package evolution

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/llm"
	"github.com/steveyegge/gastown/internal/orchestrator"
)

//go:embed fixtures/*.yaml
var embeddedFixtures embed.FS

// Completer abstracts LLM completion so evals run against internal/llm.Client
// in production and deterministic fakes in tests.
type Completer interface {
	Complete(ctx context.Context, systemPrompt, userPrompt string) (string, error)
}

// Assertion defines a single deterministic check on a model response.
type Assertion struct {
	Type        string   `yaml:"type" json:"type"` // contains, not_contains, regex, not_regex, valid_json, max_chars
	Value       string   `yaml:"value,omitempty" json:"value,omitempty"`
	Pattern     string   `yaml:"pattern,omitempty" json:"pattern,omitempty"`
	IgnoreCase  bool     `yaml:"ignore_case,omitempty" json:"ignore_case,omitempty"`
	JSONField   string   `yaml:"json_field,omitempty" json:"json_field,omitempty"`
	JSONEquals  string   `yaml:"json_equals,omitempty" json:"json_equals,omitempty"`
	JSONIn      []string `yaml:"json_in,omitempty" json:"json_in,omitempty"`
	MaxChars    int      `yaml:"max_chars,omitempty" json:"max_chars,omitempty"`
	Description string   `yaml:"description,omitempty" json:"description,omitempty"`
}

// Fixture is a frozen regression test case bound to an orchestrator prompt or standard.
type Fixture struct {
	ID           string      `yaml:"id" json:"id"`
	TargetAsset  string      `yaml:"target_asset" json:"target_asset"`
	Role         string      `yaml:"role" json:"role"`
	Description  string      `yaml:"description" json:"description"`
	SystemPrefix string      `yaml:"system_prefix,omitempty" json:"system_prefix,omitempty"`
	UserPrompt   string      `yaml:"user_prompt" json:"user_prompt"`
	Assertions   []Assertion `yaml:"assertions" json:"assertions"`
}

// AssertionResult records the outcome of one Assertion.
type AssertionResult struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
	Passed      bool   `json:"passed"`
	Detail      string `json:"detail,omitempty"`
}

// FixtureComparison holds baseline vs. candidate results for a single fixture.
type FixtureComparison struct {
	FixtureID         string            `json:"fixture_id"`
	TargetAsset       string            `json:"target_asset"`
	Role              string            `json:"role"`
	BaselinePassRate  float64           `json:"baseline_pass_rate"`
	CandidatePassRate float64           `json:"candidate_pass_rate"`
	Delta             float64           `json:"delta"`
	Status            string            `json:"status"` // "improved", "unchanged", "regressed", "error"
	Error             string            `json:"error,omitempty"`
	BaselineFailures  []AssertionResult `json:"baseline_failures,omitempty"`
	CandidateFailures []AssertionResult `json:"candidate_failures,omitempty"`
}

// EvalScorecard summarizes a full baseline-vs-candidate evaluation run.
type EvalScorecard struct {
	GeneratedAt        string              `json:"generated_at"`
	BaseRef            string              `json:"base_ref"`
	Repeat             int                 `json:"repeat"`
	Guardrails         *GuardrailResult    `json:"guardrails,omitempty"`
	FixturesEvaluated  int                 `json:"fixtures_evaluated"`
	BaselinePassRate   float64             `json:"baseline_pass_rate"`
	CandidatePassRate  float64             `json:"candidate_pass_rate"`
	Delta              float64             `json:"delta"`
	Improvements       int                 `json:"improvements"`
	Regressions        int                 `json:"regressions"`
	Passed             bool                `json:"passed"`
	FailureReason      string              `json:"failure_reason,omitempty"`
	Comparisons        []FixtureComparison `json:"comparisons"`
}

// EvalConfig controls an evaluation run.
type EvalConfig struct {
	RepoDir            string
	BaseRef            string // default "HEAD"
	ExtraFixtureDir    string // optional directory with custom *.yaml fixtures
	TargetAssets       []string
	AllFixtures        bool
	Repeat             int // default 1
	RequireImprovement bool
	SkipGuardrails     bool
	ClientForRole      func(role string) (Completer, error)
}

// LoadFixtures loads embedded frozen fixtures plus any custom *.yaml fixtures in extraDir.
func LoadFixtures(extraDir string) ([]Fixture, error) {
	var fixtures []Fixture
	seen := map[string]bool{}

	loadBytes := func(name string, data []byte) error {
		var f Fixture
		if err := yaml.Unmarshal(data, &f); err != nil {
			return fmt.Errorf("parse fixture %s: %w", name, err)
		}
		if strings.TrimSpace(f.ID) == "" {
			f.ID = strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
		}
		if seen[f.ID] {
			return nil
		}
		seen[f.ID] = true
		f.TargetAsset = filepath.ToSlash(strings.TrimSpace(f.TargetAsset))
		fixtures = append(fixtures, f)
		return nil
	}

	err := fs.WalkDir(embeddedFixtures, "fixtures", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		data, rerr := embeddedFixtures.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		return loadBytes(path, data)
	})
	if err != nil {
		return nil, err
	}

	if strings.TrimSpace(extraDir) != "" {
		if entries, err := os.ReadDir(extraDir); err == nil {
			for _, de := range entries {
				if de.IsDir() || (!strings.HasSuffix(de.Name(), ".yaml") && !strings.HasSuffix(de.Name(), ".yml")) {
					continue
				}
				full := filepath.Join(extraDir, de.Name())
				data, rerr := os.ReadFile(full)
				if rerr != nil {
					return nil, rerr
				}
				if err := loadBytes(full, data); err != nil {
					return nil, err
				}
			}
		}
	}

	sort.Slice(fixtures, func(i, j int) bool {
		return fixtures[i].ID < fixtures[j].ID
	})
	return fixtures, nil
}

// DefaultRoleClient builds an internal/llm.Client using models.json and
// environment/town role configuration (no Anthropic-only dependency).
func DefaultRoleClient(townRoot, role string, timeout time.Duration) (*llm.Client, error) {
	if role == "" {
		role = "default"
	}
	endpoint := strings.TrimSpace(os.Getenv("LLM_ENDPOINT"))
	model := strings.TrimSpace(os.Getenv("LLM_MODEL"))
	if model == "" {
		model = orchestrator.GetModel(role)
	}
	if rc := config.ResolveRoleAgentConfig(role, townRoot, ""); rc != nil {
		if endpoint == "" {
			endpoint = strings.TrimSpace(rc.Env["LLM_ENDPOINT"])
		}
		if model == "" {
			model = strings.TrimSpace(rc.Env["LLM_MODEL"])
		}
	}
	if endpoint == "" {
		endpoint = config.DefaultFreerideProxyEndpoint
	}
	if model == "" {
		model = orchestrator.GetModel("default")
	}
	if model == "" {
		return nil, fmt.Errorf("no LLM model configured for role %q (check models.json or LLM_MODEL)", role)
	}
	c := llm.NewClient(endpoint, model, role, timeout)
	c.MaxTokens = 1024
	return c, nil
}

// RunEval executes guardrails and baseline-vs-candidate fixture comparisons.
func RunEval(ctx context.Context, cfg EvalConfig) (*EvalScorecard, error) {
	if strings.TrimSpace(cfg.RepoDir) == "" {
		return nil, fmt.Errorf("repo dir is required")
	}
	baseRef := strings.TrimSpace(cfg.BaseRef)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	repeat := cfg.Repeat
	if repeat <= 0 {
		repeat = 1
	}

	sc := &EvalScorecard{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		BaseRef:     baseRef,
		Repeat:      repeat,
	}

	targetSet := map[string]bool{}
	for _, a := range cfg.TargetAssets {
		if p := filepath.ToSlash(strings.TrimSpace(a)); p != "" {
			targetSet[p] = true
		}
	}

	if !cfg.SkipGuardrails {
		gr, err := CheckRepoDiff(cfg.RepoDir, baseRef)
		if err != nil {
			return nil, err
		}
		sc.Guardrails = gr
		if !gr.OK {
			sc.Passed = false
			sc.FailureReason = fmt.Sprintf("guardrail violations (%d): %s", len(gr.Violations), gr.Violations[0].Detail)
			return sc, nil
		}
		if len(targetSet) == 0 {
			for _, f := range gr.ChangedFiles {
				targetSet[f] = true
			}
		}
	}

	allFixtures, err := LoadFixtures(cfg.ExtraFixtureDir)
	if err != nil {
		return nil, err
	}

	var selected []Fixture
	for _, f := range allFixtures {
		if cfg.AllFixtures || len(targetSet) == 0 || targetSet[f.TargetAsset] {
			selected = append(selected, f)
		}
	}
	sc.FixturesEvaluated = len(selected)
	if len(selected) == 0 {
		sc.Passed = true
		return sc, nil
	}

	clientFactory := cfg.ClientForRole
	if clientFactory == nil {
		clientFactory = func(role string) (Completer, error) {
			return DefaultRoleClient(cfg.RepoDir, role, 120*time.Second)
		}
	}

	clients := map[string]Completer{}
	var baseSum, candSum float64

	for _, fx := range selected {
		client, ok := clients[fx.Role]
		if !ok {
			c, err := clientFactory(fx.Role)
			if err != nil {
				return nil, fmt.Errorf("init LLM client for role %q: %w", fx.Role, err)
			}
			clients[fx.Role] = c
			client = c
		}

		candBytes, err := os.ReadFile(filepath.Join(cfg.RepoDir, filepath.FromSlash(fx.TargetAsset)))
		if err != nil {
			return nil, fmt.Errorf("read candidate asset %s: %w", fx.TargetAsset, err)
		}
		baseBytes, err := GitShowFile(cfg.RepoDir, baseRef, fx.TargetAsset)
		if err != nil {
			// New file or non-git test dir: fall back to candidate as baseline.
			baseBytes = candBytes
		}

		comp := evaluateFixturePair(ctx, client, fx, string(baseBytes), string(candBytes), repeat)
		sc.Comparisons = append(sc.Comparisons, comp)
		baseSum += comp.BaselinePassRate
		candSum += comp.CandidatePassRate

		switch comp.Status {
		case "improved":
			sc.Improvements++
		case "regressed", "error":
			sc.Regressions++
		}
	}

	sc.BaselinePassRate = baseSum / float64(len(selected))
	sc.CandidatePassRate = candSum / float64(len(selected))
	sc.Delta = sc.CandidatePassRate - sc.BaselinePassRate

	switch {
	case sc.Regressions > 0:
		sc.Passed = false
		sc.FailureReason = fmt.Sprintf("%d fixture(s) regressed or errored", sc.Regressions)
	case cfg.RequireImprovement && sc.Improvements == 0 && sc.Delta <= 0:
		sc.Passed = false
		sc.FailureReason = "candidate did not improve over baseline (--require-improvement)"
	default:
		sc.Passed = true
	}

	return sc, nil
}

func evaluateFixturePair(ctx context.Context, client Completer, fx Fixture, baseAsset, candAsset string, repeat int) FixtureComparison {
	comp := FixtureComparison{
		FixtureID:   fx.ID,
		TargetAsset: fx.TargetAsset,
		Role:        fx.Role,
	}

	runVariant := func(assetText string) (float64, []AssertionResult, error) {
		sysPrompt := assetText
		if strings.TrimSpace(fx.SystemPrefix) != "" {
			sysPrompt = strings.TrimSpace(fx.SystemPrefix) + "\n\n" + assetText
		}
		passedRuns := 0
		var lastFailures []AssertionResult
		for i := 0; i < repeat; i++ {
			out, err := client.Complete(ctx, sysPrompt, fx.UserPrompt)
			if err != nil {
				return 0, nil, err
			}
			results := EvaluateAssertions(out, fx.Assertions)
			allOK := true
			var fails []AssertionResult
			for _, r := range results {
				if !r.Passed {
					allOK = false
					fails = append(fails, r)
				}
			}
			if allOK {
				passedRuns++
			} else {
				lastFailures = fails
			}
		}
		return float64(passedRuns) / float64(repeat), lastFailures, nil
	}

	baseRate, baseFails, err := runVariant(baseAsset)
	if err != nil {
		comp.Status = "error"
		comp.Error = fmt.Sprintf("baseline run failed: %v", err)
		return comp
	}
	candRate, candFails, err := runVariant(candAsset)
	if err != nil {
		comp.Status = "error"
		comp.Error = fmt.Sprintf("candidate run failed: %v", err)
		return comp
	}

	comp.BaselinePassRate = baseRate
	comp.CandidatePassRate = candRate
	comp.Delta = candRate - baseRate
	comp.BaselineFailures = baseFails
	comp.CandidateFailures = candFails

	switch {
	case comp.Delta < 0:
		comp.Status = "regressed"
	case comp.Delta > 0:
		comp.Status = "improved"
	default:
		comp.Status = "unchanged"
	}
	return comp
}

// EvaluateAssertions runs all deterministic assertions against a model output.
func EvaluateAssertions(output string, assertions []Assertion) []AssertionResult {
	results := make([]AssertionResult, 0, len(assertions))
	for _, a := range assertions {
		res := AssertionResult{
			Type:        a.Type,
			Description: a.Description,
		}
		switch strings.ToLower(strings.TrimSpace(a.Type)) {
		case "contains":
			hay, needle := output, a.Value
			if a.IgnoreCase {
				hay, needle = strings.ToLower(hay), strings.ToLower(needle)
			}
			res.Passed = strings.Contains(hay, needle)
			if !res.Passed {
				res.Detail = fmt.Sprintf("output did not contain %q", a.Value)
			}
		case "not_contains":
			hay, needle := output, a.Value
			if a.IgnoreCase {
				hay, needle = strings.ToLower(hay), strings.ToLower(needle)
			}
			res.Passed = !strings.Contains(hay, needle)
			if !res.Passed {
				res.Detail = fmt.Sprintf("output unexpectedly contained %q", a.Value)
			}
		case "regex":
			pat := a.Pattern
			if a.IgnoreCase && !strings.HasPrefix(pat, "(?i)") {
				pat = "(?i)" + pat
			}
			re, err := regexp.Compile(pat)
			if err != nil {
				res.Passed = false
				res.Detail = fmt.Sprintf("invalid regex %q: %v", a.Pattern, err)
			} else {
				res.Passed = re.MatchString(output)
				if !res.Passed {
					res.Detail = fmt.Sprintf("output did not match regex %q", a.Pattern)
				}
			}
		case "not_regex":
			pat := a.Pattern
			if a.IgnoreCase && !strings.HasPrefix(pat, "(?i)") {
				pat = "(?i)" + pat
			}
			re, err := regexp.Compile(pat)
			if err != nil {
				res.Passed = false
				res.Detail = fmt.Sprintf("invalid regex %q: %v", a.Pattern, err)
			} else {
				res.Passed = !re.MatchString(output)
				if !res.Passed {
					res.Detail = fmt.Sprintf("output unexpectedly matched regex %q", a.Pattern)
				}
			}
		case "valid_json":
			cleaned := stripMarkdownFences(output)
			var obj map[string]interface{}
			if err := json.Unmarshal([]byte(cleaned), &obj); err != nil {
				res.Passed = false
				res.Detail = fmt.Sprintf("invalid JSON object: %v", err)
			} else if a.JSONField != "" {
				val, ok := obj[a.JSONField]
				if !ok {
					res.Passed = false
					res.Detail = fmt.Sprintf("missing JSON field %q", a.JSONField)
				} else {
					strVal := fmt.Sprintf("%v", val)
					switch {
					case a.JSONEquals != "":
						res.Passed = strVal == a.JSONEquals
						if !res.Passed {
							res.Detail = fmt.Sprintf("field %q = %q, want %q", a.JSONField, strVal, a.JSONEquals)
						}
					case len(a.JSONIn) > 0:
						for _, allowed := range a.JSONIn {
							if strVal == allowed {
								res.Passed = true
								break
							}
						}
						if !res.Passed {
							res.Detail = fmt.Sprintf("field %q = %q, want one of %v", a.JSONField, strVal, a.JSONIn)
						}
					default:
						res.Passed = strings.TrimSpace(strVal) != ""
						if !res.Passed {
							res.Detail = fmt.Sprintf("field %q is empty", a.JSONField)
						}
					}
				}
			} else {
				res.Passed = true
			}
		case "max_chars":
			res.Passed = len(output) <= a.MaxChars
			if !res.Passed {
				res.Detail = fmt.Sprintf("output length %d exceeds max_chars %d", len(output), a.MaxChars)
			}
		default:
			res.Passed = false
			res.Detail = fmt.Sprintf("unknown assertion type %q", a.Type)
		}
		results = append(results, res)
	}
	return results
}

func stripMarkdownFences(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if idx := strings.Index(s, "\n"); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
	}
	return strings.TrimSpace(s)
}

// FormatMarkdown renders the EvalScorecard for PR descriptions and CLI output.
func (s *EvalScorecard) FormatMarkdown() string {
	var b strings.Builder
	verdict := "PASS"
	if !s.Passed {
		verdict = "FAIL"
	}
	fmt.Fprintf(&b, "# Workflow Evolution Eval Scorecard (%s)\n\n", verdict)
	fmt.Fprintf(&b, "- **Generated:** %s\n", s.GeneratedAt)
	fmt.Fprintf(&b, "- **Base Ref:** `%s` | **Repeats:** %d\n", s.BaseRef, s.Repeat)
	fmt.Fprintf(&b, "- **Fixtures Evaluated:** %d\n", s.FixturesEvaluated)
	fmt.Fprintf(&b, "- **Baseline Pass Rate:** %.1f%% | **Candidate Pass Rate:** %.1f%% (**Delta: %+.1f%%**)\n",
		s.BaselinePassRate*100, s.CandidatePassRate*100, s.Delta*100)
	fmt.Fprintf(&b, "- **Improvements:** %d | **Regressions:** %d\n", s.Improvements, s.Regressions)
	if s.FailureReason != "" {
		fmt.Fprintf(&b, "- **Failure Reason:** %s\n", s.FailureReason)
	}
	fmt.Fprintf(&b, "\n")

	if s.Guardrails != nil && len(s.Guardrails.Violations) > 0 {
		fmt.Fprintf(&b, "## Guardrail Violations\n\n")
		for _, v := range s.Guardrails.Violations {
			fmt.Fprintf(&b, "- `%s` (**%s**): %s\n", v.Path, v.Rule, v.Detail)
		}
		fmt.Fprintf(&b, "\n")
	}

	if len(s.Comparisons) > 0 {
		fmt.Fprintf(&b, "## Fixture Results\n\n")
		fmt.Fprintf(&b, "| Fixture | Asset | Baseline | Candidate | Delta | Status |\n")
		fmt.Fprintf(&b, "|---------|-------|---------:|----------:|------:|--------|\n")
		for _, c := range s.Comparisons {
			fmt.Fprintf(&b, "| `%s` | `%s` | %.0f%% | %.0f%% | %+.0f%% | **%s** |\n",
				c.FixtureID, c.TargetAsset, c.BaselinePassRate*100, c.CandidatePassRate*100, c.Delta*100, c.Status)
		}
	}
	return b.String()
}
