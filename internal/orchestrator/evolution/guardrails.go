package evolution

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// MaxStandardBytes mirrors maxCodingStandardsContextBytes (900) so graduated
	// stack standards never truncate silently at prompt-injection time.
	MaxStandardBytes = 900

	// MaxPromptGrowthRatio bounds prompt expansion per evolution proposal (15%).
	MaxPromptGrowthRatio = 0.15

	// MinPromptGrowthFloor allows small prompts to add up to 600 bytes.
	MinPromptGrowthFloor = 600
)

// GuardrailViolation describes a single allowlist or budget failure.
type GuardrailViolation struct {
	Path   string `json:"path"`
	Rule   string `json:"rule"`
	Detail string `json:"detail"`
}

// GuardrailResult aggregates diff allowlist and size-budget checks.
type GuardrailResult struct {
	OK           bool                 `json:"ok"`
	ChangedFiles []string             `json:"changed_files"`
	Violations   []GuardrailViolation `json:"violations,omitempty"`
}

// IsAllowedEvolutionPath reports whether relPath is eligible for Level 2
// automated prompt/standard evolution. Eval fixtures, Go source, and the
// self-improve meta-workflow itself are strictly forbidden.
func IsAllowedEvolutionPath(relPath string) bool {
	p := filepath.ToSlash(strings.TrimSpace(relPath))
	p = strings.TrimPrefix(p, "./")
	if p == "" || strings.Contains(p, "..") {
		return false
	}

	// Never allow modifying the meta-workflow's own prompts in Level 2.
	if strings.HasPrefix(p, "internal/orchestrator/town/prompts/self-improve/") {
		return false
	}
	// Allow per-state workflow prompts (Markdown only).
	if strings.HasPrefix(p, "internal/orchestrator/town/prompts/") && strings.HasSuffix(p, ".md") {
		return true
	}
	// Allow stack coding standards (Markdown only).
	if strings.HasPrefix(p, "internal/orchestrator/town/standards/") && strings.HasSuffix(p, ".md") {
		return true
	}
	// Allow top-level town standards docs.
	if p == "internal/orchestrator/town/STANDARDS.md" || p == "internal/orchestrator/town/SECURITY_STANDARDS.md" {
		return true
	}
	return false
}

// ValidateChangedPaths checks every modified file against the Level 2 allowlist.
func ValidateChangedPaths(paths []string) []GuardrailViolation {
	var violations []GuardrailViolation
	for _, raw := range paths {
		p := filepath.ToSlash(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if !IsAllowedEvolutionPath(p) {
			violations = append(violations, GuardrailViolation{
				Path:   p,
				Rule:   "allowlist",
				Detail: "file is outside the Level 2 allowlist (only town/prompts/<flow>/*.md excluding self-improve and town/standards/*.md may be modified)",
			})
		}
	}
	return violations
}

// CheckAssetBudget enforces size caps on stack standards and growth caps on prompts.
func CheckAssetBudget(relPath string, baseline, candidate []byte) *GuardrailViolation {
	p := filepath.ToSlash(strings.TrimSpace(relPath))
	candLen := len(bytes.TrimSpace(candidate))
	baseLen := len(bytes.TrimSpace(baseline))

	if strings.HasPrefix(p, "internal/orchestrator/town/standards/") && strings.HasSuffix(p, ".md") {
		if candLen > MaxStandardBytes {
			return &GuardrailViolation{
				Path:   p,
				Rule:   "standard_byte_budget",
				Detail: fmt.Sprintf("standard is %d bytes (limit %d bytes); prune or compress existing bullets before adding new rules", candLen, MaxStandardBytes),
			}
		}
		return nil
	}

	if strings.HasPrefix(p, "internal/orchestrator/town/prompts/") && strings.HasSuffix(p, ".md") && baseLen > 0 {
		allowedGrowth := int(float64(baseLen) * MaxPromptGrowthRatio)
		if allowedGrowth < MinPromptGrowthFloor {
			allowedGrowth = MinPromptGrowthFloor
		}
		if candLen > baseLen+allowedGrowth {
			return &GuardrailViolation{
				Path:   p,
				Rule:   "prompt_growth_budget",
				Detail: fmt.Sprintf("prompt grew from %d to %d bytes (+%d bytes; max allowed +%d bytes); tighten or prune redundant instructions", baseLen, candLen, candLen-baseLen, allowedGrowth),
			}
		}
	}
	return nil
}

// CheckRepoDiff validates all modified/untracked files in repoDir against baseRef
// (defaults to "HEAD") for allowlist compliance and size budgets.
func CheckRepoDiff(repoDir, baseRef string) (*GuardrailResult, error) {
	if strings.TrimSpace(baseRef) == "" {
		baseRef = "HEAD"
	}
	changed, err := GitChangedFiles(repoDir, baseRef)
	if err != nil {
		return nil, err
	}

	res := &GuardrailResult{
		OK:           true,
		ChangedFiles: changed,
	}
	if len(changed) == 0 {
		return res, nil
	}

	res.Violations = append(res.Violations, ValidateChangedPaths(changed)...)

	for _, rel := range changed {
		if !IsAllowedEvolutionPath(rel) {
			continue
		}
		candBytes, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		baseBytes, _ := GitShowFile(repoDir, baseRef, rel)
		if v := CheckAssetBudget(rel, baseBytes, candBytes); v != nil {
			res.Violations = append(res.Violations, *v)
		}
	}

	res.OK = len(res.Violations) == 0
	return res, nil
}

// GitChangedFiles returns deduplicated repo-relative paths modified vs baseRef
// (staged, unstaged, and untracked files).
func GitChangedFiles(repoDir, baseRef string) ([]string, error) {
	if strings.TrimSpace(baseRef) == "" {
		baseRef = "HEAD"
	}
	seen := map[string]bool{}
	var out []string

	addLines := func(raw string) {
		for _, line := range strings.Split(raw, "\n") {
			p := filepath.ToSlash(strings.TrimSpace(line))
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}

	cmd := exec.Command("git", "diff", "--name-only", baseRef)
	cmd.Dir = repoDir
	diffOut, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff --name-only %s: %w", baseRef, err)
	}
	addLines(string(diffOut))

	untrackedCmd := exec.Command("git", "ls-files", "--others", "--exclude-standard")
	untrackedCmd.Dir = repoDir
	if untrackedOut, err := untrackedCmd.Output(); err == nil {
		addLines(string(untrackedOut))
	}

	return out, nil
}

// GitShowFile returns the file contents at ref:relPath.
func GitShowFile(repoDir, ref, relPath string) ([]byte, error) {
	p := filepath.ToSlash(strings.TrimSpace(relPath))
	cmd := exec.Command("git", "show", fmt.Sprintf("%s:%s", ref, p))
	cmd.Dir = repoDir
	return cmd.Output()
}
