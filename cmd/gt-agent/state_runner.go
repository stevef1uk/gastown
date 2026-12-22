package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/agentenv"
	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/orchestrator"
	rigpkg "github.com/steveyegge/gastown/internal/rig"
)

func taskHooks(task *orchestrator.Task) orchestrator.StateHooks {
	if task == nil {
		return orchestrator.StateHooks{}
	}
	return task.Hooks
}

// cmdTracker accumulates per-attempt command outcomes for artifact validation.
type cmdTracker struct {
	startedAt                         time.Time
	designArchWritten                 bool
	hadCmdFailure                     bool
	hadExpectedFailure                bool
	verifyOK                          bool
	beadCreateOK                      bool
	beadDeleteOK                      bool
	beadCloseOK                       bool
	listOpenOK                        bool
	didDelete                         bool
	bdListClosedOK                    bool
	unittestOK                        bool
	qaSmokeOK                         bool
	qaFilesRead                       bool
	testPlanWriteOK                   bool
	activeBead                        string
	activeBeadPath                    string
	lastVerifyOutput                  string
	lastExitCode                      *int
	bdInfraFailed                     bool
	noDiskRejects                     int
	openBeadRejects                   int
	consecutiveNonTerminalJSONRejects int
	NonTerminalJSONRejectThreshold    int
	noOpFailureRejects                int
}

type stateRunner struct {
	completionRejections              completionRejectionProgress
	initialPlanContent                []byte
	task                              *orchestrator.Task
	townRoot                          string
	rig                               string
	hooks                             orchestrator.StateHooks
	v                                 orchestrator.WorkflowValidation
	promptVars                        map[string]string
	track                             *cmdTracker
	servers                           *devServerTracker
	rewrittenQAVerifyCommands         map[string]string
	qaProgress                        *QAReviewProgress       // qa_review only; persisted across gt-agent restarts
	implProgress                      *ImplementationProgress // implementation: per-bead verify/close across restarts
	attemptFixWork                    bool                    // implementation: true after successful EDIT/WRITE, verify, or bd update/close this attempt
	attemptEditSearchMiss             bool                    // implementation: EDIT failed SEARCH-not-found this attempt (auto-READ may have run)
	turnResponse                      string                  // current LLM turn (for fenced-code vs native-tool guards)
	turnHadSuccessfulNative           bool                    // true after a successful WRITE/EDIT this turn
	consecutiveCmdTimeouts            int                     // consecutive command timeout counter for auto-warrant
	consecutiveNonTerminalJSONRejects int
	NonTerminalJSONRejectThreshold    int
}

func (r *stateRunner) qaReworkWriteScope() *orchestrator.ImplementWriteScope {
	if r == nil || r.task == nil || r.task.PendingRework == nil {
		return nil
	}
	pr := r.task.PendingRework
	reworkText := pr.Summary
	if _, ok := orchestrator.ParseQAFailureReport(pr.Summary); !ok {
		reworkText = orchestrator.CombineQAReworkText(pr.Summary, pr.Feedback)
	}
	sc := orchestrator.QAReworkWriteScopeFromTransition(r.townRoot, r.rig, pr.FromState, r.task.State, reworkText)
	if !sc.QAReworkFromQAReview {
		return nil
	}
	return &sc
}

func newStateRunner(task *orchestrator.Task, townRoot, rig string) *stateRunner {
	v := taskValidation(townRoot, task).ForActivePhase()
	vars := map[string]string{"rig": rig}
	for k, val := range v.PromptVars() {
		vars[k] = val
	}
	if townRoot != "" && rig != "" {
		vars["qa_runtime_smoke_block"] = orchestrator.RigFlowQARuntimeSmokeBlock(townRoot, rig, v)
	}
	if rig != "" {
		for _, key := range []string{"unittest_command_hint", "phase_qa_verify_command"} {
			if cmd, ok := vars[key]; ok {
				vars[key] = stripVerifyRigPrefix(cmd, rig)
			}
		}
	}
	// Reuse a completed write on a plain retry, but never let a prior design
	// satisfy a new rework request before the requested amendment is made.
	designArchWritten := false
	if task.Variables != nil && task.PendingRework == nil {
		if val, ok := task.Variables["designArchWritten"]; ok && val == "true" {
			designArchWritten = true
		}
	}
	r := &stateRunner{
		task:       task,
		townRoot:   townRoot,
		rig:        rig,
		hooks:      taskHooks(task),
		v:          v,
		promptVars: vars,
		track:      &cmdTracker{startedAt: time.Now(), designArchWritten: designArchWritten},
		servers:    newDevServerTracker(),
	}
	if task.PendingRework != nil {
		r.initialPlanContent, _ = os.ReadFile(filepath.Join(rigMayorRigDir(townRoot, rig), "plan.md"))
	}
	if task.State == "implementation" {
		r.backfillCodeCache()
	}
	return r
}

func (r *stateRunner) maxTurns() int {
	return r.hooks.EffectiveMaxCmdTurns()
}

func (r *stateRunner) runPreRun() error {
	for _, step := range r.hooks.PreRun {
		orchestratedPrintf("[gt-agent] pre_run_step starting: %s\n", step)
		if step == "repair_requirements" {
			maybeRepairWorkflowRequirements(r.townRoot, r.rig, r.v)
			orchestratedPrintf("[gt-agent] pre_run_step done: %s\n", step)
			continue
		}
		logLine, err := orchestrator.RunPreRunHook(step, r.townRoot, r.rig, r.v)
		if err != nil {
			orchestratedFprintfStderr("[gt-agent] pre_run %s: %v\n", step, err)
			orchestratedPrintf("[gt-agent] pre_run_step done (err): %s\n", step)
			return fmt.Errorf("pre_run %s failed: %w", step, err)
		}
		if logLine != "" {
			orchestratedPrintf("[gt-agent] %s: %s\n", step, logLine)
		}
		orchestratedPrintf("[gt-agent] pre_run_step done: %s\n", step)
	}
	return nil
}

func (r *stateRunner) promptContextBlocks() []string {
	blocks := orchestrator.PromptContextBlocks(r.hooks.PromptContext, r.townRoot, r.rig, r.v)
	if r.task != nil && r.task.State == "review_recovery" && r.task.PendingRework != nil {
		if dossier := orchestrator.FormatReviewRecoveryDossier(r.townRoot, r.rig, r.v, r.task.PendingRework); dossier != "" {
			blocks = append(blocks, dossier)
		}
	}
	return blocks
}

func (r *stateRunner) failurePromptContextBlocks() []string {
	keys := r.hooks.FailurePromptContext
	if len(keys) == 0 {
		return r.promptContextBlocks()
	}
	return orchestrator.PromptContextBlocks(keys, r.townRoot, r.rig, r.v)
}

func (r *stateRunner) artifactFailureFeedback(err error) string {
	msg := "Validation failed: " + err.Error() + " Do NOT send JSON success — fix the file with CMD: or WRITE: lines, then send JSON."
	if extra := r.implementationArtifactFailureExtra(err); extra != "" {
		msg += "\n\n" + extra
	}
	if h := r.failureHint(); h != "" {
		msg += ". " + h
	}
	for _, block := range r.failurePromptContextBlocks() {
		msg += "\n\n" + block
	}
	return msg
}

func (r *stateRunner) implementationArtifactFailureExtra(err error) string {
	if r.hooks.Artifacts != "implementation" || err == nil {
		return ""
	}
	em := err.Error()
	var b strings.Builder
	if strings.Contains(em, "failed commands") || strings.Contains(em, "placeholder") {
		b.WriteString("Do not use template placeholders (`<identified-bead-id>`, `BEAD_ID`, etc.). Copy bead IDs exactly from `bd list` output.\n")
	}
	if strings.Contains(em, "open implement bead(s) remain") {
		rigDir := rigMayorRigDir(r.townRoot, r.rig)
		if issues := orchestrator.AuditRequiredImplementFiles(rigDir, r.v.ForActivePhase()); len(issues) > 0 {
			b.WriteString("Missing or stubbed on disk (write files before `bd close`):\n")
			for _, issue := range issues {
				b.WriteString("- ")
				b.WriteString(issue)
				b.WriteString("\n")
			}
		}
		if next, nerr := orchestrator.NextOpenImplementBead(r.townRoot, r.rig, r.v); nerr == nil && next != nil && next.ID != "" {
			path := orchestrator.ImplementBeadPathForID(r.townRoot, r.rig, next.ID, r.v)
			b.WriteString(fmt.Sprintf("\n**Next bead:** %s (`%s`)\n", next.ID, path))
			b.WriteString(fmt.Sprintf("`CMD: export BEADS_DIR=$GT_ROOT/%s/.beads && cd %s/mayor/rig && bd update %s --status=in_progress`\n", r.rig, r.rig, next.ID))
			if r.implProgress != nil && r.implProgress.done(implVerifyKey(next.ID)) {
				b.WriteString(fmt.Sprintf("`CMD: export BEADS_DIR=$GT_ROOT/%s/.beads && cd %s/mayor/rig && bd close %s`\n", r.rig, r.rig, next.ID))
			}
		}
	}
	if strings.Contains(em, "runtime smoke") || strings.Contains(em, "compile or runtime smoke failed") {
		reopened, _ := orchestrator.ReopenImplementationBeadsAfterSmokeFailure(r.townRoot, r.rig, r.v, err)
		if block := orchestrator.FormatImplementationSmokeFailureBlock(r.townRoot, r.rig, r.v, err, reopened); block != "" {
			b.WriteString(block)
			b.WriteString("\n")
		}
	}
	next, nerr := orchestrator.NextOpenImplementBead(r.townRoot, r.rig, r.v)
	if nerr == nil && next == nil && (strings.Contains(em, "failed commands") || strings.Contains(em, "runtime smoke") || r.hasQAPendingRework()) {
		example := beadIDExample(r.townRoot, r.rig)
		b.WriteString("All implement beads are closed but work is not done. ")
		if r.hasQAPendingRework() {
			b.WriteString("Read **Prior step failed** / QA summary above. ")
		}
		b.WriteString("Run `bd list --status=closed`, pick the bead for the broken path (e.g. cmd/server or handlers), then:\n")
		b.WriteString("`bd update " + example + " --status=open` → EDIT:/WRITE: or CMD verify → `bd close " + example + "`.\n")
		b.WriteString("Do not send JSON success until verify is green.\n")
	}
	return strings.TrimSpace(b.String())
}

func (r *stateRunner) hasQAPendingRework() bool {
	return r.task != nil && r.task.PendingRework != nil &&
		(r.task.PendingRework.FromState == "qa_review" || r.task.PendingRework.FromState == "test_review")
}

func (r *stateRunner) truncationNudge() string {
	if nudge := orchestrator.SubstituteVars(strings.TrimSpace(r.hooks.TruncationNudge), r.promptVars); nudge != "" {
		return nudge
	}
	if r.task != nil && r.task.State == "implementation" {
		return "Your previous reply hit the output token limit and was cut off. Do NOT rewrite the whole file with WRITE: and do NOT narrate reasoning. Emit ONE small targeted EDIT: block (1-2 functions or methods, under 60 lines) in this turn, then apply remaining edits in follow-up turns."
	}
	return "Your previous reply hit the model output token limit and was cut off. Keep the next reply smaller: do not narrate reasoning, split large files across turns, and finish with a complete JSON outcome."
}

func (r *stateRunner) emptyResponseNudge() string {
	msg := "Empty reply."
	for _, block := range r.failurePromptContextBlocks() {
		msg += " " + block
	}
	if suffix := orchestrator.SubstituteVars(strings.TrimSpace(r.hooks.EmptyResponseSuffix), r.promptVars); suffix != "" {
		msg += " " + suffix
	} else if h := r.failureHint(); h != "" {
		msg += " " + h
	} else {
		msg += " Send CMD: lines only (no blank turns)."
	}
	if orchestrator.WorkflowUsesPython(r.v) {
		msg += " This is a Python project — use .venv/bin/python3, pytest, pip, uvicorn. No go/cmd/build."
	}
	if orchestrator.WorkflowUsesGo(r.v) {
		msg += " This is a Go project — use go test, go build, go mod tidy."
	}
	return msg
}

// reloadValidationIfPhaseChanged reloads r.v from the rig profile on disk when the
// active_phase_id has changed since this stateRunner was created. Returns true when a
// reload happened. This keeps path guards and prompt context in sync with phase rewinds.
func (r *stateRunner) reloadValidationIfPhaseChanged() bool {
	if r == nil || r.townRoot == "" || r.rig == "" || r.task == nil {
		return false
	}
	newV := taskValidation(r.townRoot, r.task).ForActivePhase()
	if newV.ActivePhaseID() == r.v.ActivePhaseID() {
		return false
	}
	r.v = newV
	// Reset stale bead tracking when the active phase changes, otherwise the polecat's
	// in-flight implement bead (activeBead/activeBeadPath) becomes invalid against the
	// new phase's bead lists, causing permanent WRITE rejections and infinite loops.
	r.track.activeBead = ""
	r.track.activeBeadPath = ""
	r.promptVars = map[string]string{"rig": r.rig}
	for k, val := range r.v.PromptVars() {
		r.promptVars[k] = val
	}
	r.promptVars["qa_runtime_smoke_block"] = orchestrator.RigFlowQARuntimeSmokeBlock(r.townRoot, r.rig, r.v)
	return true
}

func (r *stateRunner) runPerTurn() error {
	// The active delivery phase can change on disk between turns (e.g. final-phase
	// rewind after validation failure). Reload validation from workflow-profile.json
	// when that happens so guards, path checks, and prompt vars use the current phase.
	if r.reloadValidationIfPhaseChanged() {
		orchestratedPrintf("[gt-agent] reloaded workflow profile: active phase is now %s\n", r.v.ActivePhaseID())
	}
	for _, step := range r.hooks.PerTurn {
		if step == "repair_requirements" {
			maybeRepairWorkflowRequirements(r.townRoot, r.rig, r.v)
			continue
		}
		logLine, err := orchestrator.RunPreRunHook(step, r.townRoot, r.rig, r.v)
		if err != nil {
			orchestratedFprintfStderr("[gt-agent] per_turn %s: %v\n", step, err)
			return fmt.Errorf("per_turn %s failed: %w", step, err)
		}
		if logLine != "" {
			orchestratedPrintf("[gt-agent] %s: %s\n", step, logLine)
		}
	}
	return nil
}

func validateImplementationBeadOrder(townRoot, rig, cmd string, v orchestrator.WorkflowValidation) error {
	if len(v.RequiredFiles) == 0 {
		return nil
	}
	if !isBeadUpdateInProgressCommand(cmd) && !isBeadCloseCommand(cmd) {
		return nil
	}
	next, err := orchestrator.NextOpenImplementBead(townRoot, rig, v)
	if err != nil || next == nil || next.ID == "" {
		return nil
	}
	var id string
	if isBeadUpdateInProgressCommand(cmd) {
		id = extractBeadIDFromBdUpdate(cmd)
	} else {
		id = extractBeadIDFromBdClose(cmd)
	}
	if id == "" || id == next.ID {
		return nil
	}
	return fmt.Errorf("implement beads in profile order — next open bead is %s (%s); finish or bd close it before starting %s", next.ID, next.Title, id)
}

func (r *stateRunner) rejectScope() string {
	if s, ok := cmdGuardRejectScope[r.hooks.CmdGuard]; ok {
		return s
	}
	return "command scope"
}

func (r *stateRunner) validateCommand(cmd string) error {
	if fn, ok := cmdGuardHandlers[r.hooks.CmdGuard]; ok {
		return fn(r, cmd)
	}
	return nil
}

func (r *stateRunner) rewriteCommand(cmd string) string {
	original := cmd
	if stripped := stripOrchestratedShellBackticks(cmd); stripped != cmd {
		orchestratedPrintf("[gt-agent] stripped markdown backticks from command → %s\n", stripped)
		cmd = stripped
	}
	if fixed, ok := sanitizeOrchestratedShellCommand(cmd); ok {
		orchestratedPrintf("[gt-agent] trimmed glued prose/JSON from command → %s\n", fixed)
		cmd = fixed
	}
	if fixed, ok := normalizeGoCommandTypos(cmd); ok {
		orchestratedPrintf("[gt-agent] rewrote go command typo → %s\n", fixed)
		cmd = fixed
	}
	// Runtime smoke rewrite is for implementation/QA only — planner must not go run the server.
	if r.hooks.CmdGuard != "planning" && r.hooks.CmdGuard != "plan_review" && r.hooks.CmdGuard != "design" {
		if fixed, ok := normalizeGoDevServerSmokeCommand(cmd, r.townRoot, r.rig, r.v); ok {
			orchestratedPrintf("[gt-agent] rewrote dev-server smoke → %s\n", fixed)
			cmd = fixed
		}
	}
	if fixed, ok := cdPrefixMayorRig(cmd, r.rig); ok {
		orchestratedPrintf("[gt-agent] prepended cd mayor/rig: %s\n", fixed)
		cmd = fixed
	}
	if r.hooks.CmdGuard == "planning" {
		if fixed, ok := rewritePlanMDWCFromTownRoot(cmd, r.rig); ok {
			orchestratedPrintf("[gt-agent] rewrote plan.md wc path for rig dir: %s\n", fixed)
			cmd = fixed
		}
	}
	if r.hooks.CmdGuard == "qa" {
		if fixed, ok := rewriteQALayoutVerifyCommand(cmd, r.rig, r.v); ok {
			orchestratedPrintf("[gt-agent] rewrote QA layout verify cmd: %s\n", fixed)
			cmd = fixed
		}
		if fixed, ok := rewriteUnittestToWorkdirAtTownRoot(cmd, r.rig, r.townRoot, r.v); ok {
			orchestratedPrintf("[gt-agent] rewrote QA toolchain cmd for mayor/rig workdir: %s\n", fixed)
			cmd = fixed
		}
		if fixed, ok := rewriteQAMayorRigPrefix(cmd, r.rig); ok {
			orchestratedPrintf("[gt-agent] rewrote QA cmd for mayor/rig workdir: %s\n", fixed)
			cmd = fixed
		}
	}
	if orchestrator.WorkflowUsesDocker(r.v) {
		if fixed := orchestrator.NormalizeDockerCommand(cmd); fixed != cmd {
			orchestratedPrintf("[gt-agent] rewrote docker command typo → %s\n", fixed)
			cmd = fixed
		}
	}
	// Wrap host-run compose E2E commands with host server start/stop
	// Skip if this is a heredoc write (e.g. cat > <file> <<'EOF' ... EOF) — the
	// compose/E2E text inside is documentation being written to a file, not a
	// command to execute.
	if !(strings.Contains(cmd, "cat >") && strings.Contains(cmd, "<<")) {
		if fixed, ok := maybeWrapHostRunComposeE2E(cmd, r.townRoot, r.rig, r.v); ok {
			orchestratedPrintf("[gt-agent] wrapped host-run compose E2E with server bootstrap → %s\n", fixed)
			cmd = fixed
		}
	}
	for _, rw := range r.hooks.CmdRewrites {
		switch rw {
		case "rig_placeholders":
			if fixed, ok := rewriteOrchestratedRigPlaceholders(cmd, r.townRoot, r.rig); ok {
				orchestratedPrintf("[gt-agent] rewrote RIG placeholder paths → %s: %s\n", r.rig, fixed)
				cmd = fixed
			}
		case "spec_md_case":
			if fixed, ok := rewriteSpecMDPathCaseInsensitive(cmd); ok {
				cmd = fixed
			}
		case "plan_md_after_cd":
			if fixed, ok := rewritePlanMDPathAfterCD(cmd, r.rig); ok {
				orchestratedPrintf("[gt-agent] rewrote plan.md path after cd: %s\n", fixed)
				cmd = fixed
			}
		case "test_plan_md_after_cd":
			if fixed, ok := rewriteTestPlanMDPathAfterCD(cmd, r.rig); ok {
				orchestratedPrintf("[gt-agent] rewrote TEST_PLAN.md path after cd: %s\n", fixed)
				cmd = fixed
			}
		case "arch_md_after_cd":
			if fixed, ok := rewriteArchitectureMDPathAfterCD(cmd, r.rig); ok {
				orchestratedPrintf("[gt-agent] rewrote architecture.md path after cd: %s\n", fixed)
				cmd = fixed
			}
		case "spec_md_after_cd":
			if fixed, ok := rewriteSPECMDPathAfterCD(cmd, r.rig); ok {
				orchestratedPrintf("[gt-agent] rewrote SPEC.md path after cd: %s\n", fixed)
				cmd = fixed
			}
		case "plan_md_wc_dir":
			if fixed, ok := rewritePlanMDWCFromTownRoot(cmd, r.rig); ok {
				orchestratedPrintf("[gt-agent] rewrote plan.md wc path for rig dir: %s\n", fixed)
				cmd = fixed
			}
		case "backend_path_after_cd":
			if fixed, ok := rewriteBackendPathAfterCD(cmd, r.rig, r.v.LayoutRoot); ok {
				orchestratedPrintf("[gt-agent] rewrote layout path after cd: %s\n", fixed)
				cmd = fixed
			}
		case "unwrap_bash_lc":
			if unwrapped := agentenv.UnwrapBashLcSingleLine(cmd); unwrapped != cmd {
				orchestratedPrintf("[gt-agent] unwrapped bash -lc → %s\n", unwrapped)
				cmd = unwrapped
			}
		case "bd_list_implement_scope":
			if title := r.v.BeadTitleContains; title != "" {
				if fixed, ok := rewriteBdListImplementScope(cmd, title); ok {
					orchestratedPrintf("[gt-agent] scoped bd list to implement beads: %s\n", fixed)
					cmd = fixed
				}
			}
		case "unittest_workdir":
			if fixed, ok := rewriteUnittestToWorkdirAtTownRoot(cmd, r.rig, r.townRoot, r.v); ok {
				orchestratedPrintf("[gt-agent] rewrote verify/toolchain cmd for workdir: %s\n", fixed)
				cmd = fixed
			}
		case "bd_list_limit":
			if fixed, ok := rewriteBdListLimit(cmd); ok {
				cmd = fixed
			}
		case "bd_close_auto_commit":
			if fixed := rewriteBdCloseWithAutoCommit(cmd); fixed != cmd {
				orchestratedPrintf("[gt-agent] added --dolt-auto-commit=on to bd close\n")
				cmd = fixed
			}
		case "bd_strip_beads_dir":
			if fixed, ok := rewriteBdStripBeadsDir(cmd); ok {
				orchestratedPrintf("[gt-agent] stripped BEADS_DIR redirect from bd command\n")
				cmd = fixed
			}
		}
	}
	verifyMatches := isQATestCommandOK(original, r.v)
	if r.hooks.Track == "test_review" {
		verifyMatches = testReviewVerifyCommandMatches(original, r.v)
	}
	if cmd != original && verifyMatches {
		if r.rewrittenQAVerifyCommands == nil {
			r.rewrittenQAVerifyCommands = make(map[string]string)
		}
		r.rewrittenQAVerifyCommands[cmd] = r.v.ActivePhaseQAVerifyCommand()
	}
	return cmd
}

func (r *stateRunner) isQATestCommandOK(cmd string) bool {
	if isQATestCommandOK(cmd, r.v) {
		return true
	}
	return r.rewrittenVerifyCommandMatchesActivePhase(cmd)
}

// rewrittenVerifyCommandMatchesActivePhase credits a verify command that the
// runner itself rewrote for workdir or server bootstrap (registered in
// rewrittenQAVerifyCommands during rewriteCommand). The implementation track
// needs this too: without it a green rewritten verify never sets verifyOK and
// bd close loops forever on "run green verify before bd close".
func (r *stateRunner) rewrittenVerifyCommandMatchesActivePhase(cmd string) bool {
	verify, ok := r.rewrittenQAVerifyCommands[cmd]
	return ok && verify == r.v.ActivePhaseQAVerifyCommand()
}

func (r *stateRunner) isTestReviewVerifyCommandOK(cmd string) bool {
	if testReviewVerifyCommandMatches(cmd, r.v) {
		return true
	}
	verify, ok := r.rewrittenQAVerifyCommands[cmd]
	return ok && verify == r.v.ActivePhaseQAVerifyCommand()
}

func (r *stateRunner) autoInstallDepsAndRetry(verifyCmd, workDir, sessionName string, cmdEnv []string, combined *strings.Builder) ([]byte, error) {
	rigDir := rigMayorRigDir(r.townRoot, r.rig)
	reqRel := r.v.RequirementsFilePath()
	reqPath := filepath.Join(rigDir, reqRel)
	if reqRel == "" {
		out, err := r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
		return out, err
	}
	if _, err := os.Stat(reqPath); err != nil {
		orchestratedFprintfStderr("[gt-agent] cannot auto-install deps: %s missing: %v\n", reqRel, err)
		combined.WriteString(fmt.Sprintf("Auto-install deps skipped (%s missing)\n", reqRel))
		out, err := r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
		return out, err
	}
	venvDir := filepath.Join(rigDir, r.v.PythonVenvRelDir())
	venvPip := filepath.Join(venvDir, "bin", "pip")

	// Check if pip itself is broken (e.g. ModuleNotFoundError in pip internals).
	// If so, rebuild the venv before attempting to install requirements.
	pipCheckOut, _ := r.runShellCommand(venvPip+" --version", rigDir, sessionName, cmdEnv)
	if orchestrator.PipOutputIndicatesBrokenVenv(string(pipCheckOut)) {
		orchestratedPrintf("[gt-agent] pip is broken in %s — rebuilding venv\n", venvDir)
		rebuildLog, rebuilt := orchestrator.RecoverPythonVenvAndRetry(r.townRoot, r.rig, r.v, fmt.Errorf("pip broken"))
		if rebuilt {
			orchestratedPrintf("[gt-agent] venv rebuilt successfully: %s\n", rebuildLog)
			combined.WriteString("Python venv rebuilt (pip was broken)\n")
			venvPip = filepath.Join(venvDir, "bin", "pip")
		} else {
			orchestratedFprintfStderr("[gt-agent] venv rebuild failed: %s\n", rebuildLog)
		}
	}

	pipCmd := orchestrator.PipInstallRequirementsCmd(venvPip, reqPath)
	orchestratedPrintf("[gt-agent] auto-installing deps: %s\n", pipCmd)
	installOut, installErr := r.runShellCommand(pipCmd, rigDir, sessionName, cmdEnv)
	if installErr != nil {
		orchestratedFprintfStderr("[gt-agent] auto-install deps failed: %v\n%s\n", installErr, string(installOut))
		combined.WriteString(fmt.Sprintf("Auto-install deps failed: %v\n%s\n", installErr, string(installOut)))
	}
	out, err := r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
	return out, err
}

func (r *stateRunner) goModTidyAndRetry(verifyCmd, workDir, sessionName string, cmdEnv []string, combined *strings.Builder) ([]byte, error) {
	rigDir := rigMayorRigDir(r.townRoot, r.rig)
	layout := strings.Trim(strings.TrimSpace(r.v.LayoutRoot), "/")
	tidyDir := rigDir
	goModDir := rigDir
	if layout != "" && layout != "." {
		goModDir = filepath.Join(rigDir, layout)
	}
	if _, err := os.Stat(filepath.Join(goModDir, "go.mod")); err != nil {
		out, err := r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
		return out, err
	}
	tidyCmd := "cd " + goModDir + " && go mod tidy"
	orchestratedPrintf("[gt-agent] auto-running go mod tidy: %s\n", tidyCmd)
	tidyOut, tidyErr := r.runShellCommand(tidyCmd, tidyDir, sessionName, cmdEnv)
	if tidyErr != nil {
		orchestratedFprintfStderr("[gt-agent] go mod tidy failed: %v\n%s\n", tidyErr, string(tidyOut))
		combined.WriteString(fmt.Sprintf("go mod tidy failed: %v\n%s\n", tidyErr, string(tidyOut)))
	}
	out, err := r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
	return out, err
}

func (r *stateRunner) repairPipBeforeRun(cmd string) {
	if !r.hooks.PipRepairBeforeRun {
		return
	}
	if reqRel := agentenv.RequirementsPathFromPipInstall(cmd); reqRel != "" {
		reqPath := filepath.Join(rigMayorRigDir(r.townRoot, r.rig), reqRel)
		if changed, err := agentenv.RepairRequirementsFile(reqPath); err != nil {
			orchestratedFprintfStderr("[gt-agent] requirements repair: %v\n", err)
		} else if changed {
			orchestratedPrintf("[gt-agent] repaired shell lines in %s\n", reqRel)
		}
	}
}

func (r *stateRunner) commandEnv(base []string) []string {
	env := agentenv.WithPython3(agentenv.EnsurePATH(base))
	if r.rig == "" || r.townRoot == "" {
		return env
	}
	workDir := rigMayorRigDir(r.townRoot, r.rig)
	if r.hooks.Env.BeadsDir {
		beadsDir := config.ResolveBeadsDirForRig(r.townRoot, r.rig)
		env = withEnvKey(env, "BEADS_DIR", beadsDir)
	}
	if r.v.UsesPythonVenv() {
		env = r.applyPythonVenvEnv(env, workDir)
	}
	return env
}

func (r *stateRunner) applyPythonVenvEnv(env []string, workDir string) []string {
	venvRel := r.v.PythonVenvRelDir()
	switch strings.ToLower(strings.TrimSpace(r.hooks.Env.PythonVenv)) {
	case "create":
		return r.ensureRigVenvEnv(env, workDir, venvRel)
	case "activate":
		if r.hooks.Env.PythonPATH {
			for _, d := range orchestrator.PythonPathDirs(workDir, r.v.LayoutRoot) {
				env = prependEnvPath(env, "PYTHONPATH", d)
			}
		}
		venvPy := agentenv.VenvPython(workDir, venvRel)
		if !isExecutablePath(venvPy) {
			orchestratedFprintfStderr("[gt-agent] venv %s missing at %s — creating (project_setup may have been skipped)\n", venvRel, rigMayorRigPath(r.rig))
			return r.ensureRigVenvEnv(env, workDir, venvRel)
		}
		return agentenv.ActivateRigVenvIfExists(env, workDir, venvRel)
	default:
		return env
	}
}

func (r *stateRunner) ensureRigVenvEnv(env []string, workDir, venvRel string) []string {
	env, _, created, venvErr := agentenv.WithRigVenv(env, workDir, venvRel)
	if venvErr != nil {
		orchestratedFprintfStderr("[gt-agent] venv %s: %v (using host python)\n", venvRel, venvErr)
		return env
	}
	if created {
		orchestratedPrintf("[gt-agent] created python venv at %s/%s\n", rigMayorRigPath(r.rig), venvRel)
		if err := rigpkg.EnsureGitignorePatterns(workDir); err != nil {
			orchestratedFprintfStderr("[gt-agent] gitignore: %v\n", err)
		}
	}
	return env
}

func isExecutablePath(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

func (r *stateRunner) rewritePythonCmd(cmd string, cmdEnv []string) string {
	if !r.hooks.Python3Rewrite || orchestrator.IsPythonImportCheckCommand(cmd) {
		return cmd
	}
	py := agentenv.ResolvePython3(cmdEnv)
	if fixed := agentenv.RewritePython3InCommand(cmd, py); fixed != cmd {
		orchestratedPrintf("[gt-agent] using python %s\n", py)
		return fixed
	}
	return cmd
}

func (r *stateRunner) workDir() string {
	return orchestratedCommandWorkDir(r.townRoot, r.rig, "")
}

// isFastUnitTestCommand reports whether cmd is a pure unit-test/compile command
// (not Docker, Playwright, or npm build/install) that should fail fast on hangs
// instead of blocking for a 15-minute Docker/E2E cmd_timeout_seconds.
func isFastUnitTestCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	if strings.Contains(lower, "docker") || strings.Contains(lower, "playwright") ||
		strings.Contains(lower, "npm install") || strings.Contains(lower, "npm run build") ||
		strings.Contains(lower, "uv sync") {
		return false
	}
	return strings.Contains(lower, "pytest") || strings.Contains(lower, "unittest") ||
		strings.Contains(lower, "compileall") || strings.Contains(lower, "go test")
}

// isSignaledOrTimedOut reports whether a shell command failed because it was
// killed by a signal or exceeded its deadline — never a false-positive pass.
func isSignaledOrTimedOut(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "signal:") || strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "killed")
}

// effectiveCommandTimeoutSec returns per-CMD wall clock: yaml cmd_timeout_seconds, else track defaults.
func (r *stateRunner) effectiveCommandTimeoutSec(cmd string) int {
	sec := 0
	if s := r.hooks.EffectiveCmdTimeoutSeconds(); s > 0 {
		sec = s
	} else if d := orchestratedCommandTimeoutForTrack(r.hooks.Track, cmd); d > 0 {
		sec = int(d / time.Second)
	}
	if sec > 120 && isFastUnitTestCommand(cmd) {
		return 120
	}
	return sec
}

func (r *stateRunner) runShellCommand(cmd, workDir, sessionName string, env []string) ([]byte, error) {
	if fixed := agentenv.NormalizeNestedPythonPytestModule(cmd); fixed != cmd {
		orchestratedPrintf("[gt-agent] repaired duplicated Python pytest module invocation\n")
		cmd = fixed
	}
	out, err := runOrchestratedCommand(cmd, workDir, sessionName, env, r.effectiveCommandTimeoutSec(cmd))
	if err != nil {
		if isCmdTimeoutError(err) {
			r.consecutiveCmdTimeouts++
			threshold := r.hooks.EffectiveConsecutiveCmdTimeoutThreshold()
			if threshold > 0 && r.consecutiveCmdTimeouts >= threshold {
				r.consecutiveCmdTimeouts = 0
				fileSelfWarrant(r.townRoot, r.rig, r.hooks.Track, cmd)
			}
		} else {
			r.consecutiveCmdTimeouts = 0
		}
		if isGrepExitCode1(cmd, err) {
			err = nil
		}
	} else {
		r.consecutiveCmdTimeouts = 0
	}
	return out, err
}

func isCmdTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "command exceeded") || strings.Contains(msg, "script exceeded")
}

// handleCmdError tracks consecutive command timeouts and files a warrant when threshold reached.
// Exposed for testing.
func (r *stateRunner) handleCmdError(err error) {
	if isCmdTimeoutError(err) {
		r.consecutiveCmdTimeouts++
		threshold := r.hooks.EffectiveConsecutiveCmdTimeoutThreshold()
		if threshold > 0 && r.consecutiveCmdTimeouts >= threshold {
			r.consecutiveCmdTimeouts = 0
			fileSelfWarrant(r.townRoot, r.rig, r.hooks.Track, "")
		}
	} else {
		r.consecutiveCmdTimeouts = 0
	}
}

func fileSelfWarrant(townRoot, rig, track, cmd string) {
	warrantDir := filepath.Join(townRoot, "warrants")
	if err := os.MkdirAll(warrantDir, 0755); err != nil {
		orchestratedFprintfStderr("[gt-agent] auto-warrant: mkdir %s: %v\n", warrantDir, err)
		return
	}
	target := "finally/" + rig
	if rig == "" {
		target = "polecat"
	}
	if track != "" {
		target = target + "/" + track
	}
	summary := fmt.Sprintf("Auto-warrant: %d consecutive command timeouts: %s", 3, truncateCmdForLog(cmd, 80))
	w := struct {
		ID       string    `json:"id"`
		Target   string    `json:"target"`
		Reason   string    `json:"reason"`
		FiledBy  string    `json:"filed_by"`
		FiledAt  time.Time `json:"filed_at"`
		Executed bool      `json:"executed,omitempty"`
	}{
		ID:       fmt.Sprintf("auto-warrant-%d", time.Now().UnixMilli()),
		Target:   target,
		Reason:   summary,
		FiledBy:  "gt-agent/state-runner",
		FiledAt:  time.Now(),
		Executed: false,
	}
	data, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		orchestratedFprintfStderr("[gt-agent] auto-warrant: marshal: %v\n", err)
		return
	}
	safe := strings.ReplaceAll(target, "/", "_")
	warrantPath := filepath.Join(warrantDir, safe+".warrant.json")
	if err := os.WriteFile(warrantPath, data, 0644); err != nil {
		orchestratedFprintfStderr("[gt-agent] auto-want: write %s: %v\n", warrantPath, err)
		return
	}
	orchestratedPrintf("[gt-agent] AUTO-WARRANT filed for %s (threshold reached)\n", target)
}

func (r *stateRunner) repairGoModRequiresAfterTidy(combined *strings.Builder) {
	if r == nil {
		return
	}
	rigDir := rigMayorRigDir(r.townRoot, r.rig)
	logLine, err := orchestrator.RepairGoModRequiresFromSpec(rigDir, r.v)
	if err != nil {
		orchestratedFprintfStderr("[gt-agent] repair go.mod requires: %v\n", err)
		if combined != nil {
			combined.WriteString("go.mod repair failed: " + err.Error() + "\n")
		}
		return
	}
	if logLine != "" {
		orchestratedPrintf("[gt-agent] %s\n", logLine)
		if combined != nil {
			combined.WriteString(logLine + "\n")
		}
	}
}

func isExit143(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 143
}

// buildDoltCommitAfterCloseCmd builds a `bd dolt commit` command using ONLY the
// directory/env setup (`cd`, `export`) that preceded `bd close` in cmd.
// Non-setup commands before `bd close` (e.g. `bd update <id> --status=in_progress`)
// MUST NOT be re-executed, or they silently reopen the bead that was just closed.
func buildDoltCommitAfterCloseCmd(cmd string) string {
	lower := strings.ToLower(cmd)
	idx := strings.Index(lower, "bd close")
	if idx < 0 {
		return ""
	}
	rawPrefix := cmd[:idx]
	// Split on && and ; to keep only harmless env/dir setup segments.
	var setup []string
	for _, semiPart := range strings.Split(rawPrefix, ";") {
		for _, seg := range strings.Split(semiPart, "&&") {
			s := strings.TrimSpace(seg)
			if s == "" {
				continue
			}
			sl := strings.ToLower(s)
			if strings.HasPrefix(sl, "cd ") || sl == "cd" || strings.HasPrefix(sl, "export ") {
				setup = append(setup, s)
			}
		}
	}
	const commit = `bd dolt commit -m "auto-commit after bd close"`
	if len(setup) == 0 {
		return commit
	}
	return strings.Join(setup, " && ") + " && " + commit
}

// commitDoltAfterClose runs `bd dolt commit` after a successful bd close to ensure
// the Dolt SQL server sees the change (BD_DOLT_AUTO_COMMIT=off in polecat/daemon env).
// This extracts ONLY the BEADS_DIR export / cd setup from the original close command
// so the commit targets the same Dolt database without re-running prior bd/test commands.
func (r *stateRunner) commitDoltAfterClose(cmd, workDir, sessionName string, cmdEnv []string) {
	commitCmd := buildDoltCommitAfterCloseCmd(cmd)
	if commitCmd == "" {
		return
	}
	out, err := r.runShellCommand(commitCmd, workDir, sessionName, cmdEnv)
	if err != nil {
		// "nothing to commit" is fine — the close might already be committed.
		outStr := strings.ToLower(string(out))
		if strings.Contains(outStr, "nothing to commit") || strings.Contains(outStr, "no changes") {
			return
		}
		orchestratedFprintfStderr("[gt-agent] bd dolt commit after close: %v\n", err)
	}
}

func (r *stateRunner) afterCommand(cmd string, cmdErr error, workDir, sessionName string, cmdEnv []string, combined *strings.Builder) {
	if trackNeedsDevServerCleanup(r.hooks.Track) {
		r.servers.noteCommand(cmd)
	}
	if r.hooks.EmptyBdListOK && isScopedImplementBdListEmpty(cmd, cmdErr) {
		cmdErr = nil
		combined.WriteString("(no matching open/in_progress implement beads)\n")
	}
	// Dev-server smoke with kill/wait returns 143 (SIGTERM) — not a real failure.
	if cmdErr != nil && commandStartsDevServer(cmd) && isExit143(cmdErr) {
		cmdErr = nil
	}
	if cmdErr == nil && writesRequirementsFile(cmd) {
		maybeRepairWorkflowRequirements(r.townRoot, r.rig, r.v)
	}
	// Harden against Dolt overload: commit the working set after bd close so the
	// SQL server sees the change (BD_DOLT_AUTO_COMMIT=off in polecat/daemon env).
	if cmdErr == nil && isBeadCloseCommand(cmd) {
		r.commitDoltAfterClose(cmd, workDir, sessionName, cmdEnv)
	}
	r.trackCommand(cmd, cmdErr)
	if cmdErr == nil {
		if strings.EqualFold(strings.TrimSpace(r.hooks.Track), "qa") {
			r.persistQAReviewProgress(cmd)
		}
		if strings.EqualFold(strings.TrimSpace(r.hooks.Track), "implementation") {
			r.persistImplementationProgress(cmd)
		}
		r.noteImplementationFixAttempt(cmd, false)
		appendBdListImplementationHintIfNeeded(r, cmd, combined.String(), combined)
		if isGoModTidyCommand(cmd) && orchestrator.WorkflowUsesGo(r.v) {
			r.repairGoModRequiresAfterTidy(combined)
		}
	}
	r.runAutoVerify(cmd, workDir, sessionName, cmdEnv, combined)
	if cmdErr != nil {
		if strings.EqualFold(strings.TrimSpace(r.hooks.Track), "qa") && qaCommandFailureNeedsCleanup(cmd) {
			if r.servers != nil {
				r.servers.rigDir = rigMayorRigDir(r.townRoot, r.rig)
			}
			shutdownStartedDevServers(r.servers)
		}
	}
}

func (r *stateRunner) trackCommand(cmd string, cmdErr error) {
	if fn, ok := trackHandlers[r.hooks.Track]; ok {
		fn(r, cmd, cmdErr)
	}
}

func (r *stateRunner) scrubStaleDevServersAtTaskStart() {
	if !trackNeedsDevServerCleanup(r.hooks.Track) {
		return
	}
	scrubStaleDevServersAtTaskStart(r.v, rigMayorRigDir(r.townRoot, r.rig))
}

func (r *stateRunner) beforeDevServerCommand(cmd string) {
	if !trackNeedsDevServerCleanup(r.hooks.Track) {
		return
	}
	freeDevServersBeforeCommand(cmd, rigMayorRigDir(r.townRoot, r.rig))
}

func (r *stateRunner) shutdownStartedServers() {
	if !trackNeedsDevServerCleanup(r.hooks.Track) {
		return
	}
	if r.servers != nil {
		r.servers.rigDir = rigMayorRigDir(r.townRoot, r.rig)
	}
	shutdownStartedDevServers(r.servers)
}

// goAutoVerifyNoPackagesIsError reports whether "matched no packages" output should fail auto-verify.
// project_setup / go_setup / go mod tidy only scaffold go.mod — no .go files exist yet.
func goAutoVerifyNoPackagesIsError(verifyKind, state, verifyCmd string) bool {
	if verifyKind == "go_setup" || state == "project_setup" {
		return false
	}
	if orchestrator.GoModScaffoldOnlyCommand(verifyCmd) {
		return false
	}
	return true
}

// prepareProjectSetupVerifyCommand prepends the rig workdir to python_setup/node_setup
// auto-verify commands so they run from the correct directory.
func prepareProjectSetupVerifyCommand(verifyCmd, townRoot, rig, kind string) string {
	if strings.TrimSpace(verifyCmd) == "" {
		return verifyCmd
	}
	// All project setup runs from mayor/rig where source files (package.json, go.mod, pyproject.toml) live.
	prefix := "{{rig}}/mayor/rig"
	trimmed := strings.TrimSpace(verifyCmd)
	// Only treat as absolute rig path if it includes "mayor/rig" — bare "cd <rig>/<dir>"
	// is the LLM's wrong path (e.g. "cd finally/frontend") and needs mayor/rig prepended.
	hasMayorRigPath := strings.HasPrefix(trimmed, "cd "+rig+"/mayor/rig") ||
		strings.HasPrefix(trimmed, "cd "+rig+" ") ||
		strings.Contains(trimmed, "&& cd "+rig+"/mayor/rig") ||
		strings.Contains(trimmed, "&& cd "+rig+" ")
	if !hasMayorRigPath && !strings.Contains(verifyCmd, prefix) && !strings.Contains(verifyCmd, rig+"/mayor/rig") {
		verifyCmd = "cd " + prefix + " && " + verifyCmd
	}
	if fixed, ok := rewriteOrchestratedRigPlaceholders(verifyCmd, townRoot, rig); ok {
		verifyCmd = fixed
	}
	return verifyCmd
}

// recordAutoVerifySuccess keeps setup-only hooks from certifying an implementation
// bead. In particular, a successful dependency tidy must not erase a test failure.
func (r *stateRunner) recordAutoVerifySuccess(cmd, output string, clearCmdFailure bool) {
	if strings.EqualFold(strings.TrimSpace(r.hooks.Track), "implementation") &&
		!isImplementationVerifyCommandOK(cmd, r.townRoot, r.rig, r.track.activeBead, r.v) &&
		!r.rewrittenVerifyCommandMatchesActivePhase(cmd) {
		return
	}
	r.track.verifyOK = true
	if clearCmdFailure {
		r.track.hadCmdFailure = false
	}
	r.track.lastVerifyOutput = output
}

func (r *stateRunner) runAutoVerify(cmd, workDir, sessionName string, cmdEnv []string, combined *strings.Builder) {
	for _, hook := range r.hooks.AutoVerify {
		if !r.autoVerifyMatches(cmd, hook.When) {
			continue
		}
		verifyCmd := r.verifyCommand(hook.Verify)
		if verifyCmd == "" {
			continue
		}
		if hook.Verify != "python_setup" && hook.Verify != "node_setup" {
			if fixed, ok := rewriteUnittestToWorkdirAtTownRoot(verifyCmd, r.rig, r.townRoot, r.v); ok {
				verifyCmd = fixed
			}
		} else {
			verifyCmd = prepareProjectSetupVerifyCommand(verifyCmd, r.townRoot, r.rig, hook.Verify)
		}
		verifyOut, verifyErr := r.runShellCommand(verifyCmd, workDir, sessionName, cmdEnv)
		if verifyErr != nil {
			// Python pytest "no tests ran" (exit 4/5) is not a code failure —
			// the test file simply doesn't exist yet (test bead not implemented).
			if orchestrator.WorkflowUsesPython(r.v) && !isSignaledOrTimedOut(verifyErr) && orchestrator.PythonVerifyNoTestsOK(string(verifyOut)) {
				r.recordAutoVerifySuccess(verifyCmd, string(verifyOut), false)
			} else if orchestrator.WorkflowUsesPython(r.v) && !isSignaledOrTimedOut(verifyErr) && orchestrator.PythonTestsAllPassed(string(verifyOut)) {
				r.recordAutoVerifySuccess(verifyCmd, string(verifyOut), r.hooks.AutoVerifyOKClearsCmdFailure)
				orchestratedPrintf("[gt-agent] auto-verify ok (all tests passed despite exit code): %s\n", verifyCmd)
			} else if orchestrator.WorkflowUsesPython(r.v) && !isSignaledOrTimedOut(verifyErr) && pythonVerifyOutputSuggestsMissingDeps(string(verifyOut)) {
				// Auto-install from requirements.txt and retry once.
				verifyOut, verifyErr = r.autoInstallDepsAndRetry(verifyCmd, workDir, sessionName, cmdEnv, combined)
				if verifyErr == nil {
					r.recordAutoVerifySuccess(verifyCmd, string(verifyOut), r.hooks.AutoVerifyOKClearsCmdFailure)
					orchestratedPrintf("[gt-agent] auto-verify ok (after pip install): %s\n", verifyCmd)
				} else if !isSignaledOrTimedOut(verifyErr) && orchestrator.PythonTestsAllPassed(string(verifyOut)) {
					r.recordAutoVerifySuccess(verifyCmd, string(verifyOut), r.hooks.AutoVerifyOKClearsCmdFailure)
					orchestratedPrintf("[gt-agent] auto-verify ok (after pip install, all tests passed): %s\n", verifyCmd)
				} else {
					r.track.hadCmdFailure = true
					r.track.verifyOK = false
					r.track.lastVerifyOutput = string(verifyOut)
					orchestratedFprintfStderr("[gt-agent] auto-verify failed (after pip install): %v\n%s\n", verifyErr, string(verifyOut))
					combined.WriteString(fmt.Sprintf("Auto-verify (after pip install): %s\nError: %v\nOutput: %s\n\n", verifyCmd, verifyErr, string(verifyOut)))
				}
			} else if hook.Verify == "go_setup" &&
				strings.EqualFold(strings.TrimSpace(r.task.State), "project_setup") &&
				orchestrator.GoToolOutputMatchedNoPackages(string(verifyOut)) {
				// Go module scaffold (go mod download) fails on empty go.mod —
				// no packages exist yet (polecat writes them in implementation).
				r.recordAutoVerifySuccess(verifyCmd, string(verifyOut), false)
			} else if orchestrator.WorkflowUsesGo(r.v) && orchestrator.GoToolOutputMissingDeps(string(verifyOut)) &&
				hook.Verify != "go_setup" && !goAutoVerifyNoPackagesIsError(hook.Verify, r.task.State, verifyCmd) {
				// Go verify failed due to missing modules — run go mod tidy and retry once.
				verifyOut, verifyErr = r.goModTidyAndRetry(verifyCmd, workDir, sessionName, cmdEnv, combined)
				if verifyErr == nil {
					r.recordAutoVerifySuccess(verifyCmd, string(verifyOut), r.hooks.AutoVerifyOKClearsCmdFailure)
					orchestratedPrintf("[gt-agent] auto-verify ok (after go mod tidy): %s\n", verifyCmd)
				} else {
					r.track.hadCmdFailure = true
					r.track.verifyOK = false
					r.track.lastVerifyOutput = string(verifyOut)
					orchestratedFprintfStderr("[gt-agent] auto-verify failed (after go mod tidy): %v\n%s\n", verifyErr, string(verifyOut))
					combined.WriteString(fmt.Sprintf("Auto-verify (after go mod tidy): %s\nError: %v\nOutput: %s\n\n", verifyCmd, verifyErr, string(verifyOut)))
				}
			} else {
				r.track.hadCmdFailure = true
				r.track.verifyOK = false
				r.track.lastVerifyOutput = string(verifyOut)
				orchestratedFprintfStderr("[gt-agent] auto-verify failed: %v\n%s\n", verifyErr, string(verifyOut))
				combined.WriteString(fmt.Sprintf("Auto-verify: %s\nError: %v\nOutput: %s\n\n", verifyCmd, verifyErr, string(verifyOut)))
				if r.hooks.AppendGoCompileContext && orchestrator.WorkflowUsesGo(r.v) {
					out := string(verifyOut)
					appendGoCompileSourceContext(combined, r.townRoot, r.rig, rigMayorRigDir(r.townRoot, r.rig), r.v.LayoutRoot,
						r.activeImplementBeadPath(), r.v, verifyCmd, out)
					r.noteImplementationVerifyFailure(verifyCmd, out)
				}
				if strings.EqualFold(strings.TrimSpace(r.hooks.Track), "qa") {
					appendQAFailureReportNudge(combined, verifyCmd, verifyErr)
				}
			}
		} else if orchestrator.GoToolOutputMatchedNoPackages(string(verifyOut)) &&
			goAutoVerifyNoPackagesIsError(hook.Verify, r.task.State, verifyCmd) {
			// project_setup leaves only go.mod/go.sum (no .go yet); go mod tidy warns but exits 0.
			r.track.hadCmdFailure = true
			r.track.verifyOK = false
			r.track.lastVerifyOutput = string(verifyOut)
			errNoPkg := fmt.Errorf("go matched no packages (no .go sources in target path)")
			orchestratedFprintfStderr("[gt-agent] auto-verify failed: %v\n%s\n", errNoPkg, string(verifyOut))
			combined.WriteString(fmt.Sprintf("Auto-verify: %s\nError: %v\nOutput: %s\n\n", verifyCmd, errNoPkg, string(verifyOut)))
		} else {
			r.recordAutoVerifySuccess(verifyCmd, string(verifyOut), r.hooks.AutoVerifyOKClearsCmdFailure)
			if hook.When == "go_mod_tidy" && orchestrator.WorkflowUsesGo(r.v) {
				r.repairGoModRequiresAfterTidy(combined)
			}
			orchestratedPrintf("[gt-agent] auto-verify ok: %s\n", verifyCmd)
			combined.WriteString(fmt.Sprintf("Auto-verify: %s\n%s", verifyCmd, formatSuccessCommandOutput(verifyOut)))
		}
	}
}

func (r *stateRunner) autoVerifyMatches(cmd, when string) bool {
	if fn, ok := autoVerifyWhenHandlers[when]; ok {
		return fn(r, cmd)
	}
	return false
}

func (r *stateRunner) verifyCommand(kind string) string {
	if fn, ok := verifyKindHandlers[kind]; ok {
		return fn(r)
	}
	return ""
}

func (r *stateRunner) validateArtifacts(outcome string) error {
	if r.track != nil && r.track.bdInfraFailed && isOrchestratedSuccessOutcome(outcome) {
		// Re-probe dolt health — the failure may have been transient or already fixed.
		if err := r.probeDoltHealth(); err != nil {
			return fmt.Errorf("bd/Dolt unavailable for rig %s — fix beads (bd doctor, bd bootstrap, ensure Dolt serves this rig) before JSON success; do not claim tests passed or beads closed: %w",
				r.rig, err)
		}
		r.track.bdInfraFailed = false
	}
	if outcome != "success" && outcome != "task_passed" && outcome != "all_passed" {
		return nil
	}
	fn, ok := artifactValidators[r.hooks.Artifacts]
	if !ok {
		return nil
	}
	if err := fn(r, outcome); err != nil {
		return err
	}
	return r.runPostArtifactSuccess()
}

func (r *stateRunner) probeDoltHealth() error {
	beadsDir := config.ResolveBeadsDirForRig(r.townRoot, r.rig)
	if beadsDir == "" {
		return fmt.Errorf("beads dir not resolved for rig %s", r.rig)
	}
	workDir := rigMayorRigDir(r.townRoot, r.rig)
	cmd := exec.Command("bd", "list", "--limit", "1")
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), "BEADS_DIR="+beadsDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("dolt probe failed: %w\n%s", err, string(out))
	}
	if strings.Contains(string(out), "Error 1146") || strings.Contains(string(out), "table not found") {
		return fmt.Errorf("dolt schema corrupted: %s", string(out))
	}
	return nil
}

func (r *stateRunner) runPostArtifactSuccess() error {
	for _, step := range r.hooks.PostArtifactSuccess {
		logLine, err := orchestrator.RunPreRunHook(step, r.townRoot, r.rig, r.v)
		if err != nil {
			orchestratedFprintfStderr("[gt-agent] post_artifact_success %s: %v\n", step, err)
			return err
		}
		if logLine != "" {
			orchestratedPrintf("[gt-agent] %s: %s\n", step, logLine)
		}
	}
	return nil
}

func (r *stateRunner) tryAutoOutcome() (outcome, summary string, ok bool) {
	if r.hooks.RequireExplicitOutcome {
		return "", "", false
	}
	if r.task != nil && r.task.State == "review_recovery" {
		if o, s, auto := r.tryAutoReviewRecovery(); auto {
			return o, s, true
		}
	}
	fn, ok := artifactAutoCompleters[r.hooks.Artifacts]
	if !ok {
		return "", "", false
	}
	if err := fn(r); err != nil {
		return "", "", false
	}
	o := normalizeOrchestratedOutcome("success", r.task.AllowedOutcomes)
	if o == "" {
		return "", "", false
	}
	orchestratedPrintf("[gt-agent] auto-completing %s: artifacts satisfied\n", r.hooks.Artifacts)
	return o, "artifacts validated", true
}

func (r *stateRunner) tryAutoReviewRecovery() (outcome, summary string, ok bool) {
	if r == nil || r.task == nil || r.task.State != "review_recovery" || r.task.PendingRework == nil {
		return "", "", false
	}
	pr := r.task.PendingRework
	lowerSummary := strings.ToLower(pr.Summary)

	switch pr.FromState {
	case "test_review":
		if strings.Contains(lowerSummary, "plan_gap") {
			orchestratedPrintf("[gt-agent] auto-routing review_recovery from test_review to tester_rework\n")
			return "tester_rework", "Auto-routed to Tester for TEST_PLAN rework: " + pr.Summary, true
		}
		if strings.Contains(lowerSummary, "spec contradiction") || strings.Contains(lowerSummary, "architecture") {
			orchestratedPrintf("[gt-agent] auto-routing review_recovery from test_review to architect_rework\n")
			return "architect_rework", "Auto-routed to Architect for contract resolution: " + pr.Summary, true
		}
		orchestratedPrintf("[gt-agent] auto-routing review_recovery from test_review to implementation_rework\n")
		return "implementation_rework", "Auto-routed to Polecat for test repair: " + pr.Summary, true

	case "plan_review":
		if strings.Contains(lowerSummary, "architecture") || strings.Contains(lowerSummary, "spec") {
			orchestratedPrintf("[gt-agent] auto-routing review_recovery from plan_review to architect_rework\n")
			return "architect_rework", "Auto-routed to Architect for plan/architecture alignment: " + pr.Summary, true
		}
		orchestratedPrintf("[gt-agent] auto-routing review_recovery from plan_review to planner_rework\n")
		return "planner_rework", "Auto-routed to Planner: " + pr.Summary, true

	case "qa_review":
		if strings.Contains(lowerSummary, "architecture") || strings.Contains(lowerSummary, "spec") {
			orchestratedPrintf("[gt-agent] auto-routing review_recovery from qa_review to architect_rework\n")
			return "architect_rework", "Auto-routed to Architect: " + pr.Summary, true
		}
		orchestratedPrintf("[gt-agent] auto-routing review_recovery from qa_review to implementation_rework\n")
		return "implementation_rework", "Auto-routed to Polecat for QA defect repair: " + pr.Summary, true
	}

	return "", "", false
}

func (r *stateRunner) retryHint() string {
	return r.hooks.RetryHintText(r.v, r.promptVars)
}

func (r *stateRunner) failureHint() string {
	if h := r.hooks.FailureHintText(r.v, r.promptVars); h != "" {
		return h
	}
	if fn, ok := artifactFailureHints[r.hooks.Artifacts]; ok {
		return fn(r)
	}
	return "Use CMD: with a heredoc to write files, then send JSON outcome."
}

func validateOutcomeForTask(task *orchestrator.Task, townRoot, rig, outcome, summary string) error {
	if task.State == "test_review" && orchestrator.IsFailureOutcome(outcome) {
		if err := orchestrator.ValidateTestReviewRepairSummary(rigMayorRigDir(townRoot, rig), taskValidation(townRoot, task), summary); err != nil {
			return err
		}
		if orchestrator.IsContractMismatchOutcome(outcome) {
			if err := orchestrator.ValidateContractMismatchSummary(summary); err != nil {
				return err
			}
		}
	}
	if !task.Hooks.BeadIDsInSummary {
		return nil
	}
	return validateOutcomeSummaryBeadIDs(townRoot, rig, outcome, summary)
}

// backfillCodeCache scans existing files in the active phase and caches any that
// are already valid on disk. This catches files written before the cache feature
// was active, or files written by a previous polecat session.
func (r *stateRunner) backfillCodeCache() {
	if r == nil || r.task == nil || r.task.WorkflowID == "" {
		return
	}
	rigDir := rigMayorRigDir(r.townRoot, r.rig)
	cache, err := orchestrator.OpenCodeCache(rigDir, r.task.WorkflowID)
	if err != nil {
		orchestratedPrintf("[gt-agent] cache backfill open error: %v\n", err)
		return
	}
	if cache.WasInvalidated() {
		orchestratedPrintf("[gt-agent] cache backfill skipped: design changed; stale artifacts must be regenerated\n")
		return
	}
	phaseIdx := r.v.ActivePhaseIndex()
	scoped := r.v.ForActivePhase()
	mayorDir := rigMayorRigDir(r.townRoot, r.rig)
	archDoc := ""
	if data, err := os.ReadFile(filepath.Join(mayorDir, "architecture.md")); err == nil {
		archDoc = string(data)
	}

	backfilled := 0
	for _, relPath := range scoped.RequiredFiles {
		relPath = orchestrator.NormalizeBeadPathForLayout(relPath, r.v.LayoutRoot)
		if relPath == "" {
			continue
		}
		abs := filepath.Join(rigDir, filepath.FromSlash(relPath))
		data, err := os.ReadFile(abs)
		if err != nil {
			continue
		}
		content := string(data)
		lower := strings.ToLower(relPath)

		var valid bool
		switch {
		case orchestrator.IsMainDockerfile(relPath, r.v.LayoutRoot):
			if err := orchestrator.ValidateDockerfileAgainstArchitecture(content, archDoc, relPath); err == nil {
				valid = true
			}
		case orchestrator.IsFrontendImplementPath(relPath):
			if err := orchestrator.ValidateBeadArtifactOnDisk(mayorDir, relPath, r.v); err == nil {
				valid = true
			}
		case strings.Contains(lower, "docker-compose") || strings.HasSuffix(lower, ".env.example") || strings.HasSuffix(lower, ".env"):
			valid = true
		case strings.HasSuffix(lower, ".sh") || strings.HasSuffix(lower, ".ps1"):
			valid = true
		default:
			// Source code files (.go, .py, .js, .ts, etc.) — cache if they
			// exist on disk with real content. These were likely verified
			// before the bead was closed in a prior session. The verify
			// step will catch any stale content.
			if len(data) > 100 {
				valid = true
			}
		}

		if valid {
			cache.Put(phaseIdx, relPath, content)
			cache.MarkValidated(phaseIdx, relPath)
			backfilled++
			orchestratedPrintf("[gt-agent] cache backfilled: %s (phase %d)\n", relPath, phaseIdx)
		}
	}
	if backfilled > 0 {
		orchestratedPrintf("[gt-agent] cache backfilled %d existing artifact(s)\n", backfilled)
	}
}

// cacheValidatedContent stores a successfully-verified file in the code cache
// so subsequent retries can reuse it instead of regenerating from scratch.
func (r *stateRunner) cacheValidatedContent(relPath string) {
	if r == nil || r.task == nil || r.task.WorkflowID == "" || relPath == "" {
		orchestratedPrintf("[gt-agent] cache skip: nil runner=%v task=%v wf=%q path=%q\n", r == nil, r.task == nil, r.task.WorkflowID, relPath)
		return
	}
	rigDir := rigMayorRigDir(r.townRoot, r.rig)
	cache, err := orchestrator.OpenCodeCache(rigDir, r.task.WorkflowID)
	if err != nil {
		orchestratedPrintf("[gt-agent] cache open error: %v (rigDir=%s, wf=%s)\n", err, rigDir, r.task.WorkflowID)
		return
	}
	abs := filepath.Join(rigDir, filepath.FromSlash(relPath))
	data, err := os.ReadFile(abs)
	if err != nil {
		orchestratedPrintf("[gt-agent] cache read error: %v (abs=%s)\n", err, abs)
		return
	}
	phaseIdx := r.v.ActivePhaseIndex()
	cache.Put(phaseIdx, relPath, string(data))
	cache.MarkValidated(phaseIdx, relPath)
	orchestratedPrintf("[gt-agent] cached validated: %s (phase %d)\n", relPath, phaseIdx)
}

// formatCachedContentBlock returns a prompt block injecting validated cached file
// content for the active phase, so the LLM reuses them instead of regenerating.
func (r *stateRunner) formatCachedContentBlock() string {
	if r == nil || r.task == nil || r.task.WorkflowID == "" {
		return ""
	}
	phaseIdx := r.v.ActivePhaseIndex()
	rigDir := rigMayorRigDir(r.townRoot, r.rig)
	cache, err := orchestrator.OpenCodeCache(rigDir, r.task.WorkflowID)
	if err != nil {
		return ""
	}
	scoped := r.v.ForActivePhase()
	const maxInjectedTotal = 8192
	const maxInjectedPerFile = 2048
	var totalInjected int
	var b strings.Builder
	b.WriteString("## Cached validated content (do not modify)\n\nThe following files already have validated content. Include them as-is rather than regenerating:\n\n")
	for _, p := range scoped.RequiredFiles {
		content, ok := cache.GetValidated(phaseIdx, p)
		if !ok {
			continue
		}
		if len(content) > maxInjectedPerFile {
			b.WriteString(fmt.Sprintf("- `%s` (validated, %d bytes \u2014 too large to inline, reuse existing)\n", p, len(content)))
			continue
		}
		if totalInjected+len(content) > maxInjectedTotal {
			b.WriteString(fmt.Sprintf("- `%s` (validated, %d bytes \u2014 inline limit reached, reuse existing)\n", p, len(content)))
			continue
		}
		lang := cacheContentLang(p)
		b.WriteString(fmt.Sprintf("### %s\n```%s\n%s\n```\n\n", p, lang, content))
		totalInjected += len(content)
	}
	if totalInjected == 0 {
		return ""
	}
	return b.String()
}

func cacheContentLang(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".js", ".jsx":
		return "javascript"
	case ".ts", ".tsx":
		return "typescript"
	case ".html":
		return "html"
	case ".css":
		return "css"
	case ".json":
		return "json"
	case ".yaml", ".yml":
		return "yaml"
	case ".md":
		return "markdown"
	case ".sh":
		return "bash"
	case ".sql":
		return "sql"
	case ".dockerfile", "":
		if strings.Contains(strings.ToLower(path), "dockerfile") {
			return "dockerfile"
		}
		return ""
	default:
		return ""
	}
}

// validateOutcomeSummaryBeadIDs when hooks require it (plan_review, qa).
func validateOutcomeSummaryBeadIDs(townRoot, rig, outcome, summary string) error {
	if !isOrchestratedFailureOutcome(outcome) {
		return nil
	}
	known, prefix, err := orchestrator.ListRigBeadIDSet(townRoot, rig)
	if err != nil {
		return nil
	}
	return orchestrator.ValidateSummaryBeadIDs(summary, known, prefix)
}
