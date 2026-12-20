package orchestrator

import "strings"

// StateHooks configures gt-agent behavior for one FSM state (declarative; no state-name switches in gt-agent).
// Wire new behavior via templates/rig-flow.yaml — see prompt_context.go and town/README.md (§ FSM vs Go).
type StateHooks struct {
	// VerificationErrorLimit keeps execution/reporting failures in the review
	// state and bounds retries independently of implementation defects.
	VerificationErrorLimit int `yaml:"verification_error_limit,omitempty" json:"verification_error_limit,omitempty"`
	// ReviewFailureLimit bounds failures at this review gate across intervening
	// workflow states. The budget resets on review success and is phase-scoped.
	ReviewFailureLimit int `yaml:"review_failure_limit,omitempty" json:"review_failure_limit,omitempty"`
	// ReviewRecoveryState routes a capped review failure to a Mayor diagnosis step
	// before pausing on a subsequent rejection.
	ReviewRecoveryState string `yaml:"review_recovery_state,omitempty" json:"review_recovery_state,omitempty"`
	// DependencyReview checks the full delivery contract before accepting a result.
	// Defects use the state's dependency_blocked transition, configured in YAML.
	DependencyReview   bool `yaml:"dependency_review,omitempty" json:"dependency_review,omitempty"`
	ExecutionBatchSize int  `yaml:"execution_batch_size,omitempty" json:"execution_batch_size,omitempty"`
	MaxCmdTurns        int  `yaml:"max_cmd_turns,omitempty" json:"max_cmd_turns,omitempty"`
	// MaxTokens overrides the LLM output token budget for this state. The
	// LLM_MAX_TOKENS environment variable still takes precedence.
	MaxTokens int `yaml:"max_tokens,omitempty" json:"max_tokens,omitempty"`
	// TruncationNudge replaces the default guidance after the provider stops
	// because the output token budget was exhausted.
	TruncationNudge string `yaml:"truncation_nudge,omitempty" json:"truncation_nudge,omitempty"`
	// Bound repeated rejected completion claims within an agent attempt; also
	// pause repeated failed reviews across attempts when ProgressFiles are set.
	NoProgressLimit int      `yaml:"no_progress_limit,omitempty" json:"no_progress_limit,omitempty"`
	ProgressFiles   []string `yaml:"progress_files,omitempty" json:"progress_files,omitempty"`

	PreRun []string `yaml:"pre_run,omitempty" json:"pre_run,omitempty"`
	// OnTimeout runs when max_cmd_turns is exhausted in gt-agent (e.g. recover_implementation_stall).
	OnTimeout []string `yaml:"on_timeout,omitempty" json:"on_timeout,omitempty"`
	// OnStateTimeout runs on wall-clock state_timeout_seconds in the orchestrator manager (e.g. reset_implementation_phase).
	// When empty, the manager falls back to OnTimeout.
	OnStateTimeout []string `yaml:"on_state_timeout,omitempty" json:"on_state_timeout,omitempty"`
	// StateTimeoutSeconds is the wall-clock limit for the current FSM state (0 = disabled).
	StateTimeoutSeconds int `yaml:"state_timeout_seconds,omitempty" json:"state_timeout_seconds,omitempty"`
	// CmdTimeoutSeconds caps each shell CMD in gt-agent for this state (0 = default per command type).
	CmdTimeoutSeconds int `yaml:"cmd_timeout_seconds,omitempty" json:"cmd_timeout_seconds,omitempty"`
	// ConsecutiveCmdTimeoutThreshold sets how many consecutive command timeouts trigger automatic filing of a death warrant.
	// After this many timeouts in a row, the agent files a death warrant for itself which boot will execute.
	// 0 means disabled (default); 1 would cause a warrant to be filed after a single timeout.
	ConsecutiveCmdTimeoutThreshold int      `yaml:"consecutive_cmd_timeout_threshold,omitempty" json:"consecutive_cmd_timeout_threshold,omitempty"`
	PerTurn                        []string `yaml:"per_turn,omitempty" json:"per_turn,omitempty"`
	// PromptContext lists prompt_context hook names (see orchestrator.PromptContextBlock).
	// Example keys: planning_bead_bootstrap, implementation_queue.
	PromptContext []string `yaml:"prompt_context,omitempty" json:"prompt_context,omitempty"`
	CmdGuard      string   `yaml:"cmd_guard,omitempty" json:"cmd_guard,omitempty"`
	// CmdBeforeOutcomeNudge, when set, makes gt-agent reject a structured outcome
	// (success/failure JSON) that arrives before ANY command ran this session, and
	// re-prompt with this text ({{var}} substituted). Review states that must
	// inspect artifacts before judging set it so a small/free model cannot emit a
	// groundless first-turn verdict that loops the workflow.
	CmdBeforeOutcomeNudge string `yaml:"cmd_before_outcome_nudge,omitempty" json:"cmd_before_outcome_nudge,omitempty"`

	CmdRewrites []string `yaml:"cmd_rewrites,omitempty" json:"cmd_rewrites,omitempty"`

	Env StateEnvHooks `yaml:"env,omitempty" json:"env,omitempty"`

	PipRepairBeforeRun bool `yaml:"pip_repair_before_run,omitempty" json:"pip_repair_before_run,omitempty"`
	Python3Rewrite     bool `yaml:"python3_rewrite,omitempty" json:"python3_rewrite,omitempty"`

	Track string `yaml:"track,omitempty" json:"track,omitempty"`

	AutoVerify []AutoVerifyHook `yaml:"auto_verify,omitempty" json:"auto_verify,omitempty"`

	Artifacts string `yaml:"artifacts,omitempty" json:"artifacts,omitempty"`
	// RequireExplicitOutcome disables artifact auto-completion and early failure
	// retries for reviews whose verdict must come from the reviewing agent.
	RequireExplicitOutcome bool `yaml:"require_explicit_outcome,omitempty" json:"require_explicit_outcome,omitempty"`
	// PostArtifactSuccess runs named hooks after artifact validation passes (e.g. close_project_setup_beads).
	PostArtifactSuccess []string `yaml:"post_artifact_success,omitempty" json:"post_artifact_success,omitempty"`
	// AutoVerifyOKClearsCmdFailure clears hadCmdFailure after a successful auto_verify (project_setup recovery).
	AutoVerifyOKClearsCmdFailure bool `yaml:"auto_verify_ok_clears_cmd_failure,omitempty" json:"auto_verify_ok_clears_cmd_failure,omitempty"`

	RetryHint    string `yaml:"retry_hint,omitempty" json:"retry_hint,omitempty"`
	RetryHintKey string `yaml:"retry_hint_key,omitempty" json:"retry_hint_key,omitempty"`
	FailureHint  string `yaml:"failure_hint,omitempty" json:"failure_hint,omitempty"`

	BeadIDsInSummary bool `yaml:"bead_ids_in_summary,omitempty" json:"bead_ids_in_summary,omitempty"`
	EmptyBdListOK    bool `yaml:"empty_bd_list_ok,omitempty" json:"empty_bd_list_ok,omitempty"`

	// Prompt framing (prefer these over if task.State in gt-agent).
	OmitOrchestratorContext bool     `yaml:"omit_orchestrator_context,omitempty" json:"omit_orchestrator_context,omitempty"`
	SystemPromptFooter      string   `yaml:"system_prompt_footer,omitempty" json:"system_prompt_footer,omitempty"`
	UserPromptWrapper       string   `yaml:"user_prompt_wrapper,omitempty" json:"user_prompt_wrapper,omitempty"`       // "none" = no "Complete this step only" prefix
	FailurePromptContext    []string `yaml:"failure_prompt_context,omitempty" json:"failure_prompt_context,omitempty"` // prompt_context keys on validation/empty-reply nudges only
	EmptyResponseSuffix     string   `yaml:"empty_response_suffix,omitempty" json:"empty_response_suffix,omitempty"`
	// AppendGoCompileContext injects head of .go files mentioned in failed go build/tidy output (stateless LLM repair).
	AppendGoCompileContext bool `yaml:"append_go_compile_context,omitempty" json:"append_go_compile_context,omitempty"`
	// NativeEditTools enables READ:/EDIT:/WRITE: file tools in gt-agent (preferred over sed/heredoc for implementation).
	NativeEditTools bool `yaml:"native_edit_tools,omitempty" json:"native_edit_tools,omitempty"`
}

// NativeEditPromptSection returns orchestrator-context instructions when native_edit_tools is enabled.
func (h StateHooks) NativeEditPromptSection() string {
	if !h.NativeEditTools {
		return ""
	}
	return strings.TrimSpace(`## Native file tools (preferred for source edits)
Use these instead of ` + "`" + `sed` + "`" + ` / ` + "`" + `patch` + "`" + ` / ` + "`" + `cat > file <<'EOF'` + "`" + ` on existing files:

` + "`" + `READ: <path-under-layout>` + "`" + ` — show file contents (dependencies + active bead allowed).

` + "`" + `EDIT: <path>` + "`" + ` — unique search/replace (must match file exactly once):
` + "`" + `` + NativeEditSearchMarker + `
exact old lines
` + NativeEditReplaceMarker + `
new lines
` + NativeEditEndMarker + `` + "`" + ` (exact line — not ` + "`" + `---END EDIT---` + "`" + `)

` + "`" + `WRITE: <path>` + "`" + ` — create a **new** file (or stub); body until a line containing only ` + "`" + NativeEditWriteEnd + "`" + `.

Still use ` + "`" + `CMD:` + "`" + ` for ` + "`" + `bd update` + "`" + `, ` + "`" + `bd close` + "`" + `, and **Verify** from Next bead. JSON outcome in a later message with no CMD/native tools.`)
}

// Markers exported for prompts/tests (duplicate literals in gt-agent).
const (
	NativeEditSearchMarker  = "<<<<<<< SEARCH"
	NativeEditReplaceMarker = "======="
	NativeEditEndMarker     = ">>>>>>> REPLACE"
	NativeEditWriteEnd      = "---END WRITE---"
)

// StateEnvHooks configures subprocess environment for a state.
type StateEnvHooks struct {
	BeadsDir   bool   `yaml:"beads_dir,omitempty" json:"beads_dir,omitempty"`
	PythonPATH bool   `yaml:"pythonpath,omitempty" json:"pythonpath,omitempty"`
	PythonVenv string `yaml:"python_venv,omitempty" json:"python_venv,omitempty"` // off | create | activate
}

// AutoVerifyHook runs a verify command after matching commands succeed.
type AutoVerifyHook struct {
	When   string `yaml:"when" json:"when"`
	Verify string `yaml:"verify" json:"verify"` // go_with_tidy | python | profile
}

// ApplyOverrides merges non-zero fields from override into the receiver, returning the merged result.
// Fields with zero-value in override are left unchanged (preserving the receiver's value).
// This lets lazy-loaded YAML hooks override baked task hooks without wiping unset fields.
func (h StateHooks) ApplyOverrides(override StateHooks) StateHooks {
	if override.VerificationErrorLimit > 0 {
		h.VerificationErrorLimit = override.VerificationErrorLimit
	}
	if override.NoProgressLimit > 0 {
		h.NoProgressLimit = override.NoProgressLimit
	}
	if len(override.ProgressFiles) > 0 {
		h.ProgressFiles = override.ProgressFiles
	}
	if override.ExecutionBatchSize > 0 {
		h.ExecutionBatchSize = override.ExecutionBatchSize
	}
	if override.MaxCmdTurns > 0 {
		h.MaxCmdTurns = override.MaxCmdTurns
	}
	if override.MaxTokens > 0 {
		h.MaxTokens = override.MaxTokens
	}
	if override.TruncationNudge != "" {
		h.TruncationNudge = override.TruncationNudge
	}
	if len(override.PreRun) > 0 {
		h.PreRun = override.PreRun
	}
	if len(override.OnTimeout) > 0 {
		h.OnTimeout = override.OnTimeout
	}
	if len(override.OnStateTimeout) > 0 {
		h.OnStateTimeout = override.OnStateTimeout
	}
	if override.StateTimeoutSeconds > 0 {
		h.StateTimeoutSeconds = override.StateTimeoutSeconds
	}
	if override.CmdTimeoutSeconds > 0 {
		h.CmdTimeoutSeconds = override.CmdTimeoutSeconds
	}
	if len(override.PerTurn) > 0 {
		h.PerTurn = override.PerTurn
	}
	if len(override.PromptContext) > 0 {
		h.PromptContext = override.PromptContext
	}
	if override.CmdGuard != "" {
		h.CmdGuard = override.CmdGuard
	}
	if override.CmdBeforeOutcomeNudge != "" {
		h.CmdBeforeOutcomeNudge = override.CmdBeforeOutcomeNudge
	}
	if len(override.CmdRewrites) > 0 {
		h.CmdRewrites = override.CmdRewrites
	}
	if override.Env != (StateEnvHooks{}) {
		h.Env = override.Env
	}
	if override.PipRepairBeforeRun {
		h.PipRepairBeforeRun = true
	}
	if override.Python3Rewrite {
		h.Python3Rewrite = true
	}
	if override.Track != "" {
		h.Track = override.Track
	}
	if len(override.AutoVerify) > 0 {
		h.AutoVerify = override.AutoVerify
	}
	if override.Artifacts != "" {
		h.Artifacts = override.Artifacts
	}
	if override.RequireExplicitOutcome {
		h.RequireExplicitOutcome = true
	}
	if len(override.PostArtifactSuccess) > 0 {
		h.PostArtifactSuccess = override.PostArtifactSuccess
	}
	if override.AutoVerifyOKClearsCmdFailure {
		h.AutoVerifyOKClearsCmdFailure = true
	}
	if override.RetryHint != "" {
		h.RetryHint = override.RetryHint
	}
	if override.RetryHintKey != "" {
		h.RetryHintKey = override.RetryHintKey
	}
	if override.FailureHint != "" {
		h.FailureHint = override.FailureHint
	}
	if override.BeadIDsInSummary {
		h.BeadIDsInSummary = true
	}
	if override.EmptyBdListOK {
		h.EmptyBdListOK = true
	}
	if override.OmitOrchestratorContext {
		h.OmitOrchestratorContext = true
	}
	if override.SystemPromptFooter != "" {
		h.SystemPromptFooter = override.SystemPromptFooter
	}
	if override.UserPromptWrapper != "" {
		h.UserPromptWrapper = override.UserPromptWrapper
	}
	if len(override.FailurePromptContext) > 0 {
		h.FailurePromptContext = override.FailurePromptContext
	}
	if override.EmptyResponseSuffix != "" {
		h.EmptyResponseSuffix = override.EmptyResponseSuffix
	}
	if override.AppendGoCompileContext {
		h.AppendGoCompileContext = true
	}
	if override.NativeEditTools {
		h.NativeEditTools = true
	}
	return h
}

// RetryHintText returns retry guidance for agents (YAML text or computed key).
func (h StateHooks) RetryHintText(v WorkflowValidation, vars map[string]string) string {
	if t := strings.TrimSpace(h.RetryHint); t != "" {
		return SubstituteVars(t, vars) + "\n"
	}
	if k := strings.TrimSpace(h.RetryHintKey); k != "" {
		return SubstituteVars(resolveRetryHintKey(k, v, vars), vars) + "\n"
	}
	return "One CMD: per line.\n"
}

// FailureHintText returns validation-failure guidance for the agent.
func (h StateHooks) FailureHintText(v WorkflowValidation, vars map[string]string) string {
	if t := strings.TrimSpace(h.FailureHint); t != "" {
		return SubstituteVars(t, vars)
	}
	return ""
}

// SystemPromptFooterText returns optional per-state footer appended after the prompt file ({{var}} substitution).
func (h StateHooks) SystemPromptFooterText(vars map[string]string) string {
	return SubstituteVars(strings.TrimSpace(h.SystemPromptFooter), vars)
}

// UserPromptWrapsWithCompleteStep reports whether gt-agent should prefix user prompts with "Complete this step only".
func (h StateHooks) UserPromptWrapsWithCompleteStep() bool {
	return !strings.EqualFold(strings.TrimSpace(h.UserPromptWrapper), "none")
}

func resolveRetryHintKey(key string, v WorkflowValidation, vars map[string]string) string {
	switch key {
	case "project_setup":
		scoped := v.ForActivePhase()
		if WorkflowUsesGo(scoped) {
			layout := scoped.LayoutRootDir()
			if layout == "" {
				layout = "."
			}
			return "Go rig: run go mod init/get/tidy under " + layout +
				" only — never cat/heredoc/touch source files (.go/.js/.html/.css) under " + layout +
				"/ (polecat implements them). No heredoc go.mod/go.sum, no go build/run/curl in setup. Green verify: " +
				GoProjectSetupVerifyCommand(scoped, "") + ". Then JSON success in a separate message."
		}
		if WorkflowUsesNodeJS(scoped) {
			return "Node.js rig: run " + NodeProjectSetupVerifyCommand(scoped) +
				" to install dependencies. No go mod, no python venv, no source files in setup. Then JSON success."
		}
		if WorkflowUsesPython(scoped) {
			req := scoped.RequirementsFilePath()
			if req == "" {
				req = "requirements.txt"
			}
			return "Python rig: create " + scoped.PythonVenvRelDir() + " with python3 -m venv, pip install -r " + req +
				" once, split beads one file each. Green verify: " + PythonProjectSetupVerifyCommand(scoped)
		}
		return "Run project_setup per profile (Go, Python, or Node.js); do not skip with empty success."
	case "implementation":
		layout := v.LayoutRootDir()
		return "One CMD: per line. Run `bd list` first; use only bead IDs from that output. " +
			"Create files under " + layout + "/ per bead titles and profile required_files. " +
			"Heredoc: `cat > path <<'EOF'` then EOF alone on its own line."
	default:
		if rig := vars["rig"]; rig != "" {
			return "Work from " + rig + "/mayor/rig with BEADS_DIR=$GT_ROOT/" + rig + "/.beads. One CMD: per line."
		}
		return "One CMD: per line."
	}
}

// EffectiveMaxCmdTurns returns per-state turn limit (default 5; QA/plan_review often 8).
func (h StateHooks) EffectiveMaxCmdTurns() int {
	if h.MaxCmdTurns > 0 {
		return h.MaxCmdTurns
	}
	return 5
}

// EffectiveStateTimeoutSeconds returns the wall-clock limit for this state (0 = disabled).
// When StateTimeoutEnvVar is set to a positive integer, it overrides the YAML value.
func (h StateHooks) EffectiveStateTimeoutSeconds() int {
	if n, ok := stateTimeoutFromEnv(); ok {
		return n
	}
	if h.StateTimeoutSeconds > 0 {
		return h.StateTimeoutSeconds
	}
	return 0
}

// EffectiveCmdTimeoutSeconds returns per-shell-command wall clock for gt-agent (0 = use defaults).
// EffectiveOnStateTimeoutHooks returns hooks for wall-clock state timeout (may differ from max-turn hooks).
func (h StateHooks) EffectiveOnStateTimeoutHooks() []string {
	if len(h.OnStateTimeout) > 0 {
		return h.OnStateTimeout
	}
	return h.OnTimeout
}

func (h StateHooks) EffectiveCmdTimeoutSeconds() int {
	if h.CmdTimeoutSeconds > 0 {
		return h.CmdTimeoutSeconds
	}
	return 0
}

func (h StateHooks) EffectiveConsecutiveCmdTimeoutThreshold() int {
	if h.ConsecutiveCmdTimeoutThreshold > 0 {
		return h.ConsecutiveCmdTimeoutThreshold
	}
	return 3 // default threshold
}
