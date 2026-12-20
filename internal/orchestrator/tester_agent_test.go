package orchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseTestPlanBlocksPhase(t *testing.T) {
	plan := `### req-1
Requirement: Go module initialization
Level: unit
Phase: go-module
Test file: pingapp/go.mod
Bead ID: pw-001

### req-2
Requirement: HTTP server
Level: unit
Phase: core
Test file: pingapp/cmd/server/main_test.go
Bead ID: pw-002

### req-3
Requirement: Web UI
Level: ui
Phase: web
Test file: pingapp/e2e/ping.spec.ts
Bead ID: pw-003
`
	blocks := ParseTestPlanBlocks(plan)
	if len(blocks) != 3 {
		t.Fatalf("expected 3 blocks, got %d", len(blocks))
	}
	if blocks[0].Phase != "go-module" {
		t.Errorf("block 0 phase = %q, want go-module", blocks[0].Phase)
	}
	if blocks[1].Phase != "core" {
		t.Errorf("block 1 phase = %q, want core", blocks[1].Phase)
	}
	if blocks[2].Phase != "web" {
		t.Errorf("block 2 phase = %q, want web", blocks[2].Phase)
	}
}

func TestParseTestPlanBlocksBackwardCompatible(t *testing.T) {
	plan := `### req-1
Requirement: Go module initialization
Level: unit
Test file: pingapp/go.mod
Bead ID: pw-001
`
	blocks := ParseTestPlanBlocks(plan)
	if len(blocks) != 1 {
		t.Fatalf("expected 1 block, got %d", len(blocks))
	}
	if blocks[0].Phase != "" {
		t.Errorf("block 0 phase = %q, want empty (backward compatible)", blocks[0].Phase)
	}
}

func TestValidateTestPlanSingleTestFilePerBlock(t *testing.T) {
	tests := []struct {
		name       string
		plan       string
		wantRepeat string
	}{
		{
			name: "multiple test files under one heading",
			plan: `### week1-e2e
Requirement: search
Level: ui
Test file: tests/search.spec.ts
Bead ID: closed
Phase: week1-e2e

Test file: tests/deals.spec.ts
Bead ID: crm-2
Phase: week1-e2e
`,
			wantRepeat: "week1-e2e",
		},
		{
			name: "repeated heading id with one test file each",
			plan: `### week1-e2e
Requirement: search
Level: ui
Test file: tests/search.spec.ts
Bead ID: closed
Phase: week1-e2e

### week1-e2e
Requirement: deals
Level: ui
Test file: tests/deals.spec.ts
Bead ID: crm-2
Phase: week1-e2e
`,
		},
		{
			name: "comma separated test files on one line",
			plan: `### week1-e2e
Requirement: search and deals
Level: ui
Test file: tests/search.spec.ts, tests/deals.spec.ts
Bead ID: closed
Phase: week1-e2e
`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			headings := TestPlanRepeatedTestFileHeadings(tc.plan)
			got := strings.Join(headings, ",")
			if got != tc.wantRepeat {
				t.Fatalf("repeated headings = %q, want %q", got, tc.wantRepeat)
			}
			err := ValidateTestPlanSingleTestFilePerBlock(tc.plan)
			if tc.wantRepeat == "" && err != nil {
				t.Fatalf("ValidateTestPlanSingleTestFilePerBlock() error = %v, want nil", err)
			}
			if tc.wantRepeat != "" && err == nil {
				t.Fatal("ValidateTestPlanSingleTestFilePerBlock() error = nil, want rejection")
			}
		})
	}
}

func TestValidateTestPlanRejectsRepeatedTestFileRows(t *testing.T) {
	townRoot := t.TempDir()
	rig := "demo"
	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	profileDir := filepath.Join(rigDir, ".gastown")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatalf("MkdirAll profile dir: %v", err)
	}
	profile := `{"version":1,"validation":{"delivery_phases":[{"id":"week1-e2e","required_files":["tests/search.spec.ts","tests/deals.spec.ts"]}]}}`
	if err := os.WriteFile(filepath.Join(profileDir, "workflow-profile.json"), []byte(profile), 0o644); err != nil {
		t.Fatalf("write workflow profile: %v", err)
	}
	plan := `### week1-e2e
Requirement: search
Level: ui
Test file: tests/search.spec.ts
Bead ID: closed
Phase: week1-e2e

Test file: tests/deals.spec.ts
Bead ID: closed
Phase: week1-e2e
`
	if err := os.WriteFile(TestPlanPath(rigDir), []byte(plan), 0o644); err != nil {
		t.Fatalf("write TEST_PLAN.md: %v", err)
	}
	err := validateTestPlan(townRoot, rig)
	if err == nil || !strings.Contains(err.Error(), "multiple `Test file:` rows") {
		t.Fatalf("validateTestPlan() error = %v, want repeated Test file rejection", err)
	}
}

func TestPlannedTestFilesForPhases(t *testing.T) {
	plan := `### req-1
Requirement: Go module initialization
Level: unit
Phase: go-module
Test file: pingapp/go.mod

### req-2
Requirement: HTTP server
Level: unit
Phase: core
Test file: pingapp/cmd/server/main_test.go

### req-3
Requirement: Web UI
Level: ui
Phase: web
Test file: pingapp/e2e/ping.spec.ts

### req-4
Requirement: Generic test
Level: unit
Test file: pingapp/generic_test.go
`

	// Only core phase
	files := PlannedTestFilesForPhases(plan, []string{"core"})
	if len(files) != 2 {
		t.Fatalf("expected 2 files for core phase, got %d: %v", len(files), files)
	}
	if files[0] != "pingapp/cmd/server/main_test.go" {
		t.Errorf("file 0 = %q, want pingapp/cmd/server/main_test.go", files[0])
	}
	// req-4 has no Phase, so it's always included
	if files[1] != "pingapp/generic_test.go" {
		t.Errorf("file 1 = %q, want pingapp/generic_test.go", files[1])
	}

	// Core + web phases
	files = PlannedTestFilesForPhases(plan, []string{"core", "web"})
	if len(files) != 3 {
		t.Fatalf("expected 3 files for core+web phases, got %d: %v", len(files), files)
	}

	// Empty phase list (no phases to validate - e.g., setup-only active phase with no completed phases)
	files = PlannedTestFilesForPhases(plan, nil)
	if len(files) != 0 {
		t.Fatalf("expected 0 files with nil phases (no phases to validate), got %d: %v", len(files), files)
	}
}

func TestMissingPlannedTestFilesForPhases(t *testing.T) {
	rigDir := t.TempDir()

	// Create test file for core phase only
	coreDir := filepath.Join(rigDir, "pingapp", "cmd", "server")
	if err := os.MkdirAll(coreDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coreDir, "main_test.go"), []byte("package main\nimport \"testing\"\nfunc TestMain(t *testing.T) {}"), 0644); err != nil {
		t.Fatal(err)
	}

	// Create generic test file
	if err := os.WriteFile(filepath.Join(rigDir, "pingapp", "generic_test.go"), []byte("package main\nimport \"testing\"\nfunc TestGeneric(t *testing.T) {}"), 0644); err != nil {
		t.Fatal(err)
	}

	plan := `### req-1
Requirement: Go module initialization
Level: unit
Phase: go-module
Test file: pingapp/go.mod

### req-2
Requirement: HTTP server
Level: unit
Phase: core
Test file: pingapp/cmd/server/main_test.go

### req-3
Requirement: Web UI
Level: ui
Phase: web
Test file: pingapp/e2e/ping.spec.ts

### req-4
Requirement: Generic test
Level: unit
Test file: pingapp/generic_test.go
`

	// Only core phase - should check core test and generic (no phase)
	missing := MissingPlannedTestFilesForPhases(rigDir, "", plan, []string{"core"})
	// core test exists, generic_test.go exists -> both present -> 0 missing
	if len(missing) != 0 {
		t.Fatalf("expected 0 missing for core phase, got %d: %v", len(missing), missing)
	}

	// Only web phase - web test missing, generic exists
	missing = MissingPlannedTestFilesForPhases(rigDir, "", plan, []string{"web"})
	if len(missing) != 1 {
		t.Fatalf("expected 1 missing for web phase, got %d: %v", len(missing), missing)
	}
	if missing[0] != "pingapp/e2e/ping.spec.ts" {
		t.Errorf("missing file = %q, want pingapp/e2e/ping.spec.ts", missing[0])
	}

	// go-module phase - go.mod missing, generic exists
	missing = MissingPlannedTestFilesForPhases(rigDir, "", plan, []string{"go-module"})
	if len(missing) != 1 {
		t.Fatalf("expected 1 missing for go-module phase, got %d: %v", len(missing), missing)
	}
	if missing[0] != "pingapp/go.mod" {
		t.Errorf("missing file = %q, want pingapp/go.mod", missing[0])
	}

	// No phase filter - no phases to validate (setup-only active phase)
	missing = MissingPlannedTestFilesForPhases(rigDir, "", plan, nil)
	if len(missing) != 0 {
		t.Fatalf("expected 0 missing with nil phases (no phases to validate), got %d: %v", len(missing), missing)
	}

	// "Test file: none (profile provides no automated test file)" must be ignored as a placeholder, not treated as a missing file named "none"
	planWithNone := `### go-module
Requirement: Go module initialization
Level: unit
Phase: go-module
Test file: none (profile provides no automated test file)
Bead ID: pw-001

### core
Requirement: HTTP server
Level: unit
Phase: core
Test file: none (profile provides no automated test file)
Bead ID: pw-002
`
	if got := MissingPlannedTestFilesForPhases(rigDir, "pingapp", planWithNone, []string{"go-module", "core"}); len(got) != 0 {
		t.Fatalf("expected 0 missing when Test file is 'none (...)', got %v", got)
	}
}

func TestHallucinatedTestPlanRequirements(t *testing.T) {
	specDoc := `# SPEC

### REQ-1
Requirement: GET /ping returns 200

## HTTP API
- GET /ping → 200 JSON {"message": "pong"}
`
	archDoc := `# Architecture

### REQ-1
Ownership: handlers.go
`

	t.Run("no hallucination", func(t *testing.T) {
		plan := `### REQ-1
Requirement: GET /ping returns 200
Level: unit
Test file: handlers_test.go
`
		hallucinated := HallucinatedTestPlanRequirements(plan, specDoc, archDoc)
		if len(hallucinated) != 0 {
			t.Errorf("expected no hallucinations, got %v", hallucinated)
		}
	})

	t.Run("hallucinated requirement", func(t *testing.T) {
		plan := `### REQ-1
Requirement: GET /ping returns 200
Level: unit
Test file: handlers_test.go

### REQ-2
Requirement: Health endpoint
Level: unit
Test file: health_test.go

### REQ-3
Requirement: Logger middleware
Level: unit
Test file: logger_test.go
`
		hallucinated := HallucinatedTestPlanRequirements(plan, specDoc, archDoc)
		if len(hallucinated) != 2 {
			t.Fatalf("expected 2 hallucinations, got %d: %v", len(hallucinated), hallucinated)
		}
		if hallucinated[0] != "REQ-2" {
			t.Errorf("hallucination[0] = %q, want REQ-2", hallucinated[0])
		}
		if hallucinated[1] != "REQ-3" {
			t.Errorf("hallucination[1] = %q, want REQ-3", hallucinated[1])
		}
	})

	t.Run("empty plan", func(t *testing.T) {
		hallucinated := HallucinatedTestPlanRequirements("", specDoc, archDoc)
		if len(hallucinated) != 0 {
			t.Errorf("expected no hallucinations for empty plan, got %v", hallucinated)
		}
	})

	t.Run("route-based SPEC without requirement IDs", func(t *testing.T) {
		// SPEC like testgt3/pingapp that uses ## HTTP API with route tables
		// but no ### <id> headings
		routeSpec := `# Link Shelf – MVP spec

## HTTP API

| Method | Path | Success | Error |
|--------|------|---------|-------|
| GET | /api/links | 200, JSON array | — |
| POST | /api/links | 201, JSON link | 400 |
| DELETE | /api/links/{id} | 204 | 404 |
`
		plan := `### REQ-1
Requirement: GET /api/links returns 200
Level: unit
Test file: handlers_test.go
`
		hallucinated := HallucinatedTestPlanRequirements(plan, routeSpec, "")
		if len(hallucinated) != 1 {
			t.Fatalf("expected 1 hallucination (REQ-1 not in route table), got %d: %v", len(hallucinated), hallucinated)
		}

		// Plan using route-style IDs should pass
		routePlan := `### GET /api/links
Requirement: GET /api/links returns 200
Level: unit
Test file: handlers_test.go

### POST /api/links
Requirement: POST /api/links creates link
Level: unit
Test file: handlers_test.go
`
		hallucinated = HallucinatedTestPlanRequirements(routePlan, routeSpec, "")
		if len(hallucinated) != 0 {
			t.Errorf("route-based plan should have 0 hallucinations, got %d: %v", len(hallucinated), hallucinated)
		}
	})

	t.Run("bullet-point route SPEC without requirement IDs", func(t *testing.T) {
		// SPEC like pwtest that uses bullet-point format for routes
		bulletSpec := `# Ping App - Trivial Go Web Server

## HTTP API
- GET /ping → 200 JSON {"message": "pong"}
`
		// Plan with hallucinated requirements should be detected
		plan := `### GET /ping
Requirement: GET /ping returns 200
Level: integration
Test file: handlers_test.go

### REQ-2
Requirement: Health endpoint
Level: unit
Test file: health_test.go

### REQ-3
Requirement: Logger middleware
Level: unit
Test file: logger_test.go
`
		hallucinated := HallucinatedTestPlanRequirements(plan, bulletSpec, "")
		if len(hallucinated) != 2 {
			t.Fatalf("expected 2 hallucinations (REQ-2, REQ-3), got %d: %v", len(hallucinated), hallucinated)
		}
		if hallucinated[0] != "REQ-2" {
			t.Errorf("hallucination[0] = %q, want REQ-2", hallucinated[0])
		}
		if hallucinated[1] != "REQ-3" {
			t.Errorf("hallucination[1] = %q, want REQ-3", hallucinated[1])
		}

		// Plan using route-style IDs should pass
		routePlan := `### GET /ping
Requirement: GET /ping returns 200
Level: integration
Test file: handlers_test.go
`
		hallucinated = HallucinatedTestPlanRequirements(routePlan, bulletSpec, "")
		if len(hallucinated) != 0 {
			t.Errorf("route-based plan should have 0 hallucinations, got %d: %v", len(hallucinated), hallucinated)
		}
	})
}

func TestTestPlanBeadMappingMismatches(t *testing.T) {
	t.Parallel()
	v := WorkflowValidation{
		LayoutRoot:        "linkshelf",
		BeadTitleContains: "Implement ",
	}
	blocks := []TestPlanBlock{
		{ReqID: "req-ok", TestFile: "linkshelf/internal/api/handlers_test.go", BeadID: "te-h5h"},
		{ReqID: "req-swap", TestFile: "linkshelf/internal/api/handlers_test.go", BeadID: "te-7o7"},
		{ReqID: "req-layout", TestFile: "internal/store/store_test.go", BeadID: "te-aoz"},
		{ReqID: "req-unknown", TestFile: "linkshelf/tests/e2e.spec.js", BeadID: "te-zzz"},
		{ReqID: "req-nobead", TestFile: "linkshelf/go.mod"},
	}
	titles := map[string]string{
		"te-h5h": "Implement linkshelf/internal/api/handlers_test.go per architecture",
		"te-7o7": "Implement linkshelf/internal/api/handlers.go per architecture",
		"te-aoz": "Implement linkshelf/internal/store/store_test.go per architecture",
	}
	got := testPlanBeadMappingMismatches(v, blocks, titles)
	if len(got) != 1 {
		t.Fatalf("got %d mismatches, want 1 (the swapped bead): %v", len(got), got)
	}
	if !strings.Contains(got[0], "req-swap") || !strings.Contains(got[0], "te-7o7") ||
		!strings.Contains(got[0], "handlers.go") {
		t.Fatalf("mismatch should name row, cited bead, and the file that bead actually owns: %q", got[0])
	}
}

func TestValidateTestPlanPathsCompanions(t *testing.T) {
	v := WorkflowValidation{
		LayoutRoot: "app",
		DeliveryPhases: []DeliveryPhase{
			{ID: "core", RequiredFiles: []string{"app/internal/store/store.go", "app/backend/service.py"}},
			{ID: "ui", RequiredFiles: []string{"app/tests/browser.spec.js", "app/package.json"}},
		},
	}
	for _, tc := range []struct {
		file, phase string
		valid       bool
	}{
		{"app/internal/store/store_test.go", "core", true},
		{"app/backend/test_service.py", "core", true},
		{"app/backend/service_test.py", "core", true},
		{"app/tests/test_service.py", "core", true},
		{"app/tests/browser.spec.js", "ui", true},
		{"app/internal/store/store.go", "core", false},
		{"app/package.json", "ui", false},
		{"app/tests/browser.spec.js", "core", false},
		{"app/internal/other/store_test.go", "core", false},
		{"app/internal/store/store_test.go", "unknown", false},
		{"", "core", false},
	} {
		t.Run(tc.file+"/"+tc.phase, func(t *testing.T) {
			err := ValidateTestPlanPaths(v, []TestPlanBlock{{ReqID: "req", TestFile: tc.file, Phase: tc.phase}})
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, error=%v", tc.valid, err)
			}
		})
	}
	blocks := []TestPlanBlock{{ReqID: "core", TestFile: "app/internal/store/store_test.go", BeadID: "bead-1", Phase: "core"}}
	v.RequiredFiles = []string{"app/internal/store/store.go", "app/internal/store/store_test.go"}
	if got := testPlanBeadMappingMismatches(v, blocks, map[string]string{"bead-1": "Implement app/internal/store/store.go per architecture"}); len(got) != 0 {
		t.Fatalf("implicit companion should use its source bead: %v", got)
	}
	for _, test := range []string{"app/backend/test_service.py", "app/backend/service_test.py", "app/tests/test_service.py"} {
		blocks := []TestPlanBlock{{ReqID: "core", TestFile: test, BeadID: "bead-1", Phase: "core"}}
		if got := testPlanBeadMappingMismatches(v, blocks, map[string]string{"bead-1": "Implement app/backend/service.py per architecture"}); len(got) != 0 {
			t.Fatalf("Python companion %s should use its unique source bead: %v", test, got)
		}
	}
}

func TestStubTestFilesForPhasesManifestNotStub(t *testing.T) {
	t.Parallel()
	rigDir := t.TempDir()
	appDir := filepath.Join(rigDir, "pingapp")
	if err := os.MkdirAll(appDir, 0755); err != nil {
		t.Fatal(err)
	}
	// go.mod has only two substantive lines ("module pingapp", "go 1.22"), which
	// trips the default min-substantive-lines=3 heuristic when treated as a test
	// file — but a dependency manifest only needs to be non-empty.
	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte("module pingapp\n\ngo 1.22\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// A one-line file is a genuine stub and must still be flagged.
	if err := os.WriteFile(filepath.Join(appDir, "main_test.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}

	plan := `### go-module
Requirement: Go module initialized
Level: unit
Phase: go-module
Test file: pingapp/go.mod

### core
Requirement: HTTP server
Level: unit
Phase: core
Test file: pingapp/main_test.go
`

	got := StubTestFilesForPhases(rigDir, "", WorkflowValidation{}, plan, []string{"go-module"})
	if len(got) != 0 {
		t.Fatalf("dependency manifest go.mod must not be flagged as a stub, got %v", got)
	}

	got = StubTestFilesForPhases(rigDir, "", WorkflowValidation{}, plan, []string{"core"})
	if len(got) != 1 || got[0] != "pingapp/main_test.go" {
		t.Fatalf("one-line test file should still be flagged as a stub, got %v", got)
	}
}

func TestTestPlanBeadMappingMismatchesSkipsFuturePhases(t *testing.T) {
	t.Parallel()
	v := WorkflowValidation{
		LayoutRoot:         "linkshelf",
		BeadTitleContains:  "Implement ",
		ActivePhaseIDField: "go-module",
		DeliveryPhases: []DeliveryPhase{
			{ID: "go-module", RequiredFiles: []string{"linkshelf/go.mod"}},
			{ID: "core", RequiredFiles: []string{"linkshelf/internal/api/handlers.go"}},
			{ID: "test", RequiredFiles: []string{"linkshelf/internal/api/handlers_test.go"}},
		},
	}
	blocks := []TestPlanBlock{
		// Active phase: the cited bead owns go.mod and the row names go.mod — ok.
		{ReqID: "go-module", Phase: "go-module", TestFile: "linkshelf/go.mod", BeadID: "te-gm"},
		// Future phases cite the go-module bead but name later files. Their own
		// beads do not exist yet, so these rows must be skipped, not flagged.
		{ReqID: "core", Phase: "core", TestFile: "linkshelf/internal/api/handlers.go", BeadID: "te-gm"},
		{ReqID: "test", Phase: "test", TestFile: "linkshelf/internal/api/handlers_test.go", BeadID: "te-gm"},
	}
	titles := map[string]string{"te-gm": "Implement linkshelf/go.mod per architecture"}

	if got := testPlanBeadMappingMismatches(v, blocks, titles); len(got) != 0 {
		t.Fatalf("future-phase rows must be skipped, got %v", got)
	}

	// Sanity check: without phase scoping (unphased rig) the future rows do mismatch.
	unphased := v
	unphased.DeliveryPhases = nil
	unphased.ActivePhaseIDField = ""
	if got := testPlanBeadMappingMismatches(unphased, blocks, titles); len(got) != 2 {
		t.Fatalf("unphased rig should flag the 2 future rows, got %v", got)
	}
}

func TestTestPlanBeadMappingMismatchesSkipsClosedPlaceholder(t *testing.T) {
	t.Parallel()
	v := WorkflowValidation{
		LayoutRoot:             "finally",
		BeadTitleContains:      "Implement ",
		ActivePhaseIDField:     "ai-trading-assistant",
		CompletedPhaseIDsField: []string{"project-foundation"},
		DeliveryPhases: []DeliveryPhase{
			{ID: "project-foundation", RequiredFiles: []string{"finally/backend/app/main.py", "finally/backend/app/main_test.py"}},
			{ID: "ai-trading-assistant", RequiredFiles: []string{"finally/backend/app/ai/llm.py", "finally/backend/tests/test_chat.py"}},
		},
	}
	blocks := []TestPlanBlock{
		// Completed phase has "Bead ID: closed" and names main_test.py.
		{ReqID: "project-foundation", Phase: "project-foundation", TestFile: "finally/backend/app/main_test.py", BeadID: "closed"},
		// Active phase has a real bead.
		{ReqID: "ai-trading-assistant", Phase: "ai-trading-assistant", TestFile: "finally/backend/tests/test_chat.py", BeadID: "te-62z"},
	}
	titles := map[string]string{
		"te-62z": "Implement finally/backend/tests/test_chat.py per architecture",
	}

	if got := testPlanBeadMappingMismatches(v, blocks, titles); len(got) != 0 {
		t.Fatalf("completed phase row with Bead ID: closed should not be flagged as mismatch, got %v", got)
	}
}

func TestTestPlanBeadMappingMismatchesAcceptsTSXCompanionSourceOwner(t *testing.T) {
	t.Parallel()
	v := WorkflowValidation{
		LayoutRoot:             "finally",
		BeadTitleContains:      "Implement ",
		ActivePhaseIDField:     "application-polish",
		CompletedPhaseIDsField: []string{"ai-trading-assistant"},
		DeliveryPhases: []DeliveryPhase{
			{ID: "ai-trading-assistant", RequiredFiles: []string{"finally/frontend/components/ChatAssistant.tsx", "finally/frontend/components/ChatAssistant.test.tsx"}},
			{ID: "application-polish", RequiredFiles: []string{"finally/test/application-polish.spec.ts"}},
		},
	}
	blocks := []TestPlanBlock{
		{
			ReqID:    "ai-trading-assistant",
			Phase:    "ai-trading-assistant",
			TestFile: "finally/frontend/components/ChatAssistant.test.tsx",
			BeadID:   "te-388",
		},
	}
	titles := map[string]string{
		"te-388": "Implement finally/frontend/components/ChatAssistant.tsx per architecture",
	}

	if got := testPlanBeadMappingMismatches(v, blocks, titles); len(got) != 0 {
		t.Fatalf("expected companion TSX test with source bead to pass, got: %v", got)
	}
}

func TestPhaseShipsAutomatedTests(t *testing.T) {
	cases := []struct {
		name string
		p    DeliveryPhase
		want bool
	}{
		{"setup-no-auto-tests", DeliveryPhase{ID: "python-setup", QAVerifyCommand: "cd pingapp && echo 'verify ok (no automated tests for this phase)'"}, false},
		{"setup-echo-only", DeliveryPhase{ID: "python-setup", QAVerifyCommand: "cd pingapp && echo setup ok"}, false},
		{"pytest-phase", DeliveryPhase{ID: "test", QAVerifyCommand: "cd pingapp && python -m pytest -v"}, true},
		{"go-test-phase", DeliveryPhase{ID: "test", QAVerifyCommand: "cd pingapp && go test ./..."}, true},
		{"manifest-empty-verify", DeliveryPhase{RequiredFiles: []string{"pingapp/go.mod"}}, false},
		{"manifest-stale-test-verify", DeliveryPhase{RequiredFiles: []string{"pingapp/go.mod"}, QAVerifyCommand: "go test ./..."}, false},
		{"go-module-tidy", DeliveryPhase{RequiredFiles: []string{"pingapp/go.mod"}, QAVerifyCommand: "cd pingapp && go mod tidy"}, false},
		{"node-install", DeliveryPhase{RequiredFiles: []string{"app/package.json", "app/package-lock.json"}, QAVerifyCommand: "npm ci"}, false},
		{"source-build", DeliveryPhase{RequiredFiles: []string{"pingapp/go.mod", "pingapp/main.go"}, QAVerifyCommand: "go build ./..."}, true},
		{"declared-test", DeliveryPhase{RequiredFiles: []string{"pingapp/go.mod", "pingapp/main_test.go"}, QAVerifyCommand: "go test ./..."}, true},
		{"web-static-assets", DeliveryPhase{ID: "web", RequiredFiles: []string{"pingapp/web/index.html", "pingapp/web/app.js"}, QAVerifyCommand: "test -f pingapp/web/index.html && test -f pingapp/web/app.js"}, false},
		{"web-static-assets-with-go-regression", DeliveryPhase{ID: "core-ui", RequiredFiles: []string{"accountable/web/index.html", "accountable/web/app.js", "accountable/web/style.css"}, QAVerifyCommand: "cd accountable && go test ./... && node --check web/app.js"}, false},
		{"web-static-with-playwright-config", DeliveryPhase{ID: "week1-ui", RequiredFiles: []string{"accountable/web/index.html", "accountable/web/app.js", "accountable/web/style.css", "accountable/package.json", "accountable/playwright.config.ts"}, QAVerifyCommand: "cd accountable && go test ./... && cd .. && node --check accountable/web/app.js"}, false},
		{"python-web-static-with-pytest-config", DeliveryPhase{ID: "web-setup", RequiredFiles: []string{"app/web/index.html", "app/web/app.js", "app/pyproject.toml", "app/pytest.ini"}, QAVerifyCommand: "cd app && python -m pytest -q && node --check web/app.js"}, false},
		{"web-js-with-npm-test", DeliveryPhase{ID: "core-ui", RequiredFiles: []string{"app/web/index.html", "app/web/app.js"}, QAVerifyCommand: "cd app && npm test"}, true},
		{"playwright-docker-phase", DeliveryPhase{ID: "integration-test", RequiredFiles: []string{"pingapp/playwright.config.ts", "pingapp/e2e/ping.spec.ts"}, QAVerifyCommand: "cd pingapp && docker compose up --exit-code-from playwright"}, true},
		{"docker-deploy-phase", DeliveryPhase{ID: "deploy", RequiredFiles: []string{"taskboard/Dockerfile", "taskboard/deploy/k8s/deployment.yaml"}, QAVerifyCommand: "cd taskboard && go test ./... && docker build ."}, false},
		{"release-docs-phase", DeliveryPhase{ID: "release", RequiredFiles: []string{"taskboard/README.md"}, QAVerifyCommand: "cd taskboard && go test ./..."}, false},
		{"release-empty-files", DeliveryPhase{ID: "phase-5-release", Title: "Final integration and release QA", RequiredFiles: []string{}, QAVerifyCommand: "cd taskboard && go test ./..."}, false},
		{"empty-verify", DeliveryPhase{ID: "core", QAVerifyCommand: ""}, true},
	}
	for _, c := range cases {
		if got := PhaseShipsAutomatedTests(c.p); got != c.want {
			t.Errorf("%s: PhaseShipsAutomatedTests = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSplitTestPlanBeadIDsAndMultiBeadMapping(t *testing.T) {
	ids := SplitTestPlanBeadIDs("pw-cuh; pw-2os; pw-xbv; pw-vji")
	if len(ids) != 4 || ids[0] != "pw-cuh" || ids[3] != "pw-vji" {
		t.Fatalf("SplitTestPlanBeadIDs = %v", ids)
	}
	v := DefaultWorkflowValidation()
	v.LayoutRoot = "pingapp"
	v.BeadTitleContains = "Implement pingapp/"
	v.ActivePhaseIDField = "integration-test"
	v.DeliveryPhases = []DeliveryPhase{
		{
			ID: "integration-test",
			RequiredFiles: []string{
				"pingapp/e2e/ping.spec.ts",
				"pingapp/playwright.config.ts",
				"pingapp/package.json",
				"pingapp/docker-compose.yml",
			},
		},
	}
	blocks := []TestPlanBlock{
		{
			ReqID:    "integration-test",
			BeadID:   "pw-cuh; pw-2os; pw-xbv; pw-vji",
			Phase:    "integration-test",
			Level:    "e2e",
			TestFile: "pingapp/e2e/ping.spec.ts",
		},
	}
	titles := map[string]string{
		"pw-cuh": "Implement pingapp/e2e/ping.spec.ts per architecture",
		"pw-2os": "Implement pingapp/playwright.config.ts per architecture",
		"pw-xbv": "Implement pingapp/package.json per architecture",
		"pw-vji": "Implement pingapp/docker-compose.yml per architecture",
	}
	if got := testPlanBeadMappingMismatches(v, blocks, titles); len(got) != 0 {
		t.Fatalf("expected 0 mismatches for semicolon-separated bead IDs, got %v", got)
	}
}

func TestSetupOnlyTestPlanContract(t *testing.T) {
	v := WorkflowValidation{DeliveryPhases: []DeliveryPhase{
		{ID: "go-module", RequiredFiles: []string{"pingapp/go.mod"}},
		{ID: "core", RequiredFiles: []string{"pingapp/main.go"}},
	}}
	vars := v.PromptVars()
	if vars["test_plan_phase_ids"] != "core" || vars["setup_only_phase_ids"] != "go-module" {
		t.Fatalf("wrong phase lists: %v", vars)
	}
	err := ValidateTestPlanPaths(v, []TestPlanBlock{{ReqID: "go-module", Phase: "go-module", TestFile: "pingapp/go.mod"}})
	if err == nil || !strings.Contains(err.Error(), "omit this row") {
		t.Fatalf("setup row needs actionable omission: %v", err)
	}
}

func TestWorkflowPhaseShipsAutomatedTests_BuildOnlyCoreDeferredToTestPhase(t *testing.T) {
	goWF := WorkflowValidation{
		LayoutRoot: "pingapp",
		DeliveryPhases: []DeliveryPhase{
			{ID: "go-module", RequiredFiles: []string{"pingapp/go.mod"}, QAVerifyCommand: "cd pingapp && go mod tidy"},
			{ID: "core", RequiredFiles: []string{"pingapp/main.go"}, QAVerifyCommand: "cd pingapp && go build ./..."},
			{ID: "test", RequiredFiles: []string{"pingapp/main_test.go"}, QAVerifyCommand: "cd pingapp && go test ./..."},
		},
	}
	vars := goWF.PromptVars()
	if vars["test_plan_phase_ids"] != "test" || vars["setup_only_phase_ids"] != "go-module, core" {
		t.Fatalf("go workflow phase split wrong: test_plan=%q setup_only=%q", vars["test_plan_phase_ids"], vars["setup_only_phase_ids"])
	}

	pyWF := WorkflowValidation{
		LayoutRoot: "pingapp",
		DeliveryPhases: []DeliveryPhase{
			{ID: "python-setup", RequiredFiles: []string{"pingapp/requirements.txt"}, QAVerifyCommand: "cd pingapp && pip install -r requirements.txt"},
			{ID: "core", RequiredFiles: []string{"pingapp/main.py"}, QAVerifyCommand: "cd pingapp && python3 -m py_compile main.py"},
			{ID: "test", RequiredFiles: []string{"pingapp/test_main.py"}, QAVerifyCommand: "cd pingapp && pytest"},
		},
	}
	pyVars := pyWF.PromptVars()
	if pyVars["test_plan_phase_ids"] != "test" || pyVars["setup_only_phase_ids"] != "python-setup, core" {
		t.Fatalf("python workflow phase split wrong: test_plan=%q setup_only=%q", pyVars["test_plan_phase_ids"], pyVars["setup_only_phase_ids"])
	}
}

func TestWorkflowPhaseShipsAutomatedTests_NoTestFilesWithTestRunnerGate(t *testing.T) {
	// Foundation Go phase has zero declared test files and runs `go test` as a
	// compile/smoke gate, while later phases explicitly declare the Go test files
	// in required_files. The foundation phase must not require a TEST_PLAN.md row.
	wf := WorkflowValidation{
		LayoutRoot: "app",
		DeliveryPhases: []DeliveryPhase{
			{
				ID:              "phase-1-core",
				RequiredFiles:   []string{"app/go.mod", "app/internal/config/config.go", "app/internal/store/sqlite.go"},
				QAVerifyCommand: "cd app && go mod verify && go test ./internal/config ./internal/store",
			},
			{
				ID:              "phase-1-app",
				RequiredFiles:   []string{"app/internal/store/store_test.go", "app/internal/web/api.go", "app/internal/web/api_test.go"},
				QAVerifyCommand: "cd app && go test ./...",
			},
			{
				ID:              "phase-2-browser",
				RequiredFiles:   []string{"app/playwright/app.spec.ts"},
				QAVerifyCommand: "cd app && npx playwright test",
			},
		},
	}
	vars := wf.PromptVars()
	if vars["test_plan_phase_ids"] != "phase-1-app, phase-2-browser" || vars["setup_only_phase_ids"] != "phase-1-core" {
		t.Fatalf("explicit-test-phase split wrong: test_plan=%q setup_only=%q", vars["test_plan_phase_ids"], vars["setup_only_phase_ids"])
	}
	if err := ValidateTestPlanPaths(wf, []TestPlanBlock{{ReqID: "phase-1-core", Phase: "phase-1-core", TestFile: "app/internal/config/config_test.go"}}); err != nil {
		t.Fatalf("expected optional companion test in no-declared-test phase to remain valid: %v", err)
	}
	if err := ValidateTestPlanPaths(wf, []TestPlanBlock{{ReqID: "phase-1-core", Phase: "phase-1-core", TestFile: "app/internal/config/config.go"}}); err == nil || !strings.Contains(err.Error(), "omit this row") {
		t.Fatalf("expected non-test path in no-declared-test phase to instruct omission, got: %v", err)
	}

	// Conversely, a Go phase with `go test` whose only other declared test file is
	// a Playwright E2E spec (different ecosystem) still ships companion Go tests.
	mixedWF := WorkflowValidation{
		LayoutRoot: "app",
		DeliveryPhases: []DeliveryPhase{
			{
				ID:              "backend",
				RequiredFiles:   []string{"app/go.mod", "app/main.go"},
				QAVerifyCommand: "cd app && go test ./...",
			},
			{
				ID:              "browser",
				RequiredFiles:   []string{"app/playwright/app.spec.ts"},
				QAVerifyCommand: "cd app && npx playwright test",
			},
		},
	}
	mixedVars := mixedWF.PromptVars()
	if mixedVars["test_plan_phase_ids"] != "backend, browser" {
		t.Fatalf("cross-ecosystem split wrong: test_plan=%q setup_only=%q", mixedVars["test_plan_phase_ids"], mixedVars["setup_only_phase_ids"])
	}
}
