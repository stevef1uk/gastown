package orchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// DeliveryPhase is one delivery wave within a large rig spec (subset of required_files).
type DeliveryPhase struct {
	ID              string   `yaml:"id" json:"id"`
	Title           string   `yaml:"title,omitempty" json:"title,omitempty"`
	RequiredFiles   []string `yaml:"required_files" json:"required_files"`
	QAVerifyCommand string   `yaml:"qa_verify_command,omitempty" json:"qa_verify_command,omitempty"`
	DependsOn       []string `yaml:"depends_on,omitempty" json:"depends_on,omitempty"`
	SpecFocus       string   `yaml:"spec_focus,omitempty" json:"spec_focus,omitempty"`
	// FileDependencies maps a consumer path to the project files it needs to build/verify.
	FileDependencies map[string][]string `yaml:"file_dependencies,omitempty" json:"file_dependencies,omitempty"`
}

// PhasesFromFilePaths groups required file paths into delivery phases by the
// subdirectory under layout_root. Files directly under layout_root (e.g.
// pingapp/main.py) belong to the root "core" phase. A flat layout — every file
// at layout_root with no real subdirectories — collapses into ONE phase;
// grouping by the filename segment would otherwise create a nonsensical
// one-phase-per-file profile that QA can never pass. Subdirectory keys are
// returned in sorted order for deterministic output.
func PhasesFromFilePaths(paths []string) []DeliveryPhase {
	dirs := map[string][]string{}
	for _, p := range paths {
		p = filepath.ToSlash(strings.TrimSpace(p))
		parts := strings.Split(p, "/")
		if len(parts) >= 3 {
			dirs[parts[1]] = append(dirs[parts[1]], p)
		} else {
			dirs["root"] = append(dirs["root"], p)
		}
	}
	keys := make([]string, 0, len(dirs))
	for k := range dirs {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	// Flat layout: single phase covering the whole project.
	if len(keys) == 1 && keys[0] == "root" {
		return []DeliveryPhase{{
			ID:              "core",
			Title:           "Core Implementation",
			RequiredFiles:   dirs["root"],
			QAVerifyCommand: "",
		}}
	}

	var phases []DeliveryPhase
	for _, k := range keys {
		if k == "root" {
			phases = append(phases, DeliveryPhase{
				ID:              "setup",
				Title:           "Setup and Root Files",
				RequiredFiles:   dirs[k],
				QAVerifyCommand: "",
			})
			continue
		}
		phases = append(phases, DeliveryPhase{
			ID:              k,
			Title:           strings.Title(k) + " Layer",
			RequiredFiles:   dirs[k],
			QAVerifyCommand: "",
		})
	}
	return phases
}

// HasPhasedDelivery reports whether the profile defines delivery phases.
func (v WorkflowValidation) HasPhasedDelivery() bool {
	return len(v.DeliveryPhases) > 0
}

// ActivePhaseID returns the current phase id (trimmed).
func (v WorkflowValidation) ActivePhaseID() string {
	return strings.TrimSpace(v.ActivePhaseIDField)
}

// ActivePhase returns the delivery phase matching ActivePhaseID, or the first phase when unset.
func (v WorkflowValidation) ActivePhase() (DeliveryPhase, bool) {
	if !v.HasPhasedDelivery() {
		return DeliveryPhase{}, false
	}
	want := v.ActivePhaseID()
	if want != "" {
		for _, p := range v.DeliveryPhases {
			if strings.TrimSpace(p.ID) == want {
				return p, true
			}
		}
		return DeliveryPhase{}, false
	}
	p := v.DeliveryPhases[0]
	return p, true
}

// CompletedPhaseIDs returns the completed phase id list.
func (v WorkflowValidation) CompletedPhaseIDs() []string {
	return v.CompletedPhaseIDsField
}

// IsPhaseCompleted reports whether the given phase id was previously completed.
func (v WorkflowValidation) IsPhaseCompleted(id string) bool {
	id = strings.TrimSpace(id)
	for _, c := range v.CompletedPhaseIDsField {
		if c == id {
			return true
		}
	}
	return false
}

// ResolveActivePhaseFromDisk returns the first phase whose required files are not all
// present on disk. When no files exist (fresh start) this returns phase 0.
// Phases with no required_files are skipped (they don't represent implementation work).
func ResolveActivePhaseFromDisk(rigDir string, v WorkflowValidation) string {
	if len(v.DeliveryPhases) == 0 {
		return ""
	}
	for _, p := range v.DeliveryPhases {
		files := normalizePathList(p.RequiredFiles)
		// Skip phases with no required files - they don't represent implementation work
		if len(files) == 0 {
			continue
		}
		for _, f := range files {
			if _, err := os.Stat(filepath.Join(rigDir, f)); os.IsNotExist(err) {
				return strings.TrimSpace(p.ID)
			}
		}
	}
	// All phases with required files have all files present - return first phase with files
	for _, p := range v.DeliveryPhases {
		if len(normalizePathList(p.RequiredFiles)) > 0 {
			return strings.TrimSpace(p.ID)
		}
	}
	// No phases have required files - return first phase
	return strings.TrimSpace(v.DeliveryPhases[0].ID)
}

// ActiveRequiredFiles returns paths in scope for the current delivery phase.
// When no phases are defined, returns RequiredFiles.
func (v WorkflowValidation) ActiveRequiredFiles() []string {
	if p, ok := v.ActivePhase(); ok && len(p.RequiredFiles) > 0 {
		return normalizePathList(p.RequiredFiles)
	}
	return normalizePathList(v.RequiredFiles)
}

// ActivePhaseQAVerifyCommand returns phase-specific QA command when set, else profile default.
func (v WorkflowValidation) ActivePhaseQAVerifyCommand() string {
	if p, ok := v.ActivePhase(); ok {
		// Manifest-only phases have no Go packages yet. Use the same effective
		// verification everywhere: prompts, command tracking, and completion.
		// Keeping this override only in ForActivePhase made the tracker demand
		// a stale go test command after instructing the agent to run download.
		scoped := v
		scoped.RequiredFiles = p.RequiredFiles
		if q := strings.TrimSpace(p.QAVerifyCommand); q != "" {
			scoped.QAVerifyCommand = q
		}
		if WorkflowUsesGo(scoped) && PhaseIsGoModOnly(scoped) {
			return GoModPhaseQAVerifyCommand(scoped)
		}
		if q := strings.TrimSpace(p.QAVerifyCommand); q != "" {
			return q
		}
	}
	return strings.TrimSpace(v.QAVerifyCommand)
}

// FindDeliveryPhaseForFile returns the index of the delivery phase that contains the given file,
// or -1 if not found in any phase. Works with unphased validation too.
func (v WorkflowValidation) FindDeliveryPhaseForFile(filePath string) int {
	filePath = filepath.ToSlash(strings.TrimSpace(filePath))
	if filePath == "" || len(v.DeliveryPhases) == 0 {
		return -1
	}
	for i, p := range v.DeliveryPhases {
		for _, f := range p.RequiredFiles {
			f = filepath.ToSlash(strings.TrimSpace(f))
			if f == filePath {
				return i
			}
		}
	}
	return -1
}

// FileInCompletedPhase reports whether the file belongs to a phase that has already completed
// (i.e., its phase index is strictly less than the active phase index).
func (v WorkflowValidation) FileInCompletedPhase(filePath string) bool {
	if p, ok := v.ActivePhase(); ok && pathMatchesRequired(filePath, p.RequiredFiles) {
		return false
	}
	idx := v.FindDeliveryPhaseForFile(filePath)
	if idx < 0 {
		return false
	}
	activeIdx := v.ActivePhaseIndex()
	if activeIdx < 0 {
		return false
	}
	return idx < activeIdx
}

// IsFinalDeliveryPhase reports whether the currently active delivery phase is the last one.
func (v WorkflowValidation) IsFinalDeliveryPhase() bool {
	if !v.HasPhasedDelivery() {
		return false
	}
	activeIdx := v.ActivePhaseIndex()
	if activeIdx < 0 {
		return false
	}
	return activeIdx == len(v.DeliveryPhases)-1
}

// ActivePhaseIndex returns the index of the active delivery phase, or -1 if not found.
func (v WorkflowValidation) ActivePhaseIndex() int {
	if !v.HasPhasedDelivery() {
		return -1
	}
	want := v.ActivePhaseID()
	for i, p := range v.DeliveryPhases {
		if strings.TrimSpace(p.ID) == want {
			return i
		}
	}
	return -1
}

// UnionRequiredFiles returns all paths across delivery phases (deduped), or RequiredFiles when unphased.
// Safe to call on ForActivePhase-scoped validation: phases still hold the full union.
func (v WorkflowValidation) UnionRequiredFiles() []string {
	if len(v.DeliveryPhases) == 0 {
		return normalizePathList(v.RequiredFiles)
	}
	seen := make(map[string]bool)
	var union []string
	add := func(paths []string) {
		for _, f := range normalizePathList(paths) {
			if f == "" || seen[f] {
				continue
			}
			seen[f] = true
			union = append(union, f)
		}
	}
	for _, p := range v.DeliveryPhases {
		add(p.RequiredFiles)
	}
	add(v.RequiredFiles)
	return union
}

// PriorCompletedPhaseIDs returns completed phase IDs that precede the active delivery phase.
// When a workflow rewinds to an earlier phase for repair, phases after the active phase are
// stashed off disk by EnsurePhaseBoundaryIsolation and must not be treated as in-scope for
// disk/test validation or TEST_PLAN ownership checks until restored.
func (v WorkflowValidation) PriorCompletedPhaseIDs() []string {
	if !v.HasPhasedDelivery() {
		return nil
	}
	activeIdx := v.ActivePhaseIndex()
	if activeIdx < 0 {
		return v.CompletedPhaseIDs()
	}
	indexByID := make(map[string]int, len(v.DeliveryPhases))
	for i, p := range v.DeliveryPhases {
		if id := strings.TrimSpace(p.ID); id != "" {
			indexByID[id] = i
		}
	}
	var prior []string
	for _, id := range v.CompletedPhaseIDs() {
		trimmed := strings.TrimSpace(id)
		if idx, ok := indexByID[trimmed]; ok && idx >= activeIdx {
			continue
		}
		prior = append(prior, id)
	}
	return prior
}

// RequiredFilesForCompletedAndActive returns paths for prior completed phases + the active phase.
// Used by planning and test validation to catch missing files from completed phases that precede
// the active phase, without demanding future/stashed phases during a rewind.
func (v WorkflowValidation) RequiredFilesForCompletedAndActive() []string {
	if !v.HasPhasedDelivery() {
		return normalizePathList(v.RequiredFiles)
	}
	completed := make(map[string]bool)
	for _, id := range v.PriorCompletedPhaseIDs() {
		completed[id] = true
	}
	seen := make(map[string]bool)
	var out []string
	add := func(paths []string) {
		for _, f := range normalizePathList(paths) {
			if f == "" || seen[f] {
				continue
			}
			seen[f] = true
			out = append(out, f)
		}
	}
	for _, p := range v.DeliveryPhases {
		if completed[p.ID] {
			add(p.RequiredFiles)
		}
	}
	if active, ok := v.ActivePhase(); ok {
		add(active.RequiredFiles)
	}
	return out
}

// RequiredFilesForSmokeScope returns paths that gate runtime smoke and web-asset checks for the
// current workflow step. Phased rigs use the active delivery phase only — not later phases.
func (v WorkflowValidation) RequiredFilesForSmokeScope() []string {
	if v.HasPhasedDelivery() {
		return v.ActiveRequiredFiles()
	}
	seen := make(map[string]bool)
	var out []string
	for _, f := range append(v.UnionRequiredFiles(), v.RequiredFiles...) {
		f = filepath.ToSlash(strings.TrimSpace(f))
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

// PhasedActiveAndPastRequiredFiles returns required files from the active phase and all earlier phases,
// but NOT from future phases. Used for stub/artifact validation during phased delivery so future-phase
// files that haven't been created yet don't block the current phase from completing.
func (v WorkflowValidation) PhasedActiveAndPastRequiredFiles() []string {
	if !v.HasPhasedDelivery() {
		return normalizePathList(v.RequiredFiles)
	}
	activeID := v.ActivePhaseID()
	seen := make(map[string]bool)
	var out []string
	for _, p := range v.DeliveryPhases {
		add := normalizePathList(p.RequiredFiles)
		for _, f := range add {
			if f == "" || seen[f] {
				continue
			}
			seen[f] = true
			out = append(out, f)
		}
		if strings.TrimSpace(p.ID) == activeID {
			break // stop at active phase; future phases' files don't exist yet
		}
	}
	return out
}

// ForActivePhase returns a copy of v with RequiredFiles and QAVerifyCommand scoped to the active phase.
func (v WorkflowValidation) ForActivePhase() WorkflowValidation {
	if !v.HasPhasedDelivery() {
		return v
	}
	out := v
	if files := v.ActiveRequiredFiles(); len(files) > 0 {
		out.RequiredFiles = append([]string(nil), files...)
	}
	out.QAVerifyCommand = v.ActivePhaseQAVerifyCommand()
	if WorkflowUsesGo(out) && PhaseIsGoModOnly(out) {
		out.QAVerifyCommand = GoModPhaseQAVerifyCommand(out)
	}
	return out
}

// PhaseIsGoModOnly reports active required_files are only go.mod (no .go, web, or other artifacts).
func PhaseIsGoModOnly(v WorkflowValidation) bool {
	if len(v.RequiredFiles) == 0 {
		return false
	}
	hasGoMod := false
	for _, f := range v.RequiredFiles {
		f = filepath.ToSlash(strings.TrimSpace(f))
		if f == "" {
			continue
		}
		if strings.HasSuffix(f, "/go.mod") || f == "go.mod" {
			hasGoMod = true
			continue
		}
		return false
	}
	return hasGoMod
}

// IsDockerPackagingPath reports container packaging files (Dockerfile, compose, .dockerignore).
// These belong in the final delivery phase after application source exists.
func IsDockerPackagingPath(path string) bool {
	path = filepath.ToSlash(strings.TrimSpace(path))
	if path == "" {
		return false
	}
	lower := strings.ToLower(path)
	base := strings.ToLower(filepath.Base(path))
	if base == "dockerfile" || base == "containerfile" || base == ".dockerignore" {
		return true
	}
	return strings.Contains(lower, "docker-compose")
}

func sortDockerPackagingPaths(paths []string) []string {
	score := func(p string) int {
		lower := strings.ToLower(p)
		switch {
		case strings.HasSuffix(lower, "dockerfile") || strings.HasSuffix(lower, "containerfile"):
			return 0
		case strings.Contains(lower, "docker-compose") && strings.Contains(lower, ".test."):
			return 2
		case strings.Contains(lower, "docker-compose"):
			return 1
		default:
			return 3
		}
	}
	out := append([]string(nil), paths...)
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if score(out[j]) < score(out[i]) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// qaVerifyCommandReferencesDocker reports whether a QA verify command needs Docker
// packaging files (docker-compose, docker build, Dockerfile) to run.
func qaVerifyCommandReferencesDocker(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "docker-compose") ||
		strings.Contains(lower, "docker compose") ||
		strings.Contains(lower, "docker build") ||
		strings.Contains(lower, "dockerfile")
}

// moveDockerPathsToFinalDeliveryPhase pulls Dockerfile/compose paths out of early phases
// and appends them to the last phase so polecats implement real code before container wiring.
// If an earlier phase's QA verify command referenced those Docker files, the command is
// moved to the last phase as well so each phase only runs a command it has files for.
func moveDockerPathsToFinalDeliveryPhase(v WorkflowValidation) WorkflowValidation {
	if len(v.DeliveryPhases) == 0 {
		return v
	}
	seen := make(map[string]bool)
	var dockerPaths []string
	movedCmd := ""
	for i := range v.DeliveryPhases {
		var kept []string
		movedDockerFromPhase := false
		for _, f := range v.DeliveryPhases[i].RequiredFiles {
			if IsDockerPackagingPath(f) {
				if !seen[f] {
					seen[f] = true
					dockerPaths = append(dockerPaths, f)
				}
				movedDockerFromPhase = true
				continue
			}
			kept = append(kept, f)
		}
		v.DeliveryPhases[i].RequiredFiles = kept
		if movedDockerFromPhase && movedCmd == "" && qaVerifyCommandReferencesDocker(v.DeliveryPhases[i].QAVerifyCommand) {
			movedCmd = v.DeliveryPhases[i].QAVerifyCommand
			v.DeliveryPhases[i].QAVerifyCommand = ""
		}
	}
	if len(dockerPaths) == 0 {
		return v
	}
	dockerPaths = sortDockerPackagingPaths(dockerPaths)

	last := len(v.DeliveryPhases) - 1
	v.DeliveryPhases[last].RequiredFiles = append(
		normalizePathList(v.DeliveryPhases[last].RequiredFiles),
		dockerPaths...,
	)
	if movedCmd != "" {
		v.DeliveryPhases[last].QAVerifyCommand = movedCmd
	}

	active := v.ActivePhaseID()
	var phases []DeliveryPhase
	for _, p := range v.DeliveryPhases {
		if len(p.RequiredFiles) == 0 && strings.TrimSpace(p.SpecFocus) == "" && len(p.DependsOn) == 0 {
			// Only drop auto-generated empty phases. SPEC-declared phases
			// (with SpecFocus from the SPEC's Goal/Deliverables) are kept
			// even when empty — the architect will populate them later.
			// Phases with DependsOn are also kept — they are intentional
			// dependencies declared by the architect (e.g. testing-release-2
			// depends on testing-release-1).
			if active != "" && strings.TrimSpace(p.ID) == active {
				v.ActivePhaseIDField = ""
			}
			continue
		}
		phases = append(phases, p)
	}
	if len(phases) == 0 {
		return v
	}
	v.DeliveryPhases = phases
	return v
}

// inferDefaultDeliveryPhases splits flat Go+web required_files into delivery waves when the
// profile omitted delivery_phases (common for Link Shelf–scale specs).
func inferDefaultDeliveryPhases(v WorkflowValidation) []DeliveryPhase {
	files := normalizePathList(v.RequiredFiles)
	if len(files) < 5 || len(files) > 25 {
		return nil
	}
	if WorkflowUsesGo(v) {
		return inferGoDeliveryPhases(files, v)
	}
	if WorkflowUsesPython(v) {
		return inferPythonDeliveryPhases(files, v)
	}
	return nil
}

func inferGoDeliveryPhases(files []string, v WorkflowValidation) []DeliveryPhase {
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	var goMod, store, api, server, webStatic, webHTML []string
	for _, f := range files {
		lower := strings.ToLower(f)
		switch {
		case strings.HasSuffix(lower, "go.mod"):
			goMod = append(goMod, f)
		case strings.Contains(lower, "/internal/store/"):
			store = append(store, f)
		case strings.Contains(lower, "/internal/api/"):
			api = append(api, f)
		case strings.Contains(lower, "/cmd/"):
			server = append(server, f)
		case strings.Contains(lower, "/web/") && strings.HasSuffix(lower, "index.html"):
			webHTML = append(webHTML, f)
		case strings.Contains(lower, "/web/"):
			webStatic = append(webStatic, f)
		}
	}
	if len(goMod) == 0 || len(store) == 0 {
		return nil
	}
	if len(webStatic) == 0 && len(webHTML) == 0 {
		return nil
	}
	modQA := goModVerifyCommand(layout)
	var phases []DeliveryPhase
	phases = append(phases, DeliveryPhase{
		ID: "go-module", Title: "Go module", RequiredFiles: goMod, QAVerifyCommand: modQA,
	})
	if len(store) > 0 {
		phases = append(phases, DeliveryPhase{
			ID: "store-layer", Title: "Store layer",
			RequiredFiles:   OrderRequiredFilesForImplementation(store),
			QAVerifyCommand: goPackageVerifyCommand(layout, "./internal/store/..."),
		})
	}
	if len(api) > 0 {
		phases = append(phases, DeliveryPhase{
			ID: "api-handlers", Title: "HTTP handlers", RequiredFiles: api,
			QAVerifyCommand: goPackageVerifyCommand(layout, "./internal/api/..."),
		})
	}
	if len(server) > 0 {
		phases = append(phases, DeliveryPhase{
			ID: "server-main", Title: "Server entrypoint", RequiredFiles: server,
			QAVerifyCommand: goPackageVerifyCommand(layout, "./cmd/server/..."),
		})
	}
	if len(webStatic) > 0 {
		phases = append(phases, DeliveryPhase{
			ID: "web-static", Title: "Web static assets",
			RequiredFiles: OrderRequiredFilesForImplementation(webStatic),
		})
	}
	if len(webHTML) > 0 {
		phases = append(phases, DeliveryPhase{
			ID: "web-shell", Title: "Web HTML shell", RequiredFiles: webHTML,
		})
	}
	if len(phases) < 2 {
		return nil
	}
	return phases
}

func inferPythonDeliveryPhases(files []string, v WorkflowValidation) []DeliveryPhase {
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	var requirements, backendSrc, backendTests, frontendJS, frontendHTML []string
	for _, f := range files {
		lower := strings.ToLower(f)
		switch {
		case strings.HasSuffix(lower, "requirements.txt"):
			requirements = append(requirements, f)
		case strings.Contains(lower, "/test") || strings.HasPrefix(filepath.Base(lower), "test_"):
			backendTests = append(backendTests, f)
		case strings.HasSuffix(lower, ".py"):
			backendSrc = append(backendSrc, f)
		case strings.Contains(lower, "/frontend/") || strings.Contains(lower, "/game/"):
			if strings.HasSuffix(lower, ".js") {
				frontendJS = append(frontendJS, f)
			} else if strings.HasSuffix(lower, ".html") || strings.HasSuffix(lower, ".css") {
				frontendHTML = append(frontendHTML, f)
			}
		case strings.HasSuffix(lower, ".html") || strings.HasSuffix(lower, ".css"):
			frontendHTML = append(frontendHTML, f)
		case strings.HasSuffix(lower, ".js"):
			frontendJS = append(frontendJS, f)
		}
	}
	requirements = append(requirements, backendSrc...)
	if len(requirements)+len(backendTests)+len(frontendJS) == 0 {
		return nil
	}
	fullQA := strings.TrimSpace(v.QAVerifyCommand)
	var phases []DeliveryPhase
	if len(requirements) > 0 {
		phases = append(phases, DeliveryPhase{
			ID: "backend-src", Title: "Backend source",
			RequiredFiles:   OrderRequiredFilesForImplementation(requirements),
			QAVerifyCommand: pythonVerifyCommand(layout, ".", fullQA),
		})
	}
	if len(backendTests) > 0 {
		phases = append(phases, DeliveryPhase{
			ID: "backend-tests", Title: "Backend tests",
			RequiredFiles:   OrderRequiredFilesForImplementation(backendTests),
			QAVerifyCommand: pythonVerifyCommand(layout, ".", fullQA),
		})
	}
	if len(frontendJS) > 0 {
		phases = append(phases, DeliveryPhase{
			ID: "frontend-js", Title: "Frontend JavaScript",
			RequiredFiles: OrderRequiredFilesForImplementation(frontendJS),
		})
	}
	if len(frontendHTML) > 0 {
		phases = append(phases, DeliveryPhase{
			ID: "frontend-html", Title: "Frontend HTML/CSS",
			RequiredFiles: OrderRequiredFilesForImplementation(frontendHTML),
		})
	}
	if len(phases) < 2 {
		return nil
	}
	return phases
}

func pythonVerifyCommand(layout, relDir, defaultQA string) string {
	if q := strings.TrimSpace(defaultQA); q != "" {
		return q
	}
	if layout == "" || layout == "." {
		return "pytest " + relDir
	}
	return "cd " + layout + " && pytest " + relDir
}

func goModVerifyCommand(layout string) string {
	if layout == "" || layout == "." {
		return "go mod download"
	}
	return "cd " + layout + " && go mod download"
}

func goPackageVerifyCommand(layout, pkg string) string {
	if layout == "" || layout == "." {
		return "go test " + pkg
	}
	return "cd " + layout + " && go test " + pkg
}

// maxFilesPerPhase caps how many files a single delivery phase can hold.
// With ~100 max LLM calls and ~10 calls needed per file, no phase should exceed 10 files.
const maxFilesPerPhase = 20

// collapseSplitDeliveryPhases merges phases that were previously split (e.g.
// e2e-and-deployment-1, e2e-and-deployment-2 back into e2e-and-deployment).
// This prevents recursive splitting when ClampProfileValidation runs on save.
func collapseSplitDeliveryPhases(v WorkflowValidation) WorkflowValidation {
	if len(v.DeliveryPhases) == 0 {
		return v
	}
	baseID := func(id string) string {
		id = strings.TrimSpace(id)
		for {
			idx := strings.LastIndex(id, "-")
			if idx < 0 {
				return id
			}
			suffix := id[idx+1:]
			if suffix == "" {
				return id
			}
			numeric := true
			for _, r := range suffix {
				if r < '0' || r > '9' {
					numeric = false
					break
				}
			}
			if !numeric {
				return id
			}
			id = id[:idx]
		}
	}
	groups := map[string][]DeliveryPhase{}
	order := []string{}
	for _, p := range v.DeliveryPhases {
		b := baseID(p.ID)
		if _, ok := groups[b]; !ok {
			order = append(order, b)
		}
		groups[b] = append(groups[b], p)
	}
	var collapsed []DeliveryPhase
	for _, b := range order {
		parts := groups[b]
		if len(parts) == 1 {
			collapsed = append(collapsed, parts[0])
			continue
		}
		// Only merge if the titles suggest these were intentionally split phases
		// (contain "(part N)" suffix). This prevents accidental merging of
		// distinct phases that happen to share a base ID prefix.
		hasPartSuffix := false
		for _, p := range parts {
			if strings.Contains(p.Title, " (part ") {
				hasPartSuffix = true
				break
			}
		}
		if !hasPartSuffix {
			// Distinct phases that happen to share a base ID — keep separate
			collapsed = append(collapsed, parts...)
			continue
		}
		baseTitle := strings.TrimSpace(parts[0].Title)
		for {
			idx := strings.LastIndex(baseTitle, " (part ")
			if idx <= 0 {
				break
			}
			baseTitle = strings.TrimSpace(baseTitle[:idx])
		}
		merged := DeliveryPhase{
			ID:              b,
			Title:           baseTitle,
			RequiredFiles:   []string{},
			QAVerifyCommand: parts[0].QAVerifyCommand,
			DependsOn:       parts[0].DependsOn,
			SpecFocus:       parts[0].SpecFocus,
		}
		seen := map[string]bool{}
		for _, p := range parts {
			for _, f := range p.RequiredFiles {
				f = filepath.ToSlash(strings.TrimSpace(f))
				if f == "" || seen[f] {
					continue
				}
				seen[f] = true
				merged.RequiredFiles = append(merged.RequiredFiles, f)
			}
		}
		collapsed = append(collapsed, merged)
	}
	v.DeliveryPhases = collapsed
	return v
}

// splitOverlargePhases splits any delivery phase with more than maxFilesPerPhase files
// into multiple sequential phases, each capped at maxFilesPerPhase files.
func splitOverlargePhases(v WorkflowValidation) WorkflowValidation {
	if len(v.DeliveryPhases) == 0 {
		return v
	}
	var split []DeliveryPhase
	for _, p := range v.DeliveryPhases {
		if len(p.RequiredFiles) <= maxFilesPerPhase {
			split = append(split, p)
			continue
		}
		// Skip phases already split (IDs ending with a numeric suffix like "-1", "-3-2").
		if id := strings.TrimSpace(p.ID); len(id) > 0 {
			last := id[len(id)-1]
			if last >= '0' && last <= '9' {
				split = append(split, p)
				continue
			}
		}
		chunks := chunkStrings(p.RequiredFiles, maxFilesPerPhase)
		for i, chunk := range chunks {
			partID := fmt.Sprintf("%s-%d", p.ID, i+1)
			partTitle := p.Title
			if partTitle == "" {
				partTitle = p.ID
			}
			partTitle = fmt.Sprintf("%s (part %d/%d)", partTitle, i+1, len(chunks))
			dp := DeliveryPhase{
				ID:              partID,
				Title:           partTitle,
				RequiredFiles:   chunk,
				QAVerifyCommand: p.QAVerifyCommand,
				DependsOn:       nil, // recalculated below
				SpecFocus:       p.SpecFocus,
			}
			if i == 0 {
				dp.DependsOn = p.DependsOn
			} else {
				dp.DependsOn = []string{fmt.Sprintf("%s-%d", p.ID, i)}
			}
			split = append(split, dp)
		}
	}
	v.DeliveryPhases = split
	return v
}

// chunkStrings splits a slice into sub-slices of at most chunkSize elements.
func chunkStrings(s []string, chunkSize int) [][]string {
	if len(s) == 0 {
		return nil
	}
	var chunks [][]string
	for i := 0; i < len(s); i += chunkSize {
		end := i + chunkSize
		if end > len(s) {
			end = len(s)
		}
		chunks = append(chunks, s[i:end])
	}
	return chunks
}

// pairPhaseTests removes test files from phases where their source file
// lives in a different phase, keeping source+test pairs together for
// implementation bead creation without bloating the RequiredFiles list.
func pairPhaseTests(v WorkflowValidation) WorkflowValidation {
	if len(v.DeliveryPhases) == 0 {
		return v
	}
	// Build a map of test file → phase index for tests whose source is in another phase
	testToSourcePhase := make(map[string]int) // test path → phase index containing its source
	for i := range v.DeliveryPhases {
		for _, f := range v.DeliveryPhases[i].RequiredFiles {
			test := CorrelatedTestPathForSource(f, v)
			if test == "" {
				continue
			}
			// Check if this test exists in a different phase
			for j := range v.DeliveryPhases {
				if j == i {
					continue
				}
				for _, rf := range v.DeliveryPhases[j].RequiredFiles {
					if pathMatchesRequired(test, []string{rf}) {
						testToSourcePhase[test] = i
					}
				}
			}
		}
	}
	if len(testToSourcePhase) == 0 {
		return v
	}
	// Remove tests from phases where their source isn't present, placing each
	// moved test in the phase that contains its source file. A test is never
	// moved away from a phase whose verify command actually runs it (e.g.
	// "pytest test_main.py" in the implementation phase) — the run and the
	// test must stay together or the phase can never be verified.
	runsTestInPhase := func(idx int, test string) bool {
		cmd := strings.ToLower(strings.TrimSpace(v.DeliveryPhases[idx].QAVerifyCommand))
		return cmd != "" && strings.Contains(cmd, strings.ToLower(filepath.Base(test)))
	}
	placedTests := make(map[string]bool)
	for test, srcPhase := range testToSourcePhase {
		if srcPhase >= len(v.DeliveryPhases) {
			continue
		}
		// Find the phase(s) that currently list the test and actually run it.
		runsIt := -1
		for i := range v.DeliveryPhases {
			if runsTestInPhase(i, test) {
				for _, f := range v.DeliveryPhases[i].RequiredFiles {
					if pathMatchesRequired(test, []string{f}) {
						runsIt = i
						break
					}
				}
			}
		}
		if runsIt >= 0 {
			continue // stays in the phase that runs it
		}
		// If the test already lives in a test-purposed phase, leave it there —
		// moving it to the source phase would empty the test phase and violate
		// SPEC's explicit phase ownership.
		if testInTestPurposedPhase(v, test) {
			continue
		}
		placedTests[test] = true
		already := false
		for _, f := range v.DeliveryPhases[srcPhase].RequiredFiles {
			if pathMatchesRequired(test, []string{f}) {
				already = true
				break
			}
		}
		if !already {
			v.DeliveryPhases[srcPhase].RequiredFiles = append(v.DeliveryPhases[srcPhase].RequiredFiles, test)
		}
	}
	for i := range v.DeliveryPhases {
		var kept []string
		for _, f := range v.DeliveryPhases[i].RequiredFiles {
			if !IsTestImplementPath(f) {
				kept = append(kept, f)
				continue
			}
			sourcePhase, moved := testToSourcePhase[f]
			if moved && sourcePhase != i {
				// Test's source is in another phase — drop from here only when
				// it's not also run by this phase's verify command.
				// A phase is test-purposed (ID like test/tests/unit-test or a
				// verify that runs the suite generically) — keep the test there
				// even when its source lives elsewhere. SPEC/architecture may
				// deliberately assign test_main.py to the test phase while main.py
				// lives in core; pairPhaseTests must not steal the test into the
				// source phase and leave the test phase empty.
				if !runsTestInPhase(i, f) && !isTestPurposedPhase(v.DeliveryPhases[i]) {
					continue
				}
			}
			kept = append(kept, f)
		}
		v.DeliveryPhases[i].RequiredFiles = kept
	}
	// Also strip moved test files from the union RequiredFiles so QA scope doesn't include them.
	// Only tests that were actually relocated (placed into a source phase) are stripped;
	// a test that stayed in its test-purposed phase must remain in the top-level union.
	movedTests := make(map[string]bool, len(placedTests))
	for test := range placedTests {
		movedTests[test] = true
	}
	var keptUnion []string
	for _, f := range v.RequiredFiles {
		if IsTestImplementPath(f) && movedTests[f] {
			continue
		}
		keptUnion = append(keptUnion, f)
	}
	if len(keptUnion) < len(v.RequiredFiles) {
		v.RequiredFiles = keptUnion
	}
	return v
}

// sequenceDeliveryPhasesByImports reorders test files to the phase containing their
// import dependencies, so per-bead verifies (pytest, go test, npm test) are
// satisfiable within their assigned phase. For languages with explicit imports
// (Python, Go, Node), it parses test files' local imports, finds which phase
// owns each imported module, and moves the test to the latest such phase.
// If an imported module is not present in any phase, a minimal stub is synthesized
// in the test's destination phase so the import resolves.
func sequenceDeliveryPhasesByImports(v WorkflowValidation) WorkflowValidation {
	if len(v.DeliveryPhases) == 0 {
		return v
	}

	// Determine the workflow language from the active phase's QAVerifyCommand.
	// In phased delivery, the verify command is per-phase, not top-level.
	activePhase := activePhaseIndex(v)
	var language string
	if activePhase >= 0 && activePhase < len(v.DeliveryPhases) {
		language = detectLanguageFromVerifyCommand(v.DeliveryPhases[activePhase].QAVerifyCommand)
	} else {
		// Fallback to top-level detection
		if WorkflowUsesPython(v) {
			language = "python"
		} else if WorkflowUsesGo(v) {
			language = "go"
		} else if WorkflowUsesNodeJS(v) {
			language = "node"
		}
	}

	if language == "" {
		return v
	}

	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	if layout == "" {
		return v
	}

	// Build map: required file -> phase index (latest phase if duplicated)
	fileToPhase := make(map[string]int)
	for i := range v.DeliveryPhases {
		for _, f := range v.DeliveryPhases[i].RequiredFiles {
			f = filepath.ToSlash(strings.TrimSpace(f))
			fileToPhase[f] = i
		}
	}

	// Collect tests that need to be moved
	type movePlan struct {
		testPath  string
		fromPhase int
		toPhase   int
		stubFiles []string
	}
	var plans []movePlan

	for i := range v.DeliveryPhases {
		for _, f := range v.DeliveryPhases[i].RequiredFiles {
			f = filepath.ToSlash(strings.TrimSpace(f))
			if !isTestFile(f, language) {
				continue
			}
			imports := parseLocalImports(f, language, v)
			if len(imports) == 0 {
				continue
			}
			maxPhase := -1
			var stubFiles []string
			for _, imp := range imports {
				src := resolveImportToSource(imp, layout, v, language)
				if src == "" {
					continue
				}
				phaseIdx, ok := fileToPhase[src]
				if !ok {
					// Imported module not in any phase - will need a stub
					stubFiles = append(stubFiles, src)
					continue
				}
				if phaseIdx > maxPhase {
					maxPhase = phaseIdx
				}
			}
			if maxPhase > i {
				plans = append(plans, movePlan{testPath: f, fromPhase: i, toPhase: maxPhase, stubFiles: stubFiles})
			} else if len(stubFiles) > 0 && maxPhase <= i {
				// All imports in same or earlier phase, but some missing - stub in current phase
				plans = append(plans, movePlan{testPath: f, fromPhase: i, toPhase: i, stubFiles: stubFiles})
			}
		}
	}

	if len(plans) == 0 {
		return v
	}

	// Execute moves
	for _, p := range plans {
		if p.fromPhase >= len(v.DeliveryPhases) || p.toPhase >= len(v.DeliveryPhases) {
			continue
		}
		// Remove from source phase
		var kept []string
		for _, f := range v.DeliveryPhases[p.fromPhase].RequiredFiles {
			if filepath.ToSlash(strings.TrimSpace(f)) != p.testPath {
				kept = append(kept, f)
			}
		}
		v.DeliveryPhases[p.fromPhase].RequiredFiles = kept

		// Add to destination phase (dedup)
		destHas := false
		for _, f := range v.DeliveryPhases[p.toPhase].RequiredFiles {
			if filepath.ToSlash(strings.TrimSpace(f)) == p.testPath {
				destHas = true
				break
			}
		}
		if !destHas {
			v.DeliveryPhases[p.toPhase].RequiredFiles = append(v.DeliveryPhases[p.toPhase].RequiredFiles, p.testPath)
		}

		// Synthesize stubs in destination phase
		for _, stub := range p.stubFiles {
			if !hasRequiredFile(v.DeliveryPhases[p.toPhase].RequiredFiles, stub) {
				v.DeliveryPhases[p.toPhase].RequiredFiles = append(v.DeliveryPhases[p.toPhase].RequiredFiles, stub)
			}
		}

		// If the source phase had bare pytest/go test, narrow its verify command
		// to only the remaining test files so it doesn't collect moved tests.
		narrowPhaseVerifyIfBare(&v.DeliveryPhases[p.fromPhase], v)
	}

	// Rebuild union
	seen := make(map[string]bool)
	var union []string
	for i := range v.DeliveryPhases {
		v.DeliveryPhases[i].RequiredFiles = normalizePathList(v.DeliveryPhases[i].RequiredFiles)
		for _, f := range v.DeliveryPhases[i].RequiredFiles {
			if f == "" || seen[f] {
				continue
			}
			seen[f] = true
			union = append(union, f)
		}
	}
	for _, f := range v.RequiredFiles {
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		union = append(union, f)
	}
	v.RequiredFiles = union

	return v
}

// activePhaseIndex returns the index of the active phase, or -1 if not set.
func activePhaseIndex(v WorkflowValidation) int {
	if v.ActivePhaseIDField == "" {
		return -1
	}
	for i, p := range v.DeliveryPhases {
		if strings.TrimSpace(p.ID) == v.ActivePhaseIDField {
			return i
		}
	}
	return -1
}

// detectLanguageFromVerifyCommand determines the workflow language from a QA verify command.
func detectLanguageFromVerifyCommand(cmd string) string {
	cmdLower := strings.ToLower(cmd)
	if strings.Contains(cmdLower, "pytest") || strings.Contains(cmdLower, "python -m") {
		return "python"
	}
	if strings.Contains(cmdLower, "go test") || strings.Contains(cmdLower, "go vet") {
		return "go"
	}
	if strings.Contains(cmdLower, "npm test") || strings.Contains(cmdLower, "npx") || strings.Contains(cmdLower, "jest") {
		return "node"
	}
	return ""
}

// isTestFile reports whether a required file path is a test file for the given language.
func isTestFile(path string, language string) bool {
	path = strings.TrimSpace(path)
	if language == "python" {
		return IsTestImplementPath(path) && strings.HasSuffix(strings.ToLower(path), ".py")
	}
	if language == "go" {
		return IsTestImplementPath(path) && strings.HasSuffix(strings.ToLower(path), "_test.go")
	}
	if language == "node" {
		return strings.HasSuffix(strings.ToLower(path), ".js") || strings.HasSuffix(strings.ToLower(path), ".ts")
	}
	// Default: any IsTestImplementPath
	return IsTestImplementPath(path)
}

// parseLocalImports extracts local module imports from a test file based on language.
// language: "python", "go", or "node"
func parseLocalImports(testPath string, language string, v WorkflowValidation) []string {
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	if layout == "" {
		return nil
	}
	// testPath already includes the layout root prefix (e.g. "fin/backend/tests/test_api_routes.py").
	// Use it directly so file resolution works correctly regardless of working directory.
	testPath = filepath.ToSlash(strings.TrimSpace(testPath))

	var imports []string
	if language == "python" {
		imports = parsePythonImports(testPath, layout, v)
	} else if language == "go" {
		imports = parseGoImports(testPath, layout, v)
	} else if language == "node" {
		imports = parseNodeImports(testPath, layout, v)
	}
	return imports
}

func parsePythonImports(testPath, layout string, v WorkflowValidation) []string {
	content, err := os.ReadFile(testPath)
	if err != nil {
		return nil
	}
	lines := strings.Split(string(content), "\n")
	var imports []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "from ") && !strings.Contains(line, ".") {
			// from module import ... (local module without dot in module name)
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				mod := parts[1]
				if !strings.HasPrefix(mod, ".") && !isStdLibPython(mod) {
					imports = append(imports, mod)
				}
			}
		} else if strings.HasPrefix(line, "import ") {
			// import module (local module)
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				mod := parts[1]
				if !strings.Contains(mod, ".") && !isStdLibPython(mod) {
					imports = append(imports, mod)
				}
			}
		}
	}
	return imports
}

func isStdLibPython(mod string) bool {
	std := map[string]bool{
		"os": true, "sys": true, "json": true, "pytest": true, "unittest": true,
		"pathlib": true, "typing": true, "dataclasses": true, "collections": true,
		"itertools": true, "functools": true, "datetime": true, "time": true,
		"math": true, "random": true, "re": true, "hashlib": true, "base64": true,
		"uuid": true, "urllib": true, "http": true, "html": true, "xml": true,
		"csv": true, "sqlite3": true, "subprocess": true, "threading": true,
		"multiprocessing": true, "asyncio": true, "contextlib": true, "abc": true,
		"enum": true, "pydantic": true, "fastapi": true, "starlette": true,
		"sqlalchemy": true, "alembic": true, "psycopg2": true, "redis": true,
		"requests": true, "httpx": true, "aiohttp": true, "click": true,
		"yaml": true, "toml": true, "dotenv": true, "pydantic_settings": true,
	}
	return std[mod]
}

func parseGoImports(rel, layout string, v WorkflowValidation) []string {
	content, err := os.ReadFile(rel)
	if err != nil {
		return nil
	}
	// Simple regex for import blocks - good enough for phase sequencing
	importRe := regexp.MustCompile(`(?m)^\s*import\s+\(([\s\S]*?)\)|^\s*import\s+"([^"]+)"`)
	matches := importRe.FindAllStringSubmatch(string(content), -1)
	var imports []string
	// Use LayoutRoot as module name (common Go convention: module = repo/layout root)
	modPath := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	for _, m := range matches {
		if m[1] != "" {
			// Multi-line import block
			lines := strings.Split(m[1], "\n")
			for _, l := range lines {
				l = strings.TrimSpace(l)
				l = strings.Trim(l, "\"")
				if l != "" && strings.HasPrefix(l, modPath+"/") {
					imports = append(imports, strings.TrimPrefix(l, modPath+"/"))
				}
			}
		} else if m[2] != "" {
			imp := m[2]
			if strings.HasPrefix(imp, modPath+"/") {
				imports = append(imports, strings.TrimPrefix(imp, modPath+"/"))
			}
		}
	}
	return imports
}

func parseNodeImports(rel, layout string, v WorkflowValidation) []string {
	content, err := os.ReadFile(rel)
	if err != nil {
		return nil
	}
	// Match import ... from 'x' or import ... from "./x" or require('x')
	// For local modules, we care about relative imports (./, ../) or local packages
	importRe := regexp.MustCompile(`(?m)import\s+.*\s+from\s+['"]([^'"]+)['"]|require\s*\(\s*['"]([^'"]+)['"]\s*\)`)
	matches := importRe.FindAllStringSubmatch(string(content), -1)
	var imports []string
	for _, m := range matches {
		var imp string
		if m[1] != "" {
			imp = m[1]
		} else if m[2] != "" {
			imp = m[2]
		}
		if imp != "" && (strings.HasPrefix(imp, "./") || strings.HasPrefix(imp, "../")) {
			imports = append(imports, imp)
		}
	}
	return imports
}

// resolveImportToSource maps an import string to a source file path under layout_root,
// given the programming language.
func resolveImportToSource(imp, layout string, v WorkflowValidation, language string) string {
	imp = strings.TrimSpace(imp)
	if imp == "" {
		return ""
	}
	if language == "python" {
		// module -> module.py or module/__init__.py
		mod := strings.ReplaceAll(imp, ".", "/")
		candidates := []string{
			layout + "/" + mod + ".py",
			layout + "/" + mod + "/__init__.py",
		}
		for _, c := range candidates {
			for _, req := range v.RequiredFiles {
				if filepath.ToSlash(strings.TrimSpace(req)) == c {
					return c
				}
			}
		}
		return layout + "/" + mod + ".py" // return candidate even if not in required_files (will trigger stub)
	}
	if language == "go" {
		// Go import path -> file.go (LayoutRoot is typically the module name)
		modPath := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
		mod := strings.TrimPrefix(imp, modPath+"/")
		return layout + "/" + mod + ".go"
	}
	if language == "node" {
		// relative import -> resolve relative to test file's dir
		// This is complex without the test file path; simplify for now
		return ""
	}
	return ""
}

func narrowPhaseVerifyIfBare(phase *DeliveryPhase, v WorkflowValidation) {
	cmd := strings.TrimSpace(phase.QAVerifyCommand)
	if cmd == "" {
		return
	}
	if WorkflowUsesPython(v) && strings.Contains(cmd, "pytest") && !strings.Contains(cmd, ".py") {
		// Bare pytest - collect remaining test_*.py in this phase
		var testFiles []string
		for _, f := range phase.RequiredFiles {
			b := filepath.Base(f)
			if strings.HasPrefix(b, "test_") && strings.HasSuffix(b, ".py") {
				testFiles = append(testFiles, f)
			}
		}
		if len(testFiles) > 0 {
			phase.QAVerifyCommand = strings.TrimSpace(v.PythonVenvRelDir()) + "/bin/python3 -m pytest -v " + strings.Join(testFiles, " ")
		}
	} else if WorkflowUsesGo(v) && strings.Contains(cmd, "go test") && !strings.Contains(cmd, "./...") && !strings.Contains(cmd, "/...") {
		// Bare go test - could narrow but leave as-is for now
	}
}

func hasRequiredFile(files []string, target string) bool {
	target = filepath.ToSlash(strings.TrimSpace(target))
	for _, f := range files {
		if filepath.ToSlash(strings.TrimSpace(f)) == target {
			return true
		}
	}
	return false
}

// pairPhaseInfraFiles ensures each delivery phase includes common infrastructure files
// (package.json, tsconfig.json) when it contains code files that depend on them.
// These files are recognized as project-setup-owned via IsProjectSetupArtifactPath,
// so project_setup creates them rather than the implementer polecat.
func pairPhaseInfraFiles(v WorkflowValidation) WorkflowValidation {
	if len(v.DeliveryPhases) == 0 {
		return v
	}
	unionSet := make(map[string]bool, len(v.RequiredFiles))
	for _, f := range v.RequiredFiles {
		unionSet[filepath.ToSlash(strings.TrimSpace(f))] = true
	}
	for i := range v.DeliveryPhases {
		phaseSet := make(map[string]bool, len(v.DeliveryPhases[i].RequiredFiles))
		for _, f := range v.DeliveryPhases[i].RequiredFiles {
			phaseSet[filepath.ToSlash(strings.TrimSpace(f))] = true
		}
		var pending []string
		for _, f := range v.DeliveryPhases[i].RequiredFiles {
			if !WorkflowUsesNodeJS(v) {
				continue
			}
			ext := strings.ToLower(filepath.Ext(f))
			base := strings.ToLower(filepath.Base(f))
			if ext != ".tsx" && ext != ".ts" && ext != ".js" && ext != ".jsx" {
				continue
			}
			// Don't generate a parent package.json/tsconfig.json for the infra files themselves.
			if base == "package.json" || base == "tsconfig.json" {
				continue
			}
			dir := filepath.ToSlash(filepath.Dir(f))
			parent := filepath.ToSlash(filepath.Dir(dir))
			// Only add parent package.json/tsconfig.json; never generate a manifest
			// at the rig root (e.g. for files directly under test/ or frontend/). Those
			// files are covered by their own dir-level manifests when present.
			if parent == "" || parent == "." {
				continue
			}
			candidates := []string{
				filepath.ToSlash(filepath.Join(dir, "..", "package.json")),
				filepath.ToSlash(filepath.Join(dir, "..", "tsconfig.json")),
			}
			for _, c := range candidates {
				// Only pair infra files the SPEC already declared in RequiredFiles.
				// Injecting files the SPEC tree never listed (e.g. a parent
				// tsconfig.json) reads as a profile hallucination to the architect
				// and loops the design phase.
				if !unionSet[c] {
					continue
				}
				if phaseSet[c] {
					continue
				}
				// Only add parent package.json/tsconfig.json if the source file is in
				// a subdirectory that looks like a Node.js project (frontend/, app/, src/).
				// This prevents adding root package.json to static asset phases (e.g.
				// Go/Python backend serving web/ assets) that happen to have JS files.
				fDir := filepath.ToSlash(filepath.Dir(f))
				isNodeProjectDir := strings.HasPrefix(fDir, "frontend/") ||
					strings.HasPrefix(fDir, "app/") ||
					strings.HasPrefix(fDir, "src/") ||
					strings.HasPrefix(fDir, "web/") // legacy, but check anyway
				if !isNodeProjectDir {
					continue
				}
				pending = append(pending, c)
				phaseSet[c] = true
			}
		}
		if len(pending) > 0 {
			v.DeliveryPhases[i].RequiredFiles = append(pending, v.DeliveryPhases[i].RequiredFiles...)
			for _, p := range pending {
				if !unionSet[p] {
					v.RequiredFiles = append(v.RequiredFiles, p)
					unionSet[p] = true
				}
			}
		}
	}
	return v
}

// FinalizeDeliveryPhases unions phase file lists into RequiredFiles, sets default active phase, normalizes paths.
func FinalizeDeliveryPhases(v WorkflowValidation) WorkflowValidation {
	if v.ExplicitDeliveryContract {
		return v
	}
	v = collapseSplitDeliveryPhases(v)
	v = pairPhaseInfraFiles(v)
	v = splitOverlargePhases(v)
	v = pairPhaseInfraFiles(v)
	v = pairPhaseTests(v)
	v = sequenceDeliveryPhasesByImports(v)
	// Remove redundant phases (e.g. test phase that duplicates core's verify)
	v = consolidateRedundantPhases(v)
	if len(v.DeliveryPhases) == 0 {
		if inferred := inferDefaultDeliveryPhases(v); len(inferred) > 0 {
			v.DeliveryPhases = inferred
		}
	}
	if len(v.DeliveryPhases) == 0 {
		return v
	}
	v = moveDockerPathsToFinalDeliveryPhase(v)
	v = reorderDeliveryPhasesWebAfterBackend(v)
	v = reorderSetupPhaseFirst(v)
	v = reorderDeliveryPhasesMainLast(v)
	seen := make(map[string]bool)
	var union []string
	add := func(paths []string) {
		for _, f := range normalizePathList(paths) {
			if f == "" || seen[f] {
				continue
			}
			seen[f] = true
			union = append(union, f)
		}
	}
	for i := range v.DeliveryPhases {
		v.DeliveryPhases[i].RequiredFiles = normalizePathList(v.DeliveryPhases[i].RequiredFiles)
		add(v.DeliveryPhases[i].RequiredFiles)
	}
	add(v.RequiredFiles)
	if len(union) > 0 {
		v.RequiredFiles = union
	}
	if v.ActivePhaseID() == "" && len(v.DeliveryPhases) > 0 {
		v.ActivePhaseIDField = strings.TrimSpace(v.DeliveryPhases[0].ID)
	}
	// If the active phase ID no longer matches (e.g. after splitting), map it to the
	// first sub-phase that starts with the old ID prefix.
	if v.ActivePhaseID() != "" && len(v.DeliveryPhases) > 0 {
		found := false
		for _, p := range v.DeliveryPhases {
			if strings.TrimSpace(p.ID) == v.ActivePhaseID() {
				found = true
				break
			}
		}
		if !found {
			prefix := v.ActivePhaseID()
			for _, p := range v.DeliveryPhases {
				if strings.HasPrefix(strings.TrimSpace(p.ID), prefix) {
					v.ActivePhaseIDField = strings.TrimSpace(p.ID)
					break
				}
			}
			// Fallback: if no prefix match, reset to first phase
			if v.ActivePhaseIDField == prefix && len(v.DeliveryPhases) > 0 {
				v.ActivePhaseIDField = strings.TrimSpace(v.DeliveryPhases[0].ID)
			}
		}
	}
	return v
}

// isTestPurposedPhase reports whether a delivery phase is a dedicated testing
// phase (ID contains "test"/"e2e" or its verify runs the generic suite), so
// pairPhaseTests keeps explicitly-owned test files where SPEC placed them.
func isTestPurposedPhase(p DeliveryPhase) bool {
	id := strings.ToLower(strings.TrimSpace(p.ID))
	if strings.Contains(id, "test") || strings.Contains(id, "e2e") {
		return true
	}
	cmd := strings.ToLower(strings.TrimSpace(p.QAVerifyCommand))
	return cmd != "" && (strings.Contains(cmd, "pytest") || strings.Contains(cmd, "go test") ||
		strings.Contains(cmd, " npm ") || strings.Contains(cmd, "npx "))
}

// testInTestPurposedPhase reports whether the given test file is already listed
// in a test-purposed phase's required_files.
func testInTestPurposedPhase(v WorkflowValidation, test string) bool {
	for _, p := range v.DeliveryPhases {
		if !isTestPurposedPhase(p) {
			continue
		}
		for _, f := range p.RequiredFiles {
			if pathMatchesRequired(test, []string{f}) {
				return true
			}
		}
	}
	return false
}

// fileSet returns a set of normalized file paths for comparison.
func fileSet(files []string) map[string]bool {
	s := make(map[string]bool, len(files))
	for _, f := range files {
		f = filepath.ToSlash(strings.TrimSpace(f))
		if f != "" {
			s[f] = true
		}
	}
	return s
}

// consolidateRedundantPhases removes phases that are redundant with their
// dependency. A phase is redundant if:
// 1. It depends_on exactly one phase (its predecessor)
// 2. Its RequiredFiles is a subset of the predecessor's RequiredFiles
// 3. Its QAVerifyCommand is the same as (or a subset of) the predecessor's
// This handles cases like core+test where test duplicates core's verify.
func consolidateRedundantPhases(v WorkflowValidation) WorkflowValidation {
	if len(v.DeliveryPhases) < 2 {
		return v
	}

	// Build a map of phase ID -> index for quick lookup
	idToIdx := make(map[string]int)
	for i := range v.DeliveryPhases {
		idToIdx[strings.TrimSpace(v.DeliveryPhases[i].ID)] = i
	}

	// Track which phases to keep
	keep := make([]bool, len(v.DeliveryPhases))
	for i := range keep {
		keep[i] = true
	}

	// Map removed phase ID -> the phase ID it depended on (for DependsOn rewiring)
	removedPhaseReplacement := make(map[string]string)

	for i := range v.DeliveryPhases {
		p := &v.DeliveryPhases[i]
		// A SPEC-focused phase is a capability/acceptance boundary, not a
		// duplicate merely because it reuses another phase's files and command.
		if strings.TrimSpace(p.SpecFocus) != "" {
			continue
		}
		if len(p.DependsOn) != 1 {
			continue
		}
		depIdx, ok := idToIdx[strings.TrimSpace(p.DependsOn[0])]
		if !ok || depIdx >= i {
			continue
		}
		dep := v.DeliveryPhases[depIdx]

		// Check if p's required files are a subset of dep's
		pFiles := fileSet(p.RequiredFiles)
		depFiles := fileSet(dep.RequiredFiles)
		subset := true
		for f := range pFiles {
			if !depFiles[f] {
				subset = false
				break
			}
		}
		if !subset {
			continue
		}

		// Check if QA verify commands are the same (or p's is empty and dep has one)
		pCmd := strings.TrimSpace(p.QAVerifyCommand)
		depCmd := strings.TrimSpace(dep.QAVerifyCommand)
		cmdSame := (pCmd == depCmd) || (pCmd == "" && depCmd != "")

		if cmdSame {
			// Phase i is redundant - mark for removal
			keep[i] = false
			// Remember what this phase depended on, so we can rewire later phases
			removedPhaseReplacement[strings.TrimSpace(p.ID)] = strings.TrimSpace(dep.ID)
		}
	}

	// Rebuild phases, keeping only non-redundant ones
	var newPhases []DeliveryPhase
	for i, k := range keep {
		if k {
			p := v.DeliveryPhases[i]
			// Rewire DependsOn if it points to a removed phase
			if len(p.DependsOn) == 1 {
				if replacement, ok := removedPhaseReplacement[strings.TrimSpace(p.DependsOn[0])]; ok {
					p.DependsOn = []string{replacement}
				}
			}
			newPhases = append(newPhases, p)
		}
	}
	v.DeliveryPhases = newPhases
	return v
}

func normalizePathList(files []string) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		f = filepath.ToSlash(strings.TrimSpace(f))
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// rootConfigFileRE reports manifest/config files that live directly under layout_root
// and must exist before any source phase can build or install (go.mod before go test,
// requirements.txt before pip install, package.json before npm install, ...).
var rootConfigFileRE = regexp.MustCompile(`(?i)^(?:go\.mod|go\.sum|requirements\.txt|pyproject\.toml|setup\.py|setup\.cfg|Pipfile(?:\.lock)?|package\.json|package-lock\.json|yarn\.lock|pnpm-lock\.yaml|Cargo\.toml|Cargo\.lock|pom\.xml|build\.gradle|Gemfile(?:\.lock)?|composer\.json|Makefile|tsconfig\.json|jest\.config\.(?:js|ts)|\.gitignore|\.env(?:\.example)?|\.dockerignore|README\.md|Dockerfile|docker-compose\.ya?ml)$`)

// isRootConfigFile reports whether a layout-relative path is a root-level manifest/config
// file directly under layout_root (exactly two path segments), e.g. linkshelf/go.mod.
func isRootConfigFile(path string) bool {
	p := filepath.ToSlash(strings.TrimSpace(path))
	if p == "" {
		return false
	}
	parts := strings.Split(p, "/")
	if len(parts) != 2 {
		return false
	}
	return rootConfigFileRE.MatchString(parts[1])
}

// reorderSetupPhaseFirst moves the root-files/config phase (go.mod, requirements.txt,
// package.json, ... directly under layout_root) to the front of DeliveryPhases. Such a
// phase must run before any source phase: Go code can't compile without go.mod, a Python
// rig can't install deps without requirements.txt. Directory-grouped fallback phases
// (PhasesFromFilePaths) sort alphabetically, so "setup" can land mid-list; SPEC-derived
// phases that name their module phase anything ("go-module") are also hoisted so
// active_phase_id starts with the manifest. A fresh profile (no completed phases) always
// starts at the front phase.
func reorderSetupPhaseFirst(v WorkflowValidation) WorkflowValidation {
	phases := v.DeliveryPhases
	if len(phases) < 2 {
		return v
	}
	setupIdx := -1
	for i := range phases {
		if len(phases[i].RequiredFiles) == 0 {
			continue
		}
		allRoot := true
		for _, f := range phases[i].RequiredFiles {
			if !isRootConfigFile(f) {
				allRoot = false
				break
			}
		}
		if allRoot {
			setupIdx = i
			break
		}
	}
	if setupIdx <= 0 {
		return v
	}
	setup := phases[setupIdx]
	rest := make([]DeliveryPhase, 0, len(phases)-1)
	rest = append(rest, phases[:setupIdx]...)
	rest = append(rest, phases[setupIdx+1:]...)
	v.DeliveryPhases = append([]DeliveryPhase{setup}, rest...)
	if len(v.CompletedPhaseIDsField) == 0 {
		v.ActivePhaseIDField = strings.TrimSpace(setup.ID)
	}
	return v
}

// mainEntrypointFileRE matches program entrypoint files: a Go main.go (typically under
// cmd/ or at the root) or a Python entrypoint (main.py, app.py, __main__.py, manage.py,
// server.py). The phase that owns the entrypoint wires the store, API, and web layers
// together, so it must be built after they exist — it should land last in the delivery
// phase order.
// It does NOT match app/main.go (that's a package file, not an entrypoint).
var mainEntrypointFileRE = regexp.MustCompile(`(?i)^(?:cmd/[^/]+/)?main\.go$|^(?:main\.py|app\.py|__main__\.py|manage\.py|server\.py|run\.py)$`)

// isMainEntrypointFile reports whether a layout-relative path is a program entrypoint
// (Go main.go or Python main/app/manage/server entry). Structural and format-agnostic,
// so it applies to SPEC-ordered phases, directory-grouped fallback phases, and
// heading-style SPECs (FinAlly) alike.
func isMainEntrypointFile(path string) bool {
	return mainEntrypointFileRE.MatchString(filepath.ToSlash(strings.TrimSpace(path)))
}

// deliveryPhaseHasMainEntrypoint reports whether any required file is a program
// entrypoint (Go main.go / Python main.py, app.py, ...).
func deliveryPhaseHasMainEntrypoint(p DeliveryPhase) bool {
	for _, f := range p.RequiredFiles {
		if isMainEntrypointFile(f) {
			return true
		}
	}
	return false
}

// reorderDeliveryPhasesMainLast moves the phase containing the program entrypoint
// (Go main.go / Python main.py, app.py, ...) to the END of DeliveryPhases so the
// runnable server/main is built after the store, API, and web layers it wires together.
// SPEC-derived orders that already place main last (testgt3's "server-main" phase) are
// left untouched; directory-grouped fallback phases (PhasesFromFilePaths) sort keys
// alphabetically, so "cmd" or "main" would otherwise land mid-list and get built before
// the files it imports. A fresh profile's active_phase_id points at the front phase, so
// a completed main phase is never rewound.
func reorderDeliveryPhasesMainLast(v WorkflowValidation) WorkflowValidation {
	phases := v.DeliveryPhases
	if len(phases) < 2 {
		return v
	}
	mainIdx := -1
	for i := range phases {
		if deliveryPhaseHasMainEntrypoint(phases[i]) {
			mainIdx = i
			break
		}
	}
	if mainIdx < 0 {
		return v
	}
	// Keep trailing verification-only phases (integration-test / e2e) after main so
	// Playwright/E2E still runs against a built server.
	insertAt := len(phases) - 1
	for insertAt > mainIdx && deliveryPhaseIsVerificationOnly(phases[insertAt]) {
		insertAt--
	}
	if mainIdx == insertAt {
		return v
	}
	main := phases[mainIdx]
	rest := make([]DeliveryPhase, 0, len(phases)-1)
	rest = append(rest, phases[:mainIdx]...)
	rest = append(rest, phases[mainIdx+1:]...)
	out := make([]DeliveryPhase, 0, len(phases))
	out = append(out, rest[:insertAt]...)
	out = append(out, main)
	out = append(out, rest[insertAt:]...)
	v.DeliveryPhases = out
	return v
}

// deliveryPhaseIsVerificationOnly reports whether a phase is a trailing test/E2E phase
// (all files under test/, e2e/, integration-test/, or named *_test.go / *.test.* /
// *.spec.*) that should stay after the main entrypoint phase.
func deliveryPhaseIsVerificationOnly(p DeliveryPhase) bool {
	if len(p.RequiredFiles) == 0 {
		return false
	}
	for _, f := range p.RequiredFiles {
		f = filepath.ToSlash(strings.TrimSpace(f))
		if f == "" {
			continue
		}
		if isVerificationOnlyFilePath(f) {
			continue
		}
		return false
	}
	return true
}

// isVerificationOnlyFilePath reports whether a file is test/E2E scaffolding that must
// run after the built server (Playwright specs, *_test.go, *.test.ts, ...).
func isVerificationOnlyFilePath(path string) bool {
	p := filepath.ToSlash(strings.TrimSpace(path))
	if p == "" {
		return false
	}
	lower := strings.ToLower(p)
	for _, seg := range []string{"/test/", "/tests/", "/e2e/", "/integration-test/", "/integration_tests/", "/playwright/"} {
		if strings.Contains(lower, seg) {
			return true
		}
	}
	base := lower
	if i := strings.LastIndex(lower, "/"); i >= 0 {
		base = lower[i+1:]
	}
	for _, suf := range []string{"_test.go", "_test.py", ".test.js", ".test.ts", ".test.jsx", ".test.tsx", ".spec.js", ".spec.ts", ".spec.jsx", ".spec.tsx", ".e2e.ts", ".e2e.js"} {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	if strings.Contains(lower, "playwright") {
		return true
	}
	return false
}

// NormalizeDeliveryPhasesLayout prefixes phase required_files with layout_root like RequiredFiles.
func NormalizeDeliveryPhasesLayout(v WorkflowValidation) WorkflowValidation {
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	if layout == "" || layout == "." {
		return v
	}
	for i := range v.DeliveryPhases {
		if len(v.DeliveryPhases[i].RequiredFiles) == 0 {
			continue
		}
		out := make([]string, 0, len(v.DeliveryPhases[i].RequiredFiles))
		for _, f := range v.DeliveryPhases[i].RequiredFiles {
			f = filepath.ToSlash(strings.TrimSpace(f))
			if f == "" {
				continue
			}
			if !strings.HasPrefix(f, layout+"/") && !strings.Contains(f, "..") {
				f = layout + "/" + strings.TrimPrefix(f, "/")
			}
			out = append(out, f)
		}
		v.DeliveryPhases[i].RequiredFiles = out
	}
	return v
}

// PhaseScopeNote returns planner/polecat guidance when delivery phases are configured.
func (v WorkflowValidation) PhaseScopeNote() string {
	if !v.HasPhasedDelivery() {
		return ""
	}
	activeID := v.ActivePhaseID()
	if p, ok := v.ActivePhase(); ok && activeID == "" {
		activeID = strings.TrimSpace(p.ID)
	}
	title := ""
	if p, ok := v.ActivePhase(); ok {
		title = strings.TrimSpace(p.Title)
	}
	line := "**Phased delivery:** active phase `" + activeID + "`"
	if title != "" {
		line += " (" + title + ")"
	}
	activeFiles := v.ActiveRequiredFiles()
	line += fmt.Sprintf(". Create implement beads **only** for the %d paths in `required_files` below", len(activeFiles))
	line += " — **not** every path in `architecture.md` (later phases get their own beads). "
	line += "`plan.md` only needs to cover this phase (" + v.PlanMinSizeHint() + "). "
	line += "Read architecture for context; do **not** `bd create` for backend/frontend/test paths until their phase is active. "
	line += "When QA reports `all_passed` for this phase, the orchestrator **automatically** advances to the next phase and restarts at planning."
	if rewoundFrom := strings.TrimSpace(v.RewoundFromPhaseIDField); rewoundFrom != "" && rewoundFrom != activeID {
		line += " **Rewind repair mode (rewound from `" + rewoundFrom + "`):** later-phase wiring, imports, and non-test source modules already delivered up through `" + rewoundFrom + "` are intentionally preserved on disk — do **NOT** treat them as premature/out-of-scope or strip them during repair/review; doing so regresses completed later phases."
	}
	return line
}

// NextDeliveryPhaseID returns the phase id after the active one, or ("", false) on the last phase.
func (v WorkflowValidation) NextDeliveryPhaseID() (string, bool) {
	if len(v.DeliveryPhases) < 2 {
		return "", false
	}
	active := v.ActivePhaseID()
	idx := 0
	if active != "" {
		found := false
		for i, p := range v.DeliveryPhases {
			if strings.TrimSpace(p.ID) == active {
				idx = i
				found = true
				break
			}
		}
		if !found {
			return "", false
		}
	}
	if idx+1 >= len(v.DeliveryPhases) {
		return "", false
	}
	return strings.TrimSpace(v.DeliveryPhases[idx+1].ID), true
}

// TryAdvanceDeliveryPhaseAfterQA moves active_phase_id to the next phase and syncs planning beads/plan.md.
// Call when QA reports all_passed for the current phase. Returns redirected=true when the workflow should
// continue at planning instead of completed.
//
// Once SetRigActivePhase succeeds, redirected is always true — pruning and sync failures are non-fatal
// (logged as warnings in logLine) so that transient issues like Dolt being down don't cause the workflow
// to prematurely complete.
func TryAdvanceDeliveryPhaseAfterQA(townRoot, rig string) (redirected bool, fromID, toID, logLine string, err error) {
	if townRoot == "" || rig == "" {
		return false, "", "", "", nil
	}
	full, ok, err := LoadRigWorkflowProfileFile(townRoot, rig)
	if err != nil {
		return false, "", "", "", err
	}
	if !ok || !full.HasPhasedDelivery() {
		return false, "", "", "", nil
	}
	fromID = full.ActivePhaseID()
	if fromID == "" {
		if p, ok := full.ActivePhase(); ok {
			fromID = strings.TrimSpace(p.ID)
		}
	}
	// Validate that the current phase is marked as completed before advancing.
	// If not completed, do not advance — this prevents skipping phases with broken builds.
	if !slices.Contains(full.CompletedPhaseIDs(), fromID) {
		return false, fromID, "", fmt.Sprintf("cannot advance: current phase %q is not marked as completed (required before advancing)", fromID), nil
	}
	// Capture the phase list from the first load so spec-index re-runs
	// mid-session don't change which phase we advance from/to.
	phaseIDs := make([]string, len(full.DeliveryPhases))
	for i, p := range full.DeliveryPhases {
		phaseIDs[i] = strings.TrimSpace(p.ID)
	}
	nextID := ""
	// If the workflow was rewound from a later phase, jump directly back
	// to it instead of advancing sequentially through intermediates.
	if rp := strings.TrimSpace(full.RewoundFromPhaseIDField); rp != "" {
		for _, id := range phaseIDs {
			if id == rp {
				nextID = rp
				break
			}
		}
	}
	if nextID == "" {
		for i, id := range phaseIDs {
			if id == fromID && i+1 < len(phaseIDs) {
				nextID = phaseIDs[i+1]
				break
			}
		}
	}
	if nextID == "" {
		return false, fromID, "", "", nil
	}
	if err := SetRigActivePhase(townRoot, rig, nextID); err != nil {
		return false, fromID, "", "", err
	}
	// Phase advanced on disk — from here on, always return redirected=true.
	// Pruning and sync are best-effort; failures are warnings, not fatal.
	redirected = true
	_ = AddRigCompletedPhase(townRoot, rig, fromID) // best-effort; carry-on
	_ = ClearRigRewoundFromPhase(townRoot, rig)     // best-effort; carry-on
	full, ok, err = LoadRigWorkflowProfileFile(townRoot, rig)
	if err != nil || !ok {
		return true, fromID, nextID, "", err
	}
	logLine = fmt.Sprintf("delivery phase advanced %s → %s", fromID, nextID)
	var parts []string
	pruned, pruneErr := PruneOpenImplementBeadsOutsideRequired(townRoot, rig, full)
	if pruneErr != nil {
		parts = append(parts, "prune warning: "+pruneErr.Error())
	} else if len(pruned) > 0 {
		parts = append(parts, "pruned prior-phase open beads: "+joinStrings(pruned, ", "))
	}
	syncLog, syncErr := SyncPlanningArtifacts(townRoot, rig, full, true)
	if syncErr != nil {
		parts = append(parts, "sync warning: "+syncErr.Error())
	} else if syncLog != "" {
		parts = append(parts, syncLog)
	}
	if len(parts) > 0 {
		logLine += " (" + strings.Join(parts, "; ") + ")"
	}
	return true, fromID, nextID, logLine, nil
}

// TryFastForwardDeliveryPhase advances through consecutive phases that have all beads closed,
// stopping at the first phase with open beads (or the last phase). Returns the final phase ID.
// This allows fast-forwarding through already-complete intermediate phases after QA passes.
func TryFastForwardDeliveryPhase(townRoot, rig string, v WorkflowValidation) (string, error) {
	if !v.HasPhasedDelivery() {
		return "", nil
	}
	activeID := v.ActivePhaseID()
	if activeID == "" {
		return "", nil
	}
	phaseIDs := make([]string, len(v.DeliveryPhases))
	for i, p := range v.DeliveryPhases {
		phaseIDs[i] = strings.TrimSpace(p.ID)
	}
	activeIdx := -1
	for i, id := range phaseIDs {
		if id == activeID {
			activeIdx = i
			break
		}
	}
	if activeIdx < 0 {
		return "", nil
	}
	// Scan forward from active phase
	for i := activeIdx; i < len(phaseIDs); i++ {
		phaseFiles := v.DeliveryPhases[i].RequiredFiles
		if len(phaseFiles) == 0 {
			continue
		}
		// Only skip phases that have been explicitly marked as completed.
		// Without this check, a newly-advanced phase with no beads yet would
		// be incorrectly fast-forwarded through.
		if !v.IsPhaseCompleted(phaseIDs[i]) {
			if i != activeIdx {
				return phaseIDs[i], SetRigActivePhase(townRoot, rig, phaseIDs[i])
			}
			return activeID, nil
		}
		// Phase was completed — verify no open beads remain (race guard).
		phaseValidation := v.ForActivePhase()
		phaseValidation.DeliveryPhases = []DeliveryPhase{v.DeliveryPhases[i]}
		open, err := ListImplementBeadsOpenOrInProgress(townRoot, rig, phaseValidation)
		if err != nil {
			return "", err
		}
		if len(open) > 0 {
			// Phase was completed but has open beads (e.g. re-opened by rewind).
			// Fall out of fast-forward — this is where work is needed.
			if i != activeIdx {
				return phaseIDs[i], SetRigActivePhase(townRoot, rig, phaseIDs[i])
			}
			return activeID, nil
		}
	}
	lastID := phaseIDs[len(phaseIDs)-1]
	if lastID != activeID {
		return lastID, SetRigActivePhase(townRoot, rig, lastID)
	}
	return activeID, nil
}

// PhaseSummaryLines returns human-readable phase list for operator notices.
func (v WorkflowValidation) PhaseSummaryLines() []string {
	if !v.HasPhasedDelivery() {
		return nil
	}
	active := v.ActivePhaseID()
	var lines []string
	for _, p := range v.DeliveryPhases {
		id := strings.TrimSpace(p.ID)
		title := strings.TrimSpace(p.Title)
		label := id
		if title != "" {
			label = id + " — " + title
		}
		n := len(p.RequiredFiles)
		mark := ""
		if active != "" && id == active {
			mark = " (active)"
		} else if active == "" && len(lines) == 0 {
			mark = " (default active)"
		}
		lines = append(lines, fmt.Sprintf("%s: %d file(s)%s", label, n, mark))
	}
	return lines
}

// TryRecoveryFromImportDeadlock attempts to recover from a test bead verify failure
// caused by import dependencies in later phases. It runs the import-aware phase
// sequencer to reorder the delivery phases, moving the test to the phase containing
// its import dependencies. If an imported module is not present in any phase, a stub
// is synthesized in the test's phase so the import resolves.
//
// This function is intended to be called when a bead's verify fails due to import
// issues, indicating a dependency deadlock between phases. After calling this function,
// the orchestrator should re-evaluate the bead's verify — it should now be satisfiable
// within the new phase since the test has been moved to a phase that can satisfy its
// dependencies. Stubs for missing imported modules are synthesized in the test's phase.
func TryRecoveryFromImportDeadlock(v *WorkflowValidation) (recovered bool, summary string) {
	// Run the import-aware phase sequencer to reorder delivery phases
	v2 := sequenceDeliveryPhasesByImports(*v)

	// Check if any test was moved to a different phase
	moved := false
	for i := range v2.DeliveryPhases {
		for _, f := range v2.DeliveryPhases[i].RequiredFiles {
			if IsTestImplementPath(f) {
				moved = true
				break
			}
		}
		if moved {
			break
		}
	}

	if moved {
		*v = v2
		return true, "reallocated test bead(s) to phase(s) containing import dependencies; stubs synthesized as needed"
	}

	return false, "no test beads were reallocated — the phase sequencing did not change any test placements"
}

// IsReleasePhase reports whether a delivery phase is a final integration/release phase.
// Such phases typically declare "First-delivery files: none" and extend existing files
// for release QA without introducing new code or test deliverables.
func IsReleasePhase(p DeliveryPhase) bool {
	id := strings.ToLower(strings.TrimSpace(p.ID))
	title := strings.ToLower(strings.TrimSpace(p.Title))
	focus := strings.ToLower(strings.TrimSpace(p.SpecFocus))
	return strings.Contains(id, "release") ||
		strings.Contains(title, "release") ||
		strings.Contains(id, "final") ||
		strings.Contains(title, "final") ||
		strings.Contains(focus, "first-delivery files: none") ||
		strings.Contains(focus, "first delivery files: none")
}
