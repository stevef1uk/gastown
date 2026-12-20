package orchestrator

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Tester artifact filenames (written at rig root, i.e. {rig}/mayor/rig/).
const (
	TestPlanFileName   = "TEST_PLAN.md"
	TestReportFileName = "test-report.md"
)

var testPlanBlockRE = regexp.MustCompile(`(?m)^###\s+(\S.*)$`)

// EffectiveMinTestPlanBytes returns the minimum TEST_PLAN.md size for a rig.
func EffectiveMinTestPlanBytes(v WorkflowValidation) int64 {
	if v.MinTestPlanBytes > 0 {
		return v.MinTestPlanBytes
	}
	return DefaultMinTestPlanBytes
}

// TestPlanPath returns the TEST_PLAN.md path for a rig directory.
func TestPlanPath(rigDir string) string {
	return filepath.Join(rigDir, TestPlanFileName)
}

// TestReportPath returns the test-report.md path for a rig directory.
func TestReportPath(rigDir string) string {
	return filepath.Join(rigDir, TestReportFileName)
}

// TestPlanMeetsMinSize reports whether TEST_PLAN.md exists and is at least the
// profile's minimum size.
func TestPlanMeetsMinSize(rigDir string, v WorkflowValidation) bool {
	info, err := os.Stat(TestPlanPath(rigDir))
	if err != nil {
		return false
	}
	return info.Size() >= EffectiveMinTestPlanBytes(v)
}

var automatedTestRunnerRE = regexp.MustCompile(`(^|[\s;&|])(go\s+test\b|pytest\b|python[0-9.]*\s+-m\s+(?:pytest|unittest)\b|(?:npm|yarn|pnpm|npx)\s+(?:test|playwright|jest|vitest|cypress)\b|(?:docker|podman)\s+compose\b|docker-compose\b|playwright\s+test\b|cypress\s+run\b)`)

func hasAnyAutomatedTestRunner(cmd string) bool {
	return automatedTestRunnerRE.MatchString(strings.ToLower(cmd))
}

func isSourceWithCompanionTest(f string) bool {
	lower := strings.ToLower(f)
	if strings.HasSuffix(lower, ".go") && !strings.HasSuffix(lower, "_test.go") {
		return true
	}
	if strings.HasSuffix(lower, ".py") && !strings.HasPrefix(filepath.Base(lower), "test_") && !strings.HasSuffix(lower, "_test.py") {
		return true
	}
	return false
}

// PhaseShipsAutomatedTests reports whether a delivery phase runs automated tests.
// A setup-only phase (manifest/config files such as requirements.txt, go.mod,
// package.json; verify command that explicitly says there are no automated tests)
// has no test file and therefore must NOT get a `### <phase-id>` block in
// TEST_PLAN.md. This is the code-side twin of the test_plan.md hard rule
// ("omit the section for setup-only phases").
func isNonTestOnlyFile(f string) bool {
	base := strings.ToLower(filepath.Base(f))
	switch base {
	case "go.mod", "go.sum", "package.json", "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "requirements.txt", "pyproject.toml", "poetry.lock", "uv.lock":
		return true
	case "dockerfile", ".dockerignore", "license", "pytest.ini", "tox.ini", "setup.cfg":
		return true
	}
	// Tool config files are setup deliverables, not tests. A phase owning only
	// these plus static assets and manifests is setup-only even when its verify
	// command reruns a backend suite as a regression gate.
	if strings.HasSuffix(base, ".config.ts") || strings.HasSuffix(base, ".config.js") ||
		strings.HasSuffix(base, ".config.mjs") || base == "tsconfig.json" || base == "jsconfig.json" {
		return true
	}
	if strings.HasSuffix(base, ".md") || strings.HasSuffix(base, ".txt") || strings.HasSuffix(base, ".yaml") || strings.HasSuffix(base, ".yml") {
		return true
	}
	return false
}

func isStaticWebAssetFile(f string) bool {
	lower := strings.ToLower(filepath.Base(f))
	if IsTestImplementPath(f) || strings.HasSuffix(lower, ".test.js") || strings.HasSuffix(lower, ".spec.js") || strings.HasSuffix(lower, ".cy.js") {
		return false
	}
	return strings.HasSuffix(lower, ".html") || strings.HasSuffix(lower, ".css") || strings.HasSuffix(lower, ".js") ||
		strings.HasSuffix(lower, ".svg") || strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".ico")
}

var jsOrBrowserTestRunnerRE = regexp.MustCompile(`(^|[\s;&|])((?:npm|yarn|pnpm|npx)\s+(?:test|playwright|jest|vitest|cypress)\b|(?:docker|podman)\s+compose\b|docker-compose\b|playwright\s+test\b|cypress\s+run\b|jest\b|vitest\b)`)

// PhaseShipsAutomatedTests reports whether a delivery phase runs automated tests.
// A setup-only phase (manifest/config files such as requirements.txt, go.mod,
// package.json; deployment manifests/Dockerfiles; release docs; verify command that
// explicitly says there are no automated tests) has no test file and therefore must
// NOT get a `### <phase-id>` block in TEST_PLAN.md.
func PhaseShipsAutomatedTests(p DeliveryPhase) bool {
	// A release phase with no first-delivery files ships no new code or test deliverables.
	if len(p.RequiredFiles) == 0 && IsReleasePhase(p) {
		return false
	}
	// A phase whose required_files are all non-test deliverables (manifests, docs,
	// Dockerfiles, k8s manifests) does not ship automated tests even if its
	// regression verification command runs go test or pytest.
	// Likewise, a static-web-only phase (.html/.css/plain .js with no test files)
	// does not ship automated tests when its verify command only runs backend
	// regression tests (e.g. go test / pytest) or syntax checks (node --check)
	// rather than a JS/browser test runner.
	if len(p.RequiredFiles) > 0 {
		nonTestOnly := true
		staticWebOrNonTestOnly := true
		for _, f := range p.RequiredFiles {
			if !isNonTestOnlyFile(f) {
				nonTestOnly = false
				if !isStaticWebAssetFile(f) {
					staticWebOrNonTestOnly = false
					break
				}
			}
		}
		if nonTestOnly {
			return false
		}
		if staticWebOrNonTestOnly && !jsOrBrowserTestRunnerRE.MatchString(strings.ToLower(p.QAVerifyCommand)) {
			return false
		}
	}
	cmd := strings.ToLower(strings.TrimSpace(p.QAVerifyCommand))
	if cmd == "" {
		return true // unknown verify — be conservative and keep the phase testable
	}
	if strings.Contains(cmd, "no automated tests") {
		return false
	}
	if strings.Contains(cmd, "echo") && !hasAnyStackTool(cmd) {
		return false // "verify ok (no automated tests for this phase)" style stub
	}

	// When verification does not invoke an automated test runner (e.g. file checks,
	// go build/vet, compileall) and the phase has no test files or companion-test sources,
	// it is a non-test-carrying delivery phase.
	if !hasAnyAutomatedTestRunner(cmd) {
		hasTest := false
		for _, f := range p.RequiredFiles {
			if IsTestImplementPath(f) || isSourceWithCompanionTest(f) {
				hasTest = true
				break
			}
		}
		if !hasTest {
			return false
		}
	}

	return true
}

func sourceTestEcosystem(path string) string {
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(path)))
	if norm == "" {
		return ""
	}
	base := filepath.Base(norm)
	if strings.Contains(norm, "/playwright/") || strings.HasPrefix(norm, "playwright/") ||
		strings.Contains(norm, "/cypress/") || strings.HasPrefix(norm, "cypress/") ||
		strings.Contains(norm, "/e2e/") || strings.HasPrefix(norm, "e2e/") ||
		strings.HasSuffix(base, ".cy.ts") || strings.HasSuffix(base, ".cy.js") ||
		strings.HasSuffix(base, ".e2e.ts") || strings.HasSuffix(base, ".e2e.js") {
		return "e2e"
	}
	switch strings.ToLower(filepath.Ext(base)) {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return "js"
	case ".rs":
		return "rust"
	case ".java":
		return "java"
	case ".rb":
		return "ruby"
	default:
		return ""
	}
}

// PhaseShipsAutomatedTests reports whether delivery phase p ships automated tests
// within the context of workflow v. In addition to PhaseShipsAutomatedTests(p),
// a build/compile-only phase (no automated test runner in qa_verify_command and no
// declared test files in p.RequiredFiles) whose source files' conventional companion
// tests are explicitly owned by another delivery phase does NOT ship automated tests
// (e.g. core owns pingapp/main.go with `go build ./...`, while phase test explicitly
// owns pingapp/main_test.go with `go test ./...`).
func (v WorkflowValidation) PhaseShipsAutomatedTests(p DeliveryPhase) bool {
	if !PhaseShipsAutomatedTests(p) {
		return false
	}
	cmd := strings.ToLower(strings.TrimSpace(p.QAVerifyCommand))
	if cmd == "" || hasAnyAutomatedTestRunner(cmd) {
		return true
	}
	for _, f := range p.RequiredFiles {
		if IsTestImplementPath(f) {
			return true
		}
	}
	if len(v.DeliveryPhases) <= 1 {
		return true
	}
	var otherPhaseTests []string
	for _, other := range v.DeliveryPhases {
		if strings.EqualFold(strings.TrimSpace(other.ID), strings.TrimSpace(p.ID)) {
			continue
		}
		for _, f := range other.RequiredFiles {
			if IsTestImplementPath(f) {
				otherPhaseTests = append(otherPhaseTests, filepath.ToSlash(strings.TrimSpace(f)))
			}
		}
	}
	if len(otherPhaseTests) == 0 {
		return true
	}
	ownedScope := v
	ownedScope.RequiredFiles = p.RequiredFiles
	ownedScope.DeliveryPhases = nil
	sourcesOwnedByOtherTests := map[string]bool{}
	for _, tf := range otherPhaseTests {
		if src := SourcePathForOwnedTest(tf, ownedScope); src != "" {
			sourcesOwnedByOtherTests[filepath.ToSlash(strings.TrimSpace(src))] = true
		}
	}
	// An entrypoint phase explicitly verified by a real build/vet (and no test runner)
	// does not require a companion main_test.go when dedicated test phases already exist.
	buildOnlyVerify := strings.Contains(cmd, "go build") || strings.Contains(cmd, "go vet")
	for _, f := range p.RequiredFiles {
		norm := filepath.ToSlash(strings.TrimSpace(f))
		if buildOnlyVerify && strings.EqualFold(filepath.Base(norm), "main.go") {
			continue
		}
		if isSourceWithCompanionTest(f) && !sourcesOwnedByOtherTests[norm] {
			return true
		}
	}
	return false
}

// PhaseRequiresTestPlanBlock reports whether delivery phase p must have a
// `### <phase-id>` block in TEST_PLAN.md. Unlike PhaseShipsAutomatedTests
// (which also allows optional companion-test rows when a phase owns source
// files), a phase that declares zero test files in required_files while other
// delivery phases explicitly schedule test files for every code ecosystem in p
// (e.g. a foundation Go phase with `go test ./pkg` as a compile/smoke gate while
// later phases explicitly own the `*_test.go` files) is NOT forced to have a
// TEST_PLAN.md block — preventing a deadlock when test_review instructs the
// tester to omit tests from that phase.
func (v WorkflowValidation) PhaseRequiresTestPlanBlock(p DeliveryPhase) bool {
	if !v.PhaseShipsAutomatedTests(p) {
		return false
	}
	for _, f := range p.RequiredFiles {
		if IsTestImplementPath(f) {
			return true
		}
	}
	if len(v.DeliveryPhases) <= 1 || len(p.RequiredFiles) == 0 {
		return true
	}
	otherPhaseTestEcosystems := map[string]bool{}
	for _, other := range v.DeliveryPhases {
		if strings.EqualFold(strings.TrimSpace(other.ID), strings.TrimSpace(p.ID)) {
			continue
		}
		for _, f := range other.RequiredFiles {
			if IsTestImplementPath(f) {
				if eco := sourceTestEcosystem(f); eco != "" {
					otherPhaseTestEcosystems[eco] = true
				}
			}
		}
	}
	if len(otherPhaseTestEcosystems) == 0 {
		return true
	}
	cmd := strings.ToLower(strings.TrimSpace(p.QAVerifyCommand))
	jsRunner := jsOrBrowserTestRunnerRE.MatchString(cmd)
	sawSource := false
	for _, f := range p.RequiredFiles {
		if isNonTestOnlyFile(f) || (!jsRunner && isStaticWebAssetFile(f)) {
			continue
		}
		sawSource = true
		eco := sourceTestEcosystem(f)
		if eco == "" || !otherPhaseTestEcosystems[eco] {
			return true
		}
	}
	return !sawSource
}

// TestPlanRequirementIDs returns the `### <req-id>` headings in TEST_PLAN.md.
func TestPlanRequirementIDs(testPlan string) []string {
	var out []string
	for _, m := range testPlanBlockRE.FindAllStringSubmatch(testPlan, -1) {
		id := strings.TrimSpace(m[1])
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}

// TestPlanBlock is one requirement row parsed from TEST_PLAN.md.
type TestPlanBlock struct {
	ReqID    string
	Level    string
	TestFile string
	BeadID   string
	Phase    string
}

// ParseTestPlanBlocks parses `### <req-id>` blocks from TEST_PLAN.md.
// Lines are "Key: value"; multi-line Scenarios/Assertions lists are ignored
// for deterministic checks (they matter to the LLM judge, not the guard).
func ParseTestPlanBlocks(testPlan string) []TestPlanBlock {
	var blocks []TestPlanBlock
	var cur *TestPlanBlock
	sc := bufio.NewScanner(strings.NewReader(testPlan))
	for sc.Scan() {
		line := sc.Text()
		if m := testPlanBlockRE.FindStringSubmatch(line); m != nil {
			if cur != nil {
				blocks = append(blocks, *cur)
			}
			cur = &TestPlanBlock{ReqID: strings.TrimSpace(m[1])}
			continue
		}
		if cur == nil {
			continue
		}
		idx := strings.Index(line, ":")
		if idx <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:idx]))
		val := strings.TrimSpace(line[idx+1:])
		switch key {
		case "level":
			cur.Level = val
		case "phase":
			cur.Phase = val
		case "test file":
			// Handle comma-separated test files (e.g., "file1.go, file2.go")
			if strings.Contains(val, ",") {
				// Split by comma and clean each path
				parts := strings.Split(val, ",")
				for i, part := range parts {
					parts[i] = strings.TrimSpace(part)
					// Strip parenthetical descriptions from each part
					if idx := strings.IndexAny(parts[i], "([{"); idx >= 0 {
						parts[i] = strings.TrimSpace(parts[i][:idx])
					}
				}
				// For each additional file, create a new block
				for i := 1; i < len(parts); i++ {
					if parts[i] != "" {
						newBlock := *cur
						newBlock.TestFile = parts[i]
						blocks = append(blocks, newBlock)
					}
				}
				// Set the first file for the current block
				if len(parts) > 0 {
					cur.TestFile = parts[0]
				}
			} else {
				cur.TestFile = val
			}
		case "bead id":
			// Strip parenthetical descriptions (e.g. "(handler+tests)", "(go.mod)")
			// that the LLM may append after bead IDs — these are not valid bead IDs.
			if idx := strings.IndexAny(val, "([{"); idx >= 0 {
				val = strings.TrimSpace(val[:idx])
			}
			cur.BeadID = val
		}
	}
	if cur != nil {
		blocks = append(blocks, *cur)
	}
	return blocks
}

// TestPlanRepeatedTestFileHeadings returns ### headings that contain more than
// one "Test file:" row. ParseTestPlanBlocks keeps only the last row when a
// heading is reused this way, so guards must reject the ambiguous shape.
func TestPlanRepeatedTestFileHeadings(testPlan string) []string {
	var repeated []string
	var heading string
	count := 0
	sc := bufio.NewScanner(strings.NewReader(testPlan))
	for sc.Scan() {
		line := sc.Text()
		if m := testPlanBlockRE.FindStringSubmatch(line); m != nil {
			if count > 1 && heading != "" {
				repeated = append(repeated, heading)
			}
			heading = strings.TrimSpace(m[1])
			count = 0
			continue
		}
		if heading == "" {
			continue
		}
		idx := strings.Index(line, ":")
		if idx <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:idx]))
		if key == "test file" {
			count++
		}
	}
	if count > 1 && heading != "" {
		repeated = append(repeated, heading)
	}
	return repeated
}

// ValidateTestPlanSingleTestFilePerBlock rejects TEST_PLAN.md sections that put
// multiple "Test file:" rows under one ### heading. Each row needs its own
// heading so repair routing and file-ownership guards see every test file.
func ValidateTestPlanSingleTestFilePerBlock(testPlan string) error {
	headings := TestPlanRepeatedTestFileHeadings(testPlan)
	if len(headings) == 0 {
		return nil
	}
	return fmt.Errorf(
		"TEST_PLAN.md sections %v have multiple `Test file:` rows under one `###` heading — "+
			"the parser only sees the last row; split each test into its own `### <phase-id>` block "+
			"with Requirement, Level, Test file, Bead ID, Phase, Scenarios, and Assertions",
		headings)
}

// cleanPlannedTestFilePath normalizes a "Test file:" value from TEST_PLAN.md,
// stripping parenthetical notes and rejecting placeholder tokens ("none", "N/A", "plan_gap", etc.).
func cleanPlannedTestFilePath(raw string) string {
	f := strings.TrimSpace(strings.Trim(raw, "`*"))
	if idx := strings.IndexAny(f, "([{"); idx >= 0 {
		f = strings.TrimSpace(f[:idx])
	}
	f = strings.TrimSpace(strings.Trim(f, "`*"))
	if f == "" || IsPlanGapPlaceholderPath(f) {
		return ""
	}
	return f
}

// PlannedTestFiles returns the "Test file:" paths named in TEST_PLAN.md.
func PlannedTestFiles(testPlan string) []string {
	var out []string
	for _, b := range ParseTestPlanBlocks(testPlan) {
		if f := cleanPlannedTestFilePath(b.TestFile); f != "" {
			out = append(out, f)
		}
	}
	return dedupeStrings(out)
}

// PlannedTestFilesForPhases returns test file paths for blocks whose Phase matches
// one of the given phase IDs, plus all blocks with no Phase field (backward compatible).
func PlannedTestFilesForPhases(testPlan string, phaseIDs []string) []string {
	if len(phaseIDs) == 0 {
		// No active/completed phases with automated tests — nothing to validate
		return nil
	}
	phaseSet := make(map[string]bool, len(phaseIDs))
	for _, p := range phaseIDs {
		phaseSet[strings.ToLower(strings.TrimSpace(p))] = true
	}
	var out []string
	for _, b := range ParseTestPlanBlocks(testPlan) {
		// Include blocks with no Phase (backward compatible) or matching phase
		if b.Phase == "" || phaseSet[strings.ToLower(strings.TrimSpace(b.Phase))] {
			if f := cleanPlannedTestFilePath(b.TestFile); f != "" {
				out = append(out, f)
			}
		}
	}
	return dedupeStrings(out)
}

// MissingPlannedTestFiles reports which planned test files do not exist on disk.
// Test files are resolved relative to the rig directory (paths may or may not
// carry the layout_root prefix; both are tried).
func MissingPlannedTestFiles(rigDir, layoutRoot string, testPlan string) []string {
	var missing []string
	for _, f := range PlannedTestFiles(testPlan) {
		if !plannedTestFileExists(rigDir, layoutRoot, f) {
			missing = append(missing, f)
		}
	}
	return missing
}

// MissingPlannedTestFilesForPhases reports which planned test files do not exist on disk,
// filtered by the given phase IDs. Blocks with no Phase field are always included.
func MissingPlannedTestFilesForPhases(rigDir, layoutRoot string, testPlan string, phaseIDs []string) []string {
	var missing []string
	for _, f := range PlannedTestFilesForPhases(testPlan, phaseIDs) {
		if !plannedTestFileExists(rigDir, layoutRoot, f) {
			missing = append(missing, f)
		}
	}
	return missing
}

func plannedTestFileExists(rigDir, layoutRoot, f string) bool {
	f = filepath.ToSlash(strings.TrimSpace(f))
	if f == "" {
		return false
	}
	candidates := []string{f}
	layout := strings.Trim(strings.TrimSpace(layoutRoot), "/")
	if layout != "" && layout != "." {
		if strings.HasPrefix(f, layout+"/") {
			candidates = append(candidates, strings.TrimPrefix(f, layout+"/"))
		} else {
			candidates = append(candidates, layout+"/"+strings.TrimPrefix(f, "/"))
		}
	}
	for _, c := range candidates {
		if info, err := os.Stat(filepath.Join(rigDir, filepath.FromSlash(c))); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// StubTestFiles reports planned test files that exist but look like stubs
// (no substantive assertions/body). Uses CheckContentNotStub with the profile's
// minimums, relaxed so a focused unit test is not rejected for brevity and so
// dependency manifests (go.mod, requirements.txt, …) only need to be non-empty.
func StubTestFiles(rigDir, layoutRoot string, v WorkflowValidation, testPlan string) []string {
	opts := StubCheckOptionsFromValidation(v)
	if opts.MinFileBytes > 160 {
		opts.MinFileBytes = 160
	}
	if opts.MinSubstantiveLines < 1 {
		opts.MinSubstantiveLines = 1
	}
	var stubs []string
	for _, f := range PlannedTestFiles(testPlan) {
		data, err := os.ReadFile(testFilePath(rigDir, layoutRoot, f))
		if err != nil {
			continue // missing files are reported separately
		}
		if err := CheckContentNotStub(data, f, optsForPath(f, opts)); err != nil {
			stubs = append(stubs, f)
		}
	}
	return stubs
}

// StubTestFilesForPhases reports planned test files that exist but look like stubs,
// filtered by the given phase IDs. Blocks with no Phase field are always included.
func StubTestFilesForPhases(rigDir, layoutRoot string, v WorkflowValidation, testPlan string, phaseIDs []string) []string {
	opts := StubCheckOptionsFromValidation(v)
	if opts.MinFileBytes > 160 {
		opts.MinFileBytes = 160
	}
	if opts.MinSubstantiveLines < 1 {
		opts.MinSubstantiveLines = 1
	}
	var stubs []string
	for _, f := range PlannedTestFilesForPhases(testPlan, phaseIDs) {
		data, err := os.ReadFile(testFilePath(rigDir, layoutRoot, f))
		if err != nil {
			continue // missing files are reported separately
		}
		if err := CheckContentNotStub(data, f, optsForPath(f, opts)); err != nil {
			stubs = append(stubs, f)
		}
	}
	return stubs
}

func testFilePath(rigDir, layoutRoot, f string) string {
	layout := strings.Trim(strings.TrimSpace(layoutRoot), "/")
	f = filepath.ToSlash(strings.TrimSpace(f))
	if layout != "" && layout != "." {
		if strings.HasPrefix(f, layout+"/") {
			return filepath.Join(rigDir, filepath.FromSlash(f))
		}
		return filepath.Join(rigDir, filepath.FromSlash(layout+"/"+f))
	}
	return filepath.Join(rigDir, filepath.FromSlash(f))
}

// MaxReviewRetries returns the tester's consecutive test_review retry cap.
func MaxReviewRetries(v WorkflowValidation) int {
	if v.MaxReviewRetries < 1 || v.MaxReviewRetries > 10 {
		return DefaultMaxReviewRetries
	}
	return v.MaxReviewRetries
}

// TestPlanBeadMappingMismatches reports TEST_PLAN.md rows whose Bead ID exists
// but whose bead title does not reference the row's Test file path. A row like
// "Test file: internal/api/handlers_test.go / Bead ID: te-7o7" where te-7o7 is
// titled "Implement internal/api/handlers.go" sends rework to the wrong bead —
// the cited-ID reopen path then reopens a bead that never owned the stub.
func TestPlanBeadMappingMismatches(townRoot, rig string, v WorkflowValidation, blocks []TestPlanBlock) ([]string, error) {
	titles, err := RigBeadTitlesByID(townRoot, rig)
	if err != nil {
		return nil, err
	}
	return testPlanBeadMappingMismatches(v, blocks, titles), nil
}

// testPlanPhaseScope returns the lower-cased delivery phase IDs whose
// TEST_PLAN.md rows are in scope for bead-mapping validation: the active phase
// plus any completed phases. Future phases are excluded because their beads may
// not exist yet and their files are not implemented, so a "Bead ID owns a
// different file" mismatch there is a false positive. Rows with no Phase field
// are always in scope. Returns nil for rigs without phased delivery, meaning
// "validate every row".
func testPlanPhaseScope(v WorkflowValidation) map[string]bool {
	if !v.HasPhasedDelivery() {
		return nil
	}
	scope := make(map[string]bool)
	if active, ok := v.ActivePhase(); ok {
		if id := strings.ToLower(strings.TrimSpace(active.ID)); id != "" {
			scope[id] = true
		}
	}
	for _, id := range v.PriorCompletedPhaseIDs() {
		if id = strings.ToLower(strings.TrimSpace(id)); id != "" {
			scope[id] = true
		}
	}
	return scope
}

func isPlaceholderBeadID(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "none", "n/a", "na", "tbd", "todo", "pending", "-", "plan_gap", "plan-gap", "closed", "done", "complete", "completed":
		return true
	default:
		return false
	}
}

// SplitTestPlanBeadIDs splits a TEST_PLAN.md "Bead ID:" field (which may contain
// one ID or a semicolon/comma/space-separated list like "pw-cuh; pw-2os; pw-xbv")
// into individual normalized bead ID tokens, excluding placeholders.
func SplitTestPlanBeadIDs(raw string) []string {
	cleaned := strings.TrimSpace(strings.Trim(raw, "`*"))
	if idx := strings.IndexAny(cleaned, "([{"); idx >= 0 {
		cleaned = strings.TrimSpace(cleaned[:idx])
	}
	if isPlaceholderBeadID(cleaned) {
		return nil
	}
	parts := strings.FieldsFunc(cleaned, func(r rune) bool {
		return r == ';' || r == ',' || r == ' ' || r == '\t'
	})
	var out []string
	for _, p := range parts {
		tok := strings.TrimSpace(strings.Trim(p, "`*"))
		if isPlaceholderBeadID(tok) {
			continue
		}
		out = append(out, tok)
	}
	return dedupeStrings(out)
}

func testPlanBeadMappingMismatches(v WorkflowValidation, blocks []TestPlanBlock, titles map[string]string) []string {
	scope := testPlanPhaseScope(v)
	var bad []string
	for _, b := range blocks {
		if scope != nil {
			phase := strings.ToLower(strings.TrimSpace(b.Phase))
			if phase != "" && !scope[phase] {
				continue // future-phase row: its bead may not exist yet — see testPlanPhaseScope
			}
		}
		ids := SplitTestPlanBeadIDs(b.BeadID)
		testFile := filepath.ToSlash(cleanPlannedTestFilePath(b.TestFile))
		if len(ids) == 0 || testFile == "" {
			continue
		}
		ownedScope := v
		ownedScope.RequiredFiles = v.UnionRequiredFiles()
		ownedScope.DeliveryPhases = nil
		for _, phase := range v.DeliveryPhases {
			if strings.EqualFold(strings.TrimSpace(b.Phase), strings.TrimSpace(phase.ID)) {
				ownedScope.RequiredFiles = phase.RequiredFiles
				break
			}
		}
		sourceOwner := SourcePathForOwnedTest(testFile, ownedScope)
		testHasBead := false
		for _, title := range titles {
			path := NormalizeBeadPathForLayout(ExtractPathFromBeadTitle(title, v.BeadTitleContains), v.LayoutRoot)
			if PathMatchesImplementFile(testFile, path) {
				testHasBead = true
				break
			}
		}
		matched := false
		var firstMismatchGot string
		var firstMismatchID string
		for _, id := range ids {
			beadID := strings.ToLower(strings.TrimSpace(id))
			title := strings.TrimSpace(titles[beadID])
			if title == "" {
				continue // unknown IDs are reported by bead-ID existence checks
			}
			got := NormalizeBeadPathForLayout(ExtractPathFromBeadTitle(title, v.BeadTitleContains), v.LayoutRoot)
			if got == "" || PathMatchesImplementFile(testFile, got) ||
				(!testHasBead && got == sourceOwner) {
				matched = true
				break
			}
			if firstMismatchGot == "" {
				firstMismatchGot = got
				firstMismatchID = id
			}
		}
		if matched || firstMismatchGot == "" {
			continue
		}
		bad = append(bad, fmt.Sprintf("row %s cites %s but that bead owns %q (plan says %q)", b.ReqID, firstMismatchID, firstMismatchGot, testFile))
	}
	return bad
}

// HallucinatedTestPlanRequirements returns requirement IDs in TEST_PLAN.md that
// do not appear in SPEC.md or architecture.md. This catches LLM hallucinations
// where the tester invents requirements not defined in the source documents.
// deliveryPhaseIDs are the workflow-profile delivery phase IDs, which are always
// valid requirement IDs in TEST_PLAN.md (even if they don't appear in SPEC/arch).
func HallucinatedTestPlanRequirements(testPlan, specDoc, archDoc string, deliveryPhaseIDs ...string) []string {
	// Collect requirement IDs from SPEC.md and architecture.md
	validIDs := make(map[string]bool)
	doc := specDoc + "\n" + archDoc

	// 1. Collect explicit ### <id> headings
	for _, m := range testPlanBlockRE.FindAllStringSubmatch(doc, -1) {
		id := strings.TrimSpace(m[1])
		if id != "" {
			validIDs[strings.ToUpper(id)] = true
		}
	}

	// 2. Also extract route-based requirement IDs from HTTP API tables.
	//    e.g. "| GET | /api/links |" implies requirements for that route.
	//    These become route-style IDs like "GET /api/links" that the tester
	//    can reference instead of hallucinated REQ-N IDs.
	routeRE := regexp.MustCompile(`(?i)\|\s*(GET|POST|PUT|DELETE|PATCH)\s*\|\s*` + "`?([^`|]+)`?" + `\s*\|`)
	for _, m := range routeRE.FindAllStringSubmatch(doc, -1) {
		if len(m) >= 3 {
			method := strings.ToUpper(strings.TrimSpace(m[1]))
			path := strings.TrimSpace(m[2])
			routeID := method + " " + path
			validIDs[strings.ToUpper(routeID)] = true
		}
	}

	// 3. Also extract route-based requirement IDs from bullet-point format.
	//    e.g. "- GET /ping → 200 JSON" or "- POST /api/users → 201"
	bulletRouteRE := regexp.MustCompile(`(?im)^[-*]\s*(GET|POST|PUT|DELETE|PATCH)\s+(/[^\s→,;]+)`)
	for _, m := range bulletRouteRE.FindAllStringSubmatch(doc, -1) {
		if len(m) >= 3 {
			method := strings.ToUpper(strings.TrimSpace(m[1]))
			path := strings.TrimSpace(m[2])
			routeID := method + " " + path
			validIDs[strings.ToUpper(routeID)] = true
		}
	}

	// 4. Delivery phase IDs are always valid — they come from the workflow
	//    profile and the tester MUST create blocks for every phase.
	for _, pid := range deliveryPhaseIDs {
		validIDs[strings.ToUpper(strings.TrimSpace(pid))] = true
	}

	// If no valid IDs found in source documents, skip the check
	// (SPEC may use a different format that we don't parse).
	if len(validIDs) == 0 {
		return nil
	}

	// Check TEST_PLAN.md blocks
	var hallucinated []string
	for _, b := range ParseTestPlanBlocks(testPlan) {
		id := strings.TrimSpace(b.ReqID)
		if id == "" {
			continue
		}
		if !validIDs[strings.ToUpper(id)] {
			hallucinated = append(hallucinated, id)
		}
	}
	return hallucinated
}

// HasRequirementHeadingsForIDs reports whether doc contains a `### <id>`
// heading for EVERY given requirement ID (case-insensitive). Matching against
// the actual delivery-phase IDs prevents false positives where an unrelated
// heading (e.g. "### HTTP API Table") satisfies the check while the Tester
// still has no valid IDs to anchor TEST_PLAN.md blocks to.
func HasRequirementHeadingsForIDs(doc string, ids []string) bool {
	if len(ids) == 0 {
		return true
	}
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[strings.ToLower(strings.TrimSpace(id))] = struct{}{}
	}
	for _, line := range strings.Split(doc, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "### ") {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(t, "### ")))
		if _, ok := wanted[id]; ok {
			delete(wanted, id)
			if len(wanted) == 0 {
				return true
			}
		}
	}
	return len(wanted) == 0
}

// validateTestPlan validates that TEST_PLAN.md aligns with workflow-profile.json
// and SPEC.md/architecture.md. Called from manager.go when tester reports success
// from test_plan state. Returns error if validation fails.
func validateTestPlan(townRoot, rig string) error {
	// Load workflow-profile.json WITHOUT clamping (to get original required_files before test plan merge)
	v, _, err := LoadRawRigWorkflowProfile(townRoot, rig)
	if err != nil {
		return fmt.Errorf("load workflow profile: %w", err)
	}

	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	testPlanPath := TestPlanPath(rigDir)

	testPlanBytes, err := os.ReadFile(testPlanPath)
	if err != nil {
		return fmt.Errorf("TEST_PLAN.md not found at %s: %w", testPlanPath, err)
	}
	testPlan := string(testPlanBytes)

	// Check 1: Hallucinated requirement IDs (section headings must match delivery phase IDs)
	deliveryPhaseIDs := make([]string, len(v.DeliveryPhases))
	for i, p := range v.DeliveryPhases {
		deliveryPhaseIDs[i] = p.ID
	}

	// Read SPEC bundle and architecture.md for hallucination check
	specDoc := ReadRigSpecText(rigDir)
	archPath := filepath.Join(rigDir, "architecture.md")
	archDoc, _ := os.ReadFile(archPath)

	hallucinated := HallucinatedTestPlanRequirements(testPlan, specDoc, string(archDoc), deliveryPhaseIDs...)
	if len(hallucinated) > 0 {
		return fmt.Errorf("TEST_PLAN.md has invalid section IDs (not in SPEC/architecture/delivery phases): %v", hallucinated)
	}

	if err := ValidateTestPlanSingleTestFilePerBlock(testPlan); err != nil {
		return err
	}
	blocks := ParseTestPlanBlocks(testPlan)
	if err := ValidateTestPlanPaths(v, blocks); err != nil {
		return err
	}

	// Check 3: Bead IDs must match actual beads (if beads database exists)
	mismatches, err := TestPlanBeadMappingMismatches(townRoot, rig, v, blocks)
	if err != nil {
		// Beads database not found - skip bead mapping check but log warning
		log.Printf("[validateTestPlan] skipping bead mapping check (no beads database): %v", err)
	} else if len(mismatches) > 0 {
		return fmt.Errorf("TEST_PLAN.md bead mapping errors: %v", mismatches)
	}

	return nil
}

func ValidateTestPlanPaths(v WorkflowValidation, blocks []TestPlanBlock) error {
	for _, b := range blocks {
		phaseID := strings.TrimSpace(b.Phase)
		if phaseID == "" {
			phaseID = strings.TrimSpace(b.ReqID)
		}
		var matchedPhase *DeliveryPhase
		for idx := range v.DeliveryPhases {
			phase := &v.DeliveryPhases[idx]
			if phase.ID == phaseID {
				matchedPhase = phase
				if !v.PhaseShipsAutomatedTests(*phase) {
					return fmt.Errorf("TEST_PLAN.md includes setup-only phase %q: omit this row; no test file is required and architecture_failure is not appropriate for a setup-only phase", phaseID)
				}
				break
			}
		}
		testFile := cleanPlannedTestFilePath(b.TestFile)
		if testFile == "" || (!IsTestImplementPath(testFile) &&
			!strings.HasSuffix(testFile, ".test.js") && !strings.HasSuffix(testFile, ".spec.js") &&
			!strings.HasSuffix(testFile, ".cy.js") && !strings.HasSuffix(testFile, ".cy.ts")) {
			if matchedPhase != nil && !v.PhaseRequiresTestPlanBlock(*matchedPhase) {
				return fmt.Errorf("TEST_PLAN.md row %s must name a real test file, or omit this row because phase %q declares no test files (tests are scheduled in other phases)", b.ReqID, phaseID)
			}
			return fmt.Errorf("TEST_PLAN.md row %s must name a real test file, not an implementation file or placeholder", b.ReqID)
		}
		files := v.RequiredFiles
		if strings.TrimSpace(b.Phase) != "" && v.HasPhasedDelivery() {
			found := false
			for _, phase := range v.DeliveryPhases {
				if strings.EqualFold(strings.TrimSpace(b.Phase), strings.TrimSpace(phase.ID)) {
					files = phase.RequiredFiles
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("TEST_PLAN.md references unknown phase %q", b.Phase)
			}
		} else if v.HasPhasedDelivery() {
			files = v.UnionRequiredFiles()
		}
		matched := false
		for _, file := range files {
			if testFile == filepath.ToSlash(strings.TrimSpace(file)) {
				matched = true
				break
			}
		}
		ownedScope := v
		ownedScope.RequiredFiles = files
		ownedScope.DeliveryPhases = nil
		matched = matched || SourcePathForOwnedTest(testFile, ownedScope) != ""
		if !matched && (strings.EqualFold(b.Level, "ui") || strings.EqualFold(b.Level, "integration") || strings.EqualFold(b.Level, "e2e")) {
			for _, file := range v.UnionRequiredFiles() {
				if testFile == filepath.ToSlash(strings.TrimSpace(file)) {
					matched = true
					break
				}
			}
		}
		if !matched {
			return fmt.Errorf("TEST_PLAN.md test file %q must be a required test or a conventional companion of a required source file for phase %q; use architecture_failure if the delivery contract has no suitable test path", testFile, b.Phase)
		}
	}
	return nil
}
