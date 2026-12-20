package orchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGoSourceBytesValid_rejectsBrokenMerge(t *testing.T) {
	src := []byte("package store\n\nfunc f() {}\n}n err\n")
	if err := GoSourceBytesValid(src); err == nil {
		t.Fatal("expected syntax error")
	}
}

func TestGoSourceBytesValid_acceptsMinimalPackage(t *testing.T) {
	src := []byte("package store\n\nfunc List() error { return nil }\n")
	if err := GoSourceBytesValid(src); err != nil {
		t.Fatal(err)
	}
}

func TestImplementGoBytesCorrupted_markerOnly(t *testing.T) {
	if !ImplementGoBytesCorrupted([]byte(">>>>>>> REPLACE")) {
		t.Fatal("marker-only file should be corrupted")
	}
	if ImplementGoBytesCorrupted([]byte("package api\n\nfunc f() {}\n")) {
		t.Fatal("valid minimal Go should not be corrupted")
	}
}

func TestGoFileAtMayorRigParses_corruptReturnsFalse(t *testing.T) {
	dir := t.TempDir()
	rig := "mockrig"
	rel := "linkshelf/internal/store/store.go"
	abs := filepath.Join(dir, rig, "mayor", "rig", rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("package store\n}n err\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if GoFileAtMayorRigParses(dir, rig, rel) {
		t.Fatal("corrupt file should not parse")
	}
}

func TestFormatCorruptedGoFileRecoveryHint(t *testing.T) {
	out := "./store.go:121:2: syntax error: unexpected name n\n"
	hint := FormatCorruptedGoFileRecoveryHint(out, []string{"linkshelf/internal/store/store.go"})
	if hint == "" || !strings.Contains(hint, "WRITE:") {
		t.Fatalf("hint=%q", hint)
	}
}

func TestFormatCorruptedGoFileRecoveryHint_ignoresShellSyntaxError(t *testing.T) {
	out := "/bin/sh: -c: line 0: syntax error near unexpected token `newline'\n/bin/sh: -c: line 0: `cd tasks/mayor/rig/taskboard && go test ./...</arg_value>'\n"
	hint := FormatCorruptedGoFileRecoveryHint(out, []string{"taskboard/internal/store/postgres.go"})
	if hint != "" {
		t.Fatalf("shell syntax error must not trigger corrupted Go file hint, got: %q", hint)
	}
}

func TestFormatCorruptedGoFileRecoveryHint_requiresCitedGoFile(t *testing.T) {
	out := "./api.go:15:2: syntax error: unexpected }\n"
	hint := FormatCorruptedGoFileRecoveryHint(out, []string{"taskboard/internal/store/postgres.go", "taskboard/internal/web/api.go"})
	if !strings.Contains(hint, "taskboard/internal/web/api.go") || strings.Contains(hint, "postgres.go") {
		t.Fatalf("expected hint for cited api.go only, got: %q", hint)
	}
}
