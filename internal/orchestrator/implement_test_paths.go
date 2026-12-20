package orchestrator

import (
	"os"
	"path/filepath"
	"strings"
)

// IsTestImplementPath reports whether the implement bead path is a unit-test file.
func IsTestImplementPath(beadPath string) bool {
	beadPath = filepath.ToSlash(strings.TrimSpace(beadPath))
	if beadPath == "" {
		return false
	}
	base := filepath.Base(beadPath)
	lower := strings.ToLower(beadPath)
	if strings.HasSuffix(lower, "_test.go") {
		return true
	}
	if (strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py")) && strings.HasSuffix(lower, ".py") {
		return true
	}
	if strings.Contains(lower, "/tests/") && strings.HasSuffix(lower, ".py") {
		return true
	}
	// TypeScript/JavaScript test files
	if strings.HasSuffix(lower, ".test.ts") || strings.HasSuffix(lower, ".test.tsx") ||
		strings.HasSuffix(lower, ".spec.ts") || strings.HasSuffix(lower, ".spec.tsx") ||
		strings.HasSuffix(lower, ".test.js") || strings.HasSuffix(lower, ".test.jsx") ||
		strings.HasSuffix(lower, ".spec.js") || strings.HasSuffix(lower, ".spec.jsx") {
		return true
	}
	return false
}

func SourcePathForOwnedTest(testPath string, v WorkflowValidation) string {
	testPath = filepath.ToSlash(filepath.Clean(testPath))
	if !IsTestImplementPath(testPath) {
		return ""
	}
	if idx := v.FindDeliveryPhaseForFile(testPath); v.HasPhasedDelivery() && idx >= 0 && idx != v.ActivePhaseIndex() {
		return ""
	}
	v = v.ForActivePhase()
	var owner string
	for _, source := range v.RequiredFiles {
		source = filepath.ToSlash(filepath.Clean(source))
		if IsTestImplementPath(source) {
			continue
		}
		for _, candidate := range correlatedTestCandidates(source, v) {
			if candidate != "" && candidate == testPath {
				if owner != "" && owner != source {
					return ""
				}
				owner = source
			}
		}
	}
	return owner
}

func correlatedTestCandidates(source string, v WorkflowValidation) []string {
	paths := []string{CorrelatedTestPathForSource(source, v)}
	if strings.HasSuffix(source, ".py") && !IsTestImplementPath(source) {
		base := strings.TrimSuffix(filepath.Base(source), ".py")
		for _, name := range []string{"test_" + base + ".py", base + "_test.py"} {
			for _, dir := range []string{filepath.Dir(source), filepath.Join(filepath.Dir(source), "tests"), filepath.Join(v.LayoutRootDir(), "tests")} {
				paths = appendUniquePath(paths, filepath.ToSlash(filepath.Join(dir, name)))
			}
		}
	}
	for _, ext := range []string{".tsx", ".ts", ".jsx", ".js"} {
		if strings.HasSuffix(source, ext) && !IsTestImplementPath(source) {
			base := strings.TrimSuffix(filepath.Base(source), ext)
			for _, name := range []string{base + ".test" + ext, base + ".spec" + ext, base + ".test.ts", base + ".spec.ts", base + ".test.js", base + ".spec.js"} {
				for _, dir := range []string{filepath.Dir(source), filepath.Join(filepath.Dir(source), "__tests__")} {
					paths = appendUniquePath(paths, filepath.ToSlash(filepath.Join(dir, name)))
				}
			}
		}
	}
	return paths
}

// CorrelatedTestPathForSource returns the conventional unit-test path for a source bead, or "".
func CorrelatedTestPathForSource(beadPath string, v WorkflowValidation) string {
	beadPath = filepath.ToSlash(strings.TrimSpace(beadPath))
	if beadPath == "" || IsTestImplementPath(beadPath) {
		return ""
	}
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	rel := beadPath
	if layout != "" && strings.HasPrefix(rel, layout+"/") {
		rel = strings.TrimPrefix(rel, layout+"/")
	}
	if strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go") {
		dir := filepath.ToSlash(filepath.Dir(rel))
		base := strings.TrimSuffix(filepath.Base(rel), ".go")
		testPath := ""
		if dir == "." {
			testPath = base + "_test.go"
		} else {
			testPath = dir + "/" + base + "_test.go"
		}
		if layout != "" {
			testPath = layout + "/" + testPath
		}
		return testPath
	}
	if strings.HasSuffix(rel, ".py") && !strings.HasPrefix(filepath.Base(rel), "test_") {
		base := strings.TrimSuffix(filepath.Base(rel), ".py")
		testNames := []string{"test_" + base + ".py", base + "_test.py"}

		// Use the project-specific test path from required_files when available.
		// Matching by basename avoids hardcoding tests/ vs app/ layout conventions.
		for _, req := range v.RequiredFiles {
			req = filepath.ToSlash(strings.TrimSpace(req))
			reqBase := filepath.Base(req)
			for _, tn := range testNames {
				if reqBase == tn {
					return req
				}
			}
		}

		// Fallback to conventional locations.
		dir := filepath.ToSlash(filepath.Dir(rel))
		candidates := []string{
			filepath.ToSlash(filepath.Join(dir, testNames[0])),
		}
		if dir != "." {
			candidates = append(candidates, filepath.ToSlash(filepath.Join(dir, "tests", testNames[0])))
		}
		candidates = append(candidates, filepath.ToSlash(filepath.Join("tests", testNames[0])))
		var formatted []string
		for _, c := range candidates {
			if layout != "" && !strings.HasPrefix(c, layout+"/") {
				c = layout + "/" + c
			}
			formatted = append(formatted, c)
		}
		for _, c := range formatted {
			for _, req := range v.RequiredFiles {
				req = filepath.ToSlash(strings.TrimSpace(req))
				if req == c {
					return c
				}
			}
		}
		// Return first conventional candidate when no required_file match,
		// consistent with the unconditional return for Go files above.
		if len(formatted) > 0 {
			return formatted[0]
		}
		return ""
	}
	for _, ext := range []string{".tsx", ".ts", ".jsx", ".js"} {
		if strings.HasSuffix(rel, ext) {
			base := strings.TrimSuffix(filepath.Base(rel), ext)
			testNames := []string{
				base + ".test" + ext,
				base + ".spec" + ext,
			}
			if ext == ".tsx" {
				testNames = append(testNames, base+".test.ts", base+".spec.ts")
			} else if ext == ".jsx" {
				testNames = append(testNames, base+".test.js", base+".spec.js")
			}

			for _, req := range v.RequiredFiles {
				req = filepath.ToSlash(strings.TrimSpace(req))
				reqBase := filepath.Base(req)
				for _, tn := range testNames {
					if reqBase == tn {
						return req
					}
				}
			}

			dir := filepath.ToSlash(filepath.Dir(rel))
			candidates := []string{
				filepath.ToSlash(filepath.Join(dir, testNames[0])),
			}
			if dir != "." {
				candidates = append(candidates, filepath.ToSlash(filepath.Join(dir, "__tests__", testNames[0])))
			}
			var formatted []string
			for _, c := range candidates {
				if layout != "" && !strings.HasPrefix(c, layout+"/") {
					c = layout + "/" + c
				}
				formatted = append(formatted, c)
			}
			for _, c := range formatted {
				for _, req := range v.RequiredFiles {
					req = filepath.ToSlash(strings.TrimSpace(req))
					if req == c {
						return c
					}
				}
			}
			if len(formatted) > 0 {
				return formatted[0]
			}
			return ""
		}
	}
	return ""
}

// TestPathListedInRequired reports whether path or its correlated test is in required_files.
func TestPathListedInRequired(sourcePath string, v WorkflowValidation) bool {
	corr := CorrelatedTestPathForSource(sourcePath, v)
	if corr == "" {
		return false
	}
	for _, want := range v.RequiredFiles {
		if pathMatchesRequired(corr, []string{want}) {
			return true
		}
	}
	return false
}

// TestPathCoveredByOtherOpenBead reports whether the test file path belongs to a different
// open/in_progress implement bead (not the bead being closed). When true, the close guard
// defers the test check — the owning bead will verify and write the test file.
func TestPathCoveredByOtherOpenBead(townRoot, rig, closingBeadID, testPath string, v WorkflowValidation) bool {
	if townRoot == "" || rig == "" || closingBeadID == "" {
		return false
	}
	if !BeadsDatabaseReady(townRoot, rig) {
		return false
	}
	open, err := ListImplementBeadsOpenOrInProgress(townRoot, rig, v)
	if err != nil || len(open) == 0 {
		return false
	}
	for _, b := range open {
		if b.ID == closingBeadID {
			continue
		}
		beadPath := filepath.ToSlash(NormalizeBeadPathForLayout(
			ExtractPathFromBeadTitle(b.Title, v.BeadTitleContains), v.LayoutRoot))
		if pathMatchesRequired(beadPath, []string{testPath}) {
			return true
		}
	}
	return false
}

// OpenBeadIDForPath returns the open/in_progress bead ID that owns the given path, or "".
func OpenBeadIDForPath(townRoot, rig, path string, v WorkflowValidation) string {
	if townRoot == "" || rig == "" || !BeadsDatabaseReady(townRoot, rig) {
		return ""
	}
	open, err := ListImplementBeadsOpenOrInProgress(townRoot, rig, v)
	if err != nil {
		return ""
	}
	for _, b := range open {
		beadPath := filepath.ToSlash(NormalizeBeadPathForLayout(
			ExtractPathFromBeadTitle(b.Title, v.BeadTitleContains), v.LayoutRoot))
		if pathMatchesRequired(beadPath, []string{path}) {
			return b.ID
		}
	}
	return ""
}

// CorrelatedSourcePathForTest returns the expected production source file path for a test file.
func CorrelatedSourcePathForTest(testPath string, v WorkflowValidation) string {
	testPath = filepath.ToSlash(strings.TrimSpace(testPath))
	if testPath == "" || !IsTestImplementPath(testPath) {
		return ""
	}
	allRequired := v.RequiredFiles
	if v.HasPhasedDelivery() {
		allRequired = v.UnionRequiredFiles()
	}
	for _, source := range allRequired {
		source = filepath.ToSlash(filepath.Clean(source))
		if IsTestImplementPath(source) {
			continue
		}
		for _, cand := range correlatedTestCandidates(source, v) {
			if cand != "" && PathMatchesImplementWrite(cand, testPath, allRequired, v) {
				return source
			}
		}
	}
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	rel := testPath
	if layout != "" && strings.HasPrefix(rel, layout+"/") {
		rel = strings.TrimPrefix(rel, layout+"/")
	}
	if strings.HasSuffix(rel, "_test.go") {
		srcRel := strings.TrimSuffix(rel, "_test.go") + ".go"
		if layout != "" {
			return layout + "/" + srcRel
		}
		return srcRel
	}
	if strings.HasSuffix(rel, ".py") {
		dir := filepath.Dir(rel)
		base := filepath.Base(rel)
		var srcBase string
		if strings.HasPrefix(base, "test_") {
			srcBase = strings.TrimPrefix(base, "test_")
		} else if strings.HasSuffix(base, "_test.py") {
			srcBase = strings.TrimSuffix(base, "_test.py") + ".py"
		}
		if srcBase != "" {
			var srcRel string
			if dir == "." {
				srcRel = srcBase
			} else {
				srcRel = filepath.ToSlash(filepath.Join(dir, srcBase))
			}
			if layout != "" {
				return layout + "/" + srcRel
			}
			return srcRel
		}
	}
	return ""
}

// AllowedCorrelatedPackageImplementWrite allows editing the paired production or test file
// in the same package/module while a test or production implement bead is active (e.g. fix handlers.go
// while working the handlers_test.go bead, or fix main.py while working main_test.py).
func AllowedCorrelatedPackageImplementWrite(activePath, writtenPath string, v WorkflowValidation) bool {
	activePath = filepath.ToSlash(strings.TrimSpace(activePath))
	writtenPath = filepath.ToSlash(strings.TrimSpace(writtenPath))
	if activePath == "" || writtenPath == "" || activePath == writtenPath {
		return false
	}

	// Allow writing to files in the SAME DELIVERY PHASE (even different packages)
	// This fixes schema/store mismatches where polecat needs to fix dependent files
	if sameDeliveryPhase(activePath, writtenPath, v) {
		return true
	}

	allRequired := v.RequiredFiles
	if v.HasPhasedDelivery() {
		allRequired = v.UnionRequiredFiles()
	}

	// Active bead is a test file, writing to its correlated production source file
	if IsTestImplementPath(activePath) && !IsTestImplementPath(writtenPath) {
		if src := CorrelatedSourcePathForTest(activePath, v); src != "" &&
			PathMatchesImplementWrite(writtenPath, src, allRequired, v) {
			return true
		}
		if src := SourcePathForCorrelatedTest(activePath, v.LayoutRoot); src != "" &&
			PathMatchesImplementWrite(writtenPath, src, allRequired, v) {
			return true
		}
		if WorkflowUsesGo(v) && sameGoImplementPackage(activePath, writtenPath, v.LayoutRoot) {
			return productionGoPathInRequiredFiles(writtenPath, v)
		}
		return false
	}

	// Active bead is a production file, writing to its correlated test file
	if !IsTestImplementPath(activePath) && IsTestImplementPath(writtenPath) {
		if test := CorrelatedTestPathForSource(activePath, v); test != "" &&
			PathMatchesImplementWrite(writtenPath, test, allRequired, v) {
			return true
		}
		for _, cand := range correlatedTestCandidates(activePath, v) {
			if cand != "" && PathMatchesImplementWrite(writtenPath, cand, allRequired, v) {
				return true
			}
		}
		return false
	}

	// Active bead is a production Go file extending another production Go file
	// in the same package from an EARLIER (completed) delivery phase (e.g. a
	// later phase adds methods to an existing interface and its sibling
	// implementations in the same package). Same-phase files keep their own
	// beads, and future-phase files remain blocked.
	if v.HasPhasedDelivery() &&
		!IsTestImplementPath(activePath) && !IsTestImplementPath(writtenPath) &&
		WorkflowUsesGo(v) && sameGoImplementPackage(activePath, writtenPath, v.LayoutRoot) &&
		productionGoPathInRequiredFiles(writtenPath, v) {
		writtenIdx := v.FindDeliveryPhaseForFile(writtenPath)
		activeIdx := v.ActivePhaseIndex()
		if writtenIdx >= 0 && activeIdx > 0 && writtenIdx < activeIdx {
			return true
		}
	}

	return false
}

func sameDeliveryPhase(a, b string, v WorkflowValidation) bool {
	if len(v.DeliveryPhases) == 0 {
		return false
	}
	for _, phase := range v.DeliveryPhases {
		aInPhase := phaseHasFile(phase, a)
		bInPhase := phaseHasFile(phase, b)
		if aInPhase && bInPhase {
			return true
		}
	}
	return false
}

func phaseHasFile(phase DeliveryPhase, file string) bool {
	file = filepath.ToSlash(strings.TrimSpace(file))
	for _, f := range phase.RequiredFiles {
		f = filepath.ToSlash(strings.TrimSpace(f))
		if f == "" {
			continue
		}
		if pathMatchesRequired(file, []string{f}) {
			return true
		}
	}
	return false
}

func productionGoPathInRequiredFiles(path string, v WorkflowValidation) bool {
	path = filepath.ToSlash(strings.TrimSpace(path))
	if path == "" || IsTestImplementPath(path) || !strings.HasSuffix(path, ".go") {
		return false
	}
	reqs := v.RequiredFiles
	if v.HasPhasedDelivery() {
		reqs = v.UnionRequiredFiles()
	}
	for _, want := range reqs {
		if pathMatchesRequired(path, []string{want}) {
			return true
		}
	}
	return false
}

func mayorRigTestFileExists(townRoot, rig, relPath string) bool {
	relPath = filepath.ToSlash(strings.TrimSpace(relPath))
	if relPath == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(townRoot, rig, "mayor", "rig", relPath))
	return err == nil
}
