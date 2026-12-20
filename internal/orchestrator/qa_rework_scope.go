package orchestrator

import (
	"path/filepath"
	"strings"
)

// ImplementWriteScope carries optional cross-bead allowances during implementation (e.g. QA rework).
type ImplementWriteScope struct {
	QAReworkFromQAReview bool
	QACitedBeadIDs       map[string]bool // lowercase rig-prefixed ids from QA summary (te-*, de-*, …)
	QACitedPaths         map[string]bool // normalized paths from QA summary or findings
}

// QAReworkWriteScopeFromTransition builds write/reopen scope when QA sent the workflow back to implementation.
func QAReworkWriteScopeFromTransition(townRoot, rig, fromState, toState, summary string) ImplementWriteScope {
	if fromState != "qa_review" || toState != "implementation" || townRoot == "" || rig == "" {
		return ImplementWriteScope{}
	}
	var ids []string
	citedPaths := make(map[string]bool)
	if report, ok := ParseQAFailureReport(summary); ok {
		ids = qaFailureRepairBeadIDs(report)
		for _, f := range report.Findings {
			for _, p := range f.Paths {
				p = filepath.ToSlash(strings.TrimSpace(p))
				if p != "" {
					citedPaths[p] = true
				}
			}
		}
	} else {
		if IsQAAgentShellError(summary) {
			return ImplementWriteScope{}
		}
		known, prefix, err := ListRigBeadIDSet(townRoot, rig)
		if err != nil || prefix == "" {
			return ImplementWriteScope{}
		}
		ids = ExtractKnownRigBeadIDsFromSummary(summary, prefix, known)
	}
	if len(ids) == 0 && len(citedPaths) == 0 {
		return ImplementWriteScope{}
	}
	cited := make(map[string]bool, len(ids))
	for _, id := range ids {
		cited[strings.ToLower(strings.TrimSpace(id))] = true
	}
	return ImplementWriteScope{
		QAReworkFromQAReview: true,
		QACitedBeadIDs:       cited,
		QACitedPaths:         citedPaths,
	}
}

// BeadCited reports whether id (any case) was named in the QA failure summary.
func (s ImplementWriteScope) BeadCited(id string) bool {
	if len(s.QACitedBeadIDs) == 0 {
		return false
	}
	return s.QACitedBeadIDs[strings.ToLower(strings.TrimSpace(id))]
}

// PathCited reports whether path (normalized) was named in the QA failure summary or findings.
func (s ImplementWriteScope) PathCited(path string) bool {
	if len(s.QACitedPaths) == 0 {
		return false
	}
	norm := filepath.ToSlash(strings.TrimSpace(path))
	for p := range s.QACitedPaths {
		if norm == p || strings.HasSuffix(norm, "/"+p) || strings.HasSuffix(p, "/"+norm) {
			return true
		}
	}
	return false
}

func IsFrontendImplementPath(path string) bool {
	if IsE2ETestPath(path) {
		return false
	}
	lower := strings.ToLower(filepath.ToSlash(strings.TrimSpace(path)))
	return strings.HasSuffix(lower, ".html") ||
		strings.HasSuffix(lower, ".css") ||
		strings.HasSuffix(lower, ".js") ||
		strings.HasSuffix(lower, ".tsx") ||
		strings.HasSuffix(lower, ".ts")
}

// IsE2ETestPath reports whether the implement bead path is an end-to-end test file
// (Playwright, Cypress, or a dedicated e2e directory).
func IsE2ETestPath(path string) bool {
	lower := strings.ToLower(filepath.ToSlash(strings.TrimSpace(path)))
	if strings.Contains(lower, "/e2e/") ||
		strings.Contains(lower, "/playwright/") ||
		strings.Contains(lower, "/cypress/") {
		return true
	}
	if strings.HasSuffix(lower, ".spec.ts") ||
		strings.HasSuffix(lower, ".spec.js") ||
		strings.HasSuffix(lower, ".cy.ts") ||
		strings.HasSuffix(lower, ".cy.js") ||
		strings.HasSuffix(lower, ".test.ts") ||
		strings.HasSuffix(lower, ".test.js") {
		return true
	}
	base := strings.ToLower(filepath.Base(path))
	return base == "playwright.config.ts" ||
		base == "playwright.config.js" ||
		base == "cypress.config.ts" ||
		base == "cypress.config.js"
}

// AllowedQAReworkWebImplementWrite allows editing cited web/ files across beads after QA failure
// (e.g. align index.html and app.js when QA names both), even when one implement bead is closed.
func AllowedQAReworkWebImplementWrite(townRoot, rig, activeBead, activePath, written string, scope ImplementWriteScope, v WorkflowValidation) bool {
	if !scope.QAReworkFromQAReview || (len(scope.QACitedBeadIDs) == 0 && len(scope.QACitedPaths) == 0) {
		return false
	}
	activePath = filepath.ToSlash(strings.TrimSpace(activePath))
	written = filepath.ToSlash(strings.TrimSpace(written))
	if !IsFrontendImplementPath(written) {
		return false
	}
	required := v.RequiredFiles
	if v.HasPhasedDelivery() {
		required = v.UnionRequiredFiles()
	}
	if !pathMatchesRequired(written, required) {
		return false
	}
	if scope.PathCited(written) {
		return true
	}
	if activePath != "" && !IsFrontendImplementPath(activePath) {
		return false
	}
	if scope.BeadCited(activeBead) {
		for citedID := range scope.QACitedBeadIDs {
			p := ImplementBeadPathForID(townRoot, rig, citedID, v)
			if p != "" && IsFrontendImplementPath(p) &&
				PathMatchesImplementWrite(written, p, required, v) {
				return true
			}
		}
	}
	if id, ok := ClosedImplementBeadForPath(townRoot, rig, written, v); ok && scope.BeadCited(id) {
		return true
	}
	if id, _, ok := OpenImplementBeadForPath(townRoot, rig, written, v); ok && scope.BeadCited(id) {
		return true
	}
	return false
}

// IsE2EConfigPath reports whether path is an E2E runner configuration file
// (e.g. playwright.config.ts). Config files are validated per-file on disk so
// closing a config bead does not deadlock behind an unimplemented E2E spec bead.
func IsE2EConfigPath(path string) bool {
	switch strings.ToLower(filepath.Base(strings.TrimSpace(path))) {
	case "playwright.config.ts", "playwright.config.js", "playwright.config.mjs", "playwright.config.cjs",
		"cypress.config.ts", "cypress.config.js", "cypress.config.mjs", "cypress.config.cjs":
		return true
	default:
		return false
	}
}

// ImplementationBeadRequiresVerify reports whether closing this implement bead must
// wait for a green per-bead or phase verify. Compiled backend source and tests
// (.go, .py) and end-to-end test files (Playwright/Cypress) carry a real
// compile/test verify and stay gated. Docs, config, manifests, scripts, frontend
// assets, and other non-compiled artifacts are validated per-file on disk
// instead: requiring the phase verify for them deadlocks the queue behind a later
// source or package.json bead, because the phase command cannot go green until
// every required file exists. The full phase command is still mandatory before
// implementation can complete.
func ImplementationBeadRequiresVerify(beadPath string) bool {
	beadPath = filepath.ToSlash(strings.TrimSpace(beadPath))
	if IsE2EConfigPath(beadPath) {
		return false
	}
	if IsE2ETestPath(beadPath) {
		return true
	}
	switch strings.ToLower(filepath.Ext(beadPath)) {
	case ".go", ".py":
		return true
	}
	return false
}

// IsPlaceholderFile reports whether the path is a placeholder/marker file that is
// intentionally small or 0-byte (e.g., .gitkeep, __init__.py, pytest conftest.py).
func IsPlaceholderFile(path string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(path)))
	return base == ".gitkeep" || base == ".gitignore" || base == ".keep" || base == "__init__.py" || base == "conftest.py"
}
