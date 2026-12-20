package orchestrator

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func completedPhaseGoCompileFailure(rigDir string, v WorkflowValidation) (int, []string, string) {
	active := v.ActivePhaseIndex()
	if !WorkflowUsesGo(v) || !v.HasPhasedDelivery() || active <= 0 {
		return -1, nil, ""
	}
	moduleDir := filepath.Join(rigDir, v.LayoutRootDir())
	if _, err := os.Stat(filepath.Join(moduleDir, "go.mod")); err != nil {
		return -1, nil, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-o", os.DevNull, "./...")
	cmd.Dir = moduleDir
	output, err := cmd.CombinedOutput()
	if err == nil || ctx.Err() != nil || GoToolchainMismatch(err, string(output)) || GoToolOutputMissingDeps(string(output)) {
		return -1, nil, ""
	}
	idx, paths := earlierPhaseDiagnosticPaths(v, GoFilePathsFromCompileOutput(string(output), v.LayoutRoot))
	return idx, paths, string(output)
}

func earlierPhaseDiagnosticPaths(v WorkflowValidation, diagnosticPaths []string) (int, []string) {
	active := v.ActivePhaseIndex()
	first := -1
	var paths []string
	for _, path := range diagnosticPaths {
		idx := v.FindDeliveryPhaseForFile(path)
		if idx < 0 || idx >= active {
			continue
		}
		if first < 0 || idx < first {
			first = idx
			paths = nil
		}
		if idx == first {
			paths = appendUniquePath(paths, path)
		}
	}
	return first, paths
}

func extractGoTestDiagnosticPaths(output string, v WorkflowValidation) []string {
	var paths []string
	if strings.TrimSpace(output) == "" {
		return nil
	}
	for _, p := range GoFilePathsFromCompileOutput(output, v.LayoutRoot) {
		paths = appendUniquePath(paths, p)
	}
	for _, p := range GoTestFailureProductionPaths(output, v.LayoutRoot) {
		paths = appendUniquePath(paths, p)
	}
	active := v.ActivePhaseIndex()
	for _, m := range goTestFailLineRE.FindAllStringSubmatch(output, -1) {
		if len(m) >= 2 {
			testPath := resolveGoTestFilePath(m[1], v.LayoutRoot, output)
			if testPath != "" {
				paths = appendUniquePath(paths, testPath)
				if src := SourcePathForCorrelatedTest(testPath, v.LayoutRoot); src != "" {
					paths = appendUniquePath(paths, src)
				}
				// Only consider other package files if the failing test itself belongs to an earlier phase.
				// If the failing test belongs to the active or a future phase, it is active-phase work
				// and must NOT falsely implicate earlier-phase files in the same package.
				testPhase := v.FindDeliveryPhaseForFile(testPath)
				if testPhase >= 0 && testPhase < active {
					for _, req := range v.UnionRequiredFiles() {
						if strings.HasSuffix(req, ".go") && !IsTestImplementPath(req) && SameImplementGoPackage(testPath, req, v.LayoutRoot) {
							paths = appendUniquePath(paths, req)
						}
					}
				}
			}
		}
	}
	return paths
}

func hasGoTestFailureMarker(output string) bool {
	return strings.Contains(output, "--- FAIL:") ||
		strings.Contains(output, "FAIL\t") ||
		strings.Contains(output, "FAIL\n") ||
		strings.Contains(output, "[build failed]") ||
		strings.Contains(output, "[setup failed]") ||
		strings.Contains(output, "FAIL:")
}

func completedPhaseGoTestFailure(rigDir string, v WorkflowValidation, failureOutput string) (int, []string, string) {
	active := v.ActivePhaseIndex()
	if !WorkflowUsesGo(v) || !v.HasPhasedDelivery() || active <= 0 {
		return -1, nil, ""
	}
	moduleDir := filepath.Join(rigDir, v.LayoutRootDir())
	if _, err := os.Stat(filepath.Join(moduleDir, "go.mod")); err != nil {
		return -1, nil, ""
	}

	// First: execute go test ./... to check actual test status in the module.
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "./...")
	cmd.Dir = moduleDir
	outputBytes, err := cmd.CombinedOutput()
	if err == nil {
		// All tests pass in the workspace! Never rewind a completed phase when tests pass.
		return -1, nil, ""
	}

	// Tests failed. Check if an earlier phase's files are responsible.
	output := string(outputBytes)
	diagnosticPaths := extractGoTestDiagnosticPaths(output, v)
	if idx, paths := earlierPhaseDiagnosticPaths(v, diagnosticPaths); idx >= 0 {
		return idx, paths, output
	}

	// If go test failed but didn't identify earlier files, check failureOutput only
	// if it contains genuine Go test failure markers.
	if strings.TrimSpace(failureOutput) != "" && hasGoTestFailureMarker(failureOutput) {
		diagPaths := extractGoTestDiagnosticPaths(failureOutput, v)
		if idx, paths := earlierPhaseDiagnosticPaths(v, diagPaths); idx >= 0 {
			return idx, paths, failureOutput
		}
	}

	return -1, nil, ""
}

func isPathTokenChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-' || b == '/' || b == '.'
}

func summaryContainsPathToken(summary, candidate string) bool {
	if summary == "" || candidate == "" {
		return false
	}
	lowerText := strings.ToLower(summary)
	lowerCand := strings.ToLower(candidate)
	start := 0
	for {
		idx := strings.Index(lowerText[start:], lowerCand)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(lowerCand)
		beforeOK := pos == 0 || !isPathTokenChar(lowerText[pos-1])
		afterOK := end == len(lowerText) || !isPathTokenChar(lowerText[end])
		if beforeOK && afterOK {
			return true
		}
		start = pos + 1
	}
}

func activePhaseHasNonGoRuntimeVerify(v WorkflowValidation) bool {
	qaCmd := strings.ToLower(strings.TrimSpace(v.ActivePhaseQAVerifyCommand()))
	for _, marker := range []string{"playwright", "cypress", "docker", "e2e", "pytest", "npm test", "curl "} {
		if strings.Contains(qaCmd, marker) {
			return true
		}
	}
	for _, rel := range v.ForActivePhase().RequiredFiles {
		if IsE2ETestPath(rel) {
			return true
		}
	}
	return false
}

func summaryHasEarlierPhaseProviderFailureSignal(v WorkflowValidation, summary string) bool {
	lower := strings.ToLower(strings.TrimSpace(summary))
	if lower == "" {
		return false
	}
	hasBlocker := false
	for _, cue := range []string{
		"blocked", "missing", "registers no", "404", "500", "timeout", "timed out",
		"fail", "not implemented", "does not exist", "undefined", "broken", "cannot",
		"no route", "no endpoint", "no handler", "no task", "must add", "need to add",
		"add ", "implement ", "repair",
	} {
		if strings.Contains(lower, cue) {
			hasBlocker = true
			break
		}
	}
	if !hasBlocker {
		return false
	}
	if strings.Contains(lower, "verify is green") && !strings.Contains(lower, "blocked") && !strings.Contains(lower, "fail") && !strings.Contains(lower, "timeout") {
		return false
	}
	if activePhaseHasNonGoRuntimeVerify(v) {
		return true
	}
	for _, cue := range []string{
		"earlier-phase", "earlier phase", "completed phase", "provider",
		"route", "endpoint", "handler", "store", "model", "api",
	} {
		if strings.Contains(lower, cue) {
			return true
		}
	}
	return false
}

// completedPhaseCitedProviderFailure detects when an active phase (e.g. browser/Playwright E2E)
// fails runtime verification even though Go build/tests pass, and the failure summary explicitly
// cites completed earlier-phase source files (by full or layout-relative directory path) as the
// missing/broken provider. Only the structured summary is scanned (never raw shell dumps).
func completedPhaseCitedProviderFailure(v WorkflowValidation, summary string) (int, []string, string) {
	active := v.ActivePhaseIndex()
	if !v.HasPhasedDelivery() || active <= 0 {
		return -1, nil, ""
	}
	summary = strings.TrimSpace(summary)
	if !summaryHasEarlierPhaseProviderFailureSignal(v, summary) {
		return -1, nil, ""
	}
	layoutPrefix := strings.Trim(strings.TrimSpace(filepath.ToSlash(v.LayoutRoot)), "/")
	if layoutPrefix != "" {
		layoutPrefix += "/"
	}
	first := -1
	var paths []string
	for i := 0; i < active; i++ {
		for _, rel := range normalizePathList(v.DeliveryPhases[i].RequiredFiles) {
			if rel == "" {
				continue
			}
			matched := summaryContainsPathToken(summary, rel)
			if !matched && layoutPrefix != "" && strings.HasPrefix(strings.ToLower(rel), strings.ToLower(layoutPrefix)) {
				stripped := rel[len(layoutPrefix):]
				if strings.Contains(stripped, "/") {
					matched = summaryContainsPathToken(summary, stripped)
				}
			}
			if !matched {
				continue
			}
			if first < 0 {
				first = i
			}
			if i == first {
				paths = appendUniquePath(paths, rel)
			}
		}
		if first >= 0 {
			break
		}
	}
	if first < 0 || len(paths) == 0 {
		return -1, nil, ""
	}
	return first, paths, summary
}

func appendCorrelatedPhaseTests(paths, phaseRequired []string, v WorkflowValidation) []string {
	out := make([]string, 0, len(paths))
	reqSet := map[string]bool{}
	for _, r := range normalizePathList(phaseRequired) {
		reqSet[r] = true
	}
	for _, p := range paths {
		out = appendUniquePath(out, p)
		if testPath := CorrelatedTestPathForSource(p, v); testPath != "" && reqSet[testPath] {
			out = appendUniquePath(out, testPath)
		}
	}
	return out
}

// RewindForCitedEarlierPhaseProvider rewinds the rig to the earliest completed delivery phase
// whose required files are explicitly cited in a structured failure/recovery summary (for example,
// when review_recovery routes implementation_rework to fix missing backend routes/methods in an
// earlier phase). Returns "", nil when no earlier-phase provider repair is cited.
func RewindForCitedEarlierPhaseProvider(townRoot, rig string, v WorkflowValidation, summary string) (string, error) {
	if townRoot == "" || rig == "" {
		return "", nil
	}
	idx, paths, cited := completedPhaseCitedProviderFailure(v, summary)
	if idx < 0 {
		return "", nil
	}
	phase := v.DeliveryPhases[idx]
	if _, err := performRewindToPhase(townRoot, rig, phase.ID, v.ActivePhaseID(), paths); err != nil {
		return "", err
	}
	reloaded, _, err := LoadRigWorkflowProfileFile(townRoot, rig)
	if err != nil {
		return "", err
	}
	reopenTargets := appendCorrelatedPhaseTests(paths, phase.RequiredFiles, v)
	reopened, err := reopenClosedImplementBeadsForPaths(townRoot, rig, reloaded.ForActivePhase(), reopenTargets)
	if err != nil {
		return "", err
	}
	_ = commitDoltWorkingSet(townRoot, rig)
	logLine := fmt.Sprintf("rewound active phase %s → %s for cited earlier-phase provider gap in %s", v.ActivePhaseID(), phase.ID, strings.Join(paths, ", "))
	if len(reopened) > 0 {
		logLine += "; reopened phase beads: " + strings.Join(reopened, ", ")
	}
	return logLine, fmt.Errorf("%s\n\nVerification summary:\n%s\nRepair this phase's files against SPEC/architecture, preserving their contracts, before returning to %s", logLine, truncateWorkflowText(cited, 4000), v.ActivePhaseID())
}

func rewindCompletedPhaseVerificationFailure(townRoot, rig string, v WorkflowValidation, failureOutput, failureSummary string) (string, error) {
	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	idx, paths, output := completedPhasePythonFailure(rigDir, v, failureOutput)
	kind := "Python verification errors"
	reopenAllPhaseFiles := true
	if idx < 0 {
		idx, paths, output = completedPhaseGoCompileFailure(rigDir, v)
		kind = "compiler errors"
	}
	if idx < 0 {
		idx, paths, output = completedPhaseGoTestFailure(rigDir, v, failureOutput)
		kind = "test failures"
	}
	if idx < 0 {
		idx, paths, output = completedPhaseCitedProviderFailure(v, failureSummary)
		kind = "cited earlier-phase provider gap"
		reopenAllPhaseFiles = false
	}
	if idx < 0 {
		return recoverSamePhaseTestFailure(townRoot, rig, v, failureOutput)
	}
	phase := v.DeliveryPhases[idx]
	if _, err := performRewindToPhase(townRoot, rig, phase.ID, v.ActivePhaseID(), paths); err != nil {
		return "", err
	}
	reloaded, _, err := LoadRigWorkflowProfileFile(townRoot, rig)
	if err != nil {
		return "", err
	}
	reopenTargets := phase.RequiredFiles
	if !reopenAllPhaseFiles {
		reopenTargets = appendCorrelatedPhaseTests(paths, phase.RequiredFiles, v)
	}
	reopened, err := reopenClosedImplementBeadsForPaths(townRoot, rig, reloaded.ForActivePhase(), reopenTargets)
	if err != nil {
		return "", err
	}
	_ = commitDoltWorkingSet(townRoot, rig)
	logLine := fmt.Sprintf("rewound active phase %s → %s for %s in %s", v.ActivePhaseID(), phase.ID, kind, strings.Join(paths, ", "))
	if len(reopened) > 0 {
		logLine += "; reopened phase beads: " + strings.Join(reopened, ", ")
	}
	return logLine, fmt.Errorf("%s\n\nVerification output:\n%s\nRepair this phase's files against SPEC/architecture, preserving their contracts, before returning to %s", logLine, truncateWorkflowText(output, 4000), v.ActivePhaseID())
}
