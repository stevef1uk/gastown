package orchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// SpecDoc represents one markdown document belonging to a rig's specification.
type SpecDoc struct {
	RelPath string // slash-normalized path relative to mayor/rig (e.g. "SPEC.md", "docs/specs/backend.md")
	Content string
	Bytes   int
}

// SpecBundle represents a rig's root SPEC.md (or docs/spec.md fallback) plus any
// local markdown documents referenced from it (BFS up to depth 2, cycle-safe,
// strictly bounded to mayor/rig). Single-file SPEC.md rigs naturally produce a
// 1-doc bundle with Linked == nil, keeping CombinedText() identical to SPEC.md.
type SpecBundle struct {
	RootPath string    // e.g. "SPEC.md" (or "docs/spec.md" when SPEC.md is absent)
	Root     SpecDoc   // root specification document
	Linked   []SpecDoc // deterministically ordered linked local .md documents
	Refs     []string  // non-.md local reference files mentioned in SPEC (e.g. docs/mockups/4-chosen-design.html)
}

var (
	// Matches standard markdown links: [label](target) — excluding images ![alt](img) via leading check in code.
	specMarkdownLinkRE = regexp.MustCompile(`!?\[[^\]]*\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	// Matches inline backticked relative doc/mockup paths like `docs/TECH_STACK.md` or `docs/mockups/4-chosen-design.html`.
	specBacktickDocRE = regexp.MustCompile("`([A-Za-z0-9_./-]+\\.(?:md|MD|html|htm))`")
)

// workflowRootArtifacts are generated workflow documents at mayor/rig root that
// must never be pulled into a SpecBundle as linked spec sub-documents.
var workflowRootArtifacts = map[string]bool{
	"architecture.md": true,
	"plan.md":         true,
	"test_plan.md":    true,
	"requirements.md": true,
	"spec_audit.md":   true,
	"readme.md":       true,
}

// FindRigSpecRootPath returns the slash-normalized relative path of the rig's root
// specification file ("SPEC.md", or fallback "docs/spec.md" / "docs/SPEC.md"),
// or "" if none exists on disk.
func FindRigSpecRootPath(rigDir string) string {
	for _, cand := range []string{"SPEC.md", "docs/spec.md", "docs/SPEC.md"} {
		abs := filepath.Join(rigDir, filepath.FromSlash(cand))
		if info, err := os.Stat(abs); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

// LoadSpecBundle discovers and reads the root SPEC document and all local linked
// markdown spec documents under rigDir (BFS depth <= 2, cycle-safe, bounded to rigDir).
func LoadSpecBundle(rigDir string) (*SpecBundle, error) {
	rootRel := FindRigSpecRootPath(rigDir)
	if rootRel == "" {
		return nil, fmt.Errorf("SPEC.md not found under %s", rigDir)
	}
	rootAbs := filepath.Join(rigDir, filepath.FromSlash(rootRel))
	rootData, err := os.ReadFile(rootAbs)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rootAbs, err)
	}

	rootDoc := SpecDoc{
		RelPath: rootRel,
		Content: string(rootData),
		Bytes:   len(rootData),
	}
	bundle := &SpecBundle{
		RootPath: rootRel,
		Root:     rootDoc,
	}

	seenMD := map[string]bool{strings.ToLower(rootRel): true}
	seenRef := map[string]bool{}

	type queueItem struct {
		doc   SpecDoc
		depth int
	}
	queue := []queueItem{{doc: rootDoc, depth: 0}}
	const maxDepth = 2

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth >= maxDepth {
			continue
		}
		targets := extractLocalSpecLinks(cur.doc.Content)
		for _, rawTarget := range targets {
			rel, isMD, ok := resolveLocalSpecTarget(rigDir, cur.doc.RelPath, rawTarget)
			if !ok {
				continue
			}
			key := strings.ToLower(rel)
			if !isMD {
				if !seenRef[key] {
					seenRef[key] = true
					bundle.Refs = append(bundle.Refs, rel)
				}
				continue
			}
			if seenMD[key] {
				continue
			}
			abs := filepath.Join(rigDir, filepath.FromSlash(rel))
			data, rerr := os.ReadFile(abs)
			if rerr != nil {
				continue
			}
			seenMD[key] = true
			doc := SpecDoc{
				RelPath: rel,
				Content: string(data),
				Bytes:   len(data),
			}
			bundle.Linked = append(bundle.Linked, doc)
			queue = append(queue, queueItem{doc: doc, depth: cur.depth + 1})
		}
	}

	return bundle, nil
}

// extractLocalSpecLinks extracts candidate relative file targets from markdown links
// and inline backticked .md/.html paths, preserving document order.
func extractLocalSpecLinks(content string) []string {
	var out []string
	// 1. Standard markdown links [label](target)
	for _, m := range specMarkdownLinkRE.FindAllStringSubmatch(content, -1) {
		if len(m) < 2 {
			continue
		}
		// Skip image links ![alt](...)
		if strings.HasPrefix(m[0], "!") {
			continue
		}
		target := cleanLinkTarget(m[1])
		if target != "" {
			out = append(out, target)
		}
	}
	// 2. Backticked local doc paths like `docs/TECH_STACK.md` or `docs/mockups/4-chosen-design.html`
	for _, m := range specBacktickDocRE.FindAllStringSubmatch(content, -1) {
		if len(m) < 2 {
			continue
		}
		target := cleanLinkTarget(m[1])
		if target != "" {
			out = append(out, target)
		}
	}
	return out
}

func cleanLinkTarget(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "<>")
	if s == "" || strings.HasPrefix(s, "#") {
		return ""
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "mailto:") || strings.HasPrefix(lower, "file://") ||
		strings.HasPrefix(lower, "data:") {
		return ""
	}
	if idx := strings.IndexAny(s, "#?"); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return filepath.ToSlash(s)
}

// resolveLocalSpecTarget resolves rawTarget relative to fromDocRel's directory first,
// then relative to rigDir root, enforcing strict containment inside rigDir.
func resolveLocalSpecTarget(rigDir, fromDocRel, rawTarget string) (rel string, isMD bool, ok bool) {
	lower := strings.ToLower(rawTarget)
	switch {
	case strings.HasSuffix(lower, ".md"):
		isMD = true
	case strings.HasSuffix(lower, ".html"), strings.HasSuffix(lower, ".htm"):
		isMD = false
	default:
		return "", false, false
	}

	candidates := []string{}
	fromDir := filepath.ToSlash(filepath.Dir(fromDocRel))
	if fromDir != "" && fromDir != "." {
		candidates = append(candidates, filepath.ToSlash(filepath.Clean(filepath.Join(fromDir, rawTarget))))
	}
	candidates = append(candidates, filepath.ToSlash(filepath.Clean(rawTarget)))

	for _, cand := range candidates {
		cand = strings.TrimPrefix(cand, "./")
		if cand == "" || cand == "." || strings.HasPrefix(cand, "/") || strings.HasPrefix(cand, "../") || cand == ".." {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(cand)) {
			continue
		}
		// Never pull root-level generated workflow artifacts into the SpecBundle.
		if !strings.Contains(cand, "/") && workflowRootArtifacts[strings.ToLower(cand)] {
			continue
		}
		abs := filepath.Join(rigDir, filepath.FromSlash(cand))
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() {
			continue
		}
		return cand, isMD, true
	}
	return "", false, false
}

// AllDocs returns the root spec doc followed by all linked markdown docs.
func (b *SpecBundle) AllDocs() []SpecDoc {
	if b == nil {
		return nil
	}
	docs := make([]SpecDoc, 0, 1+len(b.Linked))
	docs = append(docs, b.Root)
	docs = append(docs, b.Linked...)
	return docs
}

// IsMultiDoc reports whether the bundle includes linked markdown spec documents beyond the root.
func (b *SpecBundle) IsMultiDoc() bool {
	return b != nil && len(b.Linked) > 0
}

// RelPaths returns the slash-normalized relative paths of all markdown docs in the bundle.
func (b *SpecBundle) RelPaths() []string {
	if b == nil {
		return nil
	}
	out := make([]string, 0, 1+len(b.Linked))
	out = append(out, b.Root.RelPath)
	for _, d := range b.Linked {
		out = append(out, d.RelPath)
	}
	return out
}

// AllReadablePaths returns all markdown spec paths plus non-markdown local reference paths (e.g. HTML mockups).
func (b *SpecBundle) AllReadablePaths() []string {
	if b == nil {
		return nil
	}
	out := b.RelPaths()
	out = append(out, b.Refs...)
	return out
}

// TotalBytes returns the total byte size across all markdown docs in the bundle.
func (b *SpecBundle) TotalBytes() int {
	if b == nil {
		return 0
	}
	total := b.Root.Bytes
	for _, d := range b.Linked {
		total += d.Bytes
	}
	return total
}

// CombinedText returns the root spec verbatim for single-file rigs, or a clearly
// delimited concatenation of root + all linked markdown docs for multi-doc rigs.
func (b *SpecBundle) CombinedText() string {
	if b == nil {
		return ""
	}
	if len(b.Linked) == 0 {
		return b.Root.Content
	}
	var sb strings.Builder
	sb.Grow(b.TotalBytes() + len(b.Linked)*64)
	sb.WriteString(b.Root.Content)
	for _, d := range b.Linked {
		sb.WriteString("\n\n<!-- spec-doc: ")
		sb.WriteString(d.RelPath)
		sb.WriteString(" -->\n# [Spec: ")
		sb.WriteString(d.RelPath)
		sb.WriteString("]\n\n")
		sb.WriteString(d.Content)
	}
	return sb.String()
}

// ContainsPath reports whether relPath (relative to mayor/rig) belongs to this bundle
// (either as a markdown spec doc or a local reference file).
func (b *SpecBundle) ContainsPath(relPath string) bool {
	if b == nil {
		return false
	}
	norm := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(strings.TrimSpace(relPath))), "./")
	if norm == "" || norm == "." {
		return false
	}
	for _, p := range b.AllReadablePaths() {
		if strings.EqualFold(p, norm) {
			return true
		}
	}
	return false
}

// ReadRigSpecText loads the rig's SpecBundle and returns CombinedText() (or "" if missing).
// Single-file rigs return SPEC.md verbatim; multi-doc rigs return SPEC.md plus linked docs.
func ReadRigSpecText(rigDir string) string {
	b, err := LoadSpecBundle(rigDir)
	if err != nil {
		return ""
	}
	return b.CombinedText()
}

// ResolveRigSpecFiles returns the relative paths of all markdown docs in the rig's SpecBundle.
func ResolveRigSpecFiles(rigDir string) []string {
	b, err := LoadSpecBundle(rigDir)
	if err != nil {
		return nil
	}
	return b.RelPaths()
}

// IsRigSpecPath reports whether relPath (relative to mayor/rig) is part of the rig's SpecBundle.
func IsRigSpecPath(rigDir, relPath string) bool {
	b, err := LoadSpecBundle(rigDir)
	if err != nil {
		return false
	}
	return b.ContainsPath(relPath)
}

// FormatSpecBundleManifest returns a compact markdown list of linked spec files
// for multi-doc rigs (returns "" for single-file rigs).
func FormatSpecBundleManifest(rigDir string) string {
	b, err := LoadSpecBundle(rigDir)
	if err != nil || !b.IsMultiDoc() {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## Multi-Document Specification Index\n")
	sb.WriteString(fmt.Sprintf("Root spec: `%s` (%d linked spec documents, %d bytes total).\n",
		b.RootPath, len(b.Linked), b.TotalBytes()))
	sb.WriteString("Read the root spec for overview/index and inspect the relevant linked documents below using `READ:` or `cat`:\n")
	for _, d := range b.Linked {
		sb.WriteString(fmt.Sprintf("- `%s` (%d bytes)\n", d.RelPath, d.Bytes))
	}
	for _, r := range b.Refs {
		sb.WriteString(fmt.Sprintf("- `%s` (reference)\n", r))
	}
	return sb.String()
}
