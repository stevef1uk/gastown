package orchestrator

import (
	"strings"
	"testing"
)

func TestIsPlanGapPlaceholderPath(t *testing.T) {
	placeholders := []string{
		"plan_gap", "plan-gap", "plan gap", "TBD", "todo", "none", "n/a", "na", "pending", "placeholder",
		"Plan_Gap", "PLAN_GAP", "pingapp/plan_gap",
	}
	for _, p := range placeholders {
		if !IsPlanGapPlaceholderPath(p) {
			t.Errorf("expected %q to be treated as a placeholder", p)
		}
	}
real := []string{
		"pingapp/requirements.txt", "pingapp/main.py", "pingapp/test_main.py",
		"pingapp/tests/test_api.py", "cmd/server/main.go", "requirements.py",
		"plan_gap.py", "pingapp/plan_gap.txt", "plan_todo.txt",
		"Dockerfile", "Makefile", "dockerfile", "makefile",
	}
	for _, f := range real {
		if IsPlanGapPlaceholderPath(f) {
			t.Errorf("expected %q to be treated as a real file path", f)
		}
	}
}
func TestFilterNonImplementPaths(t *testing.T) {
	in := []string{
		"pingapp/requirements.txt",
		"pingapp/plan_gap",
		"plan_gap",
		"plan.md",
		"architecture.md",
		"pingapp/main.py",
		"",
	}
	got := FilterNonImplementPaths(in)
	want := []string{"pingapp/requirements.txt", "pingapp/main.py"}
	if len(got) != len(want) {
		t.Fatalf("FilterNonImplementPaths = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("FilterNonImplementPaths[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestHealPhaseVerifyTestFiles_DoesNotDuplicateOwnedTest(t *testing.T) {
	v := WorkflowValidation{
		LayoutRoot:    "pingapp",
		RequiredFiles: []string{"pingapp/requirements.txt", "pingapp/main.py", "pingapp/test_main.py"},
		DeliveryPhases: []DeliveryPhase{
			{ID: "python-setup", Title: "python-setup", RequiredFiles: []string{"pingapp/requirements.txt"}},
			// core legitimately runs pytest (shared suite) but owns ONLY main.py —
			// test_main.py belongs to the test phase.
			{ID: "core", Title: "core", RequiredFiles: []string{"pingapp/main.py"}, QAVerifyCommand: "cd pingapp && pytest"},
			{ID: "test", Title: "test", RequiredFiles: []string{"pingapp/test_main.py"}, QAVerifyCommand: "cd pingapp && python -m pytest -v"},
			{ID: "integration-test", Title: "integration-test", RequiredFiles: []string{}, QAVerifyCommand: "cd pingapp && echo ok"},
		},
	}
	out := SanitizeRigFlowProfile(v)
	for _, p := range out.DeliveryPhases {
		switch p.ID {
		case "core":
			if len(p.RequiredFiles) != 1 || p.RequiredFiles[0] != "pingapp/main.py" {
				t.Errorf("core required_files = %v, want [pingapp/main.py]", p.RequiredFiles)
			}
		case "test":
			found := false
			for _, f := range p.RequiredFiles {
				if strings.HasSuffix(f, "test_main.py") {
					found = true
				}
			}
			if !found {
				t.Errorf("test phase should own test_main.py, got %v", p.RequiredFiles)
			}
		}
	}
}

func TestPairPhaseTests_PreservesTestPhaseOwnership(t *testing.T) {
	v := WorkflowValidation{
		LayoutRoot:    "pingapp",
		RequiredFiles: []string{"pingapp/requirements.txt", "pingapp/main.py", "pingapp/test_main.py"},
		DeliveryPhases: []DeliveryPhase{
			{ID: "python-setup", Title: "python-setup", RequiredFiles: []string{"pingapp/requirements.txt"}},
			{ID: "core", Title: "core", RequiredFiles: []string{"pingapp/main.py"}, QAVerifyCommand: "cd pingapp && python -c 'import sys; print(\"ok\")'"},
			// SPEC/architecture deliberately assign the unit test to the test phase
			// while its source (main.py) lives in core — pairPhaseTests must not
			// steal the test into core or empty the test phase.
			{ID: "test", Title: "test", RequiredFiles: []string{"pingapp/test_main.py"}, QAVerifyCommand: "cd pingapp && python -m pytest -v"},
			{ID: "integration-test", Title: "integration-test", RequiredFiles: []string{}},
		},
	}
	out := ClampProfileValidation(v)
	coreHasTest := false
	testHasTest := false
	var testFiles []string
	for _, p := range out.DeliveryPhases {
		switch p.ID {
		case "core":
			for _, f := range p.RequiredFiles {
				if strings.HasSuffix(f, "test_main.py") {
					coreHasTest = true
				}
			}
		case "test":
			testFiles = p.RequiredFiles
			for _, f := range p.RequiredFiles {
				if strings.HasSuffix(f, "test_main.py") {
					testHasTest = true
				}
			}
		}
	}
	if coreHasTest {
		t.Errorf("core should NOT own test_main.py after clamp, got it in core.required_files")
	}
	if !testHasTest {
		t.Errorf("test phase should own test_main.py, got %v", testFiles)
	}
}

func TestPromptVars_ExcludesSetupOnlyFromTestValidation(t *testing.T) {
	v := WorkflowValidation{
		LayoutRoot:    "pingapp",
		RequiredFiles: []string{"pingapp/requirements.txt", "pingapp/test_main.py"},
		DeliveryPhases: []DeliveryPhase{
			{ID: "python-setup", Title: "python-setup", RequiredFiles: []string{"pingapp/requirements.txt"}, QAVerifyCommand: "cd pingapp && echo 'verify ok (no automated tests for this phase)'"},
			{ID: "test", Title: "test", RequiredFiles: []string{"pingapp/test_main.py"}, QAVerifyCommand: "cd pingapp && python -m pytest -v"},
		},
		ActivePhaseIDField:   "python-setup",
		CompletedPhaseIDsField: nil,
	}
	vars := v.PromptVars()
	got := vars["test_validation_phase_ids"]
	// Setup-only active phase must be excluded; no test phase remains, so empty.
	if strings.Contains(got, "python-setup") {
		t.Errorf("test_validation_phase_ids should exclude setup-only active phase, got %q", got)
	}
	if vars["completed_phase_ids"] != "none" {
		t.Errorf("expected completed_phase_ids 'none', got %q", vars["completed_phase_ids"])
	}

	v.CompletedPhaseIDsField = []string{"core", "setup"}
	vars2 := v.PromptVars()
	if vars2["completed_phase_ids"] != "core, setup" {
		t.Errorf("expected completed_phase_ids 'core, setup', got %q", vars2["completed_phase_ids"])
	}
}

func TestPriorCompletedPhaseIDs_excludesLaterStashedPhasesDuringRewind(t *testing.T) {
	v := WorkflowValidation{
		LayoutRoot: "taskboard",
		DeliveryPhases: []DeliveryPhase{
			{ID: "phase-1-core", RequiredFiles: []string{"taskboard/internal/store/store.go"}, QAVerifyCommand: "cd taskboard && go test ./internal/store"},
			{ID: "phase-1-app", RequiredFiles: []string{"taskboard/internal/web/api.go", "taskboard/internal/store/store_test.go"}, QAVerifyCommand: "cd taskboard && go test ./..."},
			{ID: "phase-2-kanban", RequiredFiles: []string{"taskboard/internal/web/ui_content_test.go"}, QAVerifyCommand: "cd taskboard && go test ./..."},
			{ID: "phase-3-browser", RequiredFiles: []string{"taskboard/playwright/taskboard.spec.ts"}, QAVerifyCommand: "cd taskboard && npx playwright test"},
		},
		ActivePhaseIDField:      "phase-1-core",
		RewoundFromPhaseIDField: "phase-3-browser",
		CompletedPhaseIDsField:  []string{"phase-1-core", "phase-1-app", "phase-2-kanban"},
	}

	if prior := v.PriorCompletedPhaseIDs(); len(prior) != 0 {
		t.Fatalf("expected no prior completed phases when rewound to index 0, got %v", prior)
	}
	reqFiles := v.RequiredFilesForCompletedAndActive()
	if len(reqFiles) != 1 || reqFiles[0] != "taskboard/internal/store/store.go" {
		t.Fatalf("expected only phase-1-core files in RequiredFilesForCompletedAndActive during rewind, got %v", reqFiles)
	}
	scope := testPlanPhaseScope(v)
	if !scope["phase-1-core"] || scope["phase-1-app"] || scope["phase-2-kanban"] {
		t.Fatalf("expected only phase-1-core in testPlanPhaseScope during rewind, got %v", scope)
	}
	vars := v.PromptVars()
	if vars["completed_phase_ids"] != "none" {
		t.Fatalf("expected completed_phase_ids='none' during index-0 rewind, got %q", vars["completed_phase_ids"])
	}
	if vars["test_validation_phase_ids"] != "phase-1-core" {
		t.Fatalf("expected test_validation_phase_ids='phase-1-core', got %q", vars["test_validation_phase_ids"])
	}
	if !strings.Contains(vars["out_of_scope_phase_ids"], "phase-1-app") || !strings.Contains(vars["out_of_scope_phase_ids"], "phase-2-kanban") {
		t.Fatalf("expected stashed later phases in out_of_scope_phase_ids, got %q", vars["out_of_scope_phase_ids"])
	}

	// Rewound to phase-1-app: phase-1-core IS prior, phase-2-kanban is still stashed/out-of-scope.
	v.ActivePhaseIDField = "phase-1-app"
	priorApp := v.PriorCompletedPhaseIDs()
	if len(priorApp) != 1 || priorApp[0] != "phase-1-core" {
		t.Fatalf("expected only phase-1-core prior to phase-1-app, got %v", priorApp)
	}
}
