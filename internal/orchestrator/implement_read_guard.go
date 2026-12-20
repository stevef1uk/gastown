package orchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ExtractImplementReadPathsFromCmd returns repo-relative paths from read-only shell commands.
func ExtractImplementReadPathsFromCmd(cmd, layoutRoot string) []string {
	layoutRoot = strings.Trim(strings.TrimSpace(layoutRoot), "/")
	var out []string
	for _, segment := range splitShellSegments(cmd) {
		if p := extractReadPathFromSegment(segment, layoutRoot); p != "" {
			out = appendUniqueString(out, p)
		}
	}
	return out
}

func splitShellSegments(cmd string) []string {
	cmd = strings.ReplaceAll(cmd, "\n", " ")
	var parts []string
	for _, chunk := range strings.Split(cmd, "&&") {
		for _, piece := range strings.Split(chunk, ";") {
			if s := strings.TrimSpace(piece); s != "" {
				parts = append(parts, s)
			}
		}
	}
	return parts
}

func extractReadPathFromSegment(segment, layoutRoot string) string {
	lower := strings.ToLower(strings.TrimSpace(segment))
	for _, prefix := range []string{"cat ", "head ", "tail ", "less ", "more "} {
		if !strings.HasPrefix(lower, prefix) {
			continue
		}
		if prefix == "cat " && (strings.HasPrefix(lower, "cat >") || strings.HasPrefix(lower, "cat>>")) {
			return ""
		}
		rest := strings.TrimSpace(segment[len(prefix):])
		if rest == "" {
			return ""
		}
		// First path token (skip flags and head/tail count arguments, stop at pipes/redirects).
		takesCountArg := prefix == "head " || prefix == "tail "
		fields := strings.Fields(rest)
		skipNext := false
		for _, field := range fields {
			if skipNext {
				skipNext = false
				continue
			}
			if takesCountArg && (field == "-n" || field == "-c" || field == "--lines" || field == "--bytes") {
				skipNext = true
				continue
			}
			if strings.HasPrefix(field, "-") {
				continue
			}
			if field == ">" || field == ">>" || field == "|" || field == "<" {
				break
			}
			return normalizeImplementReadPath(field, layoutRoot)
		}
		return ""
	}
	return ""
}

func normalizeImplementReadPath(raw, layoutRoot string) string {
	raw = filepath.ToSlash(strings.Trim(raw, `"'`))
	raw = strings.TrimPrefix(raw, "./")
	if raw == "" || strings.Contains(raw, "..") {
		return ""
	}
	layoutRoot = strings.Trim(layoutRoot, "/")
	if layoutRoot != "" && !strings.HasPrefix(raw, layoutRoot+"/") {
		if idx := strings.Index(raw, "/mayor/rig/"+layoutRoot+"/"); idx >= 0 {
			raw = raw[idx+len("/mayor/rig/"):]
		} else if strings.HasPrefix(raw, "mayor/rig/"+layoutRoot+"/") {
			raw = raw[len("mayor/rig/"):]
		} else if !strings.Contains(raw, "/") && strings.HasSuffix(raw, ".go") {
			// bare filename under layout — skip ambiguous reads
			return ""
		}
	}
	return raw
}

func isImplementPlanningDocPath(relPath string) bool {
	switch strings.ToLower(filepath.Base(relPath)) {
	case "spec.md", "architecture.md", "plan.md", "readme.md", "agents.md", "test_plan.md", "test-report.md":
		return true
	default:
		return false
	}
}

// ValidateImplementReadMissingFile rejects cat/READ of absent implement paths with actionable guidance.
// activeBeadPath may be set by gt-agent when the in_progress bead path is known (avoids extra bd lookups).
func ValidateImplementReadMissingFile(townRoot, rig, activeBead, activeBeadPath, relPath string, v WorkflowValidation) error {
	relPath = NormalizeBeadPathForLayout(filepath.ToSlash(strings.TrimSpace(relPath)), v.LayoutRoot)
	if relPath == "" {
		return nil
	}
	if isImplementPlanningDocPath(relPath) {
		return nil
	}
	if strings.ContainsAny(relPath, "*?[") {
		if matches, err := filepath.Glob(mayorRigAbsPath(townRoot, rig, relPath)); err == nil && len(matches) > 0 {
			return nil
		}
		layout := strings.Trim(filepath.ToSlash(strings.TrimSpace(v.LayoutRoot)), "/")
		if layout != "" && strings.HasPrefix(relPath, layout+"/") {
			flatRel := strings.TrimPrefix(relPath, layout+"/")
			if matches, err := filepath.Glob(mayorRigAbsPath(townRoot, rig, flatRel)); err == nil && len(matches) > 0 {
				return nil
			}
		}
	}
	if _, exists, err := ImplementFileOnDisk(townRoot, rig, relPath, v.LayoutRoot); err != nil || exists {
		return err
	}
	return fmt.Errorf("%s", ImplementMissingFileReadNudge(townRoot, rig, activeBead, activeBeadPath, relPath, v))
}

// ImplementMissingFileReadNudge explains why a missing-path read failed and what to do instead.
func ImplementMissingFileReadNudge(townRoot, rig, activeBead, activeBeadPath, relPath string, v WorkflowValidation) string {
	relPath = NormalizeBeadPathForLayout(filepath.ToSlash(strings.TrimSpace(relPath)), v.LayoutRoot)
	activePath := NormalizeBeadPathForLayout(strings.TrimSpace(activeBeadPath), v.LayoutRoot)
	if activePath == "" {
		activePath = NormalizeBeadPathForLayout(ImplementBeadPathForID(townRoot, rig, activeBead, v), v.LayoutRoot)
	}
	var b strings.Builder
	b.WriteString("cannot read `")
	b.WriteString(relPath)
	b.WriteString("` — file does not exist on disk yet.\n")

	if activePath != "" && PathMatchesImplementWrite(relPath, activePath, v.RequiredFiles, v) {
		b.WriteString("This path is the **active implement bead** — use **WRITE:** to create it (or **EDIT:** after it exists), not `cat`.\n")
		return strings.TrimSpace(b.String())
	}

	if WorkflowUsesGo(v) && strings.HasSuffix(relPath, "_test.go") {
		if activePath != "" && !IsTestImplementPath(activePath) {
			testBead := CorrelatedTestPathForSource(activePath, v)
			if testBead != "" && PathMatchesImplementWrite(relPath, testBead, v.RequiredFiles, v) {
				b.WriteString("Unit tests live on a **separate implement bead** (`")
				b.WriteString(testBead)
				b.WriteString("`). Finish production code on `")
				b.WriteString(activePath)
				b.WriteString("` with **go build** Verify, then `bd close` and start the test bead.\n")
				return strings.TrimSpace(b.String())
			}
		}
	}

	if IsTestImplementPath(relPath) {
		b.WriteString("Use **WRITE:** on this test bead to add `*_test.go` / `tests/test_*.py` content mapped to plan.md acceptance, then run Verify (`go test` / `pytest`).\n")
		return strings.TrimSpace(b.String())
	}

	if next, err := NextOpenImplementBead(townRoot, rig, v); err == nil && next != nil {
		nextPath := NormalizeBeadPathForLayout(
			ExtractPathFromBeadTitle(next.Title, v.BeadTitleContains),
			v.LayoutRoot,
		)
		if nextPath != "" && PathMatchesImplementWrite(relPath, nextPath, v.RequiredFiles, v) {
			b.WriteString("Finish the current bead first — **Next bead** is `")
			b.WriteString(nextPath)
			b.WriteString("` (")
			b.WriteString(next.ID)
			b.WriteString(").\n")
			return strings.TrimSpace(b.String())
		}
	}

	// If the requested path does not exist literally (e.g. web/index.html) but
	// matches a required file from an earlier or active phase that already exists
	// on disk (e.g. web/templates/index.html), point directly to the real path.
	if existing := existingPhasePathsForMissingRead(townRoot, rig, relPath, v); len(existing) > 0 {
		b.WriteString("Matching file(s) already exist on disk at: `")
		b.WriteString(strings.Join(existing, "`, `"))
		b.WriteString("`. Read the exact path instead.\n")
		return strings.TrimSpace(b.String())
	}

	// The path often belongs to a future delivery phase (e.g. cmd/server/main.go in
	// server-and-main while backend-core is active) — say so instead of a generic nudge,
	// so the polecat stops probing files its current phase does not own.
	if later := laterDeliveryPhaseIDsForPath(v, relPath); len(later) > 0 {
		b.WriteString("This file is planned for the **later delivery phase** `")
		b.WriteString(strings.Join(later, "`, `"))
		b.WriteString("` — it is created when that phase starts. Work your active-phase beads now.\n")
		return strings.TrimSpace(b.String())
	}

	b.WriteString("Use **WRITE:** / **EDIT:** for implement files under required_files, or read dependency packages shown in Implement context.\n")
	return strings.TrimSpace(b.String())
}

// existingPhasePathsForMissingRead returns required_files from earlier or active
// phases that match relPath and already exist on disk.
func existingPhasePathsForMissingRead(townRoot, rig, relPath string, v WorkflowValidation) []string {
	relPath = filepath.ToSlash(strings.TrimSpace(relPath))
	if relPath == "" {
		return nil
	}
	var candidates []string
	if len(v.DeliveryPhases) > 0 {
		active := v.ActivePhaseID()
		activeIdx := -1
		for i, p := range v.DeliveryPhases {
			if p.ID == active {
				activeIdx = i
				break
			}
		}
		limit := len(v.DeliveryPhases)
		if activeIdx >= 0 {
			limit = activeIdx + 1
		}
		for i := 0; i < limit; i++ {
			candidates = append(candidates, v.DeliveryPhases[i].RequiredFiles...)
		}
	} else {
		candidates = append(candidates, v.RequiredFiles...)
	}
	var found []string
	for _, f := range candidates {
		f = filepath.ToSlash(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(f), " (planned)")))
		if f == "" {
			continue
		}
		if pathMatchesRequired(relPath, []string{f}) || pathMatchesRequired(f, []string{relPath}) {
			if _, exists, err := ImplementFileOnDisk(townRoot, rig, f, v.LayoutRoot); err == nil && exists {
				found = appendUniqueString(found, f)
			}
		}
	}
	return found
}

// laterDeliveryPhaseIDsForPath returns strictly future phase IDs (ordered after
// the active phase) whose required_files contain relPath (" (planned)" suffixes tolerated).
func laterDeliveryPhaseIDsForPath(v WorkflowValidation, relPath string) []string {
	active := v.ActivePhaseID()
	relPath = filepath.ToSlash(strings.TrimSpace(relPath))
	if relPath == "" || len(v.DeliveryPhases) == 0 {
		return nil
	}
	activeIdx := -1
	for i, p := range v.DeliveryPhases {
		if p.ID == active {
			activeIdx = i
			break
		}
	}
	if activeIdx < 0 {
		return nil
	}
	var ids []string
	for i := activeIdx + 1; i < len(v.DeliveryPhases); i++ {
		p := v.DeliveryPhases[i]
		if p.ID == "" {
			continue
		}
		for _, f := range p.RequiredFiles {
			f = filepath.ToSlash(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(f), " (planned)")))
			if f == "" {
				continue
			}
			if pathMatchesRequired(relPath, []string{f}) || pathMatchesRequired(f, []string{relPath}) {
				ids = append(ids, p.ID)
				break
			}
		}
	}
	return ids
}

// mayorRigAbsPath returns the absolute path under mayor/rig for a relative path.
func mayorRigAbsPath(townRoot, rig, relPath string) string {
	return filepath.Join(townRoot, rig, "mayor", "rig", filepath.FromSlash(relPath))
}

// EnsureTestBeadSkeleton creates a minimal legal test file when a test implement bead opens.
func EnsureTestBeadSkeleton(townRoot, rig, beadID string, v WorkflowValidation) (string, bool, error) {
	beadID = strings.TrimSpace(beadID)
	if beadID == "" {
		return "", false, nil
	}
	beadPath := NormalizeBeadPathForLayout(ImplementBeadPathForID(townRoot, rig, beadID, v), v.LayoutRoot)
	return ensureTestBeadSkeletonForPath(townRoot, rig, beadPath, v)
}

// EnsureTestBeadSkeletonForPath creates a skeleton at beadPath when it is a missing test file.
func EnsureTestBeadSkeletonForPath(townRoot, rig, beadPath string, v WorkflowValidation) (string, bool, error) {
	beadPath = NormalizeBeadPathForLayout(filepath.ToSlash(strings.TrimSpace(beadPath)), v.LayoutRoot)
	return ensureTestBeadSkeletonForPath(townRoot, rig, beadPath, v)
}

func ensureTestBeadSkeletonForPath(townRoot, rig, beadPath string, v WorkflowValidation) (string, bool, error) {
	if beadPath == "" || !IsTestImplementPath(beadPath) {
		return "", false, nil
	}
	abs := mayorRigAbsPath(townRoot, rig, beadPath)
	if _, err := os.Stat(abs); err == nil {
		return beadPath, false, nil
	} else if !os.IsNotExist(err) {
		return "", false, err
	}
	content := testBeadSkeletonContent(beadPath, v)
	if content == "" {
		return "", false, nil
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
		return "", false, err
	}
	if err := os.WriteFile(abs, []byte(content), 0644); err != nil {
		return "", false, err
	}
	return beadPath, true, nil
}

func testBeadSkeletonContent(beadPath string, v WorkflowValidation) string {
	beadPath = filepath.ToSlash(strings.TrimSpace(beadPath))
	if beadPath == "" {
		return ""
	}
	if WorkflowUsesGo(v) && strings.HasSuffix(beadPath, "_test.go") {
		pkg := filepath.Base(filepath.Dir(beadPath))
		if pkg == "." || pkg == "/" {
			pkg = "main"
		}
		return "package " + pkg + "\n\nimport \"testing\"\n\n// Replace with table-driven tests from plan.md acceptance.\nfunc TestPlaceholder(t *testing.T) {\n\tt.Skip(\"" + SeededTestPlaceholderReason + "\")\n}\n"
	}
	if WorkflowUsesPython(v) && IsTestImplementPath(beadPath) {
		return "import pytest\n\n\n@pytest.mark.skip(reason=\"" + SeededTestPlaceholderReason + "\")\ndef test_placeholder():\n    pass\n"
	}
	return ""
}
