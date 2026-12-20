package orchestrator

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func compileRewindFixture(t *testing.T) (string, string, WorkflowValidation) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("Go toolchain unavailable")
	}
	town, rig := t.TempDir(), "mockrig"
	rigDir := filepath.Join(town, rig, "mayor", "rig")
	files := map[string]string{
		"demo/go.mod":                      "module demo\n\ngo 1.22\n",
		"demo/internal/service/service.go": "package service\n\nimport (\"fmt\"; \"net/http\")\n\nfunc Handler(w http.ResponseWriter, r *http.Request) {\n w.Header().Set(\"Content-Type\", \"text/plain\")\n fmt.Fprintf(w, \"%s %s\", r.Method, r.URL.Path)\n}\n" + strings.Repeat("// The handler responds using the incoming request.\n", 12),
		"demo/cmd/server/main.go":          "package main\n\nimport (\"net/http\"; \"demo/internal/service\")\n\nfunc main() {\n mux := http.NewServeMux()\n mux.HandleFunc(\"/\", service.MissingHandler)\n if err := http.ListenAndServe(\":0\", mux); err != nil {\n panic(err)\n }\n}\n" + strings.Repeat("// The entrypoint wires the service into the HTTP server.\n", 12),
		"demo/tests/e2e.spec.js":           "test('loads the application', async () => {});\n",
	}
	for path, content := range files {
		abs := filepath.Join(rigDir, path)
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	v := WorkflowValidation{
		LayoutRoot: "demo", TestRunner: "go", BeadTitleContains: "Implement ",
		MinImplementationFileBytes: 1, MinSubstantiveLines: 1,
		ActivePhaseIDField: "browser", CompletedPhaseIDsField: []string{"service"},
		DeliveryPhases: []DeliveryPhase{
			{ID: "service", RequiredFiles: []string{"demo/internal/service/service.go", "demo/cmd/server/main.go"}, QAVerifyCommand: "cd demo && go test ./..."},
			{ID: "browser", RequiredFiles: []string{"demo/tests/e2e.spec.js"}, QAVerifyCommand: "cd demo && npx playwright test", DependsOn: []string{"service"}},
		},
	}
	return town, rig, v
}

func TestCompletedPhaseGoCompileFailure(t *testing.T) {
	town, rig, v := compileRewindFixture(t)
	rigDir := filepath.Join(town, rig, "mayor", "rig")
	idx, paths, output := completedPhaseGoCompileFailure(rigDir, v.ForActivePhase())
	if idx != 0 || !slices.Equal(paths, []string{"demo/cmd/server/main.go"}) || !strings.Contains(output, "undefined: service.MissingHandler") {
		t.Fatalf("earlier phase compile failure: idx=%d paths=%v output=%s", idx, paths, output)
	}
	v.DeliveryPhases[0].RequiredFiles = []string{"demo/internal/service/service.go"}
	v.DeliveryPhases[1].RequiredFiles = append(v.DeliveryPhases[1].RequiredFiles, "demo/cmd/server/main.go")
	if idx, _, _ := completedPhaseGoCompileFailure(rigDir, v); idx != -1 {
		t.Fatal("active phase's own compiler error must not rewind an earlier phase")
	}
	v.DeliveryPhases[1].RequiredFiles = []string{"demo/tests/e2e.spec.js"}
	if idx, _, _ := completedPhaseGoCompileFailure(rigDir, v); idx != -1 {
		t.Fatal("unowned compiler paths must not reopen unrelated phases")
	}
	v.DeliveryPhases = append(v.DeliveryPhases, DeliveryPhase{ID: "future", RequiredFiles: []string{"demo/cmd/server/main.go"}})
	if idx, _, _ := completedPhaseGoCompileFailure(rigDir, v); idx != -1 {
		t.Fatal("future-phase compiler paths must not rewind completed work")
	}
	v.DeliveryPhases = v.DeliveryPhases[:2]
	v.DeliveryPhases[0].RequiredFiles = append(v.DeliveryPhases[0].RequiredFiles, "demo/cmd/server/main.go")
	mainPath := filepath.Join(rigDir, "demo/cmd/server/main.go")
	source, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte(strings.ReplaceAll(string(source), "MissingHandler", "Handler")), 0644); err != nil {
		t.Fatal(err)
	}
	if idx, _, _ := completedPhaseGoCompileFailure(rigDir, v); idx != -1 {
		t.Fatal("healthy earlier phases must not be reopened for a browser failure")
	}
	mod, err := os.ReadFile(filepath.Join(rigDir, "demo/go.mod"))
	if err != nil || string(mod) != "module demo\n\ngo 1.22\n" {
		t.Fatalf("compile probe changed the module manifest: %q err=%v", mod, err)
	}
}

func TestCompletedPhaseCompileRewindIgnoresInfrastructureFailures(t *testing.T) {
	for _, message := range []string{
		"cmd/server/main.go:7:14: missing go.sum entry for module providing package external/service",
		"cmd/server/main.go:7:14: compile: version does not match go tool version",
	} {
		t.Run(message, func(t *testing.T) {
			town, rig, v := compileRewindFixture(t)
			bin := t.TempDir()
			invocation := filepath.Join(bin, "invocation")
			script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$GT_COMPILE_REWIND_CALL\"\nprintf '%s\\n' '" + message + "' >&2\nexit 1\n"
			if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GT_COMPILE_REWIND_CALL", invocation)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if idx, paths, _ := completedPhaseGoCompileFailure(filepath.Join(town, rig, "mayor", "rig"), v); idx != -1 || len(paths) != 0 {
				t.Fatalf("infrastructure failure incorrectly reopened source: idx=%d paths=%v", idx, paths)
			}
			args, err := os.ReadFile(invocation)
			if err != nil || strings.TrimSpace(string(args)) != "build -mod=readonly -o "+os.DevNull+" ./..." {
				t.Fatalf("compile probe must not change module metadata or emit binaries: args=%q err=%v", args, err)
			}
		})
	}
}

func TestImplementationFailureRewindsExistingBrokenDependency(t *testing.T) {
	town, rig, v := compileRewindFixture(t)
	rigDir := filepath.Join(town, rig, "mayor", "rig")
	profileDir := filepath.Join(rigDir, ".gastown")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"version": 1, "validation": v})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "workflow-profile.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "plan.md"), []byte("# Plan\n- mock-service: Implement demo/internal/service/service.go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "SPEC.md"), []byte("# Spec\nTask service specification.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "architecture.md"), []byte("# Architecture\nService architecture.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	status := map[string]string{"mock-service": "closed", "mock-main": "closed", "mock-browser": "open"}
	beads := []PlanBead{
		{ID: "mock-service", Title: "Implement demo/internal/service/service.go per architecture"},
		{ID: "mock-main", Title: "Implement demo/cmd/server/main.go per architecture"},
		{ID: "mock-browser", Title: "Implement demo/tests/e2e.spec.js per architecture"},
	}
	setListImplementBeadsByStatusHook(t, town, rig, func(_, _ string, _ WorkflowValidation, want string) ([]PlanBead, error) {
		var result []PlanBead
		for _, bead := range beads {
			if status[bead.ID] == want {
				result = append(result, bead)
			}
		}
		return result, nil
	})
	prev := bdUpdateImplementBeadStatusHook
	t.Cleanup(func() { bdUpdateImplementBeadStatusHook = prev })
	bdUpdateImplementBeadStatusHook = func(_, _, id, state string) error { status[id] = state; return nil }
	m := NewManager(town)
	tpl := &WorkflowTemplate{ID: "compile-recovery", InitialState: "implementation", States: map[string]State{
		"implementation": {Role: "polecat", Transitions: map[string]Transition{"failure": {To: "planning"}}},
		"planning":       {Role: "planner"},
	}}
	m.LoadTemplate(tpl)
	m.instances["wf-repair"] = &WorkflowInstance{ID: "wf-repair", TemplateID: tpl.ID, CurrentState: "implementation", Status: "running", Variables: map[string]string{"rig": rig}}
	next, err := m.CompleteTask("wf-repair", "failure", rig+"/polecat", "Browser verification cannot start; backend is outside this bead's scope", "", nil)
	if err != nil || next != "implementation" {
		t.Fatalf("must route to dependency repair rather than browser planning: next=%q err=%v", next, err)
	}
	profile, ok, err := LoadRigWorkflowProfileFile(town, rig)
	if err != nil || !ok || profile.ActivePhaseID() != "service" || profile.RewoundFromPhaseIDField != "browser" {
		t.Fatalf("owning phase rewind: active=%q resume=%q err=%v", profile.ActivePhaseID(), profile.RewoundFromPhaseIDField, err)
	}
	if status["mock-service"] != "open" || status["mock-main"] != "open" || status["mock-browser"] != "open" {
		t.Fatalf("owning phase must be reopened without discarding browser work: %v", status)
	}
	rework := m.instances["wf-repair"].PendingRework
	if rework == nil || !strings.Contains(rework.Feedback, "undefined: service.MissingHandler") {
		t.Fatalf("same-state dependency repair lost its compiler feedback: %+v", rework)
	}
}

func TestCompletedPhaseGoTestFailure_passingTestsDoNotRewindOnProse(t *testing.T) {
	town, rig, v := compileRewindFixture(t)
	rigDir := filepath.Join(town, rig, "mayor", "rig")

	// Fix the handler in main.go so it compiles and passes tests
	mainPath := filepath.Join(rigDir, "demo/cmd/server/main.go")
	source, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte(strings.ReplaceAll(string(source), "MissingHandler", "Handler")), 0644); err != nil {
		t.Fatal(err)
	}

	// Active phase is "browser", completed is "service"
	// Provide prose mentioning service.go without any actual test failure
	proseSummary := "The phase verify is green, but please check demo/internal/service/service.go"
	idx, paths, _ := completedPhaseGoTestFailure(rigDir, v, proseSummary)
	if idx != -1 || len(paths) != 0 {
		t.Fatalf("passing tests must never rewind on prose mentioning earlier files: idx=%d paths=%v", idx, paths)
	}
}

func TestCompletedPhaseGoTestFailure_activePhaseTestFailureDoesNotRewindEarlierPhaseInSamePackage(t *testing.T) {
	_, _, v := compileRewindFixture(t)
	// Suppose active phase is phase 1 (browser), earlier phase 0 is service.
	// A failure line in a test belonging to phase 1 (e.g. browser_test.go) should NOT
	// cause rewind to phase 0 even if files in the same package belong to phase 0.
	output := "--- FAIL: TestBrowserUI (0.01s)\n    browser_test.go:42: element missing\nFAIL\n"
	paths := extractGoTestDiagnosticPaths(output, v)
	idx, earlierPaths := earlierPhaseDiagnosticPaths(v, paths)
	if idx != -1 || len(earlierPaths) != 0 {
		t.Fatalf("active phase test failure must not blame earlier phase files in same package: idx=%d paths=%v", idx, earlierPaths)
	}
}

func TestCompletedPhaseCitedProviderFailure_ignoresGreenVerifyProse(t *testing.T) {
	_, _, v := compileRewindFixture(t)
	proseSummary := "The phase verify is green, but please check demo/internal/service/service.go"
	if idx, paths, _ := completedPhaseCitedProviderFailure(v, proseSummary); idx != -1 || len(paths) != 0 {
		t.Fatalf("green verify prose must not trigger cited provider rewind: idx=%d paths=%v", idx, paths)
	}
}

func TestImplementationFailureRewindsCitedEarlierPhaseProviderWhenGoTestsPass(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("Go toolchain unavailable")
	}
	town, rig := t.TempDir(), "mockrig"
	rigDir := filepath.Join(town, rig, "mayor", "rig")
	files := map[string]string{
		"taskboard/go.mod": "module taskboard\n\ngo 1.22\n",
		"taskboard/internal/store/store.go": "package store\n\n// Store manages projects.\ntype Store interface{ Ping() error }\n" +
			strings.Repeat("// Store interface contract documentation line.\n", 10),
		"taskboard/internal/web/api.go": "package web\n\nimport \"net/http\"\n\n// NewMux registers project routes.\nfunc NewMux() *http.ServeMux { return http.NewServeMux() }\n" +
			strings.Repeat("// HTTP handler helper comment line.\n", 10),
		"taskboard/internal/web/api_test.go": "package web\n\nimport \"testing\"\n\nfunc TestNewMux(t *testing.T) { if NewMux() == nil { t.Fatal(\"nil\") } }\n" +
			strings.Repeat("// API test documentation line.\n", 10),
		"taskboard/cmd/taskboard/main.go": "package main\n\nimport \"taskboard/internal/web\"\n\nfunc main() { _ = web.NewMux() }\n" +
			strings.Repeat("// Server entrypoint documentation line.\n", 10),
		"taskboard/playwright/taskboard.spec.ts": "import { test } from '@playwright/test';\ntest('creates task', async () => {});\n",
	}
	for path, content := range files {
		abs := filepath.Join(rigDir, path)
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	v := WorkflowValidation{
		LayoutRoot: "taskboard", TestRunner: "go", BeadTitleContains: "Implement ",
		MinImplementationFileBytes: 1, MinSubstantiveLines: 1,
		ExplicitDeliveryContract: true,
		ActivePhaseIDField:       "phase-3-browser", CompletedPhaseIDsField: []string{"phase-1-core", "phase-1-app"},
		DeliveryPhases: []DeliveryPhase{
			{ID: "phase-1-core", RequiredFiles: []string{"taskboard/internal/store/store.go"}, QAVerifyCommand: "cd taskboard && go test ./internal/store"},
			{ID: "phase-1-app", RequiredFiles: []string{"taskboard/cmd/taskboard/main.go", "taskboard/internal/web/api.go", "taskboard/internal/web/api_test.go"}, QAVerifyCommand: "cd taskboard && go test ./..."},
			{ID: "phase-3-browser", RequiredFiles: []string{"taskboard/playwright/taskboard.spec.ts"}, QAVerifyCommand: "cd taskboard && go test ./... && ./node_modules/.bin/playwright test"},
		},
	}
	profileDir := filepath.Join(rigDir, ".gastown")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"version": 1, "validation": v})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "workflow-profile.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
	status := map[string]string{
		"ta-store":   "closed",
		"ta-main":    "closed",
		"ta-api":     "closed",
		"ta-apitest": "closed",
		"ta-spec":    "open",
	}
	beads := []PlanBead{
		{ID: "ta-store", Title: "Implement taskboard/internal/store/store.go per architecture"},
		{ID: "ta-main", Title: "Implement taskboard/cmd/taskboard/main.go per architecture"},
		{ID: "ta-api", Title: "Implement taskboard/internal/web/api.go per architecture"},
		{ID: "ta-apitest", Title: "Implement taskboard/internal/web/api_test.go per architecture"},
		{ID: "ta-spec", Title: "Implement taskboard/playwright/taskboard.spec.ts per architecture"},
	}
	setListImplementBeadsByStatusHook(t, town, rig, func(_, _ string, _ WorkflowValidation, want string) ([]PlanBead, error) {
		var result []PlanBead
		for _, bead := range beads {
			if status[bead.ID] == want {
				result = append(result, bead)
			}
		}
		return result, nil
	})
	prev := bdUpdateImplementBeadStatusHook
	t.Cleanup(func() { bdUpdateImplementBeadStatusHook = prev })
	bdUpdateImplementBeadStatusHook = func(_, _, id, state string) error { status[id] = state; return nil }

	m := NewManager(town)
	tpl := &WorkflowTemplate{ID: "provider-rewind", InitialState: "implementation", States: map[string]State{
		"implementation": {Role: "polecat", Hooks: StateHooks{ReviewFailureLimit: 3, ReviewRecoveryState: "review_recovery"}, Transitions: map[string]Transition{"failure": {To: "planning"}}},
		"planning":       {Role: "planner"},
		"review_recovery": {Role: "mayor", Transitions: map[string]Transition{"implementation_rework": {To: "implementation"}}},
	}}
	m.LoadTemplate(tpl)
	m.instances["wf-1"] = &WorkflowInstance{ID: "wf-1", TemplateID: tpl.ID, CurrentState: "implementation", Status: "running", Variables: map[string]string{"rig": rig}}

	// Raw feedback includes a noisy `find .` listing mentioning internal/store/store.go,
	// while the structured summary cites only internal/web/api.go. Must rewind to phase-1-app
	// (NOT phase-1-core) and reopen only api.go + correlated api_test.go (NOT main.go).
	summary := "ta-spec blocked: internal/web/api.go registers no task routes; Playwright times out waiting for POST /api/projects/{id}/tasks."
	noisyFeedback := "---FILES---\n./internal/store/store.go\n./cmd/taskboard/main.go\n./internal/web/api.go\n"
	next, err := m.CompleteTask("wf-1", "failure", rig+"/polecat", summary, noisyFeedback, nil)
	if err != nil || next != "implementation" {
		t.Fatalf("expected rewind back to implementation, got next=%q err=%v", next, err)
	}
	profile, ok, err := LoadRigWorkflowProfileFile(town, rig)
	if err != nil || !ok || profile.ActivePhaseID() != "phase-1-app" || profile.RewoundFromPhaseIDField != "phase-3-browser" {
		t.Fatalf("expected rewind phase-3-browser -> phase-1-app, got active=%q rewound_from=%q err=%v", profile.ActivePhaseID(), profile.RewoundFromPhaseIDField, err)
	}
	if status["ta-api"] != "open" || status["ta-apitest"] != "open" {
		t.Fatalf("expected api.go and correlated api_test.go reopened, got %v", status)
	}
	if status["ta-main"] != "closed" || status["ta-store"] != "closed" {
		t.Fatalf("unrelated beads should stay closed, got %v", status)
	}
	if got := m.instances["wf-1"].ReviewFailures["implementation:phase-1-app"]; got != 0 {
		t.Fatalf("rewound phase should not be charged a review failure, got %d", got)
	}
	if got := m.instances["wf-1"].PhaseRewinds["phase-3-browser"]; got != 1 {
		t.Fatalf("expected PhaseRewinds[phase-3-browser]=1, got %d", got)
	}

	// Simulate reaching the rewind cap on phase-3-browser: a 4th rewind attempt must NOT rewind
	// again and instead let normal failure/review_recovery handling proceed.
	if err := SetRigActivePhase(town, rig, "phase-3-browser"); err != nil {
		t.Fatal(err)
	}
	m.instances["wf-1"].CurrentState = "implementation"
	m.instances["wf-1"].PhaseRewinds["phase-3-browser"] = 3
	next2, err := m.CompleteTask("wf-1", "failure", rig+"/polecat", summary, noisyFeedback, nil)
	if err != nil || next2 != "planning" {
		t.Fatalf("after rewind cap, expected fallthrough to planning (not another rewind), got next=%q err=%v", next2, err)
	}
	profile2, ok, err := LoadRigWorkflowProfileFile(town, rig)
	if err != nil || !ok || profile2.ActivePhaseID() != "phase-3-browser" {
		t.Fatalf("after rewind cap, active phase should stay phase-3-browser, got %q err=%v", profile2.ActivePhaseID(), err)
	}
}

func TestReviewRecoveryImplementationReworkRewindsCitedEarlierPhaseProvider(t *testing.T) {
	town, rig, v := compileRewindFixture(t)
	rigDir := filepath.Join(town, rig, "mayor", "rig")
	// Make main.go compile cleanly so only cited-provider rewind applies.
	mainPath := filepath.Join(rigDir, "demo/cmd/server/main.go")
	source, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte(strings.ReplaceAll(string(source), "MissingHandler", "Handler")), 0644); err != nil {
		t.Fatal(err)
	}
	profileDir := filepath.Join(rigDir, ".gastown")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"version": 1, "validation": v})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "workflow-profile.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "plan.md"), []byte("# Plan\n- mock-service: Implement demo/internal/service/service.go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "SPEC.md"), []byte("# Spec\nTask service specification.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "architecture.md"), []byte("# Architecture\nService architecture.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	status := map[string]string{"mock-service": "closed", "mock-main": "closed", "mock-browser": "open"}
	beads := []PlanBead{
		{ID: "mock-service", Title: "Implement demo/internal/service/service.go per architecture"},
		{ID: "mock-main", Title: "Implement demo/cmd/server/main.go per architecture"},
		{ID: "mock-browser", Title: "Implement demo/tests/e2e.spec.js per architecture"},
	}
	setListImplementBeadsByStatusHook(t, town, rig, func(_, _ string, _ WorkflowValidation, want string) ([]PlanBead, error) {
		var result []PlanBead
		for _, bead := range beads {
			if status[bead.ID] == want {
				result = append(result, bead)
			}
		}
		return result, nil
	})
	prev := bdUpdateImplementBeadStatusHook
	t.Cleanup(func() { bdUpdateImplementBeadStatusHook = prev })
	bdUpdateImplementBeadStatusHook = func(_, _, id, state string) error { status[id] = state; return nil }

	m := NewManager(town)
	tpl := &WorkflowTemplate{ID: "recovery-rewind", InitialState: "review_recovery", States: map[string]State{
		"review_recovery": {Role: "mayor", Transitions: map[string]Transition{"implementation_rework": {To: "implementation"}}},
		"implementation":  {Role: "polecat"},
	}}
	m.LoadTemplate(tpl)
	m.instances["wf-rec"] = &WorkflowInstance{ID: "wf-rec", TemplateID: tpl.ID, CurrentState: "review_recovery", Status: "running", Variables: map[string]string{"rig": rig}}

	summary := "Root cause: missing task endpoints. Repair demo/internal/service/service.go to add task handlers."
	next, err := m.CompleteTask("wf-rec", "implementation_rework", "mayor", summary, "", nil)
	if err != nil || next != "implementation" {
		t.Fatalf("expected implementation transition, got next=%q err=%v", next, err)
	}
	profile, ok, err := LoadRigWorkflowProfileFile(town, rig)
	if err != nil || !ok || profile.ActivePhaseID() != "service" || profile.RewoundFromPhaseIDField != "browser" {
		t.Fatalf("expected review_recovery rewind to service, got active=%q rewound_from=%q err=%v", profile.ActivePhaseID(), profile.RewoundFromPhaseIDField, err)
	}
	if status["mock-service"] != "open" || status["mock-main"] != "closed" {
		t.Fatalf("expected only cited service bead reopened, got %v", status)
	}
}

func TestRewindToPhaseForClosedFile_reopensExistingNonStubbedFile(t *testing.T) {
	town, rig, v := compileRewindFixture(t)
	rigDir := filepath.Join(town, rig, "mayor", "rig")
	profileDir := filepath.Join(rigDir, ".gastown")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"version": 1, "validation": v})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "workflow-profile.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "plan.md"), []byte("# Plan\n- mock-service: Implement demo/internal/service/service.go\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "SPEC.md"), []byte("# Spec\nTask service specification.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigDir, "architecture.md"), []byte("# Architecture\nService architecture.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	status := map[string]string{"mock-service": "closed", "mock-main": "closed", "mock-browser": "open"}
	beads := []PlanBead{
		{ID: "mock-service", Title: "Implement demo/internal/service/service.go per architecture"},
		{ID: "mock-main", Title: "Implement demo/cmd/server/main.go per architecture"},
		{ID: "mock-browser", Title: "Implement demo/tests/e2e.spec.js per architecture"},
	}
	setListImplementBeadsByStatusHook(t, town, rig, func(_, _ string, _ WorkflowValidation, want string) ([]PlanBead, error) {
		var result []PlanBead
		for _, bead := range beads {
			if status[bead.ID] == want {
				result = append(result, bead)
			}
		}
		return result, nil
	})
	prev := bdUpdateImplementBeadStatusHook
	t.Cleanup(func() { bdUpdateImplementBeadStatusHook = prev })
	bdUpdateImplementBeadStatusHook = func(_, _, id, state string) error { status[id] = state; return nil }

	// demo/internal/service/service.go already exists and is non-stubbed on disk.
	logLine, err := RewindToPhaseForClosedFile(town, rig, "demo/internal/service/service.go", v)
	if err != nil {
		t.Fatalf("RewindToPhaseForClosedFile failed: %v", err)
	}
	if !strings.Contains(logLine, "rewound active phase browser → service") || !strings.Contains(logLine, "mock-service") {
		t.Fatalf("expected rewind log with reopened bead ID, got %q", logLine)
	}
	if status["mock-service"] != "open" {
		t.Fatalf("expected closed bead for existing non-stubbed file to be reopened, got %v", status)
	}
}
