package orchestrator

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// PlanReviewFailureNeedsArchitect reports plan_review failures that require architecture.md edits
// (planner cannot write architecture.md — send workflow to design instead of planning loop).
// Generic checklist wording ("architecture.md and plan.md must agree on store API names") must not
// escalate; only explicit architecture revision signals do.
func PlanReviewFailureNeedsArchitect(summary string) bool {
	lower := strings.ToLower(strings.TrimSpace(summary))
	if lower == "" {
		return false
	}
	if planReviewFailureIsPlannerOwned(lower) {
		return false
	}
	if strings.Contains(lower, "revise architecture") ||
		strings.Contains(lower, "rewrite architecture") ||
		strings.Contains(lower, "architecture.md must") ||
		strings.Contains(lower, "architecture drift") ||
		strings.Contains(lower, "architecture_failure") {
		return true
	}
	if !strings.Contains(lower, "architecture.md") {
		return false
	}
	return strings.Contains(lower, "store api signature") ||
		strings.Contains(lower, "signatures drift") ||
		strings.Contains(lower, "context.context") ||
		strings.Contains(lower, "package-level") ||
		(strings.Contains(lower, "drift") && strings.Contains(lower, "spec"))
}

func planReviewFailureIsPlannerOwned(lower string) bool {
	plannerOwned := []string{
		"planner must",
		"missing bead",
		"duplicate",
		"bd delete",
		"bd create",
		"zero open implement",
		"no open implement",
		"no implement bead",
		"integration contract",
		"plan.md is missing",
		"plan.md missing",
		"plan.md does not",
		"plan.md incorrectly",
		"beads database not initialized",
		"bd list fails",
		"bd list command failed",
	}
	for _, needle := range plannerOwned {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// PlanReviewSpuriousFailureReason returns guidance when a plan_review failure summary cites
// issues that contradict mechanical checks (empty string when not spurious).
func PlanReviewSpuriousFailureReason(townRoot, rig, summary string, v WorkflowValidation) string {
	v = v.ForActivePhase()
	lower := strings.ToLower(summary)
	if !profileHasServerEntrypoint(v) &&
		planReviewSummaryClaimsMissingIntegrationContract(lower) {
		return "Integration contract is not required in the active phase (no cmd/.../main.go in required_files). Do not fail for a missing ## Integration contract."
	}
	if planReviewSummaryClaimsMissingImplementBead(lower) {
		covered, err := PlanningBeadCoverageSatisfied(townRoot, rig, v)
		if err == nil && covered {
			return "Implement beads exist for every active-phase required_files path (open, in_progress, or closed with green artifacts). Re-run `bd list --status=open,in_progress,closed` — do not fail for a missing bead."
		}
	}
	if planReviewSummaryClaimsDuplicateImplementBead(lower) {
		hasDupes, err := hasDuplicateCanonicalImplementBeads(townRoot, rig, v)
		if err == nil && !hasDupes {
			return "No duplicate canonical implement beads exist — closed beads labeled `gt:implement-superseded:<canonical-id>` are already deduplicated historical audit records and must not be flagged as duplicates."
		}
	}
	return ""
}

func planReviewSummaryClaimsMissingIntegrationContract(lower string) bool {
	if !strings.Contains(lower, "integration contract") {
		return false
	}
	// Explicit acknowledgements that an integration contract is NOT required
	// must not trigger the spurious-failure guard when QA is reporting other
	// legitimate blocking defects.
	negators := []string{
		"no integration contract",
		"does not require an integration contract",
		"does not require integration contract",
		"not require an integration contract",
		"not require integration contract",
		"integration contract is not required",
		"integration contract not required",
		"integration contract: not required",
		"without needing an integration contract",
	}
	for _, n := range negators {
		if strings.Contains(lower, n) {
			return false
		}
	}
	return true
}

func planReviewSummaryClaimsDuplicateImplementBead(lower string) bool {
	return strings.Contains(lower, "duplicate implementation bead") ||
		strings.Contains(lower, "duplicate canonical") ||
		strings.Contains(lower, "duplicate bead") ||
		strings.Contains(lower, "superseded duplicate")
}

func hasDuplicateCanonicalImplementBeads(townRoot, rig string, v WorkflowValidation) (bool, error) {
	v = v.ForActivePhase()
	owners := map[string]map[string]bool{}
	for _, status := range []string{"open", "in_progress", "closed"} {
		rows, err := listImplementBeadsForGuard(townRoot, rig, v, status)
		if err != nil {
			return false, err
		}
		for _, b := range rows {
			path := NormalizePlannerBeadPath(ExtractPathFromBeadTitle(b.Title, v.BeadTitleContains), v.LayoutRoot, rig)
			if path == "" {
				continue
			}
			if len(v.RequiredFiles) > 0 && !pathMatchesRequiredForProfile(path, v.RequiredFiles, v) {
				continue
			}
			if owners[path] == nil {
				owners[path] = map[string]bool{}
			}
			owners[path][b.ID] = true
			if len(owners[path]) > 1 {
				return true, nil
			}
		}
	}
	return false, nil
}

func planReviewSummaryClaimsMissingImplementBead(lower string) bool {
	return strings.Contains(lower, "missing bead") ||
		strings.Contains(lower, "bead coverage is missing") ||
		strings.Contains(lower, "no 'implement") ||
		strings.Contains(lower, "no implement bead") ||
		strings.Contains(lower, "zero open") ||
		strings.Contains(lower, "zero open/in_progress") ||
		strings.Contains(lower, "do not appear in this session's bd list")
}

func allRequiredPathsCoveredByActiveBeads(townRoot, rig string, v WorkflowValidation) (bool, error) {
	v = v.ForActivePhase()
	if len(v.RequiredFiles) == 0 {
		return true, nil
	}
	for _, want := range v.RequiredFiles {
		ok, err := openBeadCoversRequiredPath(townRoot, rig, want, v)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// PlanReviewGateSatisfied reports whether plan_review success preconditions hold on disk.
func PlanReviewGateSatisfied(townRoot, rig string, v WorkflowValidation) error {
	return ValidatePlanningPhaseGate(townRoot, rig, "plan_review", v.ForActivePhase())
}

// rejectSpuriousArchitectureRework validates QA architecture_failure claims against
// actual file content before allowing the workflow to reset to design. Returns a
// rejection reason when the claim is contradicted by files on disk.
func rejectSpuriousArchitectureRework(townRoot, rig, summary string) string {
	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	lower := strings.ToLower(strings.TrimSpace(summary))

	// Check for static path complaints — only reject when QA is actively
	// faulting the static prefix, not just mentioning it in passing.
	if isStaticPrefixComplaint(lower) {
		findFiles := projectFrontendFiles(rigDir, false)
		for _, rel := range findFiles {
			abs := filepath.Join(rigDir, filepath.FromSlash(rel))
			body, err := os.ReadFile(abs)
			if err != nil {
				continue
			}
			text := string(body)
			if strings.Contains(text, "/static/") {
				return fmt.Sprintf("QA claims missing /static/ prefix but %s already uses /static/ paths on disk", rel)
			}
		}
	}

	// Check for DOM id / field name complaints — only reject when QA mentions
	// a DOM element mismatch that actually exists on disk.
	if isDOMIdComplaint(summary) {
		findFiles := projectFrontendFiles(rigDir, true)
		for _, rel := range findFiles {
			abs := filepath.Join(rigDir, filepath.FromSlash(rel))
			body, err := os.ReadFile(abs)
			if err != nil {
				continue
			}
			text := string(body)
			if htmlGetElementByIDRE.MatchString(text) {
				for _, m := range htmlGetElementByIDRE.FindAllStringSubmatch(text, -1) {
					if len(m) >= 2 {
						id := strings.TrimSpace(m[1])
						if strings.Contains(string(body), `id="`+id+`"`) || strings.Contains(string(body), `id='`+id+`'`) {
							return fmt.Sprintf("QA claims DOM id %q mismatch but it exists in on-disk files", id)
						}
					}
				}
			}
		}
	}
	return ""
}

// isStaticPrefixComplaint reports whether summary actively faults the /static/ URL prefix.
func isStaticPrefixComplaint(lower string) bool {
	if !strings.Contains(lower, "static") {
		return false
	}
	// Positive/acknowledging mentions of static paths are not complaints.
	negators := []string{
		"correct static",
		"static path",
		"references correct",
		"already uses",
	}
	for _, n := range negators {
		if strings.Contains(lower, n) {
			return false
		}
	}
	return strings.Contains(lower, "missing") ||
		strings.Contains(lower, "should use") ||
		strings.Contains(lower, "needs /static") ||
		strings.Contains(lower, "require /static") ||
		strings.Contains(lower, "expects /static") ||
		strings.Contains(lower, "not at /static") ||
		strings.Contains(lower, "prefix") ||
		strings.Contains(lower, ".js") ||
		strings.Contains(lower, ".css")
}

// isDOMIdComplaint reports whether summary actively faults a DOM element ID mismatch.
func isDOMIdComplaint(summary string) bool {
	lower := strings.ToLower(strings.TrimSpace(summary))
	if !strings.Contains(lower, "dom") && !strings.Contains(lower, "getelementbyid") &&
		!strings.Contains(lower, "id mismatch") && !strings.Contains(lower, "id not found") {
		return false
	}
	return true
}

var htmlGetElementByIDRE = regexp.MustCompile(`getElementById\s*\(\s*["']([^"']+)["']\s*\)`)

// rejectSpuriousQAFailure validates QA failure claims against on-disk files before
// allowing the workflow to return to implementation. Returns a rejection reason when
// the QA's claim is contradicted by files that already exist and are correct.
func rejectSpuriousQAFailure(townRoot, rig, summary, rawFeedback string) string {
	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	lower := strings.ToLower(strings.TrimSpace(summary))

	// If the summary explicitly reports a missing file, treat it as legitimate regardless
	// of shell-error noise in rawFeedback (e.g. from a failed smoke-test subprocess).
	if strings.Contains(lower, "does not exist") || strings.Contains(lower, "missing") ||
		strings.Contains(lower, "no such file") || strings.Contains(lower, "missing file") {
		return ""
	}

	// A substantive SPEC-compliance / layout complaint in the summary is legitimate
	// and must never be overridden by shell-error noise in rawFeedback. A failed
	// smoke-test subprocess can leak "command not found" into feedback even when the
	// QA's real finding is that the implementation violates the SPEC layout tree
	// (e.g. extra cmd/ or internal/ packages where SPEC requires a single main.go).
	// Such violations are invisible to `go test ./...` passing, so phaseVerifyPasses
	// must not veto them.
	if summaryComplainsAboutSpecLayout(lower) {
		return ""
	}

	// Only a pure command-execution complaint can be retried here. Shell noise
	// in captured feedback does not disprove substantive review findings.
	if strings.HasPrefix(lower, "command not found:") || strings.HasPrefix(lower, "no such file or directory:") {
		if phaseVerifyPasses(townRoot, rig) {
			return "QA verification command failed although the configured phase verify passes; correct the command/environment, inspect the artifacts, and report the actual review outcome. Passing verification does not establish SPEC compliance."
		}
		return ""
	}
	// Not a shell error — QA may have found a legitimate issue. Fall through to heuristic matching.
	if strings.Contains(lower, "collected 0 items") || strings.Contains(lower, "no tests ran") ||
		strings.Contains(lower, "no tests found") {
		if !hasAnyTestFiles(rigDir) {
			return "QA claims missing/empty tests but no test file exists on disk — test bead not yet implemented. Re-run QA after implementation completes."
		}
	}
	return ""
}

func isFailureKeyWord(summary string) bool {
	lower := strings.ToLower(summary)
	for _, w := range []string{"missing", "not found", "no such", "does not exist",
		"broken", "incomplete", "truncated", "missing file", "doesn't exist",
		"exit status", "can't cd", "cannot cd", "command not found"} {
		if strings.Contains(lower, w) {
			return true
		}
	}
	return false
}

// summaryComplainsAboutSpecLayout reports whether a QA failure summary faults the
// implementation for deviating from the SPEC layout / required file set — e.g.
// extra packages, files not in SPEC, or code that belongs in a different file.
// Such complaints are substantive; a passing `go test ./...` does not contradict
// them, so the spurious-QA guard must not veto them.
func summaryComplainsAboutSpecLayout(lower string) bool {
	if lower == "" {
		return false
	}
	for _, needle := range []string{
		"does not match spec",
		"does not follow spec",
		"violates the literal layout",
		"violates the spec",
		"layout prescribed",
		"layout tree",
		"not in the spec",
		"not listed in spec",
		"spec only allows",
		"spec requires",
		"spec allows",
		"single file",
		"unnecessary abstraction",
		"yagni",
		"extra package",
		"extra file",
		"should not exist",
		"not part of the spec",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func phaseVerifyPasses(townRoot, rig string) bool {
	v, ok, err := LoadRigWorkflowProfileFile(townRoot, rig)
	if err != nil || !ok {
		return false
	}
	v = v.ForActivePhase()
	return ImplementationPhaseVerifyOK(townRoot, rig, v) == nil
}

func hasPassingPythonTests(rigDir string) bool {
	venvBin := filepath.Join(rigDir, ".venv", "bin", "python3")
	if _, err := os.Stat(venvBin); err != nil {
		return false
	}
	cmd := exec.Command(venvBin, "-m", "pytest", "--collect-only", "-q")
	cmd.Dir = rigDir
	cmd.Env = append(os.Environ(), "PYTHONPATH="+rigDir)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "test") && !strings.Contains(string(out), "no tests ran")
}

func hasValidFrontendArtifacts(rigDir string) bool {
	for _, rel := range []string{"frontend/index.html", "frontend/game/main.js"} {
		data, err := os.ReadFile(filepath.Join(rigDir, rel))
		if err != nil || len(data) < 50 {
			return false
		}
	}
	return true
}

func hasAnyTestFiles(rigDir string) bool {
	found := false
	_ = filepath.WalkDir(rigDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || found {
			return nil
		}
		if d.IsDir() {
			base := strings.ToLower(d.Name())
			if base == ".venv" || base == "node_modules" || base == ".git" || base == ".gastown" {
				return filepath.SkipDir
			}
			return nil
		}
		name := strings.ToLower(d.Name())
		if strings.HasPrefix(name, "test_") || strings.HasSuffix(name, "_test.py") ||
			strings.HasSuffix(name, "_test.go") {
			found = true
		}
		return nil
	})
	return found
}

func projectFrontendFiles(rigDir string, includeScripts bool) []string {
	var files []string
	_ = filepath.WalkDir(rigDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".beads", "node_modules", ".venv", "venv":
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "index.html" || (includeScripts && (strings.HasSuffix(d.Name(), ".js") || strings.HasSuffix(d.Name(), ".ts"))) {
			if rel, err := filepath.Rel(rigDir, path); err == nil {
				files = append(files, rel)
			}
		}
		return nil
	})
	return files
}
