package evolution

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/events"
	"github.com/steveyegge/gastown/internal/orchestrator"
)

const (
	DefaultWindowDays        = 30
	DefaultMinGraduationHits = 3
)

// MineOptions configures the telemetry and learnings harvester.
type MineOptions struct {
	TownRoot          string
	WindowDays        int       // 0 = all available events
	MinGraduationHits int       // default 3
	Now               time.Time // defaults to time.Now().UTC()
}

// ReworkHotspot aggregates failure/rework transitions for one (template, from_state, to_state, outcome).
type ReworkHotspot struct {
	TemplateID     string  `json:"template_id"`
	FromState      string  `json:"from_state"`
	ToState        string  `json:"to_state"`
	Outcome        string  `json:"outcome"`
	Role           string  `json:"role,omitempty"`
	Count          int     `json:"count"`
	TotalStateRuns int     `json:"total_state_runs"`
	ReworkRate     float64 `json:"rework_rate"`
	TargetPrompt   string  `json:"target_prompt,omitempty"`
}

// GraduationCandidate is a high-hit Level 1 polecat learning ready to graduate
// into a permanent stack coding standard.
type GraduationCandidate struct {
	Stack              string   `json:"stack"`
	Rule               string   `json:"rule"`
	TotalHits          int      `json:"total_hits"`
	Sources            []string `json:"sources,omitempty"`
	TargetStandardFile string   `json:"target_standard_file"`
}

// Recommendation identifies the highest-priority asset for Level 2 evolution.
type Recommendation struct {
	Kind       string `json:"kind"` // "graduate_learning", "reduce_rework_hotspot", "none"
	TargetFile string `json:"target_file,omitempty"`
	Summary    string `json:"summary"`
	Evidence   string `json:"evidence,omitempty"`
}

// EvolutionReport is the output of mining town workflow telemetry and learnings.
type EvolutionReport struct {
	GeneratedAt          string                `json:"generated_at"`
	TownRoot             string                `json:"town_root"`
	WindowDays           int                   `json:"window_days"`
	EventsScanned        int                   `json:"events_scanned"`
	EventsFilteredWindow int                   `json:"events_filtered_window,omitempty"`
	NoiseRulesFiltered   int                   `json:"noise_rules_filtered,omitempty"`
	ReworkHotspots       []ReworkHotspot       `json:"rework_hotspots"`
	GraduationCandidates []GraduationCandidate `json:"graduation_candidates"`
	TopRecommendation    Recommendation        `json:"top_recommendation"`
}

// Mine aggregates workflow transition telemetry from .events.jsonl and Level 1
// learnings stores to produce a ranked EvolutionReport.
func Mine(opts MineOptions) (*EvolutionReport, error) {
	if strings.TrimSpace(opts.TownRoot) == "" {
		return nil, fmt.Errorf("town root is required")
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	minHits := opts.MinGraduationHits
	if minHits <= 0 {
		minHits = DefaultMinGraduationHits
	}

	report := &EvolutionReport{
		GeneratedAt: now.Format(time.RFC3339),
		TownRoot:    opts.TownRoot,
		WindowDays:  opts.WindowDays,
	}

	hotspots, scanned, filteredWindow, err := mineEvents(opts.TownRoot, opts.WindowDays, now)
	if err != nil {
		return nil, err
	}
	report.EventsScanned = scanned
	report.EventsFilteredWindow = filteredWindow
	report.ReworkHotspots = hotspots

	candidates, noiseFiltered, err := mineLearnings(opts.TownRoot, minHits)
	if err != nil {
		return nil, err
	}
	report.NoiseRulesFiltered = noiseFiltered
	report.GraduationCandidates = candidates
	report.TopRecommendation = pickTopRecommendation(hotspots, candidates)

	return report, nil
}

func mineEvents(townRoot string, windowDays int, now time.Time) ([]ReworkHotspot, int, int, error) {
	paths := []string{
		filepath.Join(townRoot, events.EventsFile),
		filepath.Join(townRoot, ".feed.jsonl"),
	}
	for _, p := range paths {
		hotspots, scanned, filtered, found, err := mineEventsFromFile(p, windowDays, now)
		if err != nil {
			return nil, 0, 0, err
		}
		if found && (scanned > 0 || filtered > 0) {
			return hotspots, scanned, filtered, nil
		}
	}
	return nil, 0, 0, nil
}

func mineEventsFromFile(eventsPath string, windowDays int, now time.Time) ([]ReworkHotspot, int, int, bool, error) {
	f, err := os.Open(eventsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, 0, false, nil
		}
		return nil, 0, 0, false, fmt.Errorf("open events file: %w", err)
	}
	defer f.Close()

	var cutoff time.Time
	if windowDays > 0 {
		cutoff = now.Add(-time.Duration(windowDays) * 24 * time.Hour)
	}

	type stateKey struct {
		template string
		state    string
	}
	type edgeKey struct {
		template string
		from     string
		to       string
		outcome  string
		role     string
	}

	stateTotals := map[stateKey]int{}
	edgeCounts := map[edgeKey]int{}
	scanned := 0
	filteredWindow := 0

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev events.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Type != events.TypeWorkflowTransition {
			continue
		}
		if !cutoff.IsZero() && ev.Timestamp != "" {
			if ts, err := time.Parse(time.RFC3339Nano, ev.Timestamp); err == nil && ts.Before(cutoff) {
				filteredWindow++
				continue
			}
		}
		scanned++

		tpl := payloadString(ev.Payload, "template_id", "template")
		from := payloadString(ev.Payload, "from_state", "from")
		to := payloadString(ev.Payload, "to_state", "to")
		outcome := strings.ToLower(payloadString(ev.Payload, "outcome"))
		role := payloadString(ev.Payload, "role")
		if from == "" || outcome == "" {
			continue
		}
		if tpl == "" {
			tpl = "rig-flow"
		}
		stateTotals[stateKey{template: tpl, state: from}]++
		if isReworkOutcome(outcome, from, to) {
			edgeCounts[edgeKey{
				template: tpl,
				from:     from,
				to:       to,
				outcome:  outcome,
				role:     role,
			}]++
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, scanned, filteredWindow, true, fmt.Errorf("scan events file: %w", err)
	}

	hotspots := make([]ReworkHotspot, 0, len(edgeCounts))
	for k, count := range edgeCounts {
		total := stateTotals[stateKey{template: k.template, state: k.from}]
		rate := 0.0
		if total > 0 {
			rate = float64(count) / float64(total)
		}
		hotspots = append(hotspots, ReworkHotspot{
			TemplateID:     k.template,
			FromState:      k.from,
			ToState:        k.to,
			Outcome:        k.outcome,
			Role:           k.role,
			Count:          count,
			TotalStateRuns: total,
			ReworkRate:     rate,
			TargetPrompt:   fmt.Sprintf("internal/orchestrator/town/prompts/%s/%s.md", k.template, k.from),
		})
	}

	sort.Slice(hotspots, func(i, j int) bool {
		if hotspots[i].Count != hotspots[j].Count {
			return hotspots[i].Count > hotspots[j].Count
		}
		if hotspots[i].ReworkRate != hotspots[j].ReworkRate {
			return hotspots[i].ReworkRate > hotspots[j].ReworkRate
		}
		return hotspots[i].FromState < hotspots[j].FromState
	})

	return hotspots, scanned, filteredWindow, true, nil
}

func isReworkOutcome(outcome, from, to string) bool {
	switch outcome {
	case "failure", "fail", "rework", "timeout", "dependency_blocked", "paused", "rejected", "error":
		return true
	case "reset", "deleted", "success", "done", "ok":
		return false
	default:
		return strings.Contains(outcome, "fail") || strings.Contains(outcome, "rework") || strings.Contains(outcome, "timeout")
	}
}

func payloadString(m map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func mineLearnings(townRoot string, minHits int) ([]GraduationCandidate, int, error) {
	type ruleKey struct {
		stack string
		norm  string
	}
	type agg struct {
		stack   string
		rule    string
		hits    int
		sources map[string]bool
	}
	merged := map[ruleKey]*agg{}
	noiseFiltered := 0

	ingestFile := func(path, defaultStack string) {
		data, err := os.ReadFile(path)
		if err != nil {
			return
		}
		var store orchestrator.LearningsStore
		if err := json.Unmarshal(data, &store); err != nil {
			return
		}
		for _, entry := range store.Entries {
			rule := orchestrator.SanitizeLearningRule(entry.Rule)
			if rule == "" {
				continue
			}
			if orchestrator.IsNoiseLearningRule(rule) {
				noiseFiltered++
				continue
			}
			stack := strings.ToLower(strings.TrimSpace(entry.Stack))
			if stack == "" {
				stack = defaultStack
			}
			if stack == "" {
				continue
			}
			norm := strings.ToLower(strings.TrimRight(rule, ".!?;:"))
			key := ruleKey{stack: stack, norm: norm}
			item, ok := merged[key]
			if !ok {
				item = &agg{
					stack:   stack,
					rule:    rule,
					sources: map[string]bool{},
				}
				merged[key] = item
			}
			hits := entry.Hits
			if hits <= 0 {
				hits = 1
			}
			item.hits += hits
			if entry.Source != "" {
				item.sources[entry.Source] = true
			}
		}
	}

	// 1. Town-scoped stack learnings: {townRoot}/orchestrator/learnings/*.json
	townLearningsDir := filepath.Join(townRoot, orchestrator.TownAssetsSubdir, "learnings")
	if entries, err := os.ReadDir(townLearningsDir); err == nil {
		for _, de := range entries {
			if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
				continue
			}
			stack := strings.TrimSuffix(de.Name(), ".json")
			ingestFile(filepath.Join(townLearningsDir, de.Name()), stack)
		}
	}

	// 2. Rig-scoped learnings: {townRoot}/*/mayor/rig/.gastown/polecat-learnings.json
	if rigDirs, err := os.ReadDir(townRoot); err == nil {
		for _, de := range rigDirs {
			if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
				continue
			}
			p := orchestrator.ProjectLearningsPath(townRoot, de.Name())
			ingestFile(p, "")
		}
	}

	candidates := make([]GraduationCandidate, 0)
	for _, item := range merged {
		if item.hits < minHits {
			continue
		}
		sources := make([]string, 0, len(item.sources))
		for s := range item.sources {
			sources = append(sources, s)
		}
		sort.Strings(sources)
		candidates = append(candidates, GraduationCandidate{
			Stack:              item.stack,
			Rule:               item.rule,
			TotalHits:          item.hits,
			Sources:            sources,
			TargetStandardFile: fmt.Sprintf("internal/orchestrator/town/standards/%s.md", item.stack),
		})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].TotalHits != candidates[j].TotalHits {
			return candidates[i].TotalHits > candidates[j].TotalHits
		}
		if candidates[i].Stack != candidates[j].Stack {
			return candidates[i].Stack < candidates[j].Stack
		}
		return candidates[i].Rule < candidates[j].Rule
	})

	return candidates, noiseFiltered, nil
}

func pickTopRecommendation(hotspots []ReworkHotspot, candidates []GraduationCandidate) Recommendation {
	if len(hotspots) > 0 && hotspots[0].Count >= 3 {
		h := hotspots[0]
		return Recommendation{
			Kind:       "reduce_rework_hotspot",
			TargetFile: h.TargetPrompt,
			Summary:    fmt.Sprintf("Reduce %s rework (%s -> %s, outcome=%s)", h.TemplateID, h.FromState, h.ToState, h.Outcome),
			Evidence:   fmt.Sprintf("%d/%d runs (%.0f%% rework rate)", h.Count, h.TotalStateRuns, h.ReworkRate*100),
		}
	}
	if len(candidates) > 0 {
		c := candidates[0]
		return Recommendation{
			Kind:       "graduate_learning",
			TargetFile: c.TargetStandardFile,
			Summary:    fmt.Sprintf("Graduate %s learning into permanent standard: %s", c.Stack, c.Rule),
			Evidence:   fmt.Sprintf("%d hits across stores (sources: %s)", c.TotalHits, strings.Join(c.Sources, ", ")),
		}
	}
	if len(hotspots) > 0 {
		h := hotspots[0]
		return Recommendation{
			Kind:       "reduce_rework_hotspot",
			TargetFile: h.TargetPrompt,
			Summary:    fmt.Sprintf("Investigate %s rework (%s -> %s, outcome=%s)", h.TemplateID, h.FromState, h.ToState, h.Outcome),
			Evidence:   fmt.Sprintf("%d/%d runs (%.0f%% rework rate)", h.Count, h.TotalStateRuns, h.ReworkRate*100),
		}
	}
	return Recommendation{
		Kind:    "none",
		Summary: "No actionable rework hotspots or learning graduation candidates found.",
	}
}

// FormatMarkdown renders the EvolutionReport as human-readable Markdown.
func (r *EvolutionReport) FormatMarkdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Workflow Evolution Report\n\n")
	fmt.Fprintf(&b, "- **Generated:** %s\n", r.GeneratedAt)
	fmt.Fprintf(&b, "- **Town Root:** `%s`\n", r.TownRoot)
	fmt.Fprintf(&b, "- **Events Scanned:** %d", r.EventsScanned)
	if r.EventsFilteredWindow > 0 {
		fmt.Fprintf(&b, " (%d older than %dd window; use `--window-days 0` to include all)", r.EventsFilteredWindow, r.WindowDays)
	}
	fmt.Fprintf(&b, "\n")
	if r.NoiseRulesFiltered > 0 {
		fmt.Fprintf(&b, "- **Noise Learnings Filtered:** %d (truncated stubs, infra errors, or bead-routing notes)\n", r.NoiseRulesFiltered)
	}
	fmt.Fprintf(&b, "\n")

	fmt.Fprintf(&b, "## Top Recommendation\n\n")
	fmt.Fprintf(&b, "- **Kind:** `%s`\n", r.TopRecommendation.Kind)
	if r.TopRecommendation.TargetFile != "" {
		fmt.Fprintf(&b, "- **Target Asset:** `%s`\n", r.TopRecommendation.TargetFile)
	}
	fmt.Fprintf(&b, "- **Summary:** %s\n", r.TopRecommendation.Summary)
	if r.TopRecommendation.Evidence != "" {
		fmt.Fprintf(&b, "- **Evidence:** %s\n", r.TopRecommendation.Evidence)
	}
	fmt.Fprintf(&b, "\n")

	fmt.Fprintf(&b, "## Rework Hotspots\n\n")
	if len(r.ReworkHotspots) == 0 {
		fmt.Fprintf(&b, "_None detected._\n\n")
	} else {
		fmt.Fprintf(&b, "| Template | Transition | Outcome | Count | Rework Rate | Target Prompt |\n")
		fmt.Fprintf(&b, "|----------|------------|---------|------:|------------:|---------------|\n")
		for _, h := range r.ReworkHotspots {
			fmt.Fprintf(&b, "| `%s` | `%s -> %s` | `%s` | %d/%d | %.0f%% | `%s` |\n",
				h.TemplateID, h.FromState, h.ToState, h.Outcome, h.Count, h.TotalStateRuns, h.ReworkRate*100, h.TargetPrompt)
		}
		fmt.Fprintf(&b, "\n")
	}

	fmt.Fprintf(&b, "## Learning Graduation Candidates\n\n")
	if len(r.GraduationCandidates) == 0 {
		fmt.Fprintf(&b, "_None above hit threshold._\n")
	} else {
		fmt.Fprintf(&b, "| Stack | Hits | Target Standard | Rule |\n")
		fmt.Fprintf(&b, "|-------|-----:|-----------------|------|\n")
		for _, c := range r.GraduationCandidates {
			fmt.Fprintf(&b, "| `%s` | %d | `%s` | %s |\n",
				c.Stack, c.TotalHits, c.TargetStandardFile, c.Rule)
		}
	}
	return b.String()
}
