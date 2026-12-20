package orchestrator

import "testing"

func TestIsTestImplementPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		path string
		want bool
	}{
		{"linkshelf/internal/store/store_test.go", true},
		{"linkshelf/internal/store/store.go", false},
		{"backend/tests/test_app.py", true},
		{"backend/app.py", false},
		// TypeScript/JavaScript test files
		{"personal-space/tests/unit/frontend/Editor.test.tsx", true},
		{"personal-space/tests/unit/frontend/Sidebar.test.tsx", true},
		{"personal-space/tests/unit/backend/blocks.test.ts", true},
		{"personal-space/tests/e2e/editor.spec.ts", true},
		{"personal-space/tests/e2e/pages.spec.tsx", true},
		// Non-test TypeScript files
		{"personal-space/src/frontend/components/Editor/Editor.tsx", false},
		{"personal-space/src/server/routes/pages.ts", false},
	}
	for _, tc := range cases {
		if got := IsTestImplementPath(tc.path); got != tc.want {
			t.Errorf("%q: got %v want %v", tc.path, got, tc.want)
		}
	}
}

func TestCorrelatedTestPathForSource_go(t *testing.T) {
	t.Parallel()
	got := CorrelatedTestPathForSource("linkshelf/internal/store/store.go", WorkflowValidation{LayoutRoot: "linkshelf"})
	if got != "linkshelf/internal/store/store_test.go" {
		t.Fatalf("got %q", got)
	}
}

func TestCorrelatedTestPathForSource_python_prefersRequiredTest(t *testing.T) {
	t.Parallel()
	v := WorkflowValidation{
		LayoutRoot:    "finally",
		RequiredFiles: []string{"finally/backend/tests/test_main.py"},
	}
	got := CorrelatedTestPathForSource("finally/backend/app/main.py", v)
	if got != "finally/backend/tests/test_main.py" {
		t.Fatalf("got %q", got)
	}
}

func TestCorrelatedTestPathForSource_tsx(t *testing.T) {
	t.Parallel()
	v := WorkflowValidation{
		LayoutRoot:    "finally",
		RequiredFiles: []string{"finally/frontend/components/ChatAssistant.test.tsx"},
	}
	got := CorrelatedTestPathForSource("finally/frontend/components/ChatAssistant.tsx", v)
	if got != "finally/frontend/components/ChatAssistant.test.tsx" {
		t.Fatalf("got %q", got)
	}
}

func TestGoCompileVerifyCommandForBead_runsPackageTests(t *testing.T) {
	t.Parallel()
	v := WorkflowValidation{
		LayoutRoot:    "linkshelf",
		RequiredFiles: []string{"linkshelf/internal/store/store_test.go"},
	}
	dir := t.TempDir()
	wantTest := "cd linkshelf && go mod tidy && go test -timeout 30s -count=1 ./internal/store/..."
	gotTest := GoCompileVerifyCommandForBead(v, dir, "linkshelf/internal/store/store_test.go")
	if gotTest != wantTest {
		t.Fatalf("test bead got %q", gotTest)
	}
}

func TestAllowedCorrelatedPackageImplementWrite_SameGoPackageEarlierPhase(t *testing.T) {
	t.Parallel()
	v := WorkflowValidation{
		LayoutRoot:         "app",
		TestRunner:         "go",
		ActivePhaseIDField: "phase-2",
		DeliveryPhases: []DeliveryPhase{
			{ID: "phase-1", RequiredFiles: []string{"app/internal/config/config.go", "app/internal/store/store.go", "app/internal/store/sqlite.go"}},
			{ID: "phase-2", RequiredFiles: []string{"app/internal/store/postgres.go", "app/internal/web/api.go"}},
			{ID: "phase-3", RequiredFiles: []string{"app/internal/store/cache.go"}},
		},
	}
	v.RequiredFiles = v.UnionRequiredFiles()

	// Extending earlier-phase files in the same Go package is allowed.
	if !AllowedCorrelatedPackageImplementWrite("app/internal/store/postgres.go", "app/internal/store/store.go", v) {
		t.Fatal("expected same-package earlier-phase interface file store.go to be writable from postgres.go")
	}
	if !AllowedCorrelatedPackageImplementWrite("app/internal/store/postgres.go", "app/internal/store/sqlite.go", v) {
		t.Fatal("expected same-package earlier-phase sibling sqlite.go to be writable from postgres.go")
	}
	// Future-phase file in the same package must still be rejected.
	if AllowedCorrelatedPackageImplementWrite("app/internal/store/postgres.go", "app/internal/store/cache.go", v) {
		t.Fatal("expected future-phase file cache.go to remain blocked")
	}
	// Earlier-phase file in a different package must remain rejected.
	if AllowedCorrelatedPackageImplementWrite("app/internal/web/api.go", "app/internal/config/config.go", v) {
		t.Fatal("expected different-package earlier-phase file config.go to remain blocked")
	}
}
