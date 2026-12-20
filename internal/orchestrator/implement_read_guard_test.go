package orchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractImplementReadPathsFromCmd(t *testing.T) {
	t.Parallel()
	paths := ExtractImplementReadPathsFromCmd(
		"cd rig/mayor/rig && cat linkshelf/internal/store/store_test.go && head linkshelf/internal/store/store.go",
		"linkshelf",
	)
	if len(paths) != 2 {
		t.Fatalf("paths = %v", paths)
	}
	if paths[0] != "linkshelf/internal/store/store_test.go" {
		t.Fatalf("first = %q", paths[0])
	}

	// Command with flags like cat -n, head -20
	flagged := ExtractImplementReadPathsFromCmd(
		"cd rig/mayor/rig && cat -n linkshelf/internal/web/api.go && head -20 linkshelf/internal/model/model.go",
		"linkshelf",
	)
	if len(flagged) != 2 {
		t.Fatalf("flagged paths = %v", flagged)
	}
	if flagged[0] != "linkshelf/internal/web/api.go" {
		t.Fatalf("first flagged = %q", flagged[0])
	}
	if flagged[1] != "linkshelf/internal/model/model.go" {
		t.Fatalf("second flagged = %q", flagged[1])
	}

	// head -n <count> and tail -c <count> must skip the numeric argument, not treat it as a filename
	counted := ExtractImplementReadPathsFromCmd(
		"cd rig/mayor/rig && head -n 4000 linkshelf/web/templates/index.html && tail -c 200 linkshelf/web/static/app.js",
		"linkshelf",
	)
	if len(counted) != 2 || counted[0] != "linkshelf/web/templates/index.html" || counted[1] != "linkshelf/web/static/app.js" {
		t.Fatalf("counted paths = %v", counted)
	}

	// Subdirectories matching layoutRoot (e.g. cmd/taskboard/main.go under layout_root taskboard)
	// must NOT have their leading "cmd/" stripped.
	sameName := ExtractImplementReadPathsFromCmd(
		"cd tasks/mayor/rig/taskboard && cat cmd/taskboard/main.go && cat tasks/mayor/rig/taskboard/cmd/taskboard/main.go",
		"taskboard",
	)
	if len(sameName) != 2 || sameName[0] != "cmd/taskboard/main.go" || sameName[1] != "taskboard/cmd/taskboard/main.go" {
		t.Fatalf("same-name subdir paths = %v", sameName)
	}
}

func TestValidateImplementReadMissingFile_separateTestBead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rig := "rig"
	store := filepath.Join(dir, rig, "mayor", "rig", "linkshelf", "internal", "store")
	if err := os.MkdirAll(store, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "store.go"), []byte("package store\n"), 0644); err != nil {
		t.Fatal(err)
	}
	v := WorkflowValidation{
		LayoutRoot:    "linkshelf",
		TestRunner:    "go",
		RequiredFiles: []string{
			"linkshelf/internal/store/store.go",
			"linkshelf/internal/store/store_test.go",
		},
	}
	err := ValidateImplementReadMissingFile(dir, rig, "te-store", "linkshelf/internal/store/store.go", "linkshelf/internal/store/store_test.go", v)
	if err == nil {
		t.Fatal("expected error for missing test file on production bead")
	}
	if !strings.Contains(err.Error(), "separate implement bead") {
		t.Fatalf("error = %v", err)
	}
}

func TestValidateImplementReadMissingFile_flatModuleAtMayorRig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rig := "testgt3"
	mayorRig := filepath.Join(dir, rig, "mayor", "rig")
	store := filepath.Join(mayorRig, "internal", "store")
	if err := os.MkdirAll(store, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mayorRig, "go.mod"), []byte("module linkshelf\n\ngo 1.22\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "store.go"), []byte("package store\n\nfunc X() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	v := WorkflowValidation{
		LayoutRoot:    "linkshelf",
		TestRunner:    "go",
		RequiredFiles: []string{"linkshelf/internal/store/store.go"},
	}
	if err := ValidateImplementReadMissingFile(dir, rig, "te-store", "linkshelf/internal/store/store.go", "linkshelf/internal/store/store.go", v); err != nil {
		t.Fatalf("flat module file should resolve via layout_root: %v", err)
	}
}

func TestEnsureTestBeadSkeletonForPath_go(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rig := "rig"
	testPath := filepath.Join(dir, rig, "mayor", "rig", "linkshelf", "internal", "store", "store_test.go")
	v := WorkflowValidation{
		LayoutRoot:    "linkshelf",
		TestRunner:    "go",
		RequiredFiles: []string{"linkshelf/internal/store/store_test.go"},
	}

	rel, created, err := EnsureTestBeadSkeletonForPath(dir, rig, "linkshelf/internal/store/store_test.go", v)
	if err != nil || !created || rel != "linkshelf/internal/store/store_test.go" {
		t.Fatalf("EnsureTestBeadSkeleton = %q %v %v", rel, created, err)
	}
	data, err := os.ReadFile(testPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "package store") || !strings.Contains(string(data), "TestPlaceholder") {
		t.Fatalf("skeleton = %s", data)
	}
}

func TestValidateImplementReadMissingFile_suggestsExistingEarlierPhasePath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rig := "sample"
	tplDir := filepath.Join(dir, rig, "mayor", "rig", "app", "web", "templates")
	if err := os.MkdirAll(tplDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tplDir, "index.html"), []byte("<h1>App</h1>\n"), 0644); err != nil {
		t.Fatal(err)
	}
	v := WorkflowValidation{
		LayoutRoot:         "app",
		ActivePhaseIDField: "phase-3-browser",
		DeliveryPhases: []DeliveryPhase{
			{ID: "phase-1-app", RequiredFiles: []string{"app/web/templates/index.html"}},
			{ID: "phase-3-browser", RequiredFiles: []string{"app/playwright/app.spec.ts"}},
			{ID: "phase-4-deploy", RequiredFiles: []string{"app/Dockerfile"}},
		},
	}

	// Wrong path matching an already-built earlier-phase file must point to the real on-disk file,
	// NEVER claim phase-1-app is a "later delivery phase".
	err := ValidateImplementReadMissingFile(dir, rig, "sm-1", "app/playwright/app.spec.ts", "web/index.html", v)
	if err == nil {
		t.Fatal("expected error for wrong path web/index.html")
	}
	msg := err.Error()
	if strings.Contains(msg, "later delivery phase") {
		t.Fatalf("earlier phase misreported as later phase: %s", msg)
	}
	if !strings.Contains(msg, "app/web/templates/index.html") {
		t.Fatalf("expected suggestion for existing on-disk path, got: %s", msg)
	}

	// Truly future phase file still reports later delivery phase (without stray paren).
	futureErr := ValidateImplementReadMissingFile(dir, rig, "sm-1", "app/playwright/app.spec.ts", "app/Dockerfile", v)
	if futureErr == nil || !strings.Contains(futureErr.Error(), "later delivery phase`") && !strings.Contains(futureErr.Error(), "`phase-4-deploy`") {
		t.Fatalf("expected future phase hint, got: %v", futureErr)
	}
	if strings.Contains(futureErr.Error(), "`phase-4-deploy`)") {
		t.Fatalf("stray closing paren in future phase hint: %s", futureErr.Error())
	}

	// Shell globs matching existing files on disk (e.g. cat internal/web/*.go) must be allowed.
	webDir := filepath.Join(dir, rig, "mayor", "rig", "app", "internal", "web")
	if err := os.MkdirAll(webDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "api.go"), []byte("package web\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateImplementReadMissingFile(dir, rig, "sm-1", "app/playwright/app.spec.ts", "internal/web/*.go", v); err != nil {
		t.Fatalf("glob matching existing files should be allowed, got: %v", err)
	}
}
