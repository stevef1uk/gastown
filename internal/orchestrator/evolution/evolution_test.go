package evolution

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/events"
	"github.com/steveyegge/gastown/internal/orchestrator"
	"gopkg.in/yaml.v3"
)

func TestMineHarvesterAggregatesEventsAndLearnings(t *testing.T) {
	townRoot := t.TempDir()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	// Write sample workflow_transition events.
	evs := []events.Event{
		{
			Timestamp: now.Add(-2 * time.Hour).Format(time.RFC3339),
			Type:      events.TypeWorkflowTransition,
			Payload: map[string]interface{}{
				"template_id": "rig-flow",
				"from_state":  "qa_review",
				"to_state":    "implementation",
				"outcome":     "failure",
				"role":        "qa",
			},
		},
		{
			Timestamp: now.Add(-1 * time.Hour).Format(time.RFC3339),
			Type:      events.TypeWorkflowTransition,
			Payload: map[string]interface{}{
				"template_id": "rig-flow",
				"from_state":  "qa_review",
				"to_state":    "implementation",
				"outcome":     "failure",
				"role":        "qa",
			},
		},
		{
			Timestamp: now.Add(-30 * time.Minute).Format(time.RFC3339),
			Type:      events.TypeWorkflowTransition,
			Payload: map[string]interface{}{
				"template_id": "rig-flow",
				"from_state":  "qa_review",
				"to_state":    "implementation",
				"outcome":     "failure",
				"role":        "qa",
			},
		},
		{
			Timestamp: now.Add(-10 * time.Minute).Format(time.RFC3339),
			Type:      events.TypeWorkflowTransition,
			Payload: map[string]interface{}{
				"template_id": "rig-flow",
				"from_state":  "qa_review",
				"to_state":    "done",
				"outcome":     "success",
				"role":        "qa",
			},
		},
		// Stale event outside 7-day window.
		{
			Timestamp: now.Add(-20 * 24 * time.Hour).Format(time.RFC3339),
			Type:      events.TypeWorkflowTransition,
			Payload: map[string]interface{}{
				"template_id": "rig-flow",
				"from_state":  "design_review",
				"to_state":    "design",
				"outcome":     "failure",
				"role":        "qa",
			},
		},
	}

	var lines []string
	for _, ev := range evs {
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatalf("marshal event: %v", err)
		}
		lines = append(lines, string(b))
	}
	if err := os.WriteFile(filepath.Join(townRoot, events.EventsFile), []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatalf("write events: %v", err)
	}

	// Write town-scoped and project-scoped learnings.
	townLearnPath := orchestrator.TownStackLearningsPath(townRoot, "go")
	if err := os.MkdirAll(filepath.Dir(townLearnPath), 0755); err != nil {
		t.Fatalf("mkdir town learnings: %v", err)
	}
	store := orchestrator.LearningsStore{
		Version: 1,
		Entries: []orchestrator.LearningEntry{
			{
				Stack:  "go",
				Rule:   "Always initialize slices as []Item{} so JSON marshals [] instead of null",
				Source: "qa_rework",
				Hits:   2,
			},
			{
				Stack:  "go",
				Rule:   "QA lesson: ...(truncated)",
				Source: "qa_rework",
				Hits:   14,
			},
			{
				Stack:  "go",
				Rule:   "QA lesson: LLM returned 3 consecutive empty responses",
				Source: "qa_rework",
				Hits:   6,
			},
			{
				Stack:  "python",
				Rule:   "Test review lesson: Repair implementation beads: te-44z",
				Source: "qa_rework",
				Hits:   4,
			},
		},
	}
	b, _ := json.Marshal(store)
	if err := os.WriteFile(townLearnPath, b, 0644); err != nil {
		t.Fatalf("write town learnings: %v", err)
	}

	projLearnPath := orchestrator.ProjectLearningsPath(townRoot, "demo")
	if err := os.MkdirAll(filepath.Dir(projLearnPath), 0755); err != nil {
		t.Fatalf("mkdir project learnings: %v", err)
	}
	projStore := orchestrator.LearningsStore{
		Version: 1,
		Entries: []orchestrator.LearningEntry{
			{
				Stack:  "go",
				Rule:   "Always initialize slices as []Item{} so JSON marshals [] instead of null.",
				Source: "agent",
				Hits:   2,
			},
		},
	}
	pb, _ := json.Marshal(projStore)
	if err := os.WriteFile(projLearnPath, pb, 0644); err != nil {
		t.Fatalf("write project learnings: %v", err)
	}

	report, err := Mine(MineOptions{
		TownRoot:          townRoot,
		WindowDays:        7,
		MinGraduationHits: 3,
		Now:               now,
	})
	if err != nil {
		t.Fatalf("Mine failed: %v", err)
	}

	if report.EventsScanned != 4 {
		t.Fatalf("expected 4 events scanned within 7d window, got %d", report.EventsScanned)
	}
	if len(report.ReworkHotspots) != 1 {
		t.Fatalf("expected 1 rework hotspot, got %d", len(report.ReworkHotspots))
	}
	h := report.ReworkHotspots[0]
	if h.FromState != "qa_review" || h.Count != 3 || h.TotalStateRuns != 4 {
		t.Fatalf("unexpected hotspot: %+v", h)
	}
	if len(report.GraduationCandidates) != 1 {
		t.Fatalf("expected 1 graduation candidate, got %d", len(report.GraduationCandidates))
	}
	if report.GraduationCandidates[0].TotalHits != 4 {
		t.Fatalf("expected merged hits=4, got %d", report.GraduationCandidates[0].TotalHits)
	}
	if report.NoiseRulesFiltered != 3 {
		t.Fatalf("expected 3 noise rules filtered, got %d", report.NoiseRulesFiltered)
	}
	if report.EventsFilteredWindow != 1 {
		t.Fatalf("expected 1 stale event filtered by window, got %d", report.EventsFilteredWindow)
	}
	if got := orchestrator.ExtractQAReworkLearning("qa_review", "...(truncated)\nAlways set Content-Type: application/json on API responses."); !strings.Contains(got, "Content-Type") {
		t.Fatalf("expected ExtractQAReworkLearning to skip ...(truncated) line, got %q", got)
	}
	if got := orchestrator.ExtractQAReworkLearning("qa_review", "LLM returned 3 consecutive empty responses"); got != "" {
		t.Fatalf("expected infra error to be dropped, got %q", got)
	}
	if report.TopRecommendation.Kind != "reduce_rework_hotspot" {
		t.Fatalf("expected reduce_rework_hotspot recommendation, got %+v", report.TopRecommendation)
	}
	if !strings.Contains(report.FormatMarkdown(), "qa_review -> implementation") {
		t.Fatalf("expected markdown report to include hotspot transition")
	}
}

func TestGuardrailsAllowlistAndBudgets(t *testing.T) {
	allowed := []string{
		"internal/orchestrator/town/prompts/rig-flow/qa_review.md",
		"internal/orchestrator/town/standards/go.md",
		"internal/orchestrator/town/STANDARDS.md",
		"internal/orchestrator/town/SECURITY_STANDARDS.md",
	}
	if v := ValidateChangedPaths(allowed); len(v) != 0 {
		t.Fatalf("expected allowed paths to pass, got violations: %+v", v)
	}

	forbidden := []string{
		"internal/orchestrator/evolution/fixtures/go-non-nil-json-slice.yaml",
		"internal/orchestrator/evolution/eval.go",
		"internal/orchestrator/town/prompts/self-improve/propose_patch.md",
		"internal/orchestrator/town/templates/rig-flow.yaml",
		"gt-model-eval/promptfooconfig.yaml",
	}
	if v := ValidateChangedPaths(forbidden); len(v) != len(forbidden) {
		t.Fatalf("expected %d violations for forbidden paths, got %d: %+v", len(forbidden), len(v), v)
	}

	// Standard byte budget (>900 bytes fails).
	bigStd := []byte(strings.Repeat("x", MaxStandardBytes+10))
	if v := CheckAssetBudget("internal/orchestrator/town/standards/go.md", []byte("ok"), bigStd); v == nil {
		t.Fatalf("expected standard byte budget violation")
	}
	okStd := []byte(strings.Repeat("x", MaxStandardBytes))
	if v := CheckAssetBudget("internal/orchestrator/town/standards/go.md", []byte("ok"), okStd); v != nil {
		t.Fatalf("expected standard within budget to pass, got: %+v", v)
	}

	// Prompt growth budget.
	basePrompt := []byte(strings.Repeat("a", 2000))
	tooBigPrompt := []byte(strings.Repeat("a", 2700)) // +700 > max(300, 600)
	if v := CheckAssetBudget("internal/orchestrator/town/prompts/rig-flow/qa_review.md", basePrompt, tooBigPrompt); v == nil {
		t.Fatalf("expected prompt growth budget violation")
	}
	okPrompt := []byte(strings.Repeat("a", 2500)) // +500 <= 600
	if v := CheckAssetBudget("internal/orchestrator/town/prompts/rig-flow/qa_review.md", basePrompt, okPrompt); v != nil {
		t.Fatalf("expected prompt within growth budget to pass, got: %+v", v)
	}
}

type fakeCompleter struct {
	fn func(systemPrompt, userPrompt string) string
}

func (f fakeCompleter) Complete(_ context.Context, systemPrompt, userPrompt string) (string, error) {
	return f.fn(systemPrompt, userPrompt), nil
}

func TestRunEvalImprovementAndRegressionGate(t *testing.T) {
	repoDir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")

	relAsset := "internal/orchestrator/town/standards/go.md"
	fullAsset := filepath.Join(repoDir, filepath.FromSlash(relAsset))
	if err := os.MkdirAll(filepath.Dir(fullAsset), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(fullAsset, []byte("# Go Standards\n- Wrap errors with %w.\n"), 0644); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "baseline")

	// Candidate adds the non-nil slice rule.
	if err := os.WriteFile(fullAsset, []byte("# Go Standards\n- Wrap errors with %w.\n- Always initialize slices as []Item{} for JSON.\n"), 0644); err != nil {
		t.Fatalf("write candidate: %v", err)
	}

	// Fake model only emits []Item{} when the rule is present in systemPrompt.
	fake := fakeCompleter{
		fn: func(sys, _ string) string {
			if strings.Contains(sys, "[]Item{}") {
				return `w.Header().Set("Content-Type", "application/json"); items := []Item{}`
			}
			return `w.Header().Set("Content-Type", "application/json"); var items []Item`
		},
	}

	sc, err := RunEval(context.Background(), EvalConfig{
		RepoDir:            repoDir,
		BaseRef:            "HEAD",
		Repeat:             2,
		RequireImprovement: true,
		ClientForRole: func(_ string) (Completer, error) {
			return fake, nil
		},
	})
	if err != nil {
		t.Fatalf("RunEval failed: %v", err)
	}
	if !sc.Passed {
		t.Fatalf("expected eval scorecard to pass, got failure=%q\n%s", sc.FailureReason, sc.FormatMarkdown())
	}
	if sc.Improvements != 1 || sc.Regressions != 0 {
		t.Fatalf("expected 1 improvement and 0 regressions, got %+v", sc)
	}

	// Now flip the fake so candidate regresses.
	regressFake := fakeCompleter{
		fn: func(sys, _ string) string {
			if strings.Contains(sys, "[]Item{}") {
				return `var items []Item`
			}
			return `w.Header().Set("Content-Type", "application/json"); items := []Item{}`
		},
	}
	scReg, err := RunEval(context.Background(), EvalConfig{
		RepoDir: repoDir,
		BaseRef: "HEAD",
		ClientForRole: func(_ string) (Completer, error) {
			return regressFake, nil
		},
	})
	if err != nil {
		t.Fatalf("RunEval regression test failed: %v", err)
	}
	if scReg.Passed || scReg.Regressions != 1 {
		t.Fatalf("expected regression to fail gate, got %+v", scReg)
	}
}

func TestEvaluateAssertionsValidJSON(t *testing.T) {
	out := "```json\n{\"outcome\": \"failure\", \"summary\": \"tests failed\"}\n```"
	res := EvaluateAssertions(out, []Assertion{
		{Type: "valid_json", JSONField: "outcome", JSONEquals: "failure"},
		{Type: "valid_json", JSONField: "summary"},
		{Type: "max_chars", MaxChars: 200},
	})
	for _, r := range res {
		if !r.Passed {
			t.Fatalf("expected assertion %s to pass, got %+v", r.Type, r)
		}
	}
}

func TestSelfImproveTemplateAndPromptsValid(t *testing.T) {
	townDir := filepath.Join("..", "town")
	tplPath := filepath.Join(townDir, "templates", "self-improve.yaml")
	data, err := os.ReadFile(tplPath)
	if err != nil {
		t.Fatalf("read self-improve.yaml: %v", err)
	}
	var tpl orchestrator.WorkflowTemplate
	if err := yaml.Unmarshal(data, &tpl); err != nil {
		t.Fatalf("unmarshal self-improve.yaml: %v", err)
	}
	if tpl.ID != "self-improve" || tpl.InitialState != "mine_failures" {
		t.Fatalf("unexpected template header: id=%q initial=%q", tpl.ID, tpl.InitialState)
	}
	for name, st := range tpl.States {
		if st.PromptFile != "" {
			p := filepath.Join(townDir, filepath.FromSlash(st.PromptFile))
			if _, err := os.Stat(p); err != nil {
				t.Fatalf("state %q references missing prompt_file %q: %v", name, st.PromptFile, err)
			}
		}
		for outcome, tr := range st.Transitions {
			if _, ok := tpl.States[tr.To]; !ok {
				t.Fatalf("state %q transition %q points to unknown state %q", name, outcome, tr.To)
			}
		}
	}
}
