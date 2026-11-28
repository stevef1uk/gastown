package orchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadSpecBundle_singleFileIdentity(t *testing.T) {
	dir := t.TempDir()
	raw := "# My App\n\nSingle file spec with [external](https://example.com) and [anchor](#section).\n"
	if err := os.WriteFile(filepath.Join(dir, "SPEC.md"), []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}

	b, err := LoadSpecBundle(dir)
	if err != nil {
		t.Fatalf("LoadSpecBundle: %v", err)
	}
	if b.IsMultiDoc() {
		t.Fatalf("expected single-file bundle, got %d linked docs", len(b.Linked))
	}
	if b.CombinedText() != raw {
		t.Fatalf("single-file CombinedText must be verbatim identity")
	}
	if got := b.RelPaths(); len(got) != 1 || got[0] != "SPEC.md" {
		t.Fatalf("unexpected RelPaths: %v", got)
	}
}

func TestLoadSpecBundle_multiDocResolvesLinksAndRefs(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, body string) {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("SPEC.md", strings.Join([]string{
		"# Accountable",
		"See [Backend](docs/specs/backend.md#api) and [Visual](docs/specs/visual-design.md).",
		"Stack is in `docs/TECH_STACK.md`.",
		"Ignore [root arch](architecture.md) and [outside](../secret.md).",
	}, "\n"))
	mustWrite("docs/specs/backend.md", "## API\nRequirement B1.\nSee [Security](security.md) and [Missing](nope.md).\n")
	mustWrite("docs/specs/security.md", "## Security\nRequirement S1.\nBack to [Backend](backend.md).\n")
	mustWrite("docs/specs/visual-design.md", "## Visual\nMockup: `docs/mockups/4-chosen-design.html`.\n")
	mustWrite("docs/TECH_STACK.md", "## Stack\nGo + SQLite\n")
	mustWrite("docs/mockups/4-chosen-design.html", "<html><body>Mockup</body></html>")
	mustWrite("architecture.md", "# Generated workflow architecture — must not be included")

	b, err := LoadSpecBundle(dir)
	if err != nil {
		t.Fatalf("LoadSpecBundle: %v", err)
	}
	if !b.IsMultiDoc() {
		t.Fatal("expected multi-doc bundle")
	}
	wantPaths := []string{
		"SPEC.md",
		"docs/specs/backend.md",
		"docs/specs/visual-design.md",
		"docs/TECH_STACK.md",
		"docs/specs/security.md",
	}
	got := b.RelPaths()
	if len(got) != len(wantPaths) {
		t.Fatalf("RelPaths=%v, want %v", got, wantPaths)
	}
	for i := range wantPaths {
		if got[i] != wantPaths[i] {
			t.Fatalf("RelPaths[%d]=%q, want %q", i, got[i], wantPaths[i])
		}
	}
	if len(b.Refs) != 1 || b.Refs[0] != "docs/mockups/4-chosen-design.html" {
		t.Fatalf("unexpected Refs: %v", b.Refs)
	}
	if b.ContainsPath("architecture.md") {
		t.Fatal("root architecture.md must not be included in SpecBundle")
	}
	if !b.ContainsPath("docs/specs/security.md") || !b.ContainsPath("docs/mockups/4-chosen-design.html") {
		t.Fatal("expected linked spec and mockup ref in ContainsPath")
	}
	combined := b.CombinedText()
	for _, needle := range []string{"Requirement B1", "Requirement S1", "Go + SQLite", "<!-- spec-doc: docs/specs/backend.md -->"} {
		if !strings.Contains(combined, needle) {
			t.Fatalf("CombinedText missing %q", needle)
		}
	}
}

func TestLoadSpecBundle_docsSpecFallback(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "docs", "specs"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "spec.md"), []byte("# Index\nSee [Deals](specs/deals.md)\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "specs", "deals.md"), []byte("# Deals\nP1: Kanban\n"), 0644); err != nil {
		t.Fatal(err)
	}

	b, err := LoadSpecBundle(dir)
	if err != nil {
		t.Fatalf("LoadSpecBundle: %v", err)
	}
	if b.RootPath != "docs/spec.md" {
		t.Fatalf("RootPath=%q, want docs/spec.md", b.RootPath)
	}
	if !b.ContainsPath("docs/specs/deals.md") {
		t.Fatalf("expected docs/specs/deals.md resolved relative to docs/spec.md; got %v", b.RelPaths())
	}
}
