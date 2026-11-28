// Hook registries for rig-flow (prompt_context and pre_run).
//
// # MAINTAINER / AGENTS — config first, not Go
//
// Do NOT add behavior with `if task.State == "implementation"` (or any state name) in cmd/gt-agent.
// Do NOT shorten prompts, change bead queues, or tweak failure text in Go when YAML can do it.
//
// Configure per state in templates/rig-flow.yaml hooks:
//
//   - prompt_file + instructions     — system/task text (prompts/rig-flow/*.md)
//   - prompt_context                 — injected user blocks (e.g. implementation_queue)
//   - omit_orchestrator_context        — skip the generic "## Orchestrator context" appendix
//   - system_prompt_footer             — short per-state CMD/JSON reminder
//   - user_prompt_wrapper: none      — drop "Complete this step only:" prefix
//   - failure_prompt_context           — which prompt_context keys to repeat on validation/empty reply (not the full list)
//   - empty_response_suffix            — one line after empty LLM reply
//   - append_go_compile_context        — inject .go file snippets after failed go build/tidy (polecat repair)
//   - failure_hint, retry_hint_key, pre_run, on_timeout, state_timeout_seconds, post_artifact_success, cmd_guard, artifacts, …
//
// Add a new case to PromptContextBlock or RunPreRunHook only for a reusable named hook; reference it from YAML.
// Profile vars: {rig}/mayor/rig/.gastown/workflow-profile.json. See town/README.md § "FSM behavior belongs in YAML".
package orchestrator

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	rigpkg "github.com/steveyegge/gastown/internal/rig"
)

// PromptContextBlock returns injected user-prompt text for a rig-flow prompt_context hook name.
func PromptContextBlock(key, townRoot, rig string, v WorkflowValidation) string {
	switch key {
	case "planning_bead_bootstrap":
		return FormatPlanningBeadBootstrapBlock(townRoot, rig, v.ForActivePhase())
	case "implementation_queue":
		return FormatImplementationQueueBlock(townRoot, rig, v.ForActivePhase())
	case "implement_bead_context":
		return FormatImplementBeadContextBlock(townRoot, rig, v)
	case "project_setup_stack":
		return FormatProjectSetupStackBlock(v)
	case "missing_implement_files":
		return FormatMissingImplementFilesBlock(townRoot, rig, v)
	case "design_draft_context":
		return FormatDesignDraftContextBlock(townRoot, rig)
	case "spec_runtime_commands":
		return FormatSpecRuntimeCommandsBlock(townRoot, rig)
	case "spec_bundle_manifest":
		return FormatSpecBundleManifest(filepath.Join(townRoot, rig, "mayor", "rig"))
	case "phase_test_guards":
		return FormatPhaseTestGuards(townRoot, rig, v)
	case "test_plan_rework":
		return FormatTestPlanReworkBlock(townRoot, rig, v)
	case "coding_standards":
		return FormatCodingStandardsBlock(townRoot, rig, v)
	case "polecat_learnings":
		return FormatPolecatLearningsBlock(townRoot, rig, v)
	default:
		return ""
	}
}

const maxDesignDraftInjectBytes = 4096

func FormatSpecRuntimeCommandsBlock(townRoot, rig string) string {
	if rig == "" {
		return ""
	}
	specText := ReadRigSpecText(filepath.Join(townRoot, rig, "mayor", "rig"))
	if specText == "" {
		return ""
	}
	commands := specRuntimeLaunchCommands(specText)
	if len(commands) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## SPEC runtime launch commands — copy verbatim\n\n")
	b.WriteString("architecture.md must include each command below exactly as written in SPEC.md. Preserve `cd ... &&`, flags, and file paths; do not replace a launch command with a source path.\n\n")
	for _, command := range commands {
		b.WriteString("- `" + command + "`\n")
	}
	return b.String()
}

// FormatDesignDraftContextBlock injects the current architecture.md content
// into the prompt so the architect can build on prior work across turns.
func FormatDesignDraftContextBlock(townRoot, rig string) string {
	if rig == "" {
		return ""
	}
	archPath := filepath.Join(townRoot, rig, "mayor", "rig", "architecture.md")
	data, err := os.ReadFile(archPath)
	if err != nil || len(data) == 0 {
		return ""
	}
	content := string(data)
	if len(content) > maxDesignDraftInjectBytes {
		content = content[:maxDesignDraftInjectBytes] + "\n... (truncated)"
	}
	var b strings.Builder
	b.WriteString("## Existing architecture.md — amend in place\n\n")
	b.WriteString("This is a preview, not a replacement for the full document. FIRST read the complete architecture.md with `CMD: cat " + filepath.ToSlash(archPath) + "` before editing. Never reconstruct the document from this potentially truncated preview.\n\n")
	b.WriteString("Preserve the existing design and all completed-phase contracts. Address only the defects named in rework/validation feedback and any directly affected references using targeted `sed -i` or `patch` edits. Do not regenerate the document or change unrelated routes, symbols, paths, phase IDs, or scope. A successful in-place amendment in this attempt counts as a write; a full-file heredoc is NOT required. Then validate with `wc -c` and summarize what changed.\n\n")
	b.WriteString("```markdown\n")
	b.WriteString(content)
	b.WriteString("\n```\n")
	return b.String()
}

// FormatPhaseTestGuards injects test-environment rules based on required_files patterns.
// For example, Next.js test files (*.test.tsx) need a @jest-environment jsdom docblock
// because next/jest's createJestConfig may override testEnvironment.
func FormatPhaseTestGuards(townRoot, rig string, v WorkflowValidation) string {
	scoped := v.ForActivePhase()
	files := scoped.RequiredFiles
	if len(files) == 0 {
		files = v.UnionRequiredFiles()
	}
	var hasJSDOMTest bool
	var hasGoTest bool
	var hasPythonTest bool
	var hasFrontendSource bool
	var hasSSE bool
	var hasTypeScriptTest bool
	for _, f := range files {
		lower := strings.ToLower(filepath.ToSlash(strings.TrimSpace(f)))
		if strings.HasSuffix(lower, ".test.tsx") || strings.HasSuffix(lower, ".test.ts") {
			if !strings.HasPrefix(lower, "e2e/") && !strings.HasPrefix(lower, "playwright/") && !strings.HasPrefix(lower, "cypress/") &&
				!strings.Contains(lower, "/e2e/") && !strings.Contains(lower, "/playwright/") && !strings.Contains(lower, "/cypress/") {
				hasJSDOMTest = true
			}
		}
		if strings.HasSuffix(lower, "_test.go") {
			hasGoTest = true
		}
		if strings.HasSuffix(lower, "_test.py") || strings.HasSuffix(lower, "test_.py") {
			hasPythonTest = true
		}
		if strings.HasSuffix(lower, ".tsx") || strings.HasSuffix(lower, ".jsx") ||
			strings.HasSuffix(lower, "/package.json") || lower == "package.json" {
			if !strings.HasPrefix(lower, "e2e/") && !strings.HasPrefix(lower, "playwright/") && !strings.HasPrefix(lower, "cypress/") &&
				!strings.Contains(lower, "/e2e/") && !strings.Contains(lower, "/playwright/") && !strings.Contains(lower, "/cypress/") {
				hasFrontendSource = true
			}
		}
		// Detect SSE/EventSource usage — frontend files that import or use EventSource
		if strings.HasSuffix(lower, ".tsx") || strings.HasSuffix(lower, ".ts") || strings.HasSuffix(lower, ".jsx") || strings.HasSuffix(lower, ".js") {
			if !strings.HasPrefix(lower, "e2e/") && !strings.HasPrefix(lower, "playwright/") && !strings.HasPrefix(lower, "cypress/") &&
				!strings.Contains(lower, "/e2e/") && !strings.Contains(lower, "/playwright/") && !strings.Contains(lower, "/cypress/") {
				// Could do a deeper scan for "EventSource" but presence of frontend source is sufficient signal
				hasSSE = true
			}
		}
		// Detect TypeScript test files for comprehensive stack guidance
		if strings.HasSuffix(lower, ".test.tsx") || strings.HasSuffix(lower, ".test.ts") ||
			strings.HasSuffix(lower, ".spec.tsx") || strings.HasSuffix(lower, ".spec.ts") {
			if !strings.HasPrefix(lower, "e2e/") && !strings.HasPrefix(lower, "playwright/") && !strings.HasPrefix(lower, "cypress/") &&
				!strings.Contains(lower, "/e2e/") && !strings.Contains(lower, "/playwright/") && !strings.Contains(lower, "/cypress/") {
				hasTypeScriptTest = true
			}
		}
	}
	// Trigger jsdom guard when frontend source files exist (test files are implementation artifacts, not listed in required_files).
	if hasFrontendSource {
		hasJSDOMTest = true
	}
	if !hasJSDOMTest && !hasGoTest && !hasPythonTest && !hasTypeScriptTest {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Test file conventions\n\n")
	if hasJSDOMTest {
		b.WriteString("- **Next.js test files (`*.test.tsx`, `*.test.ts`):** Add `// @jest-environment jsdom` as the first line of every test file. `next/jest`'s `createJestConfig` may override `testEnvironment` to `node`, causing `document is not defined` errors. The docblock forces jsdom per-file.\n")
	}
	if hasSSE {
		b.WriteString("- **SSE/EventSource components:** Add a Jest polyfill for `EventSource` in `jest.setup.ts` (or per test file) — jsdom does not provide it. Example:\n  ```ts\n  global.EventSource = class EventSource { constructor(url: string) { this.url = url; } close() {} onmessage: ((ev: MessageEvent) => void) | null = null; url: string; };\n  ```\n  Without this, tests rendering SSE components fail with `ReferenceError: EventSource is not defined`.\n")
	}
	if hasGoTest {
		b.WriteString("- **Go test files (`*_test.go`):** Use `package pkg_test` (external test package) for black-box tests. Import `testing` and use `t *testing.T` parameter. Run `go test -count=1 ./...` from the layout root.\n")
	}
	if hasPythonTest {
		b.WriteString("- **Python test files (`test_*.py`, `*_test.py`):** Use `unittest.TestCase` or `pytest` functions. Run `python3 -m pytest path/to/test_file.py -v` from the layout root.\n")
	}
	if hasTypeScriptTest {
		b.WriteString("- **TypeScript/Next.js test stack requirements:**\n")
		b.WriteString("  - **tsconfig.json:** Add `\"isolatedModules\": true` to compilerOptions. Without this, `ts-jest` emits `TS151002` warning and module resolution can fail.\n")
		b.WriteString("  - **Install dev deps:** `@types/jest`, `ts-jest` (or use `babel-jest` with `@babel/preset-typescript`), `identity-obj-proxy` for CSS modules.\n")
		b.WriteString("  - **jest.config.js:** Use `babel-jest` (not `ts-jest`) for faster transforms. Set `transformIgnorePatterns: ['/node_modules/(?!(recharts|@recharts)/)']` for ESM packages. Add `haste: { throwOnModuleCollision: false }` to silence naming collisions between `package.json` and `src/package.json`.\n")
		b.WriteString("  - **babel.config.js:** Use `@babel/preset-env` with `targets: { node: 'current' }`, `@babel/preset-react` with `runtime: 'automatic'`, `@babel/preset-typescript`. Add `@babel/preset-env` for ESM transpilation.\n")
		b.WriteString("  - **Install dev deps:** `@types/jest`, `@types/react`, `@types/react-dom`, `@babel/preset-env`, `@babel/preset-react`, `@babel/preset-typescript`, `babel-jest`, `identity-obj-proxy`, `jest-environment-jsdom`, `ts-jest` (optional, if not using babel-jest).\n")
		b.WriteString("  - **Test file imports:** Import components from `../components/Component` (relative to test file), NOT `../src/components/Component`. Test files live in `src/__tests__/`.\n")
		b.WriteString("  - **Component props:** Always pass required props in tests (e.g., `<PriceFlash priceChange={0} />`). TypeScript enforces this.\n")
		b.WriteString("  - **Jest setup:** Create `jest.setup.ts` with `@testing-library/jest-dom` import and any polyfills (EventSource, etc.). Reference it in `jest.config.js` via `setupFilesAfterLoad`.\n")
		b.WriteString("  - **Run command:** From the rig root (`{{rig}}/mayor/rig/`), run `npm install --ignore-scripts`, then `cd {{layout_root}} && npx jest --no-cache`.\n")
	}
	if hasGoTest {
		b.WriteString("- **Go test files (`*_test.go`):** Use `package pkg_test` (external test package) for black-box tests. Import `testing` and use `t *testing.T` parameter. Run `go test -count=1 ./...` from the layout root.\n")
	}
	if hasPythonTest {
		b.WriteString("- **Python test files (`test_*.py`, `*_test.py`):** Use `unittest.TestCase` or `pytest` functions. Run `python3 -m pytest path/to/test_file.py -v` from the layout root.\n")
	}
	return b.String()
}
func PromptContextBlocks(keys []string, townRoot, rig string, v WorkflowValidation) []string {
	var out []string
	for _, key := range keys {
		if b := PromptContextBlock(key, townRoot, rig, v); b != "" {
			out = append(out, b)
		}
	}
	return out
}

// RunPreRunHook runs a named pre_run step from rig-flow.yaml hooks.pre_run.
// Returns a log line for stdout when the hook did work (may be empty).
func RunPreRunHook(step, townRoot, rig string, v WorkflowValidation) (string, error) {
	switch step {
	case "bootstrap_implement_beads", "bootstrap_planning_beads": // legacy alias
		created, err := EnsurePlanningImplementBeads(townRoot, rig, v)
		if err != nil {
			return "", err
		}
		if len(created) > 0 {
			return fmt.Sprintf("auto-created implement beads: %s", joinStrings(created, ", ")), nil
		}
	case "enforce_implement_bead_queue":
		var logParts []string
		dupes, err := PruneDuplicateImplementBeads(townRoot, rig, v)
		if err != nil {
			return "", err
		}
		if len(dupes) > 0 {
			logParts = append(logParts, "deduped open: "+joinStrings(dupes, ", "))
		}
		closedDupes, err := PruneDuplicateClosedImplementBeads(townRoot, rig, v)
		if err != nil {
			return "", err
		}
		if len(closedDupes) > 0 {
			logParts = append(logParts, "deduped closed: "+joinStrings(closedDupes, ", "))
		}
		deleted, err := PruneExtraImplementBeads(townRoot, rig, v)
		if err != nil {
			return "", err
		}
		if len(deleted) > 0 {
			logParts = append(logParts, "pruned extras: "+joinStrings(deleted, ", "))
		}
		promoted, reopened, err := PromoteImplementQueueHead(townRoot, rig, v)
		if err != nil {
			return "", err
		}
		if len(reopened) > 0 {
			logParts = append(logParts, "single in_progress: reopened "+joinStrings(reopened, ", "))
		}
		if promoted != "" {
			logParts = append(logParts, "promoted queue head: "+promoted)
		}
		if len(logParts) > 0 {
			return "implement bead queue: " + joinStrings(logParts, "; "), nil
		}
	case "repair_planning_beads":
		syncV := ValidationForPlanningSync(townRoot, rig, v)
		logLine, err := RepairPlanningBeadSet(townRoot, rig, syncV)
		if err != nil {
			return "", err
		}
		if logLine != "" {
			return "planning bead repair: " + logLine, nil
		}
	case "sync_planning_artifacts":
		syncV := ValidationForPlanningSync(townRoot, rig, v)
		logLine, err := SyncPlanningArtifacts(townRoot, rig, syncV, false)
		if err != nil {
			return "", err
		}
		if logLine != "" {
			return "planning sync: " + logLine, nil
		}
	case "refresh_plan_md_if_stale":
		syncV := ValidationForPlanningSync(townRoot, rig, v)
		if !PlanningPlanMDNeedsRefresh(townRoot, rig, syncV) {
			return "", nil
		}
		forcePlan := RequiresExactImplementPaths(syncV)
		logLine, err := SyncPlanningArtifacts(townRoot, rig, syncV, forcePlan)
		if err != nil {
			return "", err
		}
		if logLine != "" {
			return "plan.md refresh: " + logLine, nil
		}
	case "refresh_codeindex":
		mayorRig := filepath.Join(townRoot, rig, "mayor", "rig")
		log, err := RefreshCodeindexIndex(mayorRig, v)
		if err != nil {
			return "", err
		}
		return log, nil
	case "ensure_http_implementation_config":
		return EnsureHTTPImplementationRigConfigLog(townRoot, rig, v)
	case "ensure_implement_smoke_ready":
		return EnsureImplementSmokeReadyLog(townRoot, rig, v)
	case "ensure_handler_phase_prerequisites":
		return EnsureHandlerPhasePrerequisitesLog(townRoot, rig, v)
	case "reopen_implement_beads", "reconcile_implement_beads":
		log, err := ReconcileImplementBeads(townRoot, rig, v)
		if err != nil {
			return "", err
		}
		if log != "" && log != "implement beads and required_files are consistent" {
			return "reconcile implement beads: " + log, nil
		}
	case "ensure_test_stack_ready":
		return EnsureTestStackReadyLog(townRoot, rig, v)
	case "ensure_python_runtime_deps":
		return EnsurePythonRuntimeDepsLog(townRoot, rig, v)
	case "ensure_playwright_config_ready":
		return EnsurePlaywrightConfigReady(townRoot, rig, v)
	case "ensure_go_mod_from_spec":
		logLine, err := EnsureGoModFromSpec(townRoot, rig, v)
		if err != nil {
			return "", err
		}
		return logLine, nil
	case "ensure_dolt_schema_health":
		if err := ensureDoltSchemaHealth(townRoot, rig); err != nil {
			return "", err
		}
	case "ensure_dolt_auto_commit":
		if err := ensureDoltAutoCommit(townRoot, rig); err != nil {
			return "", err
		}
	case "prune_stale_layout_files":
		return PruneStaleLayoutFilesLog(townRoot, rig, v)
	case "ensure_phase_boundary_isolation", "ensure_phase_isolation":
		return EnsurePhaseBoundaryIsolationLog(townRoot, rig, v)
	case "prune_rig_root_junk":
		mayorRig := filepath.Join(townRoot, rig, "mayor", "rig")
		return rigpkg.RemoveMayorRigAgentJunkLog(mayorRig)
	case "repair_project_git_ignores":
		return "", rigpkg.RepairMayorRigProjectIgnores(filepath.Join(townRoot, rig, "mayor", "rig"))
	case "reset_layout_pre_implementation":
		// Legacy town templates/tasks may still request this hook. Layout cleanup
		// belongs to rig creation/adoption, never a repeatable workflow step:
		// returning to design must not delete implementation or database files.
		return "preserving existing implementation; layout cleanup only runs during rig creation/adoption", nil
	case "close_project_setup_beads":
		closed, err := CloseProjectSetupBeads(townRoot, rig, v)
		if err != nil {
			return "", err
		}
		if len(closed) > 0 {
			return "closed project_setup beads: " + joinStrings(closed, ", "), nil
		}
	}
	return "", nil
}

func EnsureTestStackReadyLog(townRoot, rig string, v WorkflowValidation) (string, error) {
	scoped := v.ForActivePhase()
	files := scoped.RequiredFiles
	if len(files) == 0 {
		files = v.UnionRequiredFiles()
	}
	hasFrontend := false
	hasTypeScriptTest := false
	for _, f := range files {
		lower := strings.ToLower(filepath.ToSlash(strings.TrimSpace(f)))
		if strings.HasSuffix(lower, ".tsx") || strings.HasSuffix(lower, ".jsx") ||
			strings.HasSuffix(lower, "/package.json") || lower == "package.json" {
			if !strings.HasPrefix(lower, "e2e/") && !strings.HasPrefix(lower, "playwright/") && !strings.HasPrefix(lower, "cypress/") &&
				!strings.Contains(lower, "/e2e/") && !strings.Contains(lower, "/playwright/") && !strings.Contains(lower, "/cypress/") {
				hasFrontend = true
			}
		}
		if strings.HasSuffix(lower, ".test.tsx") || strings.HasSuffix(lower, ".test.ts") ||
			strings.HasSuffix(lower, ".spec.tsx") || strings.HasSuffix(lower, ".spec.ts") {
			if !strings.HasPrefix(lower, "e2e/") && !strings.HasPrefix(lower, "playwright/") && !strings.HasPrefix(lower, "cypress/") &&
				!strings.Contains(lower, "/e2e/") && !strings.Contains(lower, "/playwright/") && !strings.Contains(lower, "/cypress/") {
				hasTypeScriptTest = true
			}
		}
	}
	if !hasFrontend && !hasTypeScriptTest {
		return "", nil
	}

	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	layout := strings.Trim(filepath.ToSlash(strings.TrimSpace(v.LayoutRoot)), "/")
	if layout == "" {
		return "", nil
	}
	layoutDir := filepath.Join(rigDir, layout)

	var actions []string

	// Check tsconfig.json for isolatedModules
	tsconfigPath := filepath.Join(layoutDir, "tsconfig.json")
	if data, err := os.ReadFile(tsconfigPath); err == nil {
		var cfg map[string]interface{}
		if json.Unmarshal(data, &cfg) == nil {
			if co, ok := cfg["compilerOptions"].(map[string]interface{}); ok {
				if _, ok := co["isolatedModules"]; !ok {
					co["isolatedModules"] = true
					cfg["compilerOptions"] = co
					newData, _ := json.MarshalIndent(cfg, "", "  ")
					os.WriteFile(tsconfigPath, newData, 0644)
					actions = append(actions, "tsconfig.json: added isolatedModules=true")
				}
			}
		}
	}

	// Check jest.config.js for haste collision fix
	jestConfigPath := filepath.Join(layoutDir, "jest.config.js")
	if _, err := os.Stat(jestConfigPath); err == nil {
		data, _ := os.ReadFile(jestConfigPath)
		content := string(data)
		if !strings.Contains(content, "throwOnModuleCollision: false") && !strings.Contains(content, "throwOnModuleCollision") {
			content = strings.Replace(content, "};", `  haste: {
    forceNodeFilesystemAPI: true,
    throwOnModuleCollision: false,
  },
};`, 1)
			os.WriteFile(jestConfigPath, []byte(content), 0644)
			actions = append(actions, "jest.config.js: added haste collision fix")
		}
	}

	// Check babel.config.js for proper presets
	babelPath := filepath.Join(layoutDir, "babel.config.js")
	if _, err := os.Stat(babelPath); err == nil {
		data, _ := os.ReadFile(babelPath)
		content := string(data)
		updated := false
		if !strings.Contains(content, "@babel/preset-env") {
			content = strings.Replace(content, "presets: [", `presets: [
    ["@babel/preset-env", { targets: { node: "current" } }],`, 1)
			updated = true
		}
		if !strings.Contains(content, "@babel/preset-typescript") {
			content = strings.Replace(content, `"@babel/preset-react"`, `"@babel/preset-typescript", "@babel/preset-react"`, 1)
			updated = true
		}
		if updated {
			os.WriteFile(babelPath, []byte(content), 0644)
			actions = append(actions, "babel.config.js: added @babel/preset-env and @babel/preset-typescript")
		}
	}

	// Check jest.setup.ts for EventSource polyfill
	setupPath := filepath.Join(layoutDir, "jest.setup.ts")
	if _, err := os.Stat(setupPath); err == nil {
		data, _ := os.ReadFile(setupPath)
		content := string(data)
		if !strings.Contains(content, "EventSource") {
			content += "\n// Polyfill for EventSource in jsdom\nif (typeof global.EventSource === 'undefined') {\n  global.EventSource = class EventSource {\n    constructor(url) { this.url = url; }\n    close() {}\n    onmessage: ((ev: MessageEvent) => void) | null = null;\n    url: string;\n  };\n}"
			os.WriteFile(setupPath, []byte(content), 0644)
			actions = append(actions, "jest.setup.ts: added EventSource polyfill")
		}
	} else {
		content := "// Polyfill for EventSource in jsdom\nif (typeof global.EventSource === 'undefined') {\n  global.EventSource = class EventSource {\n    constructor(url) { this.url = url; }\n    close() {}\n    onmessage: ((ev: MessageEvent) => void) | null = null;\n    url: string;\n  };\n}\nimport \"@testing-library/jest-dom\";\n"
		os.WriteFile(setupPath, []byte(content), 0644)
		actions = append(actions, "jest.setup.ts: created with EventSource polyfill and @testing-library/jest-dom")
	}

	// Ensure jest.config.js references jest.setup.ts
	jestConfigPath = filepath.Join(layoutDir, "jest.config.js")
	if _, err := os.Stat(jestConfigPath); err == nil {
		data, _ := os.ReadFile(jestConfigPath)
		content := string(data)
		if !strings.Contains(content, "setupFilesAfterLoad") && !strings.Contains(content, "setupFilesAfterLoad") {
			content = strings.Replace(content, "};", `  setupFilesAfterLoad: ["<rootDir>/jest.setup.ts"],
};`, 1)
			os.WriteFile(jestConfigPath, []byte(content), 0644)
			actions = append(actions, "jest.config.js: added setupFilesAfterLoad")
		}
	}

	if len(actions) > 0 {
		return "test stack auto-fix: " + strings.Join(actions, "; "), nil
	}
	return "", nil
}

// EnsurePlaywrightConfigReady creates playwright.config.ts if e2e tests exist but config is missing.
// Scans the union of required files across all delivery phases so the config is created even when
// the e2e specs belong to a future phase (the common case while earlier phases are still active).
//
// The config is written to the layout root (e.g. <layout>/playwright.config.ts), because the rig's
// qa_verify_command typically runs `npm run e2e` from the layout root — Playwright resolves the
// config from the CWD upward, never into a child test/ directory. testDir points at the e2e dir.
func EnsurePlaywrightConfigReady(townRoot, rig string, v WorkflowValidation) (string, error) {
	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	layout := strings.Trim(filepath.ToSlash(strings.TrimSpace(v.LayoutRoot)), "/")
	if layout == "" {
		return "", nil
	}
	layoutDir := filepath.Join(rigDir, layout)

	// Detect the e2e spec dir relative to the layout root (e.g. "tests" for
	// "<layout>/tests/e2e/foo.spec.ts", "test" for "<layout>/test/e2e/...").
	testDirRel := ""
	e2eRel := ""
	testMatch := ""
	for _, f := range v.UnionRequiredFiles() {
		lower := strings.ToLower(filepath.ToSlash(strings.TrimSpace(f)))
		if !isPlaywrightSpecPath(lower) {
			continue
		}
		rel := lower
		if strings.HasPrefix(lower, layout+"/") {
			rel = strings.TrimPrefix(lower, layout+"/")
		}
		if isTopLevelE2ESpecPath(rel) {
			testDirRel = path.Dir(rel)
			if testDirRel == "." {
				e2eRel = "."
			} else {
				e2eRel = testDirRel
			}
			testMatch = path.Base(rel)
		} else if strings.HasPrefix(rel, "e2e/") {
			testDirRel = "."
			e2eRel = "e2e"
		} else if idx := strings.Index(rel, "/e2e/"); idx >= 0 {
			testDirRel = rel[:idx]
			e2eRel = testDirRel + "/e2e"
		} else {
			testDirRel = "test"
			e2eRel = "test/e2e"
		}
		break
	}

	// Docker/Playwright harness detection must happen before the existence
	// check: a model-authored config for a host-run rig carries a webServer
	// block that launches the app server INSIDE the Playwright container
	// (where e.g. Go isn't installed) — that config has to be repaired, not
	// respected.
	hasDockerPlaywright := false
	for _, p := range v.DeliveryPhases {
		if phaseShipsDockerPlaywright(&p) {
			hasDockerPlaywright = true
			break
		}
	}

	if testDirRel == "" {
		return "", nil
	}

	testDir := layoutDir
	if testDirRel != "." {
		testDir = filepath.Join(layoutDir, testDirRel)
	}

	pwConfigPath := filepath.Join(layoutDir, "playwright.config.ts")
	existingPath := ""
	existingContent := ""
	for _, p := range []string{
		pwConfigPath,
		filepath.Join(layoutDir, "playwright.config.js"),
		filepath.Join(testDir, "playwright.config.ts"),
		filepath.Join(testDir, "playwright.config.js"),
	} {
		if b, err := os.ReadFile(p); err == nil {
			existingPath = p
			existingContent = string(b)
			break
		}
	}

	if e2eRel == "" {
		e2eRel = testDirRel + "/e2e"
		if testDirRel == "." {
			e2eRel = "e2e"
		}
	}

	packageJSONPath := filepath.Join(testDir, "package.json")
	ensurePlaywrightPackageJSON(packageJSONPath)
	if hasDockerPlaywright {
		ensurePlaywrightComposeFastCopy(layoutDir)
	}

	// Determine baseURL from workflow profile or default to 8000
	port := v.DevServerPort
	if port <= 0 {
		port = 8000
	}

	// Choose the dev-server command generically for Go, Python, and Node rigs.
	serverCmd := DevServerCommand(layoutDir, v)

	if existingContent != "" {
		_, hasTestMatch := playwrightConfigTestMatchLine(existingContent, testMatch)
		hasWebServer := strings.Contains(existingContent, "webServer")
		needsTopLevelRepair := testMatch != "" && (!hasTestMatch ||
			(!hasDockerPlaywright && serverCmd != "" && !hasWebServer))
		needsDockerRepair := hasDockerPlaywright && (strings.Contains(existingContent, "webServer") ||
			(e2eRel == "e2e" && strings.Contains(existingContent, "testDir: './test/e2e'")) ||
			(strings.Contains(existingContent, "baseURL: 'http://localhost:") && !strings.Contains(existingContent, "BASE_URL") && !strings.Contains(existingContent, "host.docker.internal")) ||
			strings.Contains(existingContent, "reporter: 'html'") ||
			strings.Contains(existingContent, "retries: process.env.CI ? 2 : 0") || needsTopLevelRepair)
		if needsDockerRepair {
			log.Printf("[playwright-config] repairing %s for Docker Playwright harness (testDir=./%s, non-blocking reporter, BASE_URL)", existingPath, e2eRel)
			// Overwrite the offending config in place (it may live in the
			// test dir rather than the layout root).
			pwConfigPath = existingPath
		} else if needsTopLevelRepair {
			repaired := repairPlaywrightConfigForTopLevelSpec(existingContent, testMatch, serverCmd, port)
			if repaired != existingContent {
				if err := os.WriteFile(existingPath, []byte(repaired), 0644); err != nil {
					return "", err
				}
				log.Printf("[playwright-config] repaired %s: scoped discovery to %s", existingPath, testMatch)
			}
			return "", nil
		} else if !hasDockerPlaywright && strings.Contains(existingContent, "host.docker.internal") {
			return "", nil // reverse drift after a stack change; leave as-is
		} else {
			return "", nil // healthy existing config
		}
	}

	// Resolve '@playwright/test' from wherever it is installed: prefer the layout
	// root (matches "run from layout root" QA), else the test dir, so the config
	// loads even when node_modules lives in a subdir (e.g. finally's test/).
	pwImport := playwrightImport(layoutDir, testDir, testDirRel)

	baseURLExpr := fmt.Sprintf("'http://localhost:%d'", port)
	if hasDockerPlaywright {
		baseURLExpr = fmt.Sprintf("process.env.BASE_URL || 'http://host.docker.internal:%d'", port)
	}

	testMatchLine := ""
	if testMatch != "" {
		testMatchLine = fmt.Sprintf("  testMatch: '%s',\n", testMatch)
	}

	pwConfig := fmt.Sprintf(`import { defineConfig, devices } from %s;

export default defineConfig({
  testDir: './%s',
%s  timeout: 10000,
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: 0,
  workers: process.env.CI ? 1 : undefined,
  reporter: [['html', { open: 'never' }], ['list']],
  use: {
    baseURL: %s,
    trace: 'on-first-retry',
  },
  projects: [
    {
      name: 'chromium',
      use: { ...devices['Desktop Chrome'] },
    },
  ],
%s});
`, pwImport, e2eRel, testMatchLine, baseURLExpr, func() string {
		if hasDockerPlaywright {
			return ""
		}
		return webServerBlock(serverCmd, port)
	}())

	if err := os.WriteFile(pwConfigPath, []byte(pwConfig), 0644); err != nil {
		return "", err
	}

	if hasDockerPlaywright {
		ensureHarnessComposeFile(layoutDir)
	}

	// Install test dependencies if package.json exists
	if _, err := os.Stat(packageJSONPath); err == nil {
		cmd := exec.Command("npm", "install")
		cmd.Dir = testDir
		cmd.Env = append(os.Environ(), "CI=true")
		if out, err := cmd.CombinedOutput(); err != nil && !hasDockerPlaywright {
			return "", fmt.Errorf("npm install in test dir failed: %v: %s", err, string(out))
		}
	}

	return fmt.Sprintf("auto-created %s with baseURL http://localhost:%d", pwConfigPath, port), nil
}

// ensurePlaywrightPackageJSON repairs an existing empty or corrupt package.json
// in the Playwright test directory so npm/docker builds never fail with EJSONPARSE.
func ensurePlaywrightPackageJSON(packageJSONPath string) {
	b, err := os.ReadFile(packageJSONPath)
	if err != nil {
		return // only repair existing empty/corrupt package.json
	}
	if len(strings.TrimSpace(string(b))) > 0 && json.Valid(b) {
		return
	}
	content := fmt.Sprintf(`{
  "name": "playwright-tests",
  "version": "1.0.0",
  "description": "Playwright E2E tests",
  "scripts": {
    "test": "npx playwright test --project=chromium"
  },
  "devDependencies": {
    "@playwright/test": "%s"
  }
}
`, PlaywrightNPMVersion())
	if err := os.WriteFile(packageJSONPath, []byte(content), 0644); err == nil {
		log.Printf("[playwright-config] repaired empty/corrupt %s", packageJSONPath)
	}
}

// ensurePlaywrightComposeFastCopy repairs an existing docker-compose.yml that uses
// the slow/broken `cp -r /src/* /app/ ... && cp -r /src/.* /app/` pattern (where
// `/src/.*` in POSIX sh expands `/src/.` and `/src/..`, copying node_modules twice
// and copying `/` into the playwright-app volume).
func ensurePlaywrightComposeFastCopy(layoutDir string) {
	path := filepath.Join(layoutDir, "docker-compose.yml")
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	s := string(b)
	orig := s
	oldCopy := "cp -r /src/* /app/ 2>/dev/null || true && cp -r /src/.* /app/ 2>/dev/null || true"
	newCopy := "tar -C /src --exclude=./node_modules --exclude=./.git --exclude=./playwright-report --exclude=./test-results -cf - . | tar -C /app -xf -"
	s = strings.ReplaceAll(s, oldCopy, newCopy)
	s = strings.ReplaceAll(s, "      - playwright-app:/app\n", "")
	s = strings.ReplaceAll(s, "      - e2e-results:/app\n", "")
	s = strings.ReplaceAll(s, "\nvolumes:\n  playwright-app:\n", "\n")
	s = strings.ReplaceAll(s, "\nvolumes:\n  playwright-app:", "")
	s = strings.ReplaceAll(s, "\nvolumes:\n  e2e-results:\n", "\n")
	s = strings.ReplaceAll(s, "\nvolumes:\n  e2e-results:", "")
	if s != orig {
		if err := os.WriteFile(path, []byte(s), 0644); err == nil {
			log.Printf("[playwright-config] repaired %s to use fast tar copy without node_modules/dotglob hang", path)
		}
	}
}

// ensureHarnessComposeFile writes (or repairs) a test-harness-only
// docker-compose.yml at the layout root for Docker/Playwright rigs whose SPEC
// mandates the application runs on the HOST. The Playwright container uses
// network_mode:host so the generated config's http://localhost baseURL reaches
// the host server directly. An existing compose that BUILDS an application
// image contradicts such specs and is replaced; a compose already referencing
// the shared runner image is left untouched.
func ensureHarnessComposeFile(layoutDir string) {
	path := filepath.Join(layoutDir, "docker-compose.yml")
	existingBytes, err := os.ReadFile(path)
	if err == nil && strings.Contains(string(existingBytes), "playwright-go-test") {
		return // already canonical
	}
	compose := `# Test-harness ONLY — the application server runs on the HOST per SPEC.
# network_mode:host lets this container reach it at http://localhost:<port>.
services:
  playwright:
    image: playwright-go-test:latest
    user: "${DOCKER_UID:-1000}:${DOCKER_GID:-1000}"
    working_dir: /src
    network_mode: host
    environment:
      - CI=1
      - PLAYWRIGHT_HTML_OPEN=never
    volumes:
      - .:/src
    command: >
      /bin/sh -c "npm install --ignore-scripts && npx playwright test"
`
	if err := os.WriteFile(path, []byte(compose), 0644); err != nil {
		log.Printf("[harness-compose] write %s failed: %v", path, err)
		return
	}
	if len(existingBytes) > 0 {
		log.Printf("[harness-compose] replaced non-canonical %s (host-run rig must not build an app image)", path)
	} else {
		log.Printf("[harness-compose] created %s", path)
	}
}

// playwrightImport returns the module specifier for '@playwright/test' that
// resolves from the layout root. If the package is not installed there but is
// present in the test dir, a relative import is used so config loading works
// even when node_modules lives in a subdir.
func playwrightImport(layoutDir, testDir, testDirRel string) string {
	if hasPlaywrightPackage(layoutDir) {
		return "'@playwright/test'"
	}
	if hasPlaywrightPackage(testDir) && testDirRel != "." {
		return "'./" + strings.TrimPrefix(filepath.ToSlash(testDirRel), "./") + "/node_modules/@playwright/test'"
	}
	return "'@playwright/test'"
}

// hasPlaywrightPackage reports whether <dir>/node_modules/@playwright/test exists.
func hasPlaywrightPackage(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "@playwright", "test")); err == nil {
		return true
	}
	return false
}

// webServerBlock renders the webServer section of a generated playwright.config.ts.
// When no dev-server command can be derived the block is omitted and playwright
// relies on a server the agent started externally.
func webServerBlock(serverCmd string, port int) string {
	if serverCmd == "" {
		return ""
	}
	return fmt.Sprintf(`  webServer: {
    command: '%s',
    url: 'http://localhost:%d',
    reuseExistingServer: !process.env.CI,
    timeout: 120000,
  },
`, serverCmd, port)
}

// isPlaywrightSpecPath reports whether a layout-relative path is a Playwright
// e2e spec file: either under a conventional e2e/ dir or a top-level
// e2e.spec.ts/js/tsx beside non-Playwright sibling scripts.
func isPlaywrightSpecPath(path string) bool {
	if !(strings.HasSuffix(path, ".spec.ts") || strings.HasSuffix(path, ".spec.js") ||
		strings.HasSuffix(path, ".spec.tsx")) {
		return false
	}
	return isTopLevelE2ESpecPath(path) || strings.HasPrefix(path, "test/e2e/") ||
		strings.HasPrefix(path, "tests/e2e/") || strings.HasPrefix(path, "e2e/") ||
		strings.Contains(path, "/e2e/")
}

// isTopLevelE2ESpecPath reports whether path is e2e.spec.ts/js/tsx in any
// directory. These files need an explicit testMatch so Playwright does not
// collect unrelated *.spec.js siblings.
func isTopLevelE2ESpecPath(path string) bool {
	switch strings.ToLower(filepath.Base(strings.ToLower(path))) {
	case "e2e.spec.ts", "e2e.spec.js", "e2e.spec.tsx":
		return true
	default:
		return false
	}
}

// playwrightConfigTestMatchLine finds an explicit Playwright testMatch line and
// reports whether it covers specName. An empty specName means "any testMatch".
func playwrightConfigTestMatchLine(content, specName string) (int, bool) {
	for i, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "testMatch:") {
			continue
		}
		if specName == "" || strings.Contains(trimmed, specName) {
			return i, true
		}
		return i, false
	}
	return -1, false
}

// repairPlaywrightConfigForTopLevelSpec narrows an existing model-authored
// config in place so sibling *.spec.js scripts are not collected. It preserves
// CommonJS/ESM syntax and all custom browser launch options.
func repairPlaywrightConfigForTopLevelSpec(content, specName, serverCmd string, port int) string {
	lines := strings.Split(content, "\n")
	matchIdx, hasMatch := playwrightConfigTestMatchLine(content, specName)
	indent := "  "
	if idx := findPlaywrightTestDirLine(lines); idx >= 0 {
		line := lines[idx]
		indent = line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	}

	insertAt := -1
	if idx := findPlaywrightTestDirLine(lines); idx >= 0 {
		insertAt = idx + 1
	} else if matchIdx >= 0 {
		insertAt = matchIdx + 1
	} else {
		for i, line := range lines {
			if strings.Contains(line, "defineConfig({") {
				insertAt = i + 1
				break
			}
		}
	}
	if insertAt < 0 {
		insertAt = len(lines)
	}

	insert := make([]string, 0, 8)
	if matchIdx >= 0 {
		if !hasMatch {
			lines[matchIdx] = indent + "testMatch: '" + specName + "',"
		}
	} else {
		insert = append(insert, indent+"testMatch: '"+specName+"',")
	}
	if serverCmd != "" && !strings.Contains(content, "webServer") {
		block := strings.TrimSuffix(webServerBlock(serverCmd, port), "\n")
		for _, line := range strings.Split(block, "\n") {
			insert = append(insert, indent+strings.TrimLeft(line, " \t"))
		}
	}
	if len(insert) == 0 {
		return strings.Join(lines, "\n")
	}
	next := make([]string, 0, len(lines)+len(insert))
	next = append(next, lines[:insertAt]...)
	next = append(next, insert...)
	next = append(next, lines[insertAt:]...)
	return strings.Join(next, "\n")
}

func findPlaywrightTestDirLine(lines []string) int {
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "testDir:") {
			return i
		}
	}
	return -1
}

// FormatTestPlanReworkBlock injects rework guidance when the tester re-enters test_plan
// after a test_plan_review failure. It tells the tester to READ the existing TEST_PLAN.md
// and apply targeted EDIT fixes for the specific issues QA identified.
func FormatTestPlanReworkBlock(townRoot, rig string, v WorkflowValidation) string {
	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	testPlanPath := filepath.Join(rigDir, "TEST_PLAN.md")
	content := ""
	if data, err := os.ReadFile(testPlanPath); err == nil {
		content = string(data)
	}
	scoped := v.ForActivePhase()
	phase := scoped.ActivePhaseID()
	var b strings.Builder
	b.WriteString("## TEST_PLAN REWORK MODE\n\n")
	b.WriteString("You are re-entering **test_plan** after a **test_plan_review failure**.\n")
	b.WriteString("The existing `TEST_PLAN.md` is at `{{rig}}/mayor/rig/TEST_PLAN.md`.\n\n")
	b.WriteString("**CRITICAL: Do NOT regenerate the entire file with `cat > TEST_PLAN.md << 'EOF'`.**\n")
	b.WriteString("Instead:\n")
	b.WriteString("1. `cat {{rig}}/mayor/rig/TEST_PLAN.md` to read the current plan\n")
	b.WriteString("2. Use `EDIT: {{rig}}/mayor/rig/TEST_PLAN.md` with targeted fixes for the **specific issues QA cited**\n")
	b.WriteString("3. Only modify the sections QA flagged — do not rewrite other phases\n")
	b.WriteString("4. Verify with `wc -c TEST_PLAN.md` then JSON success\n\n")
	if content != "" {
		b.WriteString("## Current TEST_PLAN.md (for reference)\n\n")
		b.WriteString("```markdown\n")
		b.WriteString(content)
		b.WriteString("\n```\n\n")
	}
	// Determine test file pattern based on language/test runner
	var testFilePattern string
	if v.TestRunner == "go" || strings.Contains(strings.ToLower(v.QAVerifyCommand), "go test") {
		testFilePattern = "*_test.go"
	} else if v.TestRunner == "pytest" || strings.Contains(strings.ToLower(v.QAVerifyCommand), "pytest") {
		testFilePattern = "test_*.py or *_test.py"
	} else if strings.Contains(strings.ToLower(v.QAVerifyCommand), "npm test") || strings.Contains(strings.ToLower(v.QAVerifyCommand), "playwright") {
		testFilePattern = "*.spec.ts or *.test.ts"
	} else {
		testFilePattern = "*_test.*"
	}
	b.WriteString("**Common fixes needed for this phase** (`" + phase + "`):\n")
	b.WriteString("- Setup-only phases (no automated tests per qa_verify_command): OMIT entirely — no test file, no test entry\n")
	b.WriteString("- Test file must follow pattern: `" + testFilePattern + "` and MUST match a path in workflow-profile.json required_files\n")
	b.WriteString("- Every section MUST have a valid `Bead ID:` from `bd list --status=open`\n")
	b.WriteString("- Test file paths MUST match `required_files` in workflow-profile.json\n")
	b.WriteString("- Setup-only phases (verify = `echo 'verify ok...'`) must be OMITTED entirely\n")
	return b.String()
}

// FormatReviewRecoveryDossier assembles a complete diagnostic package for review_recovery
// so the Mayor (or auto-triage) has all needed evidence without running manual shell commands.
func FormatReviewRecoveryDossier(townRoot, rig string, v WorkflowValidation, rework *WorkflowRework) string {
	if rework == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Review Recovery Triage Dossier\n\n")
	b.WriteString(fmt.Sprintf("- Prior review state: **%s**\n", rework.FromState))
	b.WriteString(fmt.Sprintf("- Review outcome: **%s**\n", rework.Outcome))
	if rework.Summary != "" {
		b.WriteString(fmt.Sprintf("- Review findings summary:\n> %s\n\n", strings.ReplaceAll(strings.TrimSpace(rework.Summary), "\n", "\n> ")))
	}
	if rework.Feedback != "" {
		b.WriteString("### Prior Review Feedback Details\n")
		b.WriteString(truncateWorkflowText(rework.Feedback, 2048))
		b.WriteString("\n\n")
	}

	scoped := v.ForActivePhase()
	b.WriteString(fmt.Sprintf("### Active Delivery Phase: `%s`\n", scoped.ActivePhaseID()))
	if len(scoped.RequiredFiles) > 0 {
		b.WriteString(fmt.Sprintf("- Required files in phase: `%s`\n", strings.Join(scoped.RequiredFiles, "`, `")))
	}
	if scoped.QAVerifyCommand != "" {
		b.WriteString(fmt.Sprintf("- Phase verification command: `%s`\n", scoped.QAVerifyCommand))
	}
	b.WriteString("\n")

	rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
	if rework.FromState == "test_review" {
		testPlanPath := filepath.Join(rigDir, "TEST_PLAN.md")
		if data, err := os.ReadFile(testPlanPath); err == nil {
			content := string(data)
			phase := scoped.ActivePhaseID()
			var matchingLines []string
			for _, line := range strings.Split(content, "\n") {
				if strings.Contains(line, phase) || (strings.Contains(line, "|") && len(matchingLines) > 0 && len(matchingLines) < 15) {
					matchingLines = append(matchingLines, line)
				}
			}
			if len(matchingLines) > 0 {
				b.WriteString("### Authoritative TEST_PLAN.md excerpt for active phase:\n```markdown\n")
				b.WriteString(strings.Join(matchingLines, "\n"))
				b.WriteString("\n```\n\n")
			}
		}

		// Look for cited test files in summary or testRepairFiles
		for path := range rework.TestRepairFiles {
			fullPath := filepath.Join(rigDir, path)
			if data, err := os.ReadFile(fullPath); err == nil {
				lines := strings.Split(string(data), "\n")
				if len(lines) > 200 {
					lines = lines[:200]
				}
				b.WriteString(fmt.Sprintf("### Current contents of rejected file `%s`:\n```go\n", path))
				b.WriteString(strings.Join(lines, "\n"))
				b.WriteString("\n```\n\n")
			}
		}
	}

	b.WriteString("### Instructions for Mayor\n")
	b.WriteString("All necessary evidence and artifacts are pre-assembled above. Select the responsible rework owner from the allowed outcomes:\n")
	b.WriteString("- `implementation_rework`: code or test implementation defect with an existing owner (Polecat)\n")
	b.WriteString("- `tester_rework`: TEST_PLAN.md requirements or bead mapping are wrong (Tester)\n")
	b.WriteString("- `planner_rework`: plan.md, beads, or phase scope drifted from contract (Planner)\n")
	b.WriteString("- `architect_rework`: SPEC/architecture contract contradiction (Architect)\n")
	b.WriteString("- `pause`: ONLY if there is an unresolvable contradiction between external requirements requiring human decision.\n")
	b.WriteString("Do NOT pause due to command execution or inspection difficulties.\n")

	return b.String()
}

func joinStrings(ss []string, sep string) string {
	if len(ss) == 0 {
		return ""
	}
	out := ss[0]
	for i := 1; i < len(ss); i++ {
		out += sep + ss[i]
	}
	return out
}
