package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/agentenv"
	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/llm"
	"github.com/steveyegge/gastown/internal/nudge"
	"github.com/steveyegge/gastown/internal/orchestrator"
	rigpkg "github.com/steveyegge/gastown/internal/rig"
)

const (
	defaultOrchPollInterval         = 15 * time.Second
	implementationLLMHealthMinTurns = 10 // rig-flow implementation uses 20; ping before long loops
	implementationLLMHealthTimeout  = 8 * time.Second
	maxOrchestratedCmdTurns         = 5
	maxOrchestratedQACmdTurns       = 8
	maxOrchestratedRetryFeedback    = 6000 // chars persisted for next fetch_task attempt
	maxRepeatedCompletionRejections = 2
	maxTruncatedResponseRetries     = 2
)

var jsonBlockRE = regexp.MustCompile("(?s)```(?:json)?\\s*([\\s\\S]*?)```")
var shellCommandOperatorRE = regexp.MustCompile(`&&|\|\||[;|&]`)
var nodeToolchainSegmentRE = regexp.MustCompile(`^(?:npm|node|yarn|pnpm|npx)(?:\s|$)`)

type orchestratedTaskResult struct {
	RepairBeadIDs []string                 `json:"repair_bead_ids,omitempty"`
	Consumer      string                   `json:"consumer,omitempty"`
	Evidence      string                   `json:"evidence,omitempty"`
	Findings      []orchestrator.QAFinding `json:"findings,omitempty"`
	Dependency    json.RawMessage          `json:"dependency,omitempty"`
	Outcome       string                   `json:"outcome"`
	Summary       string                   `json:"summary"`
	Learning      string                   `json:"learning,omitempty"`
	Learnings     []string                 `json:"learnings,omitempty"`
	CommandsRun   []string                 `json:"commands_run"`
}

func orchestratorPollInterval() time.Duration {
	if s := os.Getenv("GT_ORCH_POLL_INTERVAL"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			return d
		}
	}
	return defaultOrchPollInterval
}

func runOrchestrated(ctx context.Context, client *llm.Client, townRoot, role, rig, sessionName, stateFile string, state AgentState) error {
	defer closeOrchestratedOutputMirror()
	defer closeOrchestratedLogger()

	agentID := orchestrator.OrchestratorAgentID(role, rig)
	pollEvery := orchestratorPollInterval()
	initOrchestratedLogger(townRoot, sessionName)
	if !orchestratedQuiet() {
		orchestratedLog("orchestrated %s (poll %s)", agentID, pollEvery)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if isShutdownRequested() {
			break
		}

		task, err := orchestrator.FetchTask(townRoot, agentID)
		if err != nil {
			orchestratedFprintfStderr("[gt-agent] fetch_task error: %v\n", err)
			time.Sleep(pollEvery)
			continue
		}
		if task == nil {
			if rig != "" && orchestrator.IsRigWorkflowPaused(townRoot, rig) {
				orchestratedPrintf("[gt-agent] workflow paused for rig %s: %s — exiting\n", rig, orchestrator.RigWorkflowPauseReason(townRoot, rig))
				break
			}
			time.Sleep(pollEvery)
			continue
		}

		orchestratedPrintf("[gt-agent] Task wf=%s template=%s state=%s\n",
			task.WorkflowID, task.TemplateID, task.State)

		taskRig := resolveOrchestratedRigName(townRoot, orchestratedTaskRig(task, rig))
		if taskRig == "" {
			orchestratedFprintfStderr("[gt-agent] workflow %s has no rig name (set instance variable rig= or register rigs.json)\n", task.WorkflowID)
			_, _ = orchestrator.CompleteTask(townRoot, task.WorkflowID, "failure", orchestrator.OrchestratorAgentID(role, rig),
				"orchestrator rig variable missing", "", nil)
			continue
		}
		outcome, summary, attemptLog, runErr := executeOrchestratedTask(ctx, client, townRoot, taskRig, sessionName, task, state.OrchestratedRetry)
		if errors.Is(runErr, orchestrator.ErrWorkflowPaused) {
			return runErr
		}
		if runErr != nil && isPermanentLLMError(runErr) {
			if _, pauseErr := orchestrator.PauseWorkflow(townRoot, task.WorkflowID, runErr.Error()); pauseErr != nil {
				return fmt.Errorf("LLM resource failure (%v); pause failed: %w", runErr, pauseErr)
			}
			return fmt.Errorf("workflow %s PAUSED in %s: %w. Check gt mayor workflow status %s; resolve the reported cause before resuming", task.WorkflowID, task.State, runErr, task.WorkflowID)
		}
		if runErr != nil && isRetriableLLMError(runErr) {
			orchestratedPrintf("[gt-agent] LLM unavailable (%v) — not completing task; backing off before retry\n", runErr)
			select {
			case <-time.After(90 * time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
			state.LastActivity = time.Now()
			_ = saveState(stateFile, state)
			continue
		}
		if ctx.Err() != nil {
			orchestratedPrintf("[gt-agent] shutdown requested (%v) — exiting without submitting task outcome\n", ctx.Err())
			return ctx.Err()
		}
		if runErr != nil {
			orchestratedFprintfStderr("[gt-agent] task execution: %v\n", runErr)
			if outcome == "" {
				outcome = "fail"
			}
			if strings.TrimSpace(summary) == "" {
				summary = fmt.Sprintf("task execution error: %v", runErr)
			}
		}
		if outcome == "" {
			outcome = "fail"
		}

		orchestratedPrintf("[gt-agent] submitting outcome: wf=%s state=%s outcome=%q summary=%q\n", task.WorkflowID, task.State, outcome, summary)
		agentID := orchestrator.OrchestratorAgentID(role, rig)
		nextState, err := orchestrator.CompleteTask(townRoot, task.WorkflowID, outcome, agentID, summary, attemptLog, task.Variables)
		if err != nil {
			orchestratedFprintfStderr("[gt-agent] complete_task failed: %v\n", err)
			// Spurious QA rejection: QA said fail but code is fine on disk.
			// Do NOT store a failure retry (that would send us back to implementation).
			// Clear any retry and let the agent loop re-enter QA.
			errMsg := err.Error()
			if strings.Contains(errMsg, "qa failure rejected") || strings.Contains(errMsg, "spurious") {
				orchestratedPrintf("[gt-agent] spurious QA failure detected — retrying QA, not implementation\n")
				state.OrchestratedRetry = nil
			} else {
				rejections := recordRejectedOrchestratedCompletion(&state, task, errMsg, attemptLog)
				if shouldEscalateRejectedCompletion(task, outcome, rejections) {
					failureSummary := fmt.Sprintf(
						"Polecat completion was rejected %d times with the same workflow validation error (%s); routing to Planner for repair.",
						rejections, errMsg,
					)
					orchestratedPrintf("[gt-agent] repeated completion rejection limit reached — routing implementation to planning\n")
					nextState, fallbackErr := orchestrator.CompleteTask(
						townRoot, task.WorkflowID, "failure", agentID, failureSummary, attemptLog, task.Variables,
					)
					if fallbackErr != nil {
						orchestratedFprintfStderr("[gt-agent] Planner handoff after repeated completion rejection failed: %v\n", fallbackErr)
						if _, pauseErr := orchestrator.PauseWorkflow(
							townRoot, task.WorkflowID,
							fmt.Sprintf("repeated completion rejection could not be routed to Planner: %v", fallbackErr),
						); pauseErr != nil {
							orchestratedFprintfStderr("[gt-agent] failed to pause workflow after rejected Planner handoff: %v\n", pauseErr)
						} else {
							orchestratedPrintf("[gt-agent] workflow paused because Planner handoff was rejected\n")
						}
					} else {
						orchestratedPrintf("[gt-agent] transition accepted: wf=%s implementation -> %s (repeated completion rejection)\n", task.WorkflowID, nextState)
						updateOrchestratedRetryAfterComplete(&state, task, "failure", failureSummary, attemptLog, nextState)
						clearImplementationProgressIfLeaving(townRoot, taskRig, task.WorkflowID, task.State, nextState)
					}
				}
			}
		} else {
			orchestratedPrintf("[gt-agent] transition accepted: wf=%s %s -> %s\n", task.WorkflowID, task.State, nextState)
			updateOrchestratedRetryAfterComplete(&state, task, outcome, summary, attemptLog, nextState)
			clearQAReviewProgressIfLeaving(townRoot, taskRig, task.State, nextState)
			clearImplementationProgressIfLeaving(townRoot, taskRig, task.WorkflowID, task.State, nextState)
		}

		state.LastActivity = time.Now()
		_ = saveState(stateFile, state)
		time.Sleep(2 * time.Second)
	}

	return nil
}

// ensureLLMReachableForImplementation fails fast when the local LLM proxy is down (avoids burning max_cmd_turns).
func ensureLLMReachableForImplementation(ctx context.Context, client *llm.Client, task *orchestrator.Task, maxTurns int) error {
	if task == nil || client == nil || task.State != "implementation" || maxTurns < implementationLLMHealthMinTurns {
		return nil
	}
	pingCtx, cancel := context.WithTimeout(ctx, implementationLLMHealthTimeout)
	defer cancel()
	if err := client.Ping(pingCtx); err != nil {
		checkURL := llm.HealthCheckURL(client.Endpoint())
		return fmt.Errorf("LLM endpoint unreachable before %d-turn implementation loop: %w (GET %s — start freeride/Ollama or fix LLM_ENDPOINT)", maxTurns, err, checkURL)
	}
	orchestratedPrintf("[gt-agent] LLM health check OK (%s)\n", llm.HealthCheckURL(client.Endpoint()))
	return nil
}

// completeMessagesWithRetry delegates to the HTTP client, which owns the single
// retry allowance and charges admission for each attempt.
func completeMessagesWithRetry(ctx context.Context, client *llm.Client, messages []llm.Message, turn int) (string, error) {
	return client.CompleteMessages(ctx, messages)
}

func executeOrchestratedTask(ctx context.Context, client *llm.Client, townRoot, rig, sessionName string, task *orchestrator.Task, priorRetry *OrchestratedRetry) (outcome, summary, attemptLog string, err error) {
	rig = resolveOrchestratedRigName(townRoot, rig)
	if rig == "" {
		return "failure", "workflow rig name not set", "", fmt.Errorf("orchestrator rig variable missing")
	}
	systemPrompt := buildOrchestratedSystemPrompt(task, townRoot)
	userPrompt := buildOrchestratedUserPrompt(task)
	var contextBlocks []string
	if block := drainOrchestratedNudges(townRoot, sessionName); block != "" {
		contextBlocks = append(contextBlocks, block)
		orchestratedPrintf("[gt-agent] injected drained nudge(s) for %s/%s\n", task.WorkflowID, task.State)
	}
	if block := formatWorkflowReworkBlock(task, townRoot, rig); block != "" {
		contextBlocks = append(contextBlocks, block)
		orchestratedPrintf("[gt-agent] injecting QA/review rework context for %s/%s\n", task.WorkflowID, task.State)
	}
	if task.ActiveTestRepair != nil && (task.PendingRework == nil || task.PendingRework.FromState != "test_review") {
		v := taskValidation(townRoot, task).ForActivePhase()
		activeInPhase := true
		if v.HasPhasedDelivery() && len(task.ActiveTestRepair.TestRepairFiles) > 0 {
			activeInPhase = false
			activeIdx := v.ActivePhaseIndex()
			for _, paths := range task.ActiveTestRepair.TestRepairFiles {
				for path := range paths {
					if idx := v.FindDeliveryPhaseForFile(path); idx == activeIdx {
						activeInPhase = true
						break
					}
				}
				if activeInPhase {
					break
				}
			}
		}
		if activeInPhase {
			reviewTask := *task
			reviewTask.PendingRework = task.ActiveTestRepair
			if block := formatWorkflowReworkBlock(&reviewTask, townRoot, rig); block != "" {
				contextBlocks = append(contextBlocks, block)
			}
		}
	}
	if task.DeferredTestReview != nil {
		var b strings.Builder
		b.WriteString("## Deferred test findings for this phase\n")
		b.WriteString(task.DeferredTestReview.Summary + "\n")
		b.WriteString("Check only these in-scope test files against the original findings:\n")
		for _, paths := range task.DeferredTestReview.TestRepairFiles {
			for path := range paths {
				b.WriteString("- " + path + "\n")
			}
		}
		b.WriteString("For each file explain the relevant coverage in test-report.md and cite a real assertion line: - Evidence: {\"file\":\"relative/path\",\"line\":1,\"excerpt\":\"exact source line\"}. If coverage is missing report failure; if the finding or plan is wrong report plan_gap with evidence.\n")
		contextBlocks = append(contextBlocks, b.String())
	}
	if block := formatOrchestratedRetryBlock(priorRetry, task, rig); block != "" {
		contextBlocks = append(contextBlocks, block)
		orchestratedPrintf("[gt-agent] injecting prior failure context for %s/%s\n", task.WorkflowID, task.State)
	}
	runner := newStateRunner(task, townRoot, rig)
	if task.State != "implementation" {
		if err := resetImplementationProgressBeadTurns(townRoot, rig, task.WorkflowID); err != nil {
			orchestratedFprintfStderr("[gt-agent] recover implementation turn budget: %v\n", err)
		}
	}
	// Reload hooks from the agent's embedded rig-flow.yaml — task.Hooks may have been baked
	// from an older YAML version (cached at task creation time). Agent-side YAML wins.
	if fresh, err := orchestrator.RigFlowStateHooks(task.State); err == nil {
		runner.hooks = runner.hooks.ApplyOverrides(fresh)
	}
	runner.scrubStaleDevServersAtTaskStart()
	defer runner.shutdownStartedServers()
	// pre_run (refresh_codeindex, bead queue, reconcile) must run before prompt_context so
	// implement_bead_context sees a fresh codeindex.json and the correct queue head.
	if err := runner.runPreRun(); err != nil {
		return "", "", "", err
	}
	if task.State == "planning" {
		rigDir := rigMayorRigDir(townRoot, rig)
		if problems := orchestrator.DeliveryPlanDependencyProblems(rigDir, runner.v); len(problems) > 0 {
			contextBlocks = append(contextBlocks, "The combined plan and delivery contract has dependency defects. Repair the unsupported plan.md Depends on edges before reporting success:\n- "+strings.Join(problems, "\n- "))
		} else if problems := orchestrator.DeliveryDependencyProblems("", runner.v); len(problems) > 0 {
			contextBlocks = append(contextBlocks, "The canonical delivery contract has dependency defects. Report architecture_failure with these findings rather than hiding them in plan.md:\n- "+strings.Join(problems, "\n- "))
		}
	}
	// Never auto-complete when there's pending rework — the agent must do the work.
	// Exception: review_recovery exists specifically to triage pending rework.
	if task.State == "review_recovery" {
		if o, s, ok := runner.tryAutoOutcome(); ok {
			orchestratedPrintf("[gt-agent] auto-routing review_recovery: %s (%s)\n", o, s)
			return o, s, "", nil
		}
	} else if task.PendingRework != nil {
		orchestratedPrintf("[gt-agent] rework pending from %s — skipping auto-complete for %s\n", task.PendingRework.FromState, task.State)
	} else if !shouldSkipPlanningAutoComplete(task, townRoot, rig, runner.v) &&
		!shouldSkipImplementationAutoComplete(task, townRoot, rig, runner.v) {
		if o, s, ok := runner.tryAutoOutcome(); ok {
			orchestratedPrintf("[gt-agent] skipping LLM: %s artifacts already valid after pre_run\n", task.State)
			return o, s, "", nil
		}
	} else {
		orchestratedPrintf("[gt-agent] plan review rework pending — running planner LLM (no auto-complete)\n")
	}
	if block := runner.initQAReviewProgress(); block != "" {
		contextBlocks = append(contextBlocks, block)
		orchestratedPrintf("[gt-agent] loaded qa-review-progress for %s/%s\n", task.WorkflowID, task.State)
	}
	if block := runner.initImplementationProgress(); block != "" {
		contextBlocks = append(contextBlocks, block)
		orchestratedPrintf("[gt-agent] loaded implementation-progress for %s/%s\n", task.WorkflowID, task.State)
	}
	if err := runner.completionChurnError(); err != nil {
		if _, pauseErr := orchestrator.PauseWorkflow(townRoot, task.WorkflowID, err.Error()); pauseErr != nil {
			return "", "", "", fmt.Errorf("%v; pause failed: %w", err, pauseErr)
		}
		return "", err.Error(), "", fmt.Errorf("%w: %v", orchestrator.ErrWorkflowPaused, err)
	}
	for _, block := range runner.promptContextBlocks() {
		contextBlocks = append(contextBlocks, block)
	}
	if len(runner.hooks.PromptContext) > 0 {
		orchestratedPrintf("[gt-agent] injecting prompt_context for %s/%s: %v\n", task.WorkflowID, task.State, runner.hooks.PromptContext)
	}
	// Inject failure/rework prompt context when there's pending rework
	if task.PendingRework != nil {
		for _, block := range runner.failurePromptContextBlocks() {
			contextBlocks = append(contextBlocks, block)
		}
		orchestratedPrintf("[gt-agent] injecting failure/rework prompt_context for %s/%s: %v\n", task.WorkflowID, task.State, runner.hooks.FailurePromptContext)
	}
	runner.logCodeindexInjectionForActiveBead()
	if task.State != "qa_review" {
		if block := runner.formatCachedContentBlock(); block != "" {
			contextBlocks = append(contextBlocks, block)
			orchestratedPrintf("[gt-agent] injecting cached-content reuse hints for %s/%s\n", task.WorkflowID, task.State)
		}
	}
	if len(contextBlocks) > 0 {
		userPrompt = strings.Join(contextBlocks, "\n\n") + "\n\n" + userPrompt
	}

	messages := []llm.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: userPrompt},
	}

	previousAdmission, previousHeaders := client.BeforeRequest, client.TaskHeaders
	previousMaxTokens := client.MaxTokens
	if runner.hooks.MaxTokens > 0 {
		client.MaxTokens = runner.hooks.MaxTokens
	}
	defer func() {
		client.BeforeRequest, client.TaskHeaders = previousAdmission, previousHeaders
		client.MaxTokens = previousMaxTokens
	}()
	client.BeforeRequest = func(tokens int64) error {
		if err := orchestrator.CheckWorkflowDollarBudget(townRoot, rig, task.WorkflowID); err != nil {
			orchestratedPrintf("[gt-agent] workflow LLM dollar budget denied: %v\n", err)
			return err
		}
		available, err := orchestrator.ReserveWorkflowLLMRequestWithAvailable(townRoot, rig, task.WorkflowID, tokens)
		outputAllowance := int64(8192)
		if client.MaxTokens > 0 {
			outputAllowance = int64(client.MaxTokens)
		}
		if envMax := os.Getenv("LLM_MAX_TOKENS"); envMax != "" {
			if v, parseErr := strconv.Atoi(envMax); parseErr == nil && v > 0 {
				outputAllowance = int64(v)
			}
		}
		requestBytes := tokens - outputAllowance
		if requestBytes < 0 {
			requestBytes = 0
		}
		orchestratedPrintf("[gt-agent] workflow LLM admission: rig=%s workflow=%s state=%s role=%s request_bytes=%d reservation_units=%d available_reservation_units=%d admitted=%t\n",
			rig, task.WorkflowID, task.State, client.Role(), requestBytes, tokens, available, err == nil)
		if err != nil {
			orchestratedPrintf("[gt-agent] workflow LLM admission denied: %v\n", err)
		}
		return err
	}
	client.TaskHeaders = map[string]string{"X-GasTown-Workflow": task.WorkflowID, "X-GasTown-Rig": rig, "X-GasTown-State": task.State}
	var lastAttemptFeedback strings.Builder
	// Preserve the most recent failure JSON that was ignored because it shared a
	// turn with CMD lines, so a genuine QA verdict isn't lost when turns exhaust.
	var pendingFailureSummary string
	recordAttemptFeedback := func(s string) {
		if s == "" {
			return
		}
		lastAttemptFeedback.WriteString(s)
		if lastAttemptFeedback.Len() > maxOrchestratedRetryFeedback {
			trunc := lastAttemptFeedback.String()
			lastAttemptFeedback.Reset()
			lastAttemptFeedback.WriteString("...(truncated)\n")
			lastAttemptFeedback.WriteString(trunc[len(trunc)-maxOrchestratedRetryFeedback:])
		}
	}

	batchStart := runner.closedCheckpointCount()
	maxTurns := runner.maxTurns()
	if err := ensureLLMReachableForImplementation(ctx, client, task, maxTurns); err != nil {
		return "failure", err.Error(), "", err
	}
	var qaCmdsRan bool
	consecutiveEmptyResponses := 0
	consecutiveTruncatedResponses := 0
	for turn := 1; turn <= maxTurns; turn++ {
		if rig != "" && orchestrator.IsRigWorkflowPaused(townRoot, rig) {
			return "failure", "workflow paused", lastAttemptFeedback.String(), orchestrator.ErrWorkflowPaused
		}
		if runner.executionBatchReady(batchStart) {
			return "checkpoint", "Execution batch checkpointed; resume the remaining queue without reopening verified beads", lastAttemptFeedback.String(), nil
		}
		orchestratedPrintf("[gt-agent] LLM request (turn %d)...\n", turn)

		// Count durable per-bead attempts without deleting delivered artifacts.
		if runner.track.activeBead != "" {
			if runner.addBeadTurn(runner.track.activeBead) {
				// Return a bounded repair failure for planning to reassess the task.
				orchestratedPrintf("[gt-agent] bead %s exceeded turn limit; forcing failure\n", runner.track.activeBead)
				outcome = "failure"
				summary = fmt.Sprintf("bead %s exceeded turn limit — bead cannot complete within scope", runner.track.activeBead)
				return outcome, summary, lastAttemptFeedback.String(), nil
			}
		}

		response, llmErr := completeMessagesWithRetry(ctx, client, messages, turn)
		if llmErr != nil {
			return "fail", "", lastAttemptFeedback.String(), llmErr
		}
		orchestratedPrintf("[gt-agent] LLM response (turn %d) [model=%s finish_reason=%s]:\n%s\n", turn, client.LastModel, client.LastFinishReason, response)
		if llm.IsTruncatedFinishReason(client.LastFinishReason) {
			consecutiveTruncatedResponses++
			orchestratedPrintf("[gt-agent] LLM response truncated (finish_reason=%s, attempt %d/%d)\n", client.LastFinishReason, consecutiveTruncatedResponses, maxTruncatedResponseRetries)
			if consecutiveTruncatedResponses >= maxTruncatedResponseRetries || turn == maxTurns {
				summary := fmt.Sprintf("LLM response truncated at token limit (finish_reason=%s, model=%s); reduce the response size or raise max_tokens", client.LastFinishReason, client.LastModel)
				return "fail", summary, lastAttemptFeedback.String(), fmt.Errorf("LLM response truncated at token limit")
			}
			msg := runner.truncationNudge()
			recordAttemptFeedback(msg + "\n")
			if len(messages) > 0 && messages[len(messages)-1].Role == "user" {
				messages[len(messages)-1].Content += "\n\n" + msg
			} else {
				messages = append(messages, llm.Message{Role: "user", Content: msg})
			}
			continue
		}
		consecutiveTruncatedResponses = 0
		if strings.TrimSpace(response) == "" {
			consecutiveEmptyResponses++
			if consecutiveEmptyResponses >= 3 {
				orchestratedPrintf("[gt-agent] %d consecutive empty LLM responses — aborting turn loop to prevent runaway token burn\n", consecutiveEmptyResponses)
				summary := fmt.Sprintf("LLM returned %d consecutive empty responses; aborting session", consecutiveEmptyResponses)
				for _, allowed := range task.AllowedOutcomes {
					if strings.EqualFold(allowed, "timeout") {
						return "timeout", summary + " to recycle with fresh context", lastAttemptFeedback.String(), nil
					}
				}
				return "fail", summary, lastAttemptFeedback.String(), fmt.Errorf("consecutive empty LLM responses")
			}
			// Do not append an empty assistant message (Anthropic/OpenRouter rejects or
			// echoes empty turns). Only attach full context on the first empty reply;
			// subsequent retries get a short 1-line reminder to avoid +15KB prompt bloat.
			msg := "Empty reply — emit a concrete CMD:, READ:, EDIT:, WRITE:, or JSON outcome."
			if consecutiveEmptyResponses == 1 {
				msg = runner.emptyResponseNudge()
			}
			recordAttemptFeedback(msg + "\n")
			if len(messages) > 0 && messages[len(messages)-1].Role == "user" {
				messages[len(messages)-1].Content += "\n\n" + msg
			} else {
				messages = append(messages, llm.Message{Role: "user", Content: msg})
			}
			continue
		}
		consecutiveEmptyResponses = 0
		messages = append(messages, llm.Message{Role: "assistant", Content: response})

		runner.runPerTurn()
		if err != nil {
			return "", "", "", err
		}

		var combined strings.Builder
		hadNative, hadSuccessfulNative, cmdCount := runner.processOrchestratedTools(response, sessionName, &combined)
		if hadSuccessfulNative {
			runner.noteImplementationFixAttempt("", true)
		}

		if cmdCount == 0 && !hadNative && responseHasUnterminatedHeredoc(response) {
			msg := "Your reply started a heredoc (e.g. plan.md <<'EOF') but never sent a line with only EOF — the message was cut off, so no command ran.\n\n" +
				"Fix: split across turns — (1) `bd list --status=open`, (2) `cat > plan.md <<'EOF'` with ## Bead map and ### <id>: <full-path> sections (scope + acceptance per file; must meet min_plan_bytes), (3) line with only `EOF`, (4) `wc -c plan.md`, (5) JSON success only."
			if h := runner.failureHint(); h != "" {
				msg += "\n\n" + h
			}
			recordAttemptFeedback(msg + "\n")
			messages = append(messages, llm.Message{Role: "user", Content: msg})
			continue
		}
		if runner.hooks.VerificationErrorLimit > 0 {
			if o, s, ok := parseOrchestratedResult(response, task.AllowedOutcomes); ok && isOrchestratedFailureOutcome(o) {
				report, structured := orchestrator.ParseQAFailureReport(s)
				finding := s
				if structured {
					finding = report.Summary
				}
				shellError := orchestrator.IsQAAgentShellError(finding) && (!structured || len(orchestrator.QAFailureRepairBeadIDs(report)) == 0)
				if err := orchestrator.ValidateQAFailureReportFields(s); err != nil && !shellError {
					pendingFailureSummary = s
					if cmdCount > 0 || hadNative {
						qaCmdsRan = true
						runner.consecutiveNonTerminalJSONRejects = 0
					}
					msg := "QA failure report is incomplete: " + err.Error() +
						". Reply with JSON only, including a nonempty summary and a findings array with one entry per defect; each finding needs its own summary, repair_bead_ids for the actual defect owners, and separate evidence. Do not list unrelated beads or stop after the first finding. If verification could not run, report verification_error with the actual command and error instead."
					recordAttemptFeedback(combined.String() + "\n" + msg + "\n")
					messages = append(messages, llm.Message{Role: "user", Content: combined.String() + "\n\n" + msg})
					continue
				}
			}
		}
		if cmdCount > 0 || hadNative {
			// successful tool use breaks the non-terminal JSON streak
			runner.consecutiveNonTerminalJSONRejects = 0
			qaCmdsRan = true
			var feedbackBuilder strings.Builder
			feedbackBuilder.WriteString(combined.String())
			recordAttemptFeedback(feedbackBuilder.String())
			feedbackBuilder.WriteString("\n\nCommands executed. If the step is complete, reply with JSON only (no CMD lines): {\"outcome\":\"...\",\"summary\":\"...\"}")
			if runner.hooks.Artifacts == "design" && runner.track.designArchWritten {
				feedbackBuilder.WriteString("\n\nDesign: when architecture.md meets the byte minimum and validates, this step auto-completes — no JSON turn required.")

				// Auto-complete NOW instead of merely hinting: slow/chatty
				// models burn max_cmd_turns on extra verification turns and
				// never emit terminal JSON, looping design forever even though
				// the artifact on disk is valid. Latency must not matter.
				if vErr := runner.validateArtifacts("success"); vErr == nil {
					orchestratedPrintf("[gt-agent] auto-completing design: artifacts satisfied\n")
					return "success", "architecture.md written and validated", lastAttemptFeedback.String(), nil
				}
			}
			if turn == maxTurns {
				feedbackBuilder.WriteString(" Use an allowed outcome.")
			}
			runner.appendImplementationCodeindexReminder(&feedbackBuilder)
			feedback := feedbackBuilder.String()
			if o, s, ok := parseOrchestratedResult(response, task.AllowedOutcomes); ok {
				o = normalizeOrchestratedOutcome(o, task.AllowedOutcomes)
				if msg, reject := runner.rejectReviewRecoverySpuriousPause(o, s); reject {
					orchestratedPrintf("[gt-agent] rejecting spurious review_recovery pause JSON\n")
					feedbackBuilder.WriteString("\n\n" + msg)
					feedback = feedbackBuilder.String()
					recordAttemptFeedback(msg + "\n")
				} else if msg, reject := runner.rejectImplementationNoOpFailure(o); reject {
					orchestratedPrintf("[gt-agent] rejecting implementation failure JSON without fix work this attempt\n")
					feedbackBuilder.WriteString("\n\n" + msg)
					feedback = feedbackBuilder.String()
					recordAttemptFeedback(msg + "\n")
				} else if o == "verification_error" && turn < maxTurns {
					orchestratedPrintf("[gt-agent] ignoring premature verification_error JSON emitted alongside CMD lines (turn %d/%d)\n", turn, maxTurns)
					recordAttemptFeedback("Premature verification_error JSON ignored — command output was not yet available when you emitted it.\n")
					feedback += "\n\nPremature verification_error JSON was emitted alongside CMD lines before command results were returned and was not accepted. Review the actual command output above and now send a JSON-only outcome."
				} else if (o == "failure" || o == "fail") && turn < maxTurns && (turn <= 3 || runner.hooks.Artifacts == "implementation") && !runner.hooks.RequireExplicitOutcome {
					orchestratedPrintf("[gt-agent] ignoring premature failure JSON (turn %d/%d); try to fix the issue first\n", turn, maxTurns)
					recordAttemptFeedback("Failure JSON ignored on early turn. Review command output, try to fix the issue, then send failure if truly blocked.\n")
					feedback += "\n\nFailure JSON was emitted before command results were available and was not accepted. Review the actual command output above: if all checks and tests passed cleanly, send a JSON-only outcome approving the step (task_passed or all_passed). If genuine defects remain, explain the evidence in your failure verdict."
					pendingFailureSummary = s
				} else if (o == "failure" || o == "fail") && turn < maxTurns && task.State == "test_review" {
					if vErr := validateOutcomeForTask(task, townRoot, rig, o, s); vErr != nil {
						feedback += "\n\nSummary validation failed: " + vErr.Error()
						recordAttemptFeedback(vErr.Error() + "\n")
					} else {
						return o, s, lastAttemptFeedback.String(), nil
					}
				} else if (o == "failure" || o == "fail") && turn < maxTurns {
					orchestratedPrintf("[gt-agent] failure JSON received (with CMD lines) — accepting failure\n")
					return o, s, lastAttemptFeedback.String(), nil
				} else if o != "" {
					if vErr := validateOutcomeForTask(task, townRoot, rig, o, s); vErr != nil {
						orchestratedPrintf("[gt-agent] summary validation failed: %v\n", vErr)
						feedbackBuilder.Reset()
						feedbackBuilder.WriteString(combined.String())
						recordAttemptFeedback("Summary validation failed: " + vErr.Error() + "\n")
						feedbackBuilder.WriteString("\n\nSummary validation failed: " + vErr.Error() + "\nSend JSON success only after fixing the summary.")
						feedback = feedbackBuilder.String()
					} else if vErr := runner.validateArtifacts(o); vErr != nil {
						orchestratedPrintf("[gt-agent] artifact validation failed: %v\n", vErr)
						feedbackBuilder.Reset()
						feedbackBuilder.WriteString(combined.String())
						recordAttemptFeedback("Validation failed: " + vErr.Error() + "\n")
						feedbackBuilder.WriteString("\n\nValidation failed: " + vErr.Error() + "\n")
						if runner.hooks.Artifacts == "design" {
							feedbackBuilder.WriteString("Rewrite architecture.md with a heredoc CMD: cat > ... <<'EOF' ... EOF — do NOT send JSON success until the validation passes.")
						} else {
							feedbackBuilder.WriteString("Fix the issues above with EDIT:/WRITE:/CMD: lines — do NOT send JSON success until the validation passes.")
						}
						feedback = feedbackBuilder.String()
					} else {
						return o, s, lastAttemptFeedback.String(), nil
					}
				}
			}
			if o, s, ok := runner.tryAutoOutcome(); ok {
				return o, s, lastAttemptFeedback.String(), nil
			}
			messages = append(messages, llm.Message{Role: "user", Content: feedback})
			continue
		}

		if hadNative {
			runner.consecutiveNonTerminalJSONRejects = 0
			var feedbackBuilder strings.Builder
			feedbackBuilder.WriteString(combined.String())
			recordAttemptFeedback(feedbackBuilder.String())
			feedbackBuilder.WriteString("\n\nNative edits processed. If the step is complete, reply with JSON only: {\"outcome\":\"...\",\"summary\":\"...\"}")
			if turn == maxTurns {
				feedbackBuilder.WriteString(" Use an allowed outcome.")
			}
			runner.appendImplementationCodeindexReminder(&feedbackBuilder)
			feedback := feedbackBuilder.String()
			if o, s, ok := parseOrchestratedResult(response, task.AllowedOutcomes); ok {
				o = normalizeOrchestratedOutcome(o, task.AllowedOutcomes)
				if o != "" {
					if msg, reject := runner.rejectImplementationNoOpFailure(o); reject {
						orchestratedPrintf("[gt-agent] rejecting implementation failure JSON without fix work this attempt\n")
						recordAttemptFeedback(msg + "\n")
					} else if vErr := runner.validateArtifacts(o); vErr != nil {
						feedbackBuilder.Reset()
						feedbackBuilder.WriteString(combined.String())
						recordAttemptFeedback("Validation failed: " + vErr.Error() + "\n")
						feedbackBuilder.WriteString("\n\nValidation failed: " + vErr.Error() + "\nFix the issues above with EDIT:/WRITE:/CMD: lines — do NOT send JSON success until the validation passes.")
						feedback = feedbackBuilder.String()
					} else {
						return o, s, lastAttemptFeedback.String(), nil
					}
				}
			}
			messages = append(messages, llm.Message{Role: "user", Content: feedback})
			continue
		}

		if o, s, ok := parseOrchestratedResult(response, task.AllowedOutcomes); ok {
			o = normalizeOrchestratedOutcome(o, task.AllowedOutcomes)
			if !qaCmdsRan {
				if nudge := strings.TrimSpace(runner.hooks.CmdBeforeOutcomeNudge); nudge != "" {
					msg := orchestrator.SubstituteVars(nudge, orchestratorPromptVars(task, townRoot))
					orchestratedPrintf("[gt-agent] rejecting %s outcome on turn %d — no commands executed yet\n", task.State, turn)
					recordAttemptFeedback(msg + "\n")
					messages = append(messages, llm.Message{Role: "user", Content: msg})
					continue
				}
			}
			if isOrchestratedFailureOutcome(o) && runner.hooks.Artifacts == "planning" {
				if vErr := runner.validateArtifacts("success"); vErr == nil {
					minPlan := orchestrator.EffectiveMinPlanBytes(rigMayorRigDir(townRoot, rig), runner.v)
					orchestratedPrintf("[gt-agent] ignoring planning failure JSON — artifacts already satisfy success (min_plan_bytes=%d)\n", minPlan)
					msg := fmt.Sprintf("Do not report failure: plan.md and beads already meet requirements (≥ %d bytes, %s). Reply with JSON only: {\"outcome\":\"success\",\"summary\":\"plan and beads ready for plan review\"}", minPlan, runner.v.PlanMinSizeHint())
					recordAttemptFeedback(msg + "\n")
					messages = append(messages, llm.Message{Role: "user", Content: msg})
					continue
				}
			}
			if o, s, ok := runner.tryPlanReviewFailureToSuccess(o); ok {
				orchestratedPrintf("[gt-agent] ignoring plan_review failure JSON — artifacts already satisfy success\n")
				return o, s, lastAttemptFeedback.String(), nil
			}
			if msg, reject := runner.rejectPlanReviewSpuriousFailure(o, s); reject {
				orchestratedPrintf("[gt-agent] rejecting spurious plan_review failure JSON\n")
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if msg, reject := runner.rejectReviewRecoverySpuriousPause(o, s); reject {
				orchestratedPrintf("[gt-agent] rejecting spurious review_recovery pause JSON\n")
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if msg, reject := runner.rejectTestPlanSpuriousFailure(o); reject {
				orchestratedPrintf("[gt-agent] rejecting spurious test_plan failure JSON (inputs verified on disk)\n")
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if vErr := validateOutcomeForTask(task, townRoot, rig, o, s); vErr != nil {
				orchestratedPrintf("[gt-agent] summary validation failed: %v\n", vErr)
				msg := "Validation failed: " + vErr.Error() + ". Correct the summary and copy any required bead IDs exactly from `bd list`."
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if msg, reject := runner.rejectImplementationFalseBeadInfraFailure(o, s); reject {
				orchestratedPrintf("[gt-agent] rejecting false bead-infra failure JSON\n")
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if msg, reject := runner.rejectImplementationNoOpFailure(o); reject {
				orchestratedPrintf("[gt-agent] rejecting implementation failure JSON without fix work this attempt\n")
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if msg, reject := runner.rejectImplementationSuccessWithoutDisk(o); reject {
				orchestratedPrintf("[gt-agent] rejecting implementation success JSON while active bead file missing on disk\n")
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if msg, reject := runner.rejectImplementationPrematureSuccess(o); reject {
				orchestratedPrintf("[gt-agent] rejecting implementation completion: %s\n", msg)
				recordAttemptFeedback(msg + "\n")
				if runner.completionRejectionLimitReached() {
					summary := fmt.Sprintf("Completion verification rejected %d times without artifact changes; last failing gate: %s", runner.completionRejections.count, msg)
					orchestratedPrintf("[gt-agent] completion no-progress limit reached\n")
					return "fail", summary, lastAttemptFeedback.String(), fmt.Errorf("completion verification made no progress")
				}
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if msg, reject := runner.rejectImplementationOpenBeadsSuccess(o, s); reject {
				orchestratedPrintf("[gt-agent] rejecting implementation success JSON while open beads remain\n")
				if runner.openBeadCircuitBreakerTripped() {
					orchestratedPrintf("[gt-agent] open-bead circuit breaker tripped after %d rejections — forcing implementation fail back to planning\n", OpenBeadCircuitBreakerThreshold)
					summary := "Open implement beads remain after repeated success JSON; LLM stuck in open-bead hallucination loop. Routing back to planning so the bead set can be repaired and re-planned."
					return "fail", summary, lastAttemptFeedback.String() + msg + "\n", fmt.Errorf("open-bead circuit breaker tripped")
				}
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if msg, reject := runner.rejectQAMissingFilesSummary(o, s); reject {
				orchestratedPrintf("[gt-agent] rejecting QA failure — required files exist on disk\n")
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if msg, reject := runner.rejectQAVerifyPassedButOutputNoise(o, s); reject {
				orchestratedPrintf("[gt-agent] rejecting QA failure — verify passed (exit 0), output noise only\n")
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if msg, reject := runner.rejectTestPlanContradictorySuccess(o, s); reject {
				orchestratedPrintf("[gt-agent] rejecting contradictory test_plan success JSON\n")
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			if vErr := runner.validateArtifacts(o); vErr != nil {
				orchestratedPrintf("[gt-agent] artifact validation failed: %v\n", vErr)
				msg := runner.artifactFailureFeedback(vErr)
				recordAttemptFeedback(msg + "\n")
				messages = append(messages, llm.Message{Role: "user", Content: msg})
				continue
			}
			runner.recordTerminalTaskLearnings(response, o)
			return o, s, lastAttemptFeedback.String(), nil
		}

		// Non-terminal JSON outcome loop guard: the LLM may emit {"outcome":"continue","next_action":"..."}
		// as a no-op — it does not run any CMD or native tool commands. Free models (minimax:free etc.)
		// are verbose and need several reasoning turns before the first WRITE, so:
		// - implementation gets a higher threshold (8) than other tracks (4)
		// - first misses just nudge to use tools, only after threshold do we force fail → planning
		runner.consecutiveNonTerminalJSONRejects++
		threshold := 4
		if runner.task != nil && runner.task.State == "implementation" {
			threshold = 8
		}
		if runner.consecutiveNonTerminalJSONRejects >= threshold {
			summary := "LLM emitted repeated non-terminal outcome JSON — forcing implementation fail back to planning after consecutive no-op turns."
			return "fail", summary, lastAttemptFeedback.String() + "\n", fmt.Errorf("non-terminal JSON outcome loop exceeded threshold")
		}

		hint := orchestratedEmptyTurnHint(runner.hooks)
		if responseHasUnterminatedHeredoc(response) {
			hint = "Heredoc was truncated — shorten plan.md and end with a line containing only EOF, then wc -c."
		}
		// For implementation, give a concrete tool example so free models break out of the reasoning loop
		if runner.task != nil && runner.task.State == "implementation" && runner.consecutiveNonTerminalJSONRejects >= 1 {
			hint = "You have not executed any CMD: or WRITE: tool this turn — reasoning alone does NOT change files. " +
				"Use READ:/EDIT:/WRITE: for the Next bead path and its configured Verify command. " + hint
		}
		recordAttemptFeedback(hint + "\n")
		messages = append(messages, llm.Message{Role: "user", Content: hint})
	}

	if len(runner.hooks.OnTimeout) > 0 {
		for _, allowed := range task.AllowedOutcomes {
			if !strings.EqualFold(allowed, "timeout") {
				continue
			}
			logLine, hookErr := orchestrator.RunOnTimeoutHooks(runner.hooks.OnTimeout, townRoot, rig, runner.v)
			if hookErr != nil {
				orchestratedFprintfStderr("[gt-agent] on_timeout (max turns): %v\n", hookErr)
			} else if logLine != "" {
				orchestratedPrintf("[gt-agent] on_timeout (max turns): %s\n", logLine)
			}
			summary := fmt.Sprintf("%s exhausted %d CMD turns", task.State, maxTurns)
			if logLine != "" {
				summary += "; " + logLine
			}
			return "timeout", summary, lastAttemptFeedback.String(), fmt.Errorf("no structured outcome after %d turns", maxTurns)
		}
	}
	if task != nil && task.State == "review_recovery" && runner.task != nil && runner.task.PendingRework != nil {
		if o, s, auto := runner.tryAutoReviewRecovery(); auto {
			orchestratedPrintf("[gt-agent] turn exhaustion fallback for review_recovery: %s\n", o)
			return o, s, lastAttemptFeedback.String(), nil
		}
	}
	if task != nil && (task.State == "qa_review" || runner.hooks.VerificationErrorLimit > 0) {
		if pendingFailureSummary != "" {
			summary = pendingFailureSummary
		} else {
			summary = "QA exhausted turns without a clean outcome; check phase verify and artifact validation results above"
		}
	}
	return "fail", summary, lastAttemptFeedback.String(), fmt.Errorf("no structured outcome after %d turns", maxTurns)
}

func isOrchestratedFailureOutcome(outcome string) bool {
	switch strings.ToLower(strings.TrimSpace(outcome)) {
	case "fail", "failure":
		return true
	default:
		return false
	}
}

func isOrchestratedSuccessOutcome(outcome string) bool {
	switch strings.ToLower(strings.TrimSpace(outcome)) {
	case "success", "all_passed", "task_passed", "completed":
		return true
	default:
		return false
	}
}

func truncateOrchestratedFeedback(s string, max int) string {
	s = sanitizeRetryFeedbackForLLM(s)
	s = strings.TrimSpace(s)
	if max <= 0 || len(s) <= max {
		return s
	}
	return "...(truncated)\n" + s[len(s)-max:]
}

// htmlRetryDumpRE matches curl false-positives (agent-console Svelte HTML on :8080).
var htmlRetryDumpRE = regexp.MustCompile(`(?is)<!doctype html>[\s\S]*?</html>`)

// assistantToolCallRE strips model-native tool-call format emitted by some API
// providers (e.g. "ASSISTANT (tool call) Write\n...\nASSISTANT (tool result)").
var assistantToolCallRE = regexp.MustCompile(`(?is)\bASSISTANT\s*\(tool\s+(call|result)\)[^\n]*\n?`)

// sanitizeRetryFeedbackForLLM strips huge HTML verify noise before the next LLM turn.
func sanitizeRetryFeedbackForLLM(s string) string {
	if s == "" {
		return s
	}
	if htmlRetryDumpRE.MatchString(s) {
		s = htmlRetryDumpRE.ReplaceAllString(s, "\n[verify output: unrelated HTML on :8080 — not Link Shelf; use go mod tidy only in project_setup]\n")
	}
	return s
}

// shouldSkipPlanningAutoComplete blocks planning auto-complete while plan_review rework is pending
// or while docs would still fail plan_review (e.g. architecture store API drift).
func shouldSkipPlanningAutoComplete(task *orchestrator.Task, townRoot, rig string, v orchestrator.WorkflowValidation) bool {
	if task == nil || task.State != "planning" {
		return false
	}
	// After a plan_review bounce we still require the MECHANICAL plan_review
	// gate to pass before trusting auto-complete. But once that gate passes,
	// the artifacts satisfy review's objective requirements — blocking
	// auto-complete any longer only invites endless 20-turn timeouts on weak
	// models that never synthesize terminal JSON (fin: 14 attempts, all
	// "artifacts validated" work left unclaimed).
	if townRoot != "" && rig != "" {
		if err := orchestrator.ValidatePlanningPhaseGate(townRoot, rig, "plan_review", v); err != nil {
			return true
		}
	}
	return false
}

// shouldSkipImplementationAutoComplete blocks auto-complete after QA/tester rework or while
// go.mod still fails SPEC validation (go mod tidy alone is not enough).
func shouldSkipImplementationAutoComplete(task *orchestrator.Task, townRoot, rig string, v orchestrator.WorkflowValidation) bool {
	if task == nil || task.State != "implementation" {
		return false
	}
	// QA and tester rework both require real fix work — auto-complete would skip the
	// LLM entirely and bounce straight back to review (test_review ↔ implementation loop).
	if task.PendingRework != nil &&
		(task.PendingRework.FromState == "qa_review" || task.PendingRework.FromState == "test_review") {
		return true
	}
	if townRoot == "" || rig == "" || !orchestrator.WorkflowUsesGo(v) {
		return false
	}
	scoped := v.ForActivePhase()
	hasGoMod := false
	for _, f := range scoped.RequiredFiles {
		if strings.HasSuffix(filepath.ToSlash(f), "/go.mod") || f == "go.mod" {
			hasGoMod = true
			break
		}
	}
	if !hasGoMod {
		return false
	}
	rigDir := rigMayorRigDir(townRoot, rig)
	return orchestrator.ValidateGoModFile(rigDir, scoped) != nil
}

// formatWorkflowReworkBlock returns cross-step failure context (e.g. QA plan_review → planner).
func scopeReworkFeedback(feedback string) string {
	if feedback == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("Only findings actionable for the current step are in scope. Ignore any instructions below that target unrelated implementation code, tests, cache files, git history, or workflow state.\n\n")
	for _, line := range strings.Split(feedback, "\n") {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "git reset") || strings.Contains(lower, "git clean") ||
			strings.Contains(lower, "rm -rf") || strings.Contains(lower, "node_modules") ||
			strings.Contains(lower, "code-cache") || strings.Contains(lower, "cache json") ||
			strings.Contains(lower, "workflow state") {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

func formatWorkflowReworkBlock(task *orchestrator.Task, townRoot, rig string) string {
	if task == nil || task.PendingRework == nil {
		return ""
	}
	r := task.PendingRework
	if r.FromState == task.State && !(task.State == "test_review" && len(r.TestRepairFiles) > 0) && !(task.State == "spec_review") {
		return ""
	}
	var b strings.Builder
	if task.State == "spec_review" && r.FromState == "spec_review" {
		b.WriteString("## Human SPEC review completed — verify SPEC.md before proceeding\n")
		b.WriteString("The human operator was notified with the following recommendations:\n")
		if r.Summary != "" {
			b.WriteString(fmt.Sprintf("%s\n\n", r.Summary))
		}
		b.WriteString("Verify that SPEC.md is now self-consistent. If all checks pass, run `gt rig spec-index --force <rig>` and report success. If genuine contradictions still remain, report pause again with updated recommendations.\n")
		return b.String()
	}
	if task.State == "test_review" && r.FromState == "test_review" && len(r.TestRepairFiles) > 0 {
		b.WriteString("## Review the original test finding again\n")
		b.WriteString(r.Summary + "\n")
		b.WriteString("Read the repaired files and check the specific scenarios above; a changed file or green test run alone does not establish coverage. In test-report.md explain how each finding is covered and include one line for each repaired file in this exact format: - Evidence: {\"file\":\"relative/path\",\"line\":1,\"excerpt\":\"exact source line\"}. The excerpt must be a real assertion relevant to the finding. If coverage is still missing, report failure; if the finding or test plan is wrong, report plan_gap with evidence.\n")
		return b.String()
	}
	if r.FromState == "spec_analysis" && task.State == "spec_review" {
		b.WriteString("## Analyst spec analysis findings\n")
		if r.AgentID != "" {
			b.WriteString(fmt.Sprintf("- Reported by: %s (workflow %s)\n", r.AgentID, task.WorkflowID))
		}
		if r.Summary != "" {
			b.WriteString(fmt.Sprintf("- Summary: %s\n", r.Summary))
		}
		if r.Feedback != "" && r.Feedback != r.Summary {
			b.WriteString(fmt.Sprintf("- Details: %s\n", r.Feedback))
		}
		b.WriteString("\nVet the Analyst's findings above against SPEC.md. If verified, formulate recommendations for the human operator and report pause. If invalid, report failure to return to spec_analysis. If already clean, run spec-index and report success.\n")
		return b.String()
	}
	b.WriteString("## Prior step failed — fix before completing this step\n")
	b.WriteString(fmt.Sprintf("- Failed step: %s (workflow %s)\n", r.FromState, task.WorkflowID))
	b.WriteString(fmt.Sprintf("- Your step now: %s\n", task.State))
	if r.AgentID != "" {
		b.WriteString(fmt.Sprintf("- Reported by: %s\n", r.AgentID))
	}
	b.WriteString(fmt.Sprintf("- Outcome: %s\n", r.Outcome))
	if r.Summary != "" {
		b.WriteString(fmt.Sprintf("- Summary: %s\n", r.Summary))
	}
	if r.Feedback != "" {
		b.WriteString("\n### Details from the failed review\n")
		b.WriteString(scopeReworkFeedback(r.Feedback))
		b.WriteString("\n")
	}
	if orchestrator.PlanReviewSummarySaysPlanOK(r.Summary) {
		b.WriteString("\nFix only what the QA summary names (beads/paths). plan.md size was already accepted.\n")
	} else {
		b.WriteString("\nAddress the issues above. Use bead IDs and paths from command output — do not invent IDs.\n")
	}
	v := taskValidation(townRoot, task).ForActivePhase()
	if v.HasPhasedDelivery() && (task.State == "planning" || task.State == "implementation") {
		b.WriteString(fmt.Sprintf("\n### Phased Delivery Scope (%s)\n", v.ActivePhaseID()))
		b.WriteString("Only files and beads assigned to the active phase (" + v.ActivePhaseID() + ") are in scope. If review findings or tests reference files or beads from other phases, those findings are DEFERRED to those phases. Do NOT create beads for other phases or report failure because of them. When the active phase is covered, return success.\n")
	}
	b.WriteString(workflowReworkHints(r.FromState, task.State, rig, r.Summary, v))
	if task.State == "implementation" && (r.Outcome == "failure" || r.Outcome == "timeout") {
		if r.FromState == "test_review" && len(r.TestRepairFiles) > 0 {
			b.WriteString("\nThe named test repairs must change the cited test files before closing their beads. Green verification alone is not a repair. If the finding is incorrect, report plan_gap with concrete evidence instead of making a cosmetic edit.\n")
		}
		b.WriteString("\nUse **sed -i** or **patch** on internal packages; **cmd/…/main.go may use heredoc** when wiring is broken. Use store/handler APIs from **Dependency packages** — do not invent symbols.\n")
	}
	runner := newStateRunner(task, "", rig)
	runner.v = v
	runner.promptVars["rig"] = rig
	b.WriteString(runner.retryHint())
	return b.String()
}

func workflowReworkHints(fromState, toState, rig, summary string, v orchestrator.WorkflowValidation) string {
	if fromState == "plan_review" && toState == "planning" {
		worktree := "<rig>/mayor/rig"
		if rig != "" {
			worktree = rig + "/mayor/rig"
		}
		if orchestrator.PlanReviewSummarySaysPlanOK(summary) {
			return fmt.Sprintf(`
### Plan review failed — repair beads (plan.md is OK)
1. Read the QA **summary** above — fix duplicate or missing implementation beads only.
2. `+"`"+`CMD: export BEADS_DIR=$GT_ROOT/%s/.beads && cd %s && bd list --status=open --flat --limit=0`+"`"+`
3. Delete duplicate beads: `+"`"+`bd delete <id-from-bd-list> --force`+"`"+` (only IDs from bd list output).
4. Create missing beads with `+"`"+`bd create`+"`"+` — one per required path (implement-prefix in title).
5. Do **not** pad or rewrite `+"`"+`plan.md`+"`"+` unless the summary says it is too small.
`, rig, worktree)
		}
		return fmt.Sprintf(`
### Plan review failed — repair beads and plan.md
1. Read the QA **summary** and details above (duplicate paths, missing files, weak plan.md).
2. `+"`"+`CMD: export BEADS_DIR=$GT_ROOT/%s/.beads && cd %s && bd list --status=open --flat --limit=0`+"`"+`
3. Delete duplicate bad beads: `+"`"+`bd delete <id-from-bd-list> --force`+"`"+` (only IDs from bd list).
4. Create missing beads with `+"`"+`bd create`+"`"+` — one per required path in architecture (implement-prefix in title).
5. Rewrite `+"`"+`plan.md`+"`"+` (≥ min size) listing real bead IDs from bd output. Do not invent IDs.
`, rig, worktree)
	}
	if fromState == "qa_review" && toState == "design" {
		return "\n### QA escalated architecture rework — do this first\n" +
			"1. Read the QA **summary** and smoke/curl output above — unit tests passed; the **architecture** is wrong.\n" +
			"2. Read the full existing architecture.md and amend only the QA-named defects with sed -i or patch; preserve unrelated sections and completed-phase contracts. Do not regenerate the document or delete implementation files.\n" +
			"3. Align with SPEC.md; resolve contradictions (wrong paths in the HTTP table, missing POST routes, SPA using bare paths instead of /# anchors).\n" +
			"4. wc -c architecture.md ≥ minimum, then JSON success — the planner will update plan.md and beads next.\n"
	}
	if fromState == "design_review" && toState == "design" {
		return "\n### Design review failed — preserve what QA approved\n" +
			"1. Read the QA **summary** and details above — it names the specific architecture.md defects (workflow profile collisions, db paths, route drift, Docker judge failures).\n" +
			"2. **First read the existing architecture.md to see what QA already approved:** `CMD: cat " + rig + "/mayor/rig/architecture.md` — keep everything QA did not reject.\n" +
			"3. Fix **only** the named issues and directly affected references with `sed -i` or `patch`. Preserve unrelated content and completed-phase contracts; do not rewrite from scratch.\n" +
			"4. Match SPEC paths verbatim; resolve basename collisions exactly as QA describes.\n" +
			"5. Implementation code, tests, caches, git history, and workflow state are out of scope for this step; do not edit or reset them.\n" +
			"6. `CMD: wc -c architecture.md` ≥ minimum, then JSON success.\n"
	}
	if fromState != "qa_review" || toState != "implementation" {
		return ""
	}
	worktree := "<rig>/mayor/rig"
	if rig != "" {
		worktree = rig + "/mayor/rig"
	}
	layout := v.LayoutRootDir()
	prefix := strings.TrimSpace(v.BeadTitleContains)
	if prefix == "" {
		prefix = "implement prefix from profile"
	}
	return fmt.Sprintf(`
### QA sent you back — do this first
1. Fix the **specific** issues in the QA summary and command output (paths under %s/, tests, stubs). If QA reported **smoke/404/curl** failures, fix **handlers** and **web/** (routes + index.html asset paths) — not only package unit tests.
2. `+"`"+`CMD: bash -lc 'cd %s && bd list --status=open'`+"`"+` — pick a bead whose title contains %q (handler/web beads first when smoke failed).
3. If **no** open implement beads: `+"`"+`bd list --status=closed`+"`"+`, find closed implement beads, reopen one with `+"`"+`bd update <id-from-bd-list> --status=open`+"`"+`, then fix code and `+"`"+`bd close <id-from-bd-list>`+"`"+`.
4. **Never** invent bead IDs — copy only from bd list output for this rig.
5. **Incremental fixes only** — existing files must use `+"`"+`sed -i`+"`"+` or `+"`"+`patch`+"`"+`, not `+"`"+`cat > path <<'EOF'`+"`"+` full rewrites. Use heredoc only for **new** files.
6. **Do not** send JSON success until runtime issues are fixed; gt-agent will not auto-complete implementation on unit tests alone while QA rework is pending.
`, layout, worktree, prefix)
}

// formatOrchestratedRetryBlock returns prior-attempt context for the next LLM session.
func formatOrchestratedRetryBlock(prior *OrchestratedRetry, task *orchestrator.Task, rig string) string {
	if prior == nil || task == nil {
		return ""
	}
	if prior.WorkflowID != task.WorkflowID || prior.State != task.State {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Previous attempt on this step failed\n")
	b.WriteString(fmt.Sprintf("- Workflow: %s state: %s\n", prior.WorkflowID, prior.State))
	b.WriteString(fmt.Sprintf("- Outcome: %s\n", prior.Outcome))
	b.WriteString(fmt.Sprintf("- Summary: %s\n", prior.Summary))
	if prior.Feedback != "" {
		b.WriteString("\n### Command output from that attempt\n")
		b.WriteString(sanitizeRetryFeedbackForLLM(prior.Feedback))
		b.WriteString("\n")
	}
	b.WriteString("\nFix the issues above. Use bead IDs and paths from command output — do not invent IDs.\n")
	if task.State == "implementation" && prior.Outcome == "failure" {
		b.WriteString("\nIf **Implementation progress** or **Active bead looks complete on disk** says the file is already done, run **Verify** + `bd close` for that bead — do not repeat failure JSON.\n")
	}
	if task.State == "implementation" {
		b.WriteString("\nUse **sed -i** or **patch** on internal .go files; **cmd/…/main.go may use heredoc** when Source context shows duplicate or stub handlers. Match APIs in **Dependency packages**.\n")
		if strings.Contains(prior.Feedback, "invalid memory address") && strings.Contains(prior.Feedback, "nil pointer") {
			b.WriteString("\n### LIKELY CAUSE: package-level DB variable is nil\n")
			b.WriteString("The test calls functions that use a package-level `*sql.DB` which was never initialized. Add at the top of the failing test or TestMain:\n")
			b.WriteString("```go\ndb, err := sql.Open(\"sqlite3\", \":memory:\")\nif err != nil { t.Fatal(err) }\n\n// Set the package-level DB variable (check the owning package for the variable name)\npkg.DB = db\n// Call the schema init function from that same package\npkg.InitSchema(db)\n```\n")
			b.WriteString("Import `\"database/sql\"` and the package that owns the DB variable. Do NOT rename handler functions — the nil pointer is a test setup issue only.\n")
		}
		if strings.Contains(prior.Feedback, "got 500 want 200") || strings.Contains(prior.Feedback, "got 404 want 200") {
			b.WriteString("\n### LIKELY CAUSE: wrong working directory for file serving\n")
			b.WriteString("Go tests run with cwd set to the package directory. If the handler serves files relative to the module root, add to TestMain:\n")
			b.WriteString("```go\nfunc TestMain(m *testing.M) {\n    os.Chdir(filepath.Join(\"..\", \"..\")) // go up to module root\n    os.Exit(m.Run())\n}\n```\n")
		}
	}
	runner := newStateRunner(task, "", rig)
	b.WriteString(runner.retryHint())
	return b.String()
}

// updateOrchestratedRetryAfterComplete clears stale retry when the workflow left this step.
// Cross-step failures (e.g. plan_review → planning) must not leave QA retry context that
// replays on the next plan_review after the planner fixes beads.
func updateOrchestratedRetryAfterComplete(state *AgentState, task *orchestrator.Task, outcome, summary, attemptLog, nextState string) {
	if state == nil || task == nil {
		return
	}
	if nextState != "" && nextState != task.State {
		if state.OrchestratedRetry != nil &&
			state.OrchestratedRetry.WorkflowID == task.WorkflowID &&
			state.OrchestratedRetry.State == task.State {
			state.OrchestratedRetry = nil
		}
		return
	}
	updateOrchestratedRetry(state, task, outcome, summary, attemptLog)
}

// updateOrchestratedRetry stores failure context for the next fetch_task or clears it on success.
func updateOrchestratedRetry(state *AgentState, task *orchestrator.Task, outcome, summary, attemptLog string) {
	if state == nil || task == nil {
		return
	}
	if !isOrchestratedFailureOutcome(outcome) {
		if state.OrchestratedRetry != nil &&
			state.OrchestratedRetry.WorkflowID == task.WorkflowID &&
			state.OrchestratedRetry.State == task.State {
			state.OrchestratedRetry = nil
		}
		return
	}
	feedback := attemptLog
	if feedback == "" {
		feedback = summary
	}
	state.OrchestratedRetry = &OrchestratedRetry{
		WorkflowID: task.WorkflowID,
		TemplateID: task.TemplateID,
		State:      task.State,
		Outcome:    outcome,
		Summary:    summary,
		Feedback:   truncateOrchestratedFeedback(feedback, maxOrchestratedRetryFeedback),
		At:         time.Now(),
	}
}

func recordRejectedOrchestratedCompletion(state *AgentState, task *orchestrator.Task, reason, attemptLog string) int {
	if state == nil || task == nil {
		return 0
	}
	count := 1
	if prior := state.OrchestratedRetry; prior != nil &&
		prior.WorkflowID == task.WorkflowID && prior.State == task.State &&
		prior.CompletionRejectionError == reason {
		count = prior.CompletionRejectionCount + 1
	}
	feedback := attemptLog
	if feedback == "" {
		feedback = reason
	}
	state.OrchestratedRetry = &OrchestratedRetry{
		WorkflowID:               task.WorkflowID,
		TemplateID:               task.TemplateID,
		State:                    task.State,
		Outcome:                  "failure",
		Summary:                  reason,
		Feedback:                 truncateOrchestratedFeedback(feedback, maxOrchestratedRetryFeedback),
		CompletionRejectionError: reason,
		CompletionRejectionCount: count,
		At:                       time.Now(),
	}
	return count
}

func taskAllowsOutcome(task *orchestrator.Task, outcome string) bool {
	if task == nil {
		return false
	}
	for _, allowed := range task.AllowedOutcomes {
		if allowed == outcome {
			return true
		}
	}
	return false
}

func shouldEscalateRejectedCompletion(task *orchestrator.Task, outcome string, rejections int) bool {
	return task != nil && task.State == "implementation" && outcome != "failure" &&
		rejections >= maxRepeatedCompletionRejections && taskAllowsOutcome(task, "failure")
}

// outcomeJSONTailRE strips outcome JSON glued onto the end of a CMD line.
var outcomeJSONTailRE = regexp.MustCompile(`(?i)(?:\s*\{[\s]*"outcome"[\s\S]*$)|\s*\{\s*\}\s*$`)

// outcomeJSONLeadingColonRE strips partial JSON the model glues after a verify command
// (e.g. :"all_passed","summary":...), whether at line start or mid-line after a command.
var outcomeJSONLeadingColonRE = regexp.MustCompile(`(?i):\s*"(?:success|all_passed|passed|fail(?:ure)?)"\s*,\s*"summary"\s*:\s*"[^"]*"\s*\}?[\s\S]*$`)

// stripGluedOutcomeJSONFromLine removes outcome JSON glued onto a shell line.
func stripGluedOutcomeJSONFromLine(line string) string {
	var out []string
	for _, l := range strings.Split(line, "\n") {
		l = outcomeJSONTailRE.ReplaceAllString(l, "")
		trimmed := strings.TrimSpace(l)
		if outcomeJSONLeadingColonRE.MatchString(trimmed) {
			if strings.HasPrefix(trimmed, ":") {
				continue
			}
			l = outcomeJSONLeadingColonRE.ReplaceAllString(l, "")
			l = strings.TrimRight(l, " \t")
		}
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// Matches ```cmd: / ```CMD / ```cmd (LLMs often omit the colon).
var markdownFencedCMDRE = regexp.MustCompile("(?im)^```\\s*cmd:?\\s*$")

// stripOutcomeLines removes JSON/outcome lines so they are not fed into shell scripts.
// Heredoc bodies and WRITE/EDIT blocks are copied verbatim so Go braces and JSON files
// (such as package.json or tsconfig.json) are preserved.
func stripOutcomeLinesForCmdParse(response string) string {
	lines := strings.Split(response, "\n")
	var kept []string
	inOutcomeJSON := false
	braceDepth := 0
	heredocTerm := ""
	inNativeBlock := false
	for lineIdx, line := range lines {
		t := strings.TrimSpace(line)
		if heredocTerm != "" {
			kept = append(kept, line)
			if t == heredocTerm {
				heredocTerm = ""
			}
			continue
		}
		if inNativeBlock {
			trimmedClean := strings.Trim(t, "`")
			if trimmedClean == nativeEditWriteEnd || strings.EqualFold(trimmedClean, "---END WRITE---") ||
				isNativeEditEndMarker(t) || strings.HasPrefix(t, ">>>>>>>") {
				inNativeBlock = false
				kept = append(kept, line)
				continue
			}
			if isOrchestratedNativeToolLine(line) || strings.HasPrefix(strings.ToUpper(trimmedClean), "CMD:") {
				inNativeBlock = false
			} else {
				// Inside a WRITE/EDIT body, only strip single-line outcome JSON if the model
				// omitted ---END WRITE--- and emitted {"outcome":...} directly.
				if strings.HasPrefix(t, "{") && strings.Contains(strings.ToLower(t), `"outcome"`) {
					inNativeBlock = false
				} else {
					kept = append(kept, line)
					continue
				}
			}
		}
		trimmedClean := strings.Trim(t, "`")
		upperClean := strings.ToUpper(trimmedClean)
		if strings.HasPrefix(upperClean, "WRITE:") || strings.HasPrefix(upperClean, "EDIT:") {
			inNativeBlock = true
			kept = append(kept, line)
			continue
		}
		if term := detectHeredocTerm(line); term != "" {
			kept = append(kept, line)
			heredocTerm = term
			continue
		}
		if t == "" {
			if !inOutcomeJSON {
				kept = append(kept, line)
			}
			continue
		}
		if !inOutcomeJSON && (t == "{}" || t == "{ }" ||
			(strings.HasPrefix(t, "{") && strings.Contains(strings.ToLower(t), "outcome")) ||
			(t == "{" && looksLikeOutcomeJSONStartAt(lines, lineIdx))) {
			inOutcomeJSON = true
			braceDepth = strings.Count(t, "{") - strings.Count(t, "}")
			if braceDepth <= 0 {
				braceDepth = 1
			}
			continue
		}
		// Model glues the opening JSON brace onto the end of a CMD line
		// (e.g. `go mod download{`), then puts the outcome JSON body on the
		// following lines. Strip the glued `{` from the command and treat the
		// rest of the object (including the orphaned closing `}`) as outcome
		// JSON so only the clean command survives.
		if !inOutcomeJSON && strings.HasSuffix(t, "{") && looksLikeOutcomeJSONStartAt(lines, lineIdx) {
			line = strings.TrimSuffix(line, "{")
			t = strings.TrimSpace(line)
			if t == "" {
				continue
			}
			kept = append(kept, line)
			inOutcomeJSON = true
			braceDepth = 1
			continue
		}
		if inOutcomeJSON {
			braceDepth += strings.Count(t, "{") - strings.Count(t, "}")
			if braceDepth <= 0 {
				inOutcomeJSON = false
			}
			continue
		}
		if cleaned := stripGluedOutcomeJSONFromLine(line); cleaned != line {
			line = cleaned
			t = strings.TrimSpace(line)
			if t == "" {
				continue
			}
		}
		if isOrchestratedOutcomeLine(t) {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(t), "OUTCOME:") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// looksLikeOutcomeJSONStart reports whether the line ending in `{` opens an
// outcome JSON object: the next non-blank, non-CMD lines within the brace block
// must include an `"outcome"` or `"summary"` field before closing `}` or a new tool line.
func looksLikeOutcomeJSONStart(lines []string, line, t string) bool {
	for i, l := range lines {
		if l == line {
			if looksLikeOutcomeJSONStartAt(lines, i) {
				return true
			}
		}
	}
	return false
}

func looksLikeOutcomeJSONStartAt(lines []string, startIdx int) bool {
	if startIdx < 0 || startIdx >= len(lines) {
		return false
	}
	trimmedLine := strings.TrimSpace(lines[startIdx])
	if strings.HasPrefix(trimmedLine, "func ") ||
		strings.HasPrefix(trimmedLine, "func(") ||
		strings.HasPrefix(trimmedLine, "if ") ||
		strings.HasPrefix(trimmedLine, "for ") ||
		strings.HasPrefix(trimmedLine, "switch ") ||
		strings.HasPrefix(trimmedLine, "type ") ||
		strings.HasPrefix(trimmedLine, "var ") ||
		strings.HasPrefix(trimmedLine, "const ") {
		return false
	}
	depth := strings.Count(trimmedLine, "{") - strings.Count(trimmedLine, "}")
	if depth <= 0 {
		depth = 1
	}
	found := false
	for _, n := range lines[startIdx+1:] {
		nt := strings.TrimSpace(n)
		if nt == "" {
			continue
		}
		if strings.Contains(nt, "CMD:") || isOrchestratedNativeToolLine(n) {
			return found
		}
		lower := strings.ToLower(nt)
		if strings.Contains(lower, `"outcome"`) || strings.HasPrefix(lower, `"summary"`) {
			found = true
		}
		depth += strings.Count(nt, "{") - strings.Count(nt, "}")
		if depth <= 0 {
			return found
		}
	}
	return found
}

// isOrchestratedOutcomeLine reports JSON field lines that must not be executed as shell.
func isOrchestratedOutcomeLine(t string) bool {
	if strings.Contains(t, "CMD:") {
		return false
	}
	trimmed := strings.TrimSpace(t)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "outcome:") || strings.HasPrefix(lower, "summary:") {
		return true
	}
	// Do not match bare "{" or "}" — they appear on their own lines in Go heredocs.
	if strings.HasPrefix(trimmed, "{") && strings.Contains(lower, `"outcome"`) {
		return true
	}
	if strings.HasPrefix(trimmed, `"outcome"`) || strings.HasPrefix(trimmed, `"summary"`) {
		return true
	}
	return false
}

// responseHasUnterminatedHeredoc reports whether the model started a heredoc but omitted the closing delimiter line.
func responseHasUnterminatedHeredoc(response string) bool {
	lines := strings.Split(response, "\n")
	var heredocTerm string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if heredocTerm != "" {
			if trimmed == heredocTerm {
				heredocTerm = ""
			}
			continue
		}
		if term := detectHeredocTerm(line); term != "" {
			heredocTerm = term
		}
	}
	return heredocTerm != ""
}

// parseOrchestratedCommands extracts CMD blocks without treating JSON or outcome lines as shell.
func parseOrchestratedCommands(response string) []string {
	response, restoreHeredocs := protectResponseHeredocBodies(response)
	filtered := preprocessOrchestratedResponse(response)
	filtered = stripNativeToolBlocksForCmdParse(filtered)
	filtered = stripOutcomeLinesForCmdParse(filtered)
	filtered = stripModelToolArtifacts(filtered)
	filtered = normalizeMarkdownFencedCMD(filtered)
	cmds, _, _ := parseLLMResponse(filtered)
	cmds = expandGluedOrchestratedCommands(cmds)
	for i := range cmds {
		cmds[i] = restoreHeredocs(cmds[i])
	}
	return cmds
}

// expandGluedOrchestratedCommands splits shell lines that embed CMD: markers mid-command.
func expandGluedOrchestratedCommands(cmds []string) []string {
	var out []string
	for _, c := range cmds {
		c = strings.TrimSpace(c)
		if c == "" || isStandaloneHeredocDelimiter(c) || isOrchestratedShellNoiseLine(c) {
			continue
		}
		if !strings.Contains(c, "CMD:") {
			if fixed, ok := sanitizeOrchestratedShellCommand(c); ok {
				c = fixed
			}
			out = append(out, c)
			continue
		}
		for _, part := range splitInlineCMDs(c) {
			part = strings.TrimSpace(part)
			if fixed, ok := sanitizeOrchestratedShellCommand(part); ok {
				part = fixed
			}
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

// stripModelToolArtifacts removes [TOOL_CALLS] markers, ASSISTANT (tool call)
// blocks, and hallucinated shell output the model pastes after CMD lines
// (common with local LLMs in QA step).
func stripModelToolArtifacts(response string) string {
	// Strip ASSISTANT (tool call) Write/Edit/Read blocks the model may emit
	// in Anthropic-compatible API output format.
	response = assistantToolCallRE.ReplaceAllString(response, "")
	var kept []string
	for _, line := range strings.Split(response, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			kept = append(kept, line)
			continue
		}
		upper := strings.ToUpper(t)
		if strings.Contains(upper, "[TOOL_CALLS]") {
			continue
		}
		if strings.HasPrefix(upper, "TOOL RESULT:") || strings.HasPrefix(upper, "[TOOL RESULT]") || strings.HasPrefix(upper, "TOOL(RESULT)") {
			continue
		}
		if looksLikeHallucinatedShellOutput(t) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// normalizeMarkdownFencedCMD converts ```CMD: / ```cmd: blocks to plain CMD: lines.
func normalizeMarkdownFencedCMD(response string) string {
	response = markdownFencedCMDRE.ReplaceAllString(response, "```CMD")
	// Handle `` ```cmd <command> `` on the same line BEFORE unwrapMarkdownFencedToolBlocks,
	// so the inline regex can match the backtick prefix before it gets stripped.
	response = markdownFencedCmdInlineRE.ReplaceAllString(response, "CMD: $1")
	response = unwrapMarkdownFencedToolBlocks(response)
	response = strings.ReplaceAll(response, "```[TOOL_CALLS]", "\n")
	response = strings.ReplaceAll(response, "[TOOL_CALLS]", "")
	return response
}

var markdownFencedCmdInlineRE = regexp.MustCompile("(?im)^```\\s*cmd:?\\s+(.+)")

// orchestratedTaskRig returns the workflow rig (from fetch_task) when the agent has no GT_RIG.
func orchestratedTaskRig(task *orchestrator.Task, agentRig string) string {
	if agentRig != "" {
		return strings.TrimSpace(agentRig)
	}
	if task != nil && strings.TrimSpace(task.Rig) != "" {
		return strings.TrimSpace(task.Rig)
	}
	return ""
}

// resolveOrchestratedRigName returns the real rig directory name for shell paths.
// Never use the literal string "RIG" in commands — that was a placeholder bug when rig was empty.
func resolveOrchestratedRigName(townRoot, rig string) string {
	rig = strings.TrimSpace(rig)
	if rig != "" {
		return rig
	}
	if r := strings.TrimSpace(os.Getenv("GT_RIG")); r != "" {
		return r
	}
	return discoverOrchestratedRigName(townRoot)
}

// discoverOrchestratedRigName reads the first rig key from rigs.json (mayor/ or town root).
func discoverOrchestratedRigName(townRoot string) string {
	if townRoot == "" {
		return ""
	}
	for _, path := range []string{
		filepath.Join(townRoot, "mayor", "rigs.json"),
		filepath.Join(townRoot, "rigs.json"),
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var cfg struct {
			Rigs map[string]json.RawMessage `json:"rigs"`
		}
		if err := json.Unmarshal(data, &cfg); err != nil || len(cfg.Rigs) == 0 {
			continue
		}
		keys := make([]string, 0, len(cfg.Rigs))
		for k := range cfg.Rigs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return keys[0]
	}
	return ""
}

// rewriteOrchestratedRigPlaceholders fixes commands that copied the old "RIG/mayor/rig"
// placeholder from error hints when the workflow rig variable was empty, and rewrites
// hallucinated absolute town paths (e.g. /home/ubuntu/gt) to the real town root.
func rewriteOrchestratedRigPlaceholders(cmd, townRoot, rig string) (string, bool) {
	rig = strings.TrimSpace(rig)
	if rig == "" {
		return cmd, false
	}
	work := rig + "/mayor/rig"
	out := cmd
	changed := false

	// Protect .beads paths from being made relative (cwd is mayor/rig, so relative "rig/.beads" breaks)
	beadsPlaceholder := "__BEADS_ABS_PLACEHOLDER__"
	beadsPaths := extractBeadsPaths(out)
	for _, p := range beadsPaths {
		out = strings.ReplaceAll(out, p, beadsPlaceholder)
	}
	// Protect {{rig}}/mayor/rig placeholder from rewriteHallucinatedAbsoluteTownRoot,
	// which would replace "mayor/rig" with "<rig>/mayor/rig" → "{{rig}}/finally/mayor/rig".
	rigPlaceholder := "__RIG_MAYOR_RIG_PLACEHOLDER__"
	if strings.Contains(out, "{{rig}}/mayor/rig") {
		out = strings.ReplaceAll(out, "{{rig}}/mayor/rig", rigPlaceholder)
	}

	if townRoot != "" {
		townRoot = strings.TrimRight(filepath.Clean(townRoot), string(filepath.Separator))
		if alt, ok := rewriteHallucinatedAbsoluteTownRoot(out, townRoot, rig, work); ok {
			out = alt
			changed = true
		}
	}
	replacements := []struct{ from, to string }{
		{"{{rig}}/mayor/rig", work},
		{"{{rig}}", rig},
		{"RIG/mayor/rig", work},
		{"$GT_ROOT/RIG/.beads", "$GT_ROOT/" + rig + "/.beads"},
		{"GT_ROOT/RIG/.beads", "GT_ROOT/" + rig + "/.beads"},
		{"cd RIG/mayor/rig", "cd " + work},
		{"cd RIG/", "cd " + rig + "/"},
		{"&& cd RIG/mayor/rig", "&& cd " + work},
	}
	for _, r := range replacements {
		if strings.Contains(out, r.from) {
			out = strings.ReplaceAll(out, r.from, r.to)
			changed = true
		}
	}
	// Restore {{rig}}/mayor/rig placeholder to resolved rig path (the template replacements above
	// can't match because the placeholder was substituted before they ran).
	if strings.Contains(out, rigPlaceholder) {
		out = strings.ReplaceAll(out, rigPlaceholder, work)
		changed = true
	}
	// Restore .beads paths
	for _, p := range beadsPaths {
		out = strings.ReplaceAll(out, beadsPlaceholder, p)
	}

	// Safely replace "rig/mayor/rig" if the LLM output it literally, but avoid matching "ping_rig/..."
	re := regexp.MustCompile(`(^|[^a-zA-Z0-9_])rig/mayor/rig`)
	if re.MatchString(out) {
		out = re.ReplaceAllString(out, "${1}"+work)
		changed = true
	}
	return out, changed
}

// rewriteHallucinatedAbsoluteTownRoot replaces wrong absolute town paths in agent CMD lines.
func rewriteHallucinatedAbsoluteTownRoot(cmd, townRoot, rig, work string) (string, bool) {
	out := cmd
	changed := false
	// ~/gt/<rig>/... from town cwd — never replace bare "/gt" (breaks ~/gt/ → ~<rig>).
	if strings.Contains(out, "~/gt/") {
		out = strings.ReplaceAll(out, "~/gt/", "")
		changed = true
	}
	// Handle ~/gt/mayor/rig (missing rig name) → <rig>/mayor/rig
	// The LLM sometimes omits the rig name, using ~/gt/mayor/rig instead of ~/gt/<rig>/mayor/rig
	if strings.Contains(out, "mayor/rig") && !strings.Contains(out, rig+"/mayor/rig") {
		out = strings.ReplaceAll(out, "mayor/rig", rig+"/mayor/rig")
		changed = true
	}
	if strings.Contains(out, "~$GT_ROOT") {
		out = strings.ReplaceAll(out, "~$GT_ROOT", "$GT_ROOT")
		changed = true
	}
	for _, wrongRoot := range []string{"/home/ubuntu/gt", "/workspace/gt"} {
		if strings.Contains(out, wrongRoot) {
			out = strings.ReplaceAll(out, wrongRoot, townRoot)
			changed = true
		}
	}
	rigWorkAbs := townRoot + string(filepath.Separator) + filepath.FromSlash(work)
	// Leave correct absolute mayor/rig paths alone (e.g. …/mayor/rig/.venv/bin/python3).
	// Replacing them with relative testgt5/mayor/rig breaks venv when cwd is already mayor/rig.
	if strings.Contains(out, rigWorkAbs+"/.venv") {
		out = strings.ReplaceAll(out, rigWorkAbs+"/.venv", ".venv")
		changed = true
	} else if strings.Contains(out, rigWorkAbs) && !strings.Contains(out, "$GT_ROOT") {
		repl := work
		if strings.Contains(out, "$GT_ROOT") {
			repl = "$GT_ROOT/" + work
		}
		out = strings.ReplaceAll(out, rigWorkAbs, repl)
		changed = true
	}
	rigAbs := townRoot + string(filepath.Separator) + rig
	if strings.Contains(out, rigAbs+"/") {
		// Don't rewrite .beads paths — they must stay absolute since cwd is mayor/rig
		// and relative "rig/.beads" would resolve to mayor/rig/rig/.beads (wrong).
		// Use a placeholder for the beads path, replace others, then restore.
		beadsPlaceholder := "__BEADS_PLACEHOLDER__"
		out = strings.ReplaceAll(out, rigAbs+"/.beads", beadsPlaceholder)
		repl := rig + "/"
		if strings.Contains(out, "$GT_ROOT") {
			repl = "$GT_ROOT/" + rig + "/"
		}
		out = strings.ReplaceAll(out, rigAbs+"/", repl)
		out = strings.ReplaceAll(out, beadsPlaceholder, rigAbs+"/.beads")
		changed = true
	}
	return out, changed
}

// extractBeadsPaths finds all absolute filesystem paths containing ".beads" in the command.
// These must stay absolute because the working directory is mayor/rig and
// relative "rig/.beads" would resolve to mayor/rig/rig/.beads (wrong).
func extractBeadsPaths(cmd string) []string {
	var paths []string
	// Match absolute paths like /home/.../rig/.beads or /path/to/rig/.beads
	// Exclude placeholder patterns like $GT_ROOT/RIG/.beads
	re := regexp.MustCompile(`/[^\s;&|()<>"']*\.beads`)
	matches := re.FindAllString(cmd, -1)
	for _, m := range matches {
		if filepath.IsAbs(m) && !strings.Contains(m, "RIG") && !strings.Contains(m, "GT_ROOT") {
			paths = append(paths, m)
		}
	}
	return paths
}

func rigMayorRigDir(townRoot, rig string) string {
	if rig == "" {
		return filepath.Join(townRoot, "mayor", "rig")
	}
	return filepath.Join(townRoot, rig, "mayor", "rig")
}

func isArchitectureMDHeredoc(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "architecture.md") && strings.Contains(lower, "<<")
}

// isArchitectureMDWriteCommand reports shell commands that create/overwrite architecture.md.
func isArchitectureMDWriteCommand(cmd string) bool {
	if isArchitectureMDHeredoc(cmd) {
		return true
	}
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "architecture.md") {
		return false
	}
	return strings.Contains(lower, ">") || strings.Contains(lower, "tee ") ||
		strings.Contains(lower, "cp ") || strings.Contains(lower, "mv ") ||
		strings.Contains(lower, "sed -i") || strings.Contains(lower, "patch ")
}

func isPlanMDHeredoc(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "plan.md") && strings.Contains(lower, "<<")
}

func isPlanMDWriteCommand(cmd string) bool {
	if isPlanMDHeredoc(cmd) {
		return true
	}
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "plan.md") {
		return false
	}
	return strings.Contains(lower, ">") || strings.Contains(lower, "tee ")
}

func isPlanMDSizeCheckCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "wc") && strings.Contains(lower, "plan.md")
}

func planMDMeetsMinSize(townRoot, rig string, v orchestrator.WorkflowValidation) bool {
	rigDir := rigMayorRigDir(townRoot, rig)
	path := filepath.Join(rigDir, "plan.md")
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Size() >= orchestrator.EffectiveMinPlanBytes(rigDir, v)
}

func isTestPlanMDWriteCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "test_plan.md") {
		return false
	}
	return strings.Contains(lower, ">") || strings.Contains(lower, "tee ") || strings.Contains(lower, "<<")
}

func isTestPlanMDSizeCheckCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "wc") && strings.Contains(lower, "test_plan.md")
}

func testPlanMDMeetsMinSize(townRoot, rig string, v orchestrator.WorkflowValidation) bool {
	return orchestrator.TestPlanMeetsMinSize(rigMayorRigDir(townRoot, rig), v)
}

// symlinkRelativeTargetRE matches `ln -s` (or `ln -sf`, `ln -sfn`, etc.) followed by a relative
// target path (starting with . or ..). Rewriting the cd prefix of such a command
// would break the relative-path resolution.
var symlinkRelativeTargetRE = regexp.MustCompile(`\bln\s+(?:-\S+\s+)*-s\w*\s+(\.\.?)(?:/|\s|$)`)

// hasSymlinkWithRelativeTarget reports whether cmd creates a symlink with a relative target.
func hasSymlinkWithRelativeTarget(cmd string) bool {
	return symlinkRelativeTargetRE.MatchString(strings.ToLower(cmd))
}

// rewriteBackendPathAfterCD fixes paths like rig/mayor/rig/<layout>/... after cd into mayor/rig.
// Uses profile layout_root when set; otherwise "backend" for legacy Python rigs.
func rewriteBackendPathAfterCD(cmd, rig, layoutRoot string) (string, bool) {
	// Disabled: CWD is town root (not mayor/rig), so the full path including
	// mayor/rig/ is correct. Stripping it produces a path that doesn't exist.
	_ = cmd
	_ = rig
	_ = layoutRoot
	return cmd, false
}

// cdPrefixMayorRig prepends `cd <rig>/mayor/rig &&` to bare CMD: lines that lack a cd prefix
// but reference file paths. This fixes the common LLM mistake of dropping the cd prefix in
// multi-CMD responses — each CMD: line is processed independently so a cd on line 1 does not
// carry to line 2.
func cdPrefixMayorRig(cmd, rig string) (string, bool) {
	rig = strings.TrimSpace(rig)
	if rig == "" || cmd == "" {
		return cmd, false
	}
	lower := strings.TrimSpace(strings.ToLower(cmd))
	if lower == "" {
		return cmd, false
	}
	if strings.HasPrefix(lower, "cd ") {
		// Skip absolute cds and cds that already point into mayor/rig.
		rest := strings.TrimSpace(cmd[3:])
		if strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, "~") {
			return cmd, false
		}
		restLower := strings.ToLower(rest)
		mayorRig := strings.ToLower(rig + "/mayor/rig")
		if strings.HasPrefix(restLower, mayorRig) {
			return cmd, false
		}
		// Rewrite cd <rig>/<subdir> → cd <subdir> then prepend mayor/rig.
		// The LLM generates paths like "cd finally/frontend" which is wrong —
		// the correct path is "cd frontend" from mayor/rig.
		rigPrefix := strings.ToLower(rig + "/")
		if strings.HasPrefix(restLower, rigPrefix) {
			rest = strings.TrimSpace(rest[len(rigPrefix):])
		}
		andIdx := strings.Index(rest, " && ")
		if andIdx < 0 {
			return "cd " + rig + "/mayor/rig && cd " + rest, true
		}
		return "cd " + rig + "/mayor/rig && cd " + rest[:andIdx] + rest[andIdx:], true
	}
	if strings.HasPrefix(lower, "export ") || strings.HasPrefix(lower, "source ") {
		return cmd, false
	}
	if strings.HasPrefix(lower, ". ") {
		return cmd, false
	}
	if strings.Contains(lower, "$gt_root") || strings.Contains(lower, "~/gt") {
		return cmd, false
	}
	if strings.HasPrefix(lower, "#") || strings.HasPrefix(lower, "echo ") {
		return cmd, false
	}
	// If command already references the rig path or has a mayor/rig cd, skip.
	if commandHasRigPathContext(cmd, rig) {
		return cmd, false
	}
	// When prepending cd <rig>/mayor/rig &&, strip redundant <rig>/ or ../../
	// from relative arguments in the command, because cwd is now <rig>/mayor/rig.
	normalized := cmd
	rigPrefix := rig + "/"
	if strings.Contains(normalized, rigPrefix) && !strings.Contains(normalized, rig+"/mayor/rig") {
		normalized = strings.ReplaceAll(normalized, rigPrefix, "")
	}
	rigSpace := " " + rig + " "
	if strings.Contains(normalized, rigSpace) {
		normalized = strings.ReplaceAll(normalized, rigSpace, " . ")
	}
	if strings.Contains(normalized, "../../") {
		normalized = strings.ReplaceAll(normalized, "../../", "")
	}
	return "cd " + rig + "/mayor/rig && " + normalized, true
}

// rewritePlanMDPathAfterCD fixes a common planner mistake: after `cd rig/mayor/rig`,
// the model still writes to `rig/mayor/rig/plan.md` (missing from that cwd).
func rewritePlanMDPathAfterCD(cmd, rig string) (string, bool) {
	return rewriteRigDocPathAfterCD(cmd, rig, "plan.md")
}

func rewriteTestPlanMDPathAfterCD(cmd, rig string) (string, bool) {
	return rewriteRigDocPathAfterCD(cmd, rig, "TEST_PLAN.md")
}

// rewriteArchitectureMDPathAfterCD fixes the same mistake for architecture.md in
// the design step: after `cd rig/mayor/rig`, writing `rig/mayor/rig/architecture.md`
// fails (path is relative to the new cwd), so the heredoc errors out and the
// "written this run" guard blocks a legitimate update.
func rewriteArchitectureMDPathAfterCD(cmd, rig string) (string, bool) {
	return rewriteRigDocPathAfterCD(cmd, rig, "architecture.md")
}

// rewriteSPECMDPathAfterCD fixes the same mistake for SPEC reads: after
// `cd rig/mayor/rig`, `cat rig/mayor/rig/SPEC.md` resolves the doubled path and
// fails with "No such file or directory", so the agent never sees the SPEC.
func rewriteSPECMDPathAfterCD(cmd, rig string) (string, bool) {
	return rewriteRigDocPathAfterCD(cmd, rig, "SPEC.md")
}

// rewriteRigDocPathAfterCD rewrites `cd rig/mayor/rig && ... > rig/mayor/rig/<doc>`
// to use the bare `<doc>` after the cd, mirroring the correct cwd-relative path.
// Only checks the shell preamble (before heredoc <<) for `cd` to avoid false matches
// on `cd` inside heredoc bodies (e.g. `cd pingapp && go test` in architecture.md).
func rewriteRigDocPathAfterCD(cmd, rig, doc string) (string, bool) {
	rigName := strings.TrimSpace(rig)
	if rigName == "" {
		return cmd, false
	}
	mayorRig := rigName + "/mayor/rig"
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, strings.ToLower(doc)) {
		return cmd, false
	}
	shellPortion := designCommandShellPortion(cmd)
	shellLower := strings.ToLower(shellPortion)
	cdMayorRig := "cd " + strings.ToLower(mayorRig)
	cdMayorRigDot := "cd ./" + strings.ToLower(mayorRig)
	if !strings.Contains(shellLower, cdMayorRig) && !strings.Contains(shellLower, cdMayorRigDot) {
		return cmd, false
	}
	wrong := mayorRig + "/" + doc
	if !strings.Contains(cmd, wrong) {
		return cmd, false
	}
	return strings.ReplaceAll(cmd, wrong, doc), true
}

// rewritePlanMDWCFromTownRoot rewrites bare `wc -c plan.md` to `wc -c <rig>/mayor/rig/plan.md`
// so the LLM checks the correct location from townRoot (where sync wrote plan.md).
// Does NOT fire when a `cd` prefix is present — plan_md_after_cd handles that case.
func rewritePlanMDWCFromTownRoot(cmd, rig string) (string, bool) {
	rigName := strings.TrimSpace(rig)
	if rigName == "" {
		return cmd, false
	}
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "wc") || !strings.Contains(lower, "plan.md") {
		return cmd, false
	}
	// If there's already a cd, let plan_md_after_cd handle it.
	if strings.Contains(lower, "cd ") {
		return cmd, false
	}
	// Only rewrite bare "plan.md" — not paths like "backend/plan.md".
	idx := strings.LastIndex(cmd, "plan.md")
	if idx > 0 && cmd[idx-1] != ' ' && cmd[idx-1] != '\t' && cmd[idx-1] != '=' {
		return cmd, false
	}
	fullPath := rigName + "/mayor/rig/plan.md"
	before := cmd[:idx]
	after := strings.Replace(cmd[idx:], "plan.md", fullPath, 1)
	return before + after, true
}

// designCommandShellPortion returns the shell preamble before a heredoc delimiter (<<).
// Architecture.md bodies often mention python3, gt bd, etc. in prose; those must not
// trigger design-step side-effect checks.
func designCommandShellPortion(cmd string) string {
	lower := strings.ToLower(cmd)
	idx := strings.Index(lower, "<<")
	if idx < 0 {
		return cmd
	}
	return strings.TrimSpace(cmd[:idx])
}

// designExecRE matches commands that execute code, start servers, compile, or install
// packages — all forbidden in the design state (architect writes architecture.md only).
var designExecRE = regexp.MustCompile(`(?i)\b(go\s+(run|build|test|mod|install|tool)|python\d?\s|uvicorn|gunicorn|flask\s|django|fastapi|node\s|npm\s|npx\s|yarn\s|pnpm\s|cargo\s|rustc|dotnet\s|docker\s|docker-compose|make\s|cmake\s|pytest|nosetests|pip\s|pip3\s|conda\s|gem\s|bundler)\b`)

// isArchitectureMDInPlaceEdit reports whether the command edits architecture.md in
// place (sed -i, perl -i, etc.) rather than executing code. DesignExecRE must not
// scan sed/perl script text, which legitimately references file names like
// docker-compose.yml or commands like npm inside the document being edited.
func isArchitectureMDInPlaceEdit(lower string) bool {
	if !strings.Contains(lower, "architecture.md") {
		return false
	}
	if strings.Contains(lower, "sed ") || strings.Contains(lower, "sed\t") ||
		strings.Contains(lower, "perl ") || strings.Contains(lower, "perl\t") ||
		strings.Contains(lower, "awk ") || strings.Contains(lower, "tr ") ||
		strings.Contains(lower, "patch ") || strings.Contains(lower, "patch\t") {
		return true
	}
	return false
}

func validateDesignShellSideEffects(lower string) error {
	gitCmd := strings.Contains(lower, "git") &&
		(strings.Contains(lower, " commit") || strings.Contains(lower, " push") || strings.Contains(lower, " add"))
	execEdit := isArchitectureMDInPlaceEdit(lower)
	forbidden := []struct {
		cond bool
		msg  string
	}{
		{!execEdit && gitCmd, "must not run git add/commit/push in design step"},
		{!execEdit && designExecRE.MatchString(lower), "must not run code, servers, builds, or tests in design step — write architecture.md only"},
		{!execEdit && strings.Contains(lower, "pip install"), "must not install packages in design step"},
		{!execEdit && strings.Contains(lower, "gt bd"), "must not create beads in design step (planner)"},
		{!execEdit && strings.Contains(lower, "bd add"), "must not create beads in design step (planner)"},
		{!execEdit && strings.Contains(lower, "mkdir"), "must not mkdir in design step"},
	}
	for _, f := range forbidden {
		if f.cond {
			return fmt.Errorf("%s", f.msg)
		}
	}
	return nil
}

// validateAnalysisCommand blocks analyst scope creep before shell execution.
// The analyst may only read REQUIREMENTS.md, write SPEC.md, and check file sizes.
func validateAnalysisCommand(cmd, rig string) error {
	lower := strings.ToLower(cmd)

	// Heredoc writing SPEC.md is the primary deliverable.
	if strings.Contains(lower, "cat >") && strings.Contains(lower, "spec.md") {
		return nil
	}
	// Reading REQUIREMENTS.md is required.
	if strings.Contains(lower, "cat ") && strings.Contains(lower, "requirements.md") {
		return nil
	}
	// head/tail of REQUIREMENTS.md for reading.
	if (strings.Contains(lower, "head ") || strings.Contains(lower, "tail ")) && strings.Contains(lower, "requirements.md") {
		return nil
	}
	// wc -c on SPEC.md for size verification.
	if strings.Contains(lower, "wc") && strings.Contains(lower, "spec.md") {
		return nil
	}
	// wc -c on REQUIREMENTS.md for understanding scope.
	if strings.Contains(lower, "wc") && strings.Contains(lower, "requirements.md") {
		return nil
	}
	// test -f on SPEC.md or REQUIREMENTS.md for existence checks.
	if strings.Contains(lower, "test -f") && (strings.Contains(lower, "spec.md") || strings.Contains(lower, "requirements.md")) {
		return nil
	}

	return fmt.Errorf("analyst may only read REQUIREMENTS.md, write SPEC.md, and verify file sizes")
}

// commandReferencesSpecDoc reports whether a read-only shell command targets
// SPEC.md, REQUIREMENTS.md, SPEC_AUDIT.md, or a linked multi-doc spec file (e.g. docs/specs/*.md).
func commandReferencesSpecDoc(lower string) bool {
	return strings.Contains(lower, "spec.md") ||
		strings.Contains(lower, "requirements.md") ||
		strings.Contains(lower, "spec_audit.md") ||
		strings.Contains(lower, "docs/") ||
		strings.Contains(lower, ".md")
}

// validateSpecAnalysisCommand blocks scope creep during rig-flow spec analysis.
// Analyst may only inspect SPEC.md, linked spec docs, and REQUIREMENTS.md (strictly read-only).
func validateSpecAnalysisCommand(cmd, rig string) error {
	lower := strings.ToLower(cmd)

	// Analyst is strictly read-only on SPEC.md and linked spec docs during spec analysis.
	if strings.Contains(lower, ">") || strings.Contains(lower, "sed -i") || strings.Contains(lower, "patch") {
		return fmt.Errorf("analyst in spec analysis is read-only and may not write files")
	}

	if (strings.Contains(lower, "cat ") || strings.Contains(lower, "head ") || strings.Contains(lower, "tail ") ||
		strings.Contains(lower, "grep") || strings.Contains(lower, "wc") || strings.Contains(lower, "diff") ||
		strings.Contains(lower, "test -f")) && commandReferencesSpecDoc(lower) {
		return nil
	}
	if (strings.Contains(lower, "ls ") || strings.Contains(lower, "find ")) && strings.Contains(lower, "docs") {
		return nil
	}

	return fmt.Errorf("analyst may only inspect SPEC.md (and linked spec docs under docs/) and verify file contents")
}

// validateSpecReviewCommand blocks scope creep before shell execution.
// QA spec review may inspect REQUIREMENTS.md/SPEC.md/linked spec docs/SPEC_AUDIT.md, or run gt rig spec-index.
// QA is read-only on SPEC.md (Human-in-the-Loop makes all edits).
func validateSpecReviewCommand(cmd, rig string) error {
	lower := strings.ToLower(cmd)

	// QA in spec review is strictly read-only on SPEC.md and linked spec docs.
	if strings.Contains(lower, ">") || strings.Contains(lower, "sed") || strings.Contains(lower, "patch") {
		return fmt.Errorf("QA in spec review is read-only; human operator must edit SPEC.md")
	}

	// Reading REQUIREMENTS.md, SPEC.md, linked spec docs, or SPEC_AUDIT.md.
	if (strings.Contains(lower, "cat ") || strings.Contains(lower, "head ") || strings.Contains(lower, "tail ") ||
		strings.Contains(lower, "grep") || strings.Contains(lower, "wc") || strings.Contains(lower, "diff") ||
		strings.Contains(lower, "test -f")) && commandReferencesSpecDoc(lower) {
		return nil
	}
	if (strings.Contains(lower, "ls ") || strings.Contains(lower, "find ")) && strings.Contains(lower, "docs") {
		return nil
	}
	if strings.Contains(lower, "git diff") || strings.Contains(lower, "git status") {
		return nil
	}
	// gt rig spec-index.
	if strings.Contains(lower, "gt rig spec-index") {
		return nil
	}

	return fmt.Errorf("spec review may only read/diff SPEC.md/linked spec docs/REQUIREMENTS.md/SPEC_AUDIT.md, or run gt rig spec-index")
}

func stripStderrRedirections(s string) string {
	s = strings.ReplaceAll(s, "2>&1", "")
	s = strings.ReplaceAll(s, "2>/dev/null", "")
	s = strings.ReplaceAll(s, "&>/dev/null", "")
	s = strings.ReplaceAll(s, "2>&-", "")
	return s
}

// validateDesignCommand blocks architect scope creep before shell execution.
func validateDesignCommand(cmd, rig string) error {
	lower := strings.ToLower(cmd)
	rigSlash := ""
	if rig != "" {
		rigSlash = strings.ToLower(strings.TrimSpace(rig)) + "/"
	}

	if isArchitectureMDHeredoc(cmd) {
		// Mentioning backend/, python3, gt bd, etc. inside architecture.md body is allowed.
		shell := strings.ToLower(designCommandShellPortion(cmd))
		if err := validateDesignShellSideEffects(shell); err != nil {
			return err
		}
		return nil
	}

	if err := validateDesignShellSideEffects(lower); err != nil {
		return err
	}
	if commandWritesBackend(lower) {
		return fmt.Errorf("must not create or modify backend/ (polecat implements code)")
	}

	// Only check the first line for `>` — trailing model-injected tags (e.g.
	// </rewriting_and_reframing_attempt>) on subsequent lines must not trigger
	// a false-positive file-write rejection.
	firstLine := lower
	if idx := strings.IndexByte(lower, '\n'); idx >= 0 {
		firstLine = lower[:idx]
	}
	cleanFirstLine := stripStderrRedirections(firstLine)
	if strings.Contains(cleanFirstLine, ">") {
		if strings.Contains(firstLine, "architecture.md") {
			return nil
		}
		if strings.Contains(firstLine, rigSlash) || strings.Contains(firstLine, "mayor/rig/") {
			if rig == "" {
				return fmt.Errorf("may only write architecture.md under <rig>/mayor/rig/")
			}
			return fmt.Errorf("may only write architecture.md under %s/mayor/rig/", rig)
		}
	}
	return nil
}

func isPlanningReadOnlyCmd(cmd string) bool {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	if strings.Contains(lower, "<<") {
		return false
	}
	if isBeadCreateCommand(cmd) || isBeadDeleteCommand(cmd) || isBdListOpenCommand(cmd) || strings.Contains(lower, "bd show") {
		return true
	}
	cleanLower := stripStderrRedirections(lower)
	if strings.Contains(cleanLower, ">") && !strings.Contains(cleanLower, "plan.md") {
		return false
	}
	readPrefixes := []string{"head ", "tail ", "cat ", "wc ", "ls ", "stat ", "test ", "grep ", "less ", "more ", "find ", "export ", "cd "}
	for _, p := range readPrefixes {
		if strings.HasPrefix(lower, p) || strings.Contains(lower, " && "+p) {
			return true
		}
	}
	return false
}

func commandWritesBackend(lower string) bool {
	// Bead titles mention backend paths; creating tasks is allowed in planning.
	if strings.Contains(lower, "bd create") || strings.Contains(lower, "bd delete") ||
		strings.Contains(lower, "bd close") || strings.Contains(lower, "bd list") || strings.Contains(lower, "bd show") {
		return false
	}
	// plan.md / architecture.md heredocs describe backend paths in prose; destination is not backend/.
	if (strings.Contains(lower, "plan.md") || strings.Contains(lower, "architecture.md")) &&
		(strings.Contains(lower, "cat >") || strings.Contains(lower, "<<")) {
		return false
	}
	if strings.Contains(lower, "mkdir") && strings.Contains(lower, "backend") {
		return true
	}
	if strings.Contains(lower, "python3") && strings.Contains(lower, "backend") {
		return true
	}
	writePatterns := []string{"> backend/", ">> backend/", "cat >", "tee ", "touch ", "cp ", "mv ", "install "}
	for _, p := range writePatterns {
		if strings.Contains(lower, p) && strings.Contains(lower, "backend/") {
			return true
		}
	}
	return strings.Contains(lower, "/backend/") && strings.Contains(lower, ">")
}

func isBeadCreateCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "bd create") ||
		(strings.Contains(lower, "bd") && strings.Contains(lower, " create"))
}

// extractBeadCreateTitle returns the title string from a bd create command.
func extractBeadCreateTitle(cmd string) string {
	idx := strings.Index(strings.ToLower(cmd), "bd create")
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(cmd[idx+len("bd create"):])
	if rest == "" {
		return ""
	}
	if title := extractCLIFlagValue(rest, "--title", "-t"); title != "" {
		return title
	}
	return takeShellWord(rest)
}

// extractCLIFlagValue reads --flag value or --flag=value (quoted values may contain spaces).
func extractCLIFlagValue(s string, flags ...string) string {
	lower := strings.ToLower(s)
	for _, flag := range flags {
		fl := strings.ToLower(flag)
		search := 0
		for {
			pos := strings.Index(lower[search:], fl)
			if pos < 0 {
				break
			}
			pos += search
			after := pos + len(flag)
			if after < len(s) && s[after] == '=' {
				return takeShellWord(strings.TrimSpace(s[after+1:]))
			}
			if after >= len(s) {
				break
			}
			if s[after] != ' ' && s[after] != '\t' {
				search = pos + 1
				continue
			}
			val := strings.TrimSpace(s[after:])
			if val != "" {
				return takeShellWord(val)
			}
			break
		}
	}
	return ""
}

// takeShellWord returns the first shell token (handles "quoted strings" with spaces).
func takeShellWord(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	switch s[0] {
	case '"':
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) {
				b.WriteByte(s[i+1])
				i++
				continue
			}
			if s[i] == '"' {
				return b.String()
			}
			b.WriteByte(s[i])
		}
		return strings.Trim(s, `"`)
	case '\'':
		if end := strings.IndexByte(s[1:], '\''); end >= 0 {
			return s[1 : 1+end]
		}
		return strings.Trim(s, `'`)
	default:
		if sp := strings.IndexAny(s, " \t"); sp >= 0 {
			return s[:sp]
		}
		return s
	}
}

var bdCloseRE = regexp.MustCompile(`\bbd\s+close\b`)

func isBeadCloseCommand(cmd string) bool {
	return bdCloseRE.MatchString(strings.ToLower(cmd))
}

func isBeadUpdateInProgressCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "bd update") && strings.Contains(lower, "in_progress")
}

func extractBeadIDFromBdUpdate(cmd string) string {
	lower := strings.ToLower(cmd)
	idx := strings.Index(lower, "bd update")
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(cmd[idx+len("bd update"):])
	if rest == "" {
		return ""
	}
	id := strings.Fields(rest)[0]
	return strings.Trim(id, `"'`)
}

func extractBeadIDFromBdClose(cmd string) string {
	lower := strings.ToLower(cmd)
	idx := strings.Index(lower, "bd close")
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(cmd[idx+len("bd close"):])
	if rest == "" {
		return ""
	}
	id := strings.Fields(rest)[0]
	return strings.Trim(id, `"'`)
}

func validateImplementationCommandWithState(cmd, townRoot, rig, activeBead string, v orchestrator.WorkflowValidation, verifyOK bool, scope *orchestrator.ImplementWriteScope, lastVerifyOutput string) error {
	if err := validateImplementationCommand(cmd, rig); err != nil {
		return err
	}
	if err := rigpkg.RejectMayorRigRootShellCommand(cmd, v.LayoutRoot); err != nil {
		return err
	}
	mayorDir := rigMayorRigDir(townRoot, rig)
	if err := validateGoImplementationCommand(cmd, townRoot, rig, mayorDir, activeBead, v, verifyOK); err != nil {
		return err
	}
	if err := validatePythonImplementationCommand(cmd, townRoot, rig, activeBead, v, verifyOK); err != nil {
		return err
	}
	if err := validateNodeImplementationCommand(cmd, v); err != nil {
		return err
	}
	if isPipInstallRequirementsCommand(cmd) {
		if !verifyOK && isPipInstallForActiveBead(cmd, townRoot, rig, activeBead, v) {
			return nil
		}
		if !pythonVerifyOutputSuggestsMissingDeps(lastVerifyOutput) {
			return fmt.Errorf("install dependencies in project_setup — venv and pip install already ran there")
		}
	}
	if err := validateCustomImplementationCommand(cmd, townRoot, rig, activeBead, v, verifyOK); err != nil {
		return err
	}
	if err := validateImplementationBeadFileWrite(cmd, townRoot, rig, activeBead, v, scope, lastVerifyOutput); err != nil {
		return err
	}
	if err := validateImplementationBeadClose(cmd, townRoot, rig, v, verifyOK); err != nil {
		return err
	}
	if err := validateImplementationBeadReopen(cmd, townRoot, rig, v, scope, lastVerifyOutput); err != nil {
		return err
	}
	if activeBead == "" || !isBeadUpdateInProgressCommand(cmd) {
		return nil
	}
	if id := extractBeadIDFromBdUpdate(cmd); id != "" && id != activeBead {
		return fmt.Errorf("only one implement bead may be in_progress at a time (active: %s)", activeBead)
	}
	return nil
}

// validateImplementationBeadReopen blocks reopening implement beads when the queue is done and module tests pass.
// The LLM-failure retry loop must NOT reopen beads whose on-disk work is already verified —
// reopen is only for genuine recovery (timeout/gt restart left files missing or stub).
func validateImplementationBeadReopen(cmd, townRoot, rig string, v orchestrator.WorkflowValidation, scope *orchestrator.ImplementWriteScope, lastVerifyOutput string) error {
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "bd update") || !strings.Contains(lower, "--status=open") {
		return nil
	}
	id := extractBeadIDFromBdUpdate(cmd)
	if id == "" {
		return nil
	}
	// Explicit, file-attributed repair is different from generic recovery. A
	// phase-wide failure alone must not permit reopening arbitrary closed work.
	if scope != nil && scope.QAReworkFromQAReview && scope.BeadCited(id) {
		return nil
	}
	if verifyOutputCitesClosedBead(lastVerifyOutput, townRoot, rig, id, v) {
		return nil
	}
	beadPath := orchestrator.ImplementBeadPathForID(townRoot, rig, id, v)
	if beadPath != "" {
		rigDir := filepath.Join(townRoot, rig, "mayor", "rig")
		assessment := orchestrator.AssessImplementationArtifact(rigDir, beadPath, v)
		if assessment.Status == orchestrator.ArtifactUnavailable {
			return assessment.Err()
		}
		if assessment.Status == orchestrator.ArtifactReady {
			return fmt.Errorf("do not reopen %s — on-disk artifact already verifies green (genuine completion); LLM-failure loop must not go through open-beads route", id)
		}
	}
	// Allow reopen only for the next open implement bead (the one the polecat should work on).
	next, err := orchestrator.NextOpenImplementBead(townRoot, rig, v)
	if err == nil && next != nil && strings.EqualFold(strings.TrimSpace(next.ID), strings.TrimSpace(id)) {
		return nil
	}
	// Block reopening closed beads — the polecat should only work on the active/next open bead.
	if !orchestrator.ImplementationQueueGreen(townRoot, rig, v) {
		return fmt.Errorf("do not reopen %s — work on the current open bead `bd list --status=open`", id)
	}
	return fmt.Errorf("do not reopen implement beads (%s) — go test ./... already passes; send JSON success only", id)
}

func verifyOutputCitesClosedBead(output, townRoot, rig, beadID string, v orchestrator.WorkflowValidation) bool {
	if output == "" || townRoot == "" || rig == "" || beadID == "" {
		return false
	}
	beadPath := orchestrator.ImplementBeadPathForID(townRoot, rig, beadID, v)
	if beadPath == "" {
		return false
	}
	return strings.Contains(strings.ToLower(output), strings.ToLower(beadPath))
}

// validateImplementationBeadFileWrite rejects heredoc/touch writes to paths outside the active or next implement bead.
func validateImplementationBeadFileWrite(cmd, townRoot, rig, activeBead string, v orchestrator.WorkflowValidation, scope *orchestrator.ImplementWriteScope, lastVerifyOutput string) error {
	if reason := orchestrator.RejectFullFileHeredocReason(cmd, townRoot, rig, activeBead, v); reason != "" {
		return fmt.Errorf("%s", reason)
	}
	written := orchestrator.ExtractImplementWritePathFromCmd(cmd, v.LayoutRoot)
	if written == "" {
		return nil
	}
	allowedID := strings.TrimSpace(activeBead)
	if allowedID == "" {
		next, err := orchestrator.NextOpenImplementBead(townRoot, rig, v)
		if err != nil || next == nil {
			return nil
		}
		allowedID = next.ID
	}
	allowedPath := orchestrator.ImplementBeadPathForID(townRoot, rig, allowedID, v)
	if closedOnly, err := orchestrator.ImplementPathHasOnlyClosedBeads(townRoot, rig, written, v); err == nil && closedOnly &&
		!orchestrator.AllowedCorrelatedPackageImplementWrite(allowedPath, written, v) &&
		!orchestrator.AllowedPastPhaseTestBugfixWrite(filepath.Join(townRoot, rig, "mayor", "rig"), allowedPath, written, v) {
		var sc orchestrator.ImplementWriteScope
		if scope != nil {
			sc = *scope
		}
		// Beads can only be opened in the current phase: an earlier-phase file whose beads are
		// all closed cannot have its bead reopened while a later phase is active. Return the rig
		// to the owning phase so the bead reopens and the agent can repair the file; phase
		// advancement jumps back to the original phase afterwards.
		if rewindLog, rerr := orchestrator.RewindToPhaseForClosedFile(townRoot, rig, written, v); rerr != nil {
			return rerr
		} else if rewindLog != "" {
			orchestratedPrintf("[gt-agent] %s\n", rewindLog)
			if allowedPath != "" {
				return fmt.Errorf("%s. Edit %s now (its bead is open), run the phase Verify, then `bd close <id>`; the workflow advances back automatically (or edit only %s for %s)", rewindLog, written, allowedPath, allowedID)
			}
			return fmt.Errorf("%s. Edit %s now (its bead is open), run the phase Verify, then `bd close <id>`; the workflow advances back automatically (active bead %s)", rewindLog, written, allowedID)
		}
		if reopened, rerr := orchestrator.ReopenClosedBeadForRework(townRoot, rig, written, v); rerr != nil {
			return rerr
		} else if reopened != "" {
			return nil
		}
		if reopened, rerr := orchestrator.EnsureOpenImplementBeadForRework(townRoot, rig, written, v); rerr != nil {
			return rerr
		} else if reopened != "" {
			return nil
		}
		if !orchestrator.AllowedQAReworkWebImplementWrite(townRoot, rig, allowedID, allowedPath, written, sc, v) {
			if allowedPath != "" {
				return fmt.Errorf("do not overwrite %q — its implement bead is closed (fix via QA rework reopening that bead, or edit only %s for %s)",
					written, allowedPath, allowedID)
			}
			return fmt.Errorf("do not overwrite %q — its implement bead is closed (active bead %s)", written, allowedID)
		}
	}
	if orchestrator.IsStructuralInfraPath(written) {
		return nil
	}
	if allowedPath == "" {
		return nil
	}
	// Scope only (fullReplace false): heredoc/WRITE incremental rules handled above via RejectFullFileHeredocReason.
	return orchestrator.ValidateImplementWritePath(townRoot, rig, activeBead, written, v, false, lastVerifyOutput, scope)
}

func validatePlanningRuntimeCommands(lower string) error {
	for _, blocked := range []struct {
		sub string
		msg string
	}{
		{"go test", "must not run go test in planning — polecat verifies after implementation"},
		{"go build", "must not run go build in planning — polecat verifies after implementation"},
		{"go run", "must not run go run in planning — no server smoke until QA/implementation"},
		{"go vet", "must not run go vet in planning step"},
		{"pytest", "must not run pytest in planning step"},
		{"curl ", "must not run curl/runtime smoke in planning step"},
	} {
		if strings.Contains(lower, blocked.sub) {
			return fmt.Errorf("%s", blocked.msg)
		}
	}
	return nil
}

func validatePlanningShellSideEffects(lower string) error {
	gitCmd := strings.Contains(lower, "git") &&
		(strings.Contains(lower, " commit") || strings.Contains(lower, " push") || strings.Contains(lower, " add"))
	if isPlanningReadOnlyCmd(lower) {
		if gitCmd {
			return fmt.Errorf("must not run git add/commit/push in planning step")
		}
		return nil
	}
	forbidden := []struct {
		cond bool
		msg  string
	}{
		{commandWritesBackend(lower), "must not create or modify backend/ (polecat implements code)"},
		{strings.Contains(lower, "python3"), "must not run python in planning step"},
		{strings.Contains(lower, "pip install"), "must not install packages in planning step"},
		{gitCmd, "must not run git add/commit/push in planning step"},
		{strings.Contains(lower, "mkdir"), "must not mkdir in planning step"},
	}
	for _, f := range forbidden {
		if f.cond {
			return fmt.Errorf("%s", f.msg)
		}
	}
	return nil
}

// shellContainsGitWrite detects real git write commands, not prose like "commits to repo" or ".gitkeep".
func shellContainsGitWrite(lower string) bool {
	if !strings.Contains(lower, "git") {
		return false
	}
	for _, sub := range []string{"git commit", "git push", "git add", "git  commit", "git  add", "git  push"} {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

// stripQuotedPayload removes single- and double-quoted string literals from a command.
// Planner plan.md writes (echo -e "..." >> plan.md, printf '%s\n' '...' >> plan.md) carry
// body prose that may legitimately mention verify/runtime commands (pytest, curl, python3).
// Scanning only the shell portion prevents those inert payload mentions from false-positiving
// while still rejecting commands that actually run pytest/curl (unquoted).
func stripQuotedPayload(cmd string) string {
	var b strings.Builder
	inSingle, inDouble := false, false
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if inDouble && c == '\\' && i+1 < len(cmd) {
			i++
			continue
		}
		switch c {
		case '\'':
			if inDouble {
				b.WriteByte(c)
			} else {
				inSingle = !inSingle
			}
		case '"':
			if inSingle {
				b.WriteByte(c)
			} else {
				inDouble = !inDouble
			}
		default:
			if !inSingle && !inDouble {
				b.WriteByte(c)
			}
		}
	}
	return b.String()
}

// planHeredocBody returns the plan.md heredoc body (after <<), for content-only checks.
func planHeredocBody(cmd string) string {
	lower := strings.ToLower(cmd)
	markers := []string{"<<'eof'", "<<\"eof\"", "<<eof"}
	var start int
	for _, m := range markers {
		if i := strings.Index(lower, m); i >= 0 {
			start = i + len(m)
			break
		}
	}
	if start == 0 {
		return ""
	}
	return cmd[start:]
}

// validatePlanningPlanHeredoc allows plan.md bodies that mention backend/ paths in prose.
func validatePlanningPlanHeredoc(cmd string) error {
	shell := strings.ToLower(designCommandShellPortion(cmd))
	if shellContainsGitWrite(shell) {
		return fmt.Errorf("must not run git add/commit/push in planning step")
	}
	if strings.Contains(shell, "python3") || strings.Contains(shell, "pip install") {
		return fmt.Errorf("must not run python/pip in planning step")
	}
	body := strings.ToLower(planHeredocBody(cmd))
	if strings.Contains(body, "> backend/") || strings.Contains(body, ".py>") {
		return fmt.Errorf("must not write backend source files in planning step")
	}
	return nil
}

// validatePlanningCommand blocks planner scope creep (polecat implements code).
// Database lifecycle and configuration belong to the operator, not the planner.
// Check the entire shell chain before the permissive read/bead-command shortcuts.
var planningDatabaseAdminRE = regexp.MustCompile(`(?i)(?:^|[/\s;|&(])(?:bd|dolt)\s+(?:init|bootstrap|migrate|sql|config\s+(?:set|unset)|dolt\s+(?:set|start|stop|killall|clean-databases|pull|push))\b`)

func validatePlanningCommand(cmd, rig string) error {
	lower := strings.ToLower(cmd)
	rigPrefix := strings.TrimSpace(rig)
	rigSlash := ""
	if rigPrefix != "" {
		rigSlash = strings.ToLower(rigPrefix) + "/"
	}

	if isPlanMDHeredoc(cmd) {
		return validatePlanningPlanHeredoc(cmd)
	}
	// Non-heredoc plan.md writes (echo/printf redirects, tee) carry body prose that may
	// mention pytest/curl/python3 as verify commands. Scan the shell portion only so those
	// inert payload mentions don't false-positive; actual bare runs stay blocked.
	if isPlanMDWriteCommand(cmd) {
		lower = strings.ToLower(stripQuotedPayload(cmd))
	}
	if planningDatabaseAdminRE.MatchString(lower) || strings.Contains(lower, "--reinit-local") ||
		strings.Contains(lower, "--discard-remote") || strings.Contains(lower, "--destroy-token") {
		return fmt.Errorf("planner must not initialize, reset, migrate, reconfigure, or run SQL against the beads database; report the infrastructure error instead of repairing the database")
	}
	if err := validatePlanningRuntimeCommands(lower); err != nil {
		return err
	}

	if strings.Contains(lower, "gt bd add") || strings.Contains(lower, "bd add") {
		return fmt.Errorf("use `cd %s/mayor/rig && bd create --type task --title \"...\"` (gt bd is not the bd CLI)", rigMayorRigPath(rigPrefix))
	}

	if isPlanningReadOnlyCmd(cmd) {
		if strings.Contains(lower, "git") && (strings.Contains(lower, " commit") || strings.Contains(lower, " push") || strings.Contains(lower, " add")) {
			return fmt.Errorf("must not run git add/commit/push in planning step")
		}
		return nil
	}

	if err := validatePlanningShellSideEffects(lower); err != nil {
		return err
	}
	if strings.Contains(lower, ">") {
		if strings.Contains(lower, "plan.md") {
			return nil
		}
		if strings.Contains(lower, ".py>") || strings.Contains(lower, "> backend/") {
			return fmt.Errorf("must not write Python or backend files in planning step")
		}
		if rigSlash != "" && strings.Contains(lower, rigSlash) {
			return fmt.Errorf("may only write plan.md under %s/mayor/rig/", rigPrefix)
		}
	}
	return nil
}

func validatePlanningCommandWithProfile(cmd, townRoot, rig string, v orchestrator.WorkflowValidation) error {
	shell := strings.ToLower(designCommandShellPortion(cmd))
	if strings.Contains(shell, "gt rig sync-planning") && strings.Contains(shell, "--force") {
		return fmt.Errorf("forced planning sync replaces authored acceptance criteria with a scaffold; run gt rig sync-planning without --force to repair beads, then amend plan.md and re-read it before success")
	}
	if err := validatePlanningCommand(cmd, rig); err != nil {
		return err
	}
	if err := rigpkg.RejectMayorRigRootShellCommand(cmd, v.LayoutRoot); err != nil {
		return err
	}
	if isBeadCreateCommand(cmd) {
		if title := extractBeadCreateTitle(cmd); title != "" {
			if err := orchestrator.ValidatePlanningBeadCreate(townRoot, rig, title, v); err != nil {
				return err
			}
		}
	}
	return nil
}

var bdPlaceholderIDRE = regexp.MustCompile(`<[a-zA-Z][a-zA-Z0-9_-]*>`)

// validateImplementationCommand blocks gt bd hallucinations; polecat uses bare bd in rig workdir.
func validateImplementationCommand(cmd, rig string) error {
	lower := strings.ToLower(cmd)
	if err := validateImplementationBeadPlaceholder(cmd, "", rig); err != nil {
		return err
	}
	if strings.Contains(lower, "```") {
		return fmt.Errorf("do not wrap commands in markdown code fences")
	}
	if strings.HasPrefix(strings.TrimSpace(lower), "<<eof") ||
		(strings.Contains(lower, "<<") && !strings.Contains(lower, "cat ")) {
		return fmt.Errorf("use cat <<'EOF' > path for heredocs")
	}
	if strings.Contains(lower, "gt bd ") || strings.HasPrefix(strings.TrimSpace(lower), "gt bd") {
		return fmt.Errorf("use bare `bd` from %s (gt bd is gt bead, not the bd CLI)", rigMayorRigPath(rig))
	}
	for _, bad := range []string{"gt bead claim", "gt bead close", "gt bd claim", "gt bd close", "bd claim", "bd add "} {
		if strings.Contains(lower, bad) {
			return fmt.Errorf("use bd update/close from rig workdir, not %q", bad)
		}
	}
	if strings.Contains(lower, "git push") {
		return fmt.Errorf("do not push to remote during orchestrator implementation (local commits only)")
	}
	if strings.Contains(lower, ".beads") && (strings.Contains(lower, "rm -rf") || strings.Contains(lower, "rm -r ")) {
		return fmt.Errorf("do not delete the rig .beads database during implementation — use bd list --status=closed and bd update <id> --status=open")
	}
	if strings.Contains(lower, "rm -rf") || strings.Contains(lower, "rm -r ") {
		mayor := strings.ToLower(rigMayorRigPath(rig))
		if strings.Contains(lower, mayor) && !strings.Contains(lower, ".beads") {
			return fmt.Errorf("do not rm -rf under %s during implementation — use EDIT:/WRITE: on the active bead file", rigMayorRigPath(rig))
		}
		if commandRemovesRigRoot(cmd, rig) {
			return fmt.Errorf("do not delete the rig root directory %s — this would destroy the rig; use EDIT:/WRITE: on the active bead file instead", rigRootDisplay(rig))
		}
	}
	if commandRemovesRigFromRegistry(cmd, rig) {
		return fmt.Errorf("do not run `gt rig remove`/`gt rig delete` for %s during implementation — it unregisters the rig and wipes rigs.json; rigs may only be removed manually from the shell", rigRootDisplay(rig))
	}
	if strings.Contains(lower, "bd init") {
		return fmt.Errorf("do not run bd init during implementation — beads already exist; use bd list --status=closed")
	}
	if isGitAddEntireWorktree(lower) {
		return fmt.Errorf("do not git add entire worktree — stage a path (e.g. git add -A <layout_root>/) from %s", rigMayorRigPath(rig))
	}
	for _, artifact := range []string{"/typescript", ".claude/", ".gt-agent", ".runtime/", "bookmarks.txt", "dummy.py", "plan_complete.js"} {
		if strings.Contains(lower, artifact) {
			return fmt.Errorf("do not commit agent artifacts (%s)", artifact)
		}
	}
	return nil
}

func validateImplementationBeadPlaceholder(cmd, townRoot, rig string) error {
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "bd ") && !strings.Contains(lower, "bd\t") {
		return nil
	}
	for _, literal := range []string{
		"<id-from-bd-list>", "<bead-id>", "<identified-bead-id>", "<bead_id>",
		"<te-xxx>", "<id>", "bead_id", "identified-bead-id",
	} {
		if strings.Contains(lower, literal) {
			return fmt.Errorf("use a real bead ID from `bd list` output (e.g. %s) — not placeholder %q",
				beadIDExample(townRoot, rig), literal)
		}
	}
	if strings.Contains(cmd, "BEAD_ID") {
		return fmt.Errorf("replace BEAD_ID with a real ID from `bd list` output (e.g. %s)", beadIDExample(townRoot, rig))
	}
	if bdPlaceholderIDRE.MatchString(cmd) {
		return fmt.Errorf("do not use angle-bracket placeholders in bd commands — copy IDs from `bd list` (e.g. %s)",
			beadIDExample(townRoot, rig))
	}
	if err := validateBdCommandBeadID(cmd, townRoot, rig); err != nil {
		return err
	}
	return nil
}

func validateBdCommandBeadID(cmd, townRoot, rig string) error {
	var id string
	switch {
	case isBeadUpdateInProgressCommand(cmd):
		id = extractBeadIDFromBdUpdate(cmd)
	case isBeadCloseCommand(cmd):
		id = extractBeadIDFromBdClose(cmd)
	default:
		return nil
	}
	id = strings.Trim(id, `"'`)
	if id == "" {
		return nil
	}
	if bdBeadNumericIDRE.MatchString(id) {
		return fmt.Errorf("bead ID %q is invalid — use a real ID from `bd list` (e.g. %s), not a bare number",
			id, beadIDExample(townRoot, rig))
	}
	return nil
}

func validatePlanningArtifacts(townRoot, rig string, hadCmdFailure, beadCreateOK, beadDeleteOK bool, v orchestrator.WorkflowValidation) error {
	rigDir := rigMayorRigDir(townRoot, rig)
	if problems := orchestrator.DeliveryDependencyProblems(rigDir, v); len(problems) > 0 {
		return fmt.Errorf("planning dependency validation: %s", strings.Join(problems, "; "))
	}
	path := filepath.Join(rigDir, "plan.md")
	if err := validatePlanMDBeadIDs(townRoot, rig, path, v); err != nil {
		return err
	}
	if err := orchestrator.ValidatePlanMDBeadPathAlignment(townRoot, rig, v); err != nil {
		return err
	}
	if rig != "" {
		if err := validateRigOpenBeads(townRoot, rig); err != nil {
			return err
		}
	}
	// Check that all required_files have open/in_progress implement beads.
	// Missing bead coverage is repaired by planning sync, not an architecture rewrite.
	if rig != "" {
		if err := validateRequiredFilesHaveBeads(townRoot, rig, v); err != nil {
			return err
		}
	}
	// Check that closed implementation beads actually have their files on disk.
	// A bead can be closed (file written, verified, bd close ran) but the file
	// may have been deleted or never written. Planning sync must reopen that
	// work for the Polecat instead of escalating it to the Architect.
	if rig != "" {
		if err := validateClosedBeadFilesExist(townRoot, rig, v); err != nil {
			return err
		}
	}
	if err := orchestrator.ValidatePlanningPhaseGate(townRoot, rig, "planning", v); err != nil {
		if beadDeleteOK {
			return fmt.Errorf("bead set still invalid after bd delete: %w", err)
		}
		if !beadCreateOK {
			return fmt.Errorf("run `bd create` for missing paths or `bd delete` for duplicates in %s: %w", rigMayorRigPath(rig), err)
		}
		return err
	}
	if hadCmdFailure {
		return fmt.Errorf("planning step had failed commands; fix errors before completing")
	}
	return nil
}

// validateClosedBeadFilesExist checks that closed implementation beads for
// the active-phase required_files actually have their files on disk.
// A bead can be closed but the file may have been deleted or never written.
// Scoped to the active phase only: completed-phase gaps are the QA rewind's job
// (see MaybeRewindToProblemPhaseForQA), not a planning blocker.
func validateClosedBeadFilesExist(townRoot, rig string, v orchestrator.WorkflowValidation) error {
	rigDir := rigMayorRigDir(townRoot, rig)
	requiredFiles := v.ActiveRequiredFiles()
	if len(requiredFiles) == 0 {
		return nil
	}
	closedBeads, err := orchestrator.ListImplementBeadsByStatusForPlanning(townRoot, rig, v, "closed")
	if err != nil {
		return nil // non-fatal: can't check
	}
	activeBeads, err := orchestrator.ListImplementBeadsOpenOrInProgress(townRoot, rig, v)
	if err != nil {
		return err
	}
	activePaths := make(map[string]bool)
	for _, b := range activeBeads {
		path := orchestrator.ExtractPathFromBeadTitle(b.Title, v.BeadTitleContains)
		activePaths[orchestrator.NormalizePlannerBeadPath(path, v.LayoutRoot, rig)] = true
	}
	// Build a set of normalized required file paths for quick lookup
	requiredSet := make(map[string]bool)
	for _, rf := range requiredFiles {
		norm := filepath.ToSlash(filepath.Clean(rf))
		requiredSet[norm] = true
	}
	var missing []string
	for _, b := range closedBeads {
		path := orchestrator.ExtractPathFromBeadTitle(b.Title, v.BeadTitleContains)
		if path == "" {
			continue
		}
		normalized := orchestrator.NormalizePlannerBeadPath(path, v.LayoutRoot, rig)
		// Only validate if this file is in the active-phase required_files
		if !requiredSet[normalized] {
			continue
		}
		// An open recovery bead may coexist with a historical closed duplicate.
		// Its missing file is expected until implementation, not a planning failure.
		if activePaths[normalized] {
			continue
		}
		fullPath := filepath.Join(rigDir, filepath.FromSlash(normalized))
		if _, err := os.Stat(fullPath); os.IsNotExist(err) {
			missing = append(missing, fmt.Sprintf("%s (bead %s closed but file missing)", normalized, b.ID))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("closed implementation beads have missing files on disk — run `gt rig sync-planning %s --force` to reopen the existing beads for implementation, then re-read bd list and plan.md; preserve architecture.md. Missing: %s", rig, strings.Join(missing, "; "))
	}
	return nil
}

// validateRequiredFilesHaveBeads checks that every active-phase required_files entry
// has implement coverage: an open/in_progress bead, or a closed bead whose artifact
// is green on disk. Closed green beads satisfy planning without reopening finished
// work; missing or invalid artifacts are reported so the planner can run sync-planning
// to reopen them. Completed-phase files are deliberately NOT required here: progressive
// phase delivery only gates the active phase, and completed-phase gaps are repaired by
// the QA rewind (MaybeRewindToProblemPhaseForQA).
func validateRequiredFilesHaveBeads(townRoot, rig string, v orchestrator.WorkflowValidation) error {
	if len(v.ActiveRequiredFiles()) == 0 {
		return nil // nothing to validate
	}
	missing, err := orchestrator.MissingRequiredFileCoverage(townRoot, rig, v)
	if err != nil {
		return fmt.Errorf("failed to check bead coverage: %w", err)
	}
	if len(missing) > 0 {
		return fmt.Errorf("planning cannot succeed: required_files missing beads — run `gt rig sync-planning %s --force` to repair active-phase bead coverage, then re-read bd list and plan.md; preserve architecture.md. Missing: %s", rig, strings.Join(missing, "; "))
	}
	return nil
}

var planBeadIDLineRE = regexp.MustCompile(`(?m)^###\s+([a-zA-Z0-9][a-zA-Z0-9_-]*):\s+`)

// validatePlanMDBeadIDs rejects plan.md sections that cite bead IDs not present
// as open/in_progress or closed implement beads in bd list. Closed canonical
// beads whose artifacts are green on disk satisfy planning coverage without
// reopening finished work.
func validatePlanMDBeadIDs(townRoot, rig, planPath string, v orchestrator.WorkflowValidation) error {
	data, err := os.ReadFile(planPath)
	if err != nil {
		return err
	}
	// Do NOT scope to active phase: plan.md contains beads from ALL phases.
	// Using ForActivePhase() incorrectly filters out beads from completed/future phases.
	// Load the full profile validation (not scoped to active phase) for correct matching.
	vFull, ok, err := orchestrator.LoadRigWorkflowProfileFile(townRoot, rig)
	if err != nil {
		return err
	}
	if ok {
		vFull = orchestrator.EnrichWorkflowValidationFromArchitecture(vFull, filepath.Join(townRoot, rig, "mayor", "rig"))
		vFull = vFull.WithDefaults()
		v = vFull
	} else {
		// No profile file on disk — use the caller-provided v so downstream
		// bead/required-files checks still enforce planning constraints.
		v = v.WithDefaults()
	}
	open, err := orchestrator.ListImplementBeadsOpenOrInProgress(townRoot, rig, v)
	if err != nil {
		return err
	}
	closed, err := orchestrator.ListImplementBeadsByStatusForPlanning(townRoot, rig, v, "closed")
	if err != nil {
		return err
	}
	orchestratedPrintf("[gt-agent] validatePlanMDBeadIDs: %d open and %d closed beads for plan.md validation", len(open), len(closed))
	knownIDs := map[string]bool{}
	for _, b := range append(append([]orchestrator.PlanBead(nil), open...), closed...) {
		// For plan.md validation, accept ALL open/in_progress and closed implement
		// beads (plan.md may reference beads from any phase, not just active phase).
		knownIDs[b.ID] = true
		orchestratedPrintf("[gt-agent]   bead %s title=%q accepted for plan.md validation", b.ID, b.Title)
	}
	planIDs := planBeadIDLineRE.FindAllStringSubmatch(string(data), -1)
	orchestratedPrintf("[gt-agent] validatePlanMDBeadIDs: %d bead IDs found in plan.md", len(planIDs))
	for _, m := range planIDs {
		id := strings.TrimSpace(m[1])
		orchestratedPrintf("[gt-agent]   plan.md bead %s known=%v", id, knownIDs[id])
	}
	var missing []string
	for _, m := range planIDs {
		id := strings.TrimSpace(m[1])
		if id == "" || knownIDs[id] {
			continue
		}
		missing = append(missing, id)
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("plan.md cites bead ID(s) not present in bd list (run bd list --status=open,in_progress,closed, then rewrite or run gt rig sync-planning %s --force): %s", rig, strings.Join(missing, ", "))
}

func maybeRepairWorkflowRequirements(townRoot, rig string, v orchestrator.WorkflowValidation) {
	if !v.UsesPythonVenv() {
		return
	}
	workDir := rigMayorRigDir(townRoot, rig)
	repaired, err := agentenv.RepairRequirementsUnder(workDir)
	if err != nil {
		orchestratedFprintfStderr("[gt-agent] requirements repair: %v\n", err)
		return
	}
	if len(repaired) > 0 {
		orchestratedPrintf("[gt-agent] repaired requirements.txt: %s\n", strings.Join(repaired, ", "))
	}
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	if layout != "" {
		if fixed, err := agentenv.RepairBrokenPythonInit(workDir, layout); err != nil {
			orchestratedFprintfStderr("[gt-agent] python __init__ repair: %v\n", err)
		} else if fixed {
			orchestratedPrintf("[gt-agent] repaired %s/__init__.py (removed invalid TaskStore import)\n", layout)
		}
	}
}

func prependEnvPath(env []string, key, dir string) []string {
	return agentenv.PrependEnvPath(env, key, dir)
}

func withEnvKey(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return append(out, prefix+value)
}

// validateRigOpenBeads ensures planning created tasks in the rig DB, not town hq-* only.
func validateRigOpenBeads(townRoot, rig string) error {
	beadsDir := config.ResolveBeadsDirForRig(townRoot, rig)
	if _, err := os.Stat(beadsDir); err != nil {
		return nil
	}
	args := beads.InjectFlatForListJSON([]string{"list", "--status=open", "--json", "--limit=0"})
	cmd := exec.Command("bd", args...)
	cmd.Env = withEnvKey(os.Environ(), "BEADS_DIR", beadsDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("rig beads check (BEADS_DIR=%s): %w: %s", beadsDir, err, strings.TrimSpace(string(out)))
	}
	out = beads.StripStdoutWarnings(out)
	var issues []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(out, &issues); err != nil {
		return fmt.Errorf("parse rig beads list: %w", err)
	}
	for _, issue := range issues {
		id := strings.TrimSpace(issue.ID)
		if id == "" {
			continue
		}
		if !strings.HasPrefix(id, "hq-") {
			return nil
		}
	}
	return fmt.Errorf("no rig-scoped open beads in %s (only town hq-* or empty); planning must use BEADS_DIR=%s", rig, beadsDir)
}

// validatePlanningBeadSet checks open implementation beads against architecture (rework may only bd delete).
func validatePlanningBeadSet(townRoot, rig string, v orchestrator.WorkflowValidation) error {
	v = v.ForActivePhase()
	if logLine, err := orchestrator.RepairPlanningBeadSet(townRoot, rig, v); err != nil {
		return fmt.Errorf("planning bead repair: %w", err)
	} else if logLine != "" {
		orchestratedPrintf("[gt-agent] planning bead repair: %s\n", logLine)
	}
	open, err := listOpenImplementationBeads(townRoot, rig)
	if err != nil {
		return err
	}
	if len(open) == 0 {
		return fmt.Errorf("no open implementation beads matching %q", v.BeadTitleContains)
	}
	archPath := filepath.Join(rigMayorRigDir(townRoot, rig), "architecture.md")
	if len(v.RequiredFiles) > 0 {
		return orchestrator.ValidatePlanBeads(open, archPath, v, rig)
	}
	pathToIDs := map[string][]string{}
	for _, b := range open {
		p := orchestrator.ExtractPathFromBeadTitle(b.Title, v.BeadTitleContains)
		if p == "" {
			return fmt.Errorf("bead %s title has no file path: %q", b.ID, b.Title)
		}
		pathToIDs[p] = append(pathToIDs[p], b.ID)
	}
	for p, ids := range pathToIDs {
		if len(ids) > 1 {
			return fmt.Errorf("duplicate open beads for %s (%s)", p, strings.Join(ids, ", "))
		}
	}
	return nil
}

// countOpenMatchingBeadsHook is set by tests to avoid calling bd list.
var countOpenMatchingBeadsHook func(townRoot, rig string, v orchestrator.WorkflowValidation) (int, error)

// implementationPhaseVerifyOKHook overrides on-disk phase verify (tests only).
var implementationPhaseVerifyOKHook func(townRoot, rig string, v orchestrator.WorkflowValidation) error

func implementationPhaseVerifyOKOnDisk(townRoot, rig string, v orchestrator.WorkflowValidation) error {
	if implementationPhaseVerifyOKHook != nil {
		return implementationPhaseVerifyOKHook(townRoot, rig, v)
	}
	return orchestrator.ImplementationPhaseVerifyOK(townRoot, rig, v)
}

func validateImplementationArtifacts(townRoot, rig string, hadCmdFailure, beadCloseOK, verifyOK bool, v orchestrator.WorkflowValidation) error {
	rigDir := rigMayorRigDir(townRoot, rig)
	scoped := v.ForActivePhase()
	diskReady := len(scoped.RequiredFiles) > 0 && orchestrator.ImplementationDiskWorkReady(rigDir, scoped) == nil
	openImpl := 0
	if strings.TrimSpace(scoped.BeadTitleContains) != "" || len(scoped.RequiredFiles) > 0 {
		n, err := countOpenMatchingBeads(townRoot, rig, scoped)
		if err != nil {
			return err
		}
		openImpl = n
	}
	if openImpl > 0 {
		next, nerr := orchestrator.NextOpenImplementBead(townRoot, rig, scoped)
		if nerr == nil && next != nil && next.ID != "" {
			path := orchestrator.ImplementBeadPathForID(townRoot, rig, next.ID, scoped)
			return fmt.Errorf("%d open implement bead(s) remain — Next bead: %s (%s, `%s`). Run `bd update %s --status=in_progress`, implement, Verify, then `bd close %s`; send JSON success only when none are open",
				openImpl, next.ID, next.Title, path, next.ID, next.ID)
		}
		return fmt.Errorf("%d open implement bead(s) remain — run `bd close <id>` (bead is written and verify passes), then send JSON success. Use `bd list --status=open` for bead IDs", openImpl)
	}
	if hadCmdFailure {
		// Re-check on-disk state — the failure may have been from an orphaned
		// file that the agent already fixed, or a transient issue that resolved.
		// Block only if open beads remain or compile/check still fails.
		if openImpl > 0 || orchestrator.ImplementationModuleCompileOK(rigDir, scoped) != nil {
			return fmt.Errorf("implementation step had failed commands; fix errors before completing")
		}
	}
	if !beadCloseOK && !diskReady {
		return fmt.Errorf("at least one successful `bd close` in %s is required before success", rigMayorRigPath(rig))
	}
	phaseVerify := strings.TrimSpace(scoped.QAVerifyCommand)
	if phaseVerify != "" && !verifyOK {
		if openImpl == 0 && !orchestrator.WorkflowUsesDocker(scoped) && implementationPhaseVerifyOKOnDisk(townRoot, rig, scoped) == nil {
			// Queue empty and phase verify is green on disk — do not require a manual verify CMD
			// in this session after gt-agent restarts (verifyOK clears on new sessions).
		} else {
			if openImpl == 0 && orchestrator.WorkflowUsesDocker(scoped) {
				_, _ = orchestrator.ReopenImplementationBeadsAfterTestFailure(townRoot, rig, v, "")
			}
			return fmt.Errorf("profile verification must pass in this session before success (%s)", phaseVerify)
		}
	}
	if openImpl == 0 && orchestrator.WorkflowUsesGo(scoped) {
		if err := orchestrator.HandleImplementationPhaseVerifyFailure(townRoot, rig, scoped); err != nil {
			return fmt.Errorf("all implement beads are closed but compile or runtime smoke failed: %w", err)
		}
	}
	if err := validateRequiredWorkFiles(townRoot, rig, scoped); err != nil {
		return err
	}
	if err := orchestrator.ValidateLayoutPythonSources(rigDir, scoped); err != nil {
		return fmt.Errorf("invalid Python under %s: %w", scoped.LayoutRoot, err)
	}
	// Final-phase safety net: if the active phase is the last one but earlier phases still
	// have missing/stubbed required files, rewind active_phase_id to the earliest problematic
	// phase and reopen/create implement beads so the polecat fixes them.
	if v.IsFinalDeliveryPhase() {
		if rewindLog, err := orchestrator.MaybeRewindToProblemPhaseForFinalPhase(townRoot, rig, v); err != nil {
			return fmt.Errorf("final-phase validation failed: %s", rewindLog)
		}
	}

	stubScope := scoped
	if v.HasPhasedDelivery() {
		// During phased delivery, only validate files from active + past phases.
		// Future-phase files don't exist yet and are validated when their phase activates.
		stubScope.RequiredFiles = v.PhasedActiveAndPastRequiredFiles()
	}
	if err := orchestrator.ValidateRequiredFilesNotStubbed(rigDir, stubScope); err != nil {
		return fmt.Errorf("implementation still looks like stubs: %w", err)
	}
	return nil
}

func drainOrchestratedNudges(townRoot, sessionName string) string {
	if townRoot == "" || strings.TrimSpace(sessionName) == "" {
		return ""
	}
	drained, err := nudge.Drain(townRoot, sessionName)
	if err != nil || len(drained) == 0 {
		return ""
	}
	return "## Operator / peer nudge\n\n" + nudge.FormatForInjection(drained)
}

func isUnittestCommand(cmd, unittestModule string) bool {
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "unittest") {
		return false
	}
	mod := strings.ToLower(strings.TrimSpace(unittestModule))
	if mod == "" {
		mod = strings.ToLower(orchestrator.DefaultWorkflowValidation().UnittestModule)
	}
	slashMod := strings.ReplaceAll(mod, ".", "/")
	return strings.Contains(lower, mod) || (slashMod != mod && strings.Contains(lower, slashMod))
}

func isGitAddEntireWorktree(lower string) bool {
	if strings.Contains(lower, "git add .") || strings.Contains(lower, "git add --all") {
		return true
	}
	for _, flag := range []string{"git add -a", "git add -all"} {
		idx := strings.Index(lower, flag)
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(lower[idx+len(flag):])
		if rest == "" || strings.HasPrefix(rest, "&&") || strings.HasPrefix(rest, ";") {
			return true
		}
	}
	return false
}

func isGitCommitLayoutCommand(cmd, layoutRoot string) bool {
	layout := strings.Trim(strings.TrimSpace(layoutRoot), "/")
	if layout == "" || layout == "." {
		layout = "backend"
	}
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "git") && strings.Contains(lower, "commit") &&
		strings.Contains(lower, strings.ToLower(layout))
}

func isQAReadOnlyCommand(cmd string) bool {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	readPrefixes := []string{"head ", "tail ", "cat ", "wc ", "ls ", "stat ", "grep ", "find "}
	for _, p := range readPrefixes {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return strings.Contains(lower, "bd list") || isQAReadOnlySedCommand(cmd)
}

// isQAFileReadCommand matches commands that read file content (without bd list).
func isQAFileReadCommand(cmd string) bool {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	readPrefixes := []string{"head ", "tail ", "cat ", "wc ", "ls ", "stat ", "grep ", "find "}
	for _, p := range readPrefixes {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return isQAReadOnlySedCommand(cmd)
}

func isQAReadOnlySedCommand(cmd string) bool {
	return strings.Contains(strings.ToLower(cmd), "sed ") && !orchestrator.IsInPlaceSedCommand(cmd)
}

func validateQARuntimeSmokeCommand(cmd, rig, townRoot string, v orchestrator.WorkflowValidation) error {
	if townRoot == "" || rig == "" || !orchestrator.WorkflowNeedsQARuntimeSmoke(townRoot, rig, v) {
		return nil
	}
	lower := strings.ToLower(cmd)
	if !strings.Contains(lower, "curl ") {
		return nil
	}
	composeOwnsServer := orchestrator.RigUsesDockerComposeRuntime(townRoot, rig, v)
	if !composeOwnsServer && orchestrator.IsProfileDerivedSmokeCommand(cmd) {
		return nil
	}
	spec, _ := orchestrator.LoadAPISmokeSpecFromRig(townRoot, rig, v)
	port := spec.Port
	if port <= 0 {
		port = 8080
	}
	layout := v.LayoutRootDir()
	if !composeOwnsServer && orchestrator.WorkflowUsesPython(v) {
		if !strings.Contains(lower, "uvicorn") && !strings.Contains(lower, "gunicorn") &&
			!strings.Contains(lower, "flask run") && !strings.Contains(lower, "hypercorn") {
			return fmt.Errorf("Python runtime smoke must start the server in the same CMD (e.g. cd %s/%s && uvicorn main:app --host 127.0.0.1 --port %d & sleep 1 && curl http://127.0.0.1:%d/ping) — bare curl with no server running always fails", rigMayorRigPath(rig), layout, port, port)
		}
		if !strings.Contains(lower, "curl") && !strings.Contains(lower, "wget") {
			return fmt.Errorf("Python runtime smoke must include curl in the same CMD as the server (e.g. cd %s/%s && uvicorn main:app --host 127.0.0.1 --port %d & sleep 1 && curl http://127.0.0.1:%d/ping) — bare server with no curl hangs forever", rigMayorRigPath(rig), layout, port, port)
		}
	}
	if !composeOwnsServer && orchestrator.WorkflowUsesGo(v) {
		// Accept both `go run` and `go build` + running the binary patterns
		hasGoRun := strings.Contains(lower, "go run")
		hasGoBuild := strings.Contains(lower, "go build")
		if !hasGoRun && !hasGoBuild {
			return fmt.Errorf("Go runtime smoke must include go run or go build + run binary in the same CMD as curl — bare curl with no server running always fails")
		}
	}
	if spec.Port <= 0 {
		return nil
	}
	for _, m := range localhostPortRE.FindAllStringSubmatch(cmd, -1) {
		if len(m) < 2 {
			continue
		}
		port, err := strconv.Atoi(m[1])
		if err != nil || port == spec.Port {
			continue
		}
		return fmt.Errorf("curl uses port %d but SPEC/architecture documents port %d — use http://127.0.0.1:%d", port, spec.Port, spec.Port)
	}
	if composeOwnsServer && orchestrator.IsDevServerSmokeCommand(cmd) {
		return fmt.Errorf("SPEC/architecture declares Docker Compose as the app runtime — start the documented Compose services instead of launching a host-side dev server")
	}
	return nil
}

func validateQACommand(cmd, rig, townRoot string, v orchestrator.WorkflowValidation) error {
	if err := rejectBroadQAProcessCleanup(cmd); err != nil {
		return err
	}
	if err := rejectPlaywrightSystemDependencyInstall(cmd); err != nil {
		return err
	}
	lower := strings.ToLower(cmd)
	if strings.Contains(lower, "[tool_calls]") {
		return fmt.Errorf("do not emit [TOOL_CALLS] markers — use CMD: lines only")
	}
	if orchestrator.WorkflowUsesGo(v) && orchestrator.PhaseIsGoModOnly(v) {
		if strings.Contains(lower, "go test") || strings.Contains(lower, "go build") {
			return fmt.Errorf("active phase is go.mod only — run %s (no go test until .go sources exist)", v.QAVerifyHint())
		}
	}
	if townRoot != "" && rig != "" && !orchestrator.WorkflowNeedsQARuntimeSmoke(townRoot, rig, v) {
		if strings.Contains(lower, "curl ") || strings.Contains(lower, "go run") {
			return fmt.Errorf("this rig profile does not require runtime smoke — run %s only (no curl/go run)", v.QAVerifyHint())
		}
	}
	if err := validateQARuntimeSmokeCommand(cmd, rig, townRoot, v); err != nil {
		return err
	}
	// Only check the shell preamble (before heredoc <<) for shell patterns —
	// heredoc bodies contain prose that may incidentally include words like "then".
	shellPortion := cmd
	if idx := strings.Index(cmd, "<<"); idx >= 0 {
		shellPortion = cmd[:idx]
	}
	lowerShell := strings.ToLower(shellPortion)
	if strings.Contains(lowerShell, "if [") || strings.Contains(lowerShell, "then ") || strings.Contains(lowerShell, "fi\n") {
		return fmt.Errorf("do not use shell if/then blocks in QA — use simple CMD: lines and JSON outcomes")
	}
	if err := validateImplementationBeadPlaceholder(cmd, "", rig); err != nil {
		return err
	}
	if strings.Contains(lower, "unittest") && (strings.Contains(lower, "| grep") || strings.Contains(lower, "if [")) {
		return fmt.Errorf("run unittest as a single CMD (e.g. cd %s && python3 -m unittest %s -v); do not use pipes or shell if-blocks", rigMayorRigPath(rig), v.UnittestModule)
	}
	tr := strings.ToLower(strings.TrimSpace(v.TestRunner))
	if strings.Contains(lower, "pytest") && (strings.Contains(lower, "| grep") || strings.Contains(lower, "if [")) {
		return fmt.Errorf("run pytest as a single CMD from %s; do not use pipes or shell if-blocks", rigMayorRigPath(rig))
	}
	if strings.Contains(lower, "pytest") && tr != "pytest" && tr != "custom" {
		return fmt.Errorf("pytest not allowed for this workflow test_runner=%q — use %s or update rig workflow profile", v.TestRunner, v.QAVerifyHint())
	}
	if strings.Contains(lower, "pytest") && !strings.Contains(lower, "cd ") && !strings.Contains(lower, strings.ToLower(rigMayorRigPath(rig))) {
		return fmt.Errorf("pytest must run from under %s (e.g. cd %s && …)", rigMayorRigPath(rig), rigMayorRigPath(rig))
	}
	if strings.Contains(lower, "unittest") && !strings.Contains(lower, "cd ") && !strings.Contains(lower, rigMayorRigPath(rig)) {
		return fmt.Errorf("unittest must run from %s (e.g. cd %s && python3 -m unittest %s -v)", rigMayorRigPath(rig), rigMayorRigPath(rig), v.UnittestModule)
	}
	allowQAPipInstall := strings.Contains(strings.ToLower(v.ActivePhaseQAVerifyCommand()), "pip install")
	forbidden := []struct {
		cond bool
		msg  string
	}{
		{strings.Contains(lower, "/workspace"), "do not use /workspace paths — work from $GT_ROOT"},
		{strings.Contains(lower, "flake8"), "do not run flake8 in QA step"},
		{!allowQAPipInstall && strings.Contains(lower, "pip install"), "do not install packages in QA step"},
		{strings.Contains(lower, "follow-arch"), "do not grep for invented FOLLOW-ARCH markers"},
		{strings.Contains(lower, "arch-deviation"), "do not grep for invented ARCH-DEVIATION markers"},
		{strings.Contains(lower, "spec-not-compliant"), "do not grep for invented SPEC markers"},
		{strings.Contains(lower, "/beads/implementation"), "beads are in the rig .beads DB — use bd list"},
	}
	for _, f := range forbidden {
		if f.cond {
			return fmt.Errorf("%s", f.msg)
		}
	}
	rigSlash := strings.ToLower(rig) + "/"
	if strings.Contains(lower, "bd ") || strings.Contains(lower, "bd\t") {
		if !strings.Contains(lower, rigSlash) && !strings.Contains(lower, "beads_dir") && !strings.Contains(lower, "mayor/rig") {
			return fmt.Errorf("run bd from %s/mayor/rig with BEADS_DIR=$GT_ROOT/%s/.beads", rig, rig)
		}
	}
	if path, mutates := orchestrator.QACommandMutatesLayoutSource(cmd, v); mutates {
		return fmt.Errorf("QA must not modify implementation files (blocked write to %q) — send outcome failure with bead IDs so the polecat fixes the implementation; do not use in-place edits or redirects under %s", path, strings.TrimSpace(v.LayoutRoot))
	}
	if path, writes := orchestrator.QACommandWritesTestPlanDoc(cmd); writes {
		return fmt.Errorf("QA must not modify tester artifacts (blocked write to %q) — TEST_PLAN.md and test-report.md are owned by the tester", path)
	}
	if err := validateQAReadPath(cmd, townRoot); err != nil {
		return err
	}
	return nil
}

func validateQAReadPath(cmd, townRoot string) error {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	readPrefixes := []string{"head ", "tail ", "cat ", "wc ", "ls ", "stat ", "grep ", "find "}
	hasReadPrefix := false
	for _, p := range readPrefixes {
		if strings.HasPrefix(lower, p) {
			hasReadPrefix = true
			break
		}
	}
	hasReadPrefix = hasReadPrefix || isQAReadOnlySedCommand(cmd)
	if !hasReadPrefix {
		return nil
	}
	townRoot = filepath.ToSlash(filepath.Clean(townRoot))
	if townRoot == "" || townRoot == "." || townRoot == "/" {
		return nil
	}
	// Strip heredoc body before scanning tokens so document prose (such as API
	// routes like /api/health inside `cat > TEST_PLAN.md <<'EOF' ... EOF`) is
	// never mistaken for shell file-read arguments outside the project tree.
	header := cmd
	if idx := strings.Index(header, "<<"); idx >= 0 {
		header = header[:idx]
	}
	tokens := strings.Fields(header)
	for _, tok := range tokens {
		if !strings.HasPrefix(tok, "/") {
			continue
		}
		cleaned := filepath.ToSlash(filepath.Clean(tok))
		if strings.HasPrefix(cleaned, townRoot) {
			continue
		}
		if strings.HasPrefix(cleaned, "/tmp") {
			continue
		}
		if strings.HasPrefix(cleaned, "/proc") || strings.HasPrefix(cleaned, "/dev") || cleaned == "/dev/null" {
			continue
		}
		return fmt.Errorf("read path %q is outside the project tree (%s) — use relative paths under the rig directory", tok, townRoot)
	}
	return nil
}

func isBdListClosedCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "bd list") && strings.Contains(lower, "closed")
}

func isBdListOpenCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "bd list") && strings.Contains(lower, "open")
}

func isBeadDeleteCommand(cmd string) bool {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	return strings.Contains(lower, "bd delete") || strings.Contains(lower, "bd close")
}

func validatePlanReviewCommand(cmd, rig string) error {
	lower := strings.ToLower(cmd)
	if strings.Contains(lower, "[tool_calls]") {
		return fmt.Errorf("do not emit [TOOL_CALLS] markers — use CMD: lines only")
	}
	if strings.Contains(lower, "bd create") {
		return fmt.Errorf("do not create beads in plan_review — use outcome failure so the Planner repairs in planning")
	}
	if strings.Contains(lower, "unittest") || strings.Contains(lower, "pytest") {
		return fmt.Errorf("no test commands in plan_review — implementation has not started")
	}
	forbidden := []struct {
		cond bool
		msg  string
	}{
		{strings.Contains(lower, "/workspace"), "do not use /workspace paths — work from $GT_ROOT"},
		{strings.Contains(lower, "pip install"), "do not install packages in plan_review"},
	}
	for _, f := range forbidden {
		if f.cond {
			return fmt.Errorf("%s", f.msg)
		}
	}
	rigSlash := strings.ToLower(rig) + "/"
	if strings.Contains(lower, "bd ") || strings.Contains(lower, "bd\t") {
		if !strings.Contains(lower, rigSlash) && !strings.Contains(lower, "beads_dir") && !strings.Contains(lower, "mayor/rig") {
			return fmt.Errorf("run bd from %s/mayor/rig with BEADS_DIR=$GT_ROOT/%s/.beads", rig, rig)
		}
	}
	if isBeadCreateCommand(cmd) {
		return fmt.Errorf("bd create is not allowed in plan_review")
	}
	if err := validatePlanReviewGrep(cmd); err != nil {
		return err
	}
	if isBeadDeleteCommand(cmd) {
		return fmt.Errorf("do not delete or close beads in plan_review — use outcome failure so the Planner repairs in planning")
	}
	if isQAReadOnlyCommand(cmd) || isBdListOpenCommand(cmd) {
		return nil
	}
	if strings.Contains(lower, "bd show") {
		return nil
	}
	return fmt.Errorf("plan_review allows read-only inspection (bd list/show, head, grep on files) — not: %s", cmd)
}

func validatePlanReviewGrep(cmd string) error {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	if !strings.Contains(lower, "grep") {
		return nil
	}
	if strings.Contains(lower, "beads.md") {
		return fmt.Errorf("do not grep beads.md — use bd list --status=open and read bead IDs from that output")
	}
	if strings.Contains(lower, "te-") {
		hasFile := strings.Contains(lower, ".md") || strings.Contains(lower, ".py") ||
			strings.Contains(lower, ".yaml") || strings.Contains(lower, ".yml") ||
			strings.Contains(lower, "architecture") || strings.Contains(lower, "/")
		if !hasFile {
			return fmt.Errorf("do not grep bead IDs (te-xxx) — use bd list and bd show <id> instead")
		}
	}
	return nil
}

// validateTesterCommand enforces the tester's audit scope. Shared by test_plan
// and test_review: read-only over source/tests/docs; the ONLY writes allowed are
// TEST_PLAN.md (test_plan) and test-report.md (test_review).
func validateTesterCommand(cmd, rig, townRoot, state string, v orchestrator.WorkflowValidation) error {
	// Only check the shell preamble (before heredoc <<) for shell patterns —
	// heredoc bodies contain prose that may incidentally include words like "then".
	shellPortion := cmd
	if idx := strings.Index(cmd, "<<"); idx >= 0 {
		shellPortion = cmd[:idx]
	}
	lower := strings.ToLower(shellPortion)
	if strings.Contains(lower, "[tool_calls]") {
		return fmt.Errorf("do not emit [TOOL_CALLS] markers — use CMD: lines only")
	}
	if strings.Contains(lower, "if [") || strings.Contains(lower, "then ") || strings.Contains(lower, "fi\n") {
		return fmt.Errorf("do not use shell if/then blocks in tester steps — use simple CMD: lines and JSON outcomes")
	}
	if err := validateImplementationBeadPlaceholder(cmd, "", rig); err != nil {
		return err
	}
	if path, mutates := orchestrator.TesterCommandMutatesForbidden(cmd, v); mutates {
		return fmt.Errorf("tester must not modify source, tests, or other docs (blocked write to %q) — only TEST_PLAN.md / test-report.md may be written", path)
	}
	// Block TEST_PLAN.md writes when the plan is frozen (already validated once).
	// test_plan_rework is exempt: rewriting the plan is that state's entire
	// purpose — freezing it there deadlocks the tester (guard vs state goal).
	if orchestrator.IsTestPlanFrozen(townRoot, rig) && orchestrator.IsTesterWritingTestPlan(cmd) && state != "test_plan_rework" {
		return fmt.Errorf("TEST_PLAN.md is frozen after initial validation — cannot rewrite; use outcome plan_gap to request a new plan from the planner if needed")
	}
	allowPipInstall := state == "test_review" && strings.Contains(strings.ToLower(v.ActivePhaseQAVerifyCommand()), "pip install")
	forbidden := []struct {
		cond bool
		msg  string
	}{
		{strings.Contains(lower, "/workspace"), "do not use /workspace paths — work from $GT_ROOT"},
		{!allowPipInstall && strings.Contains(lower, "pip install"), "do not install packages in tester steps"},
		{strings.Contains(lower, "bd create"), "do not create beads in tester steps"},
		{strings.Contains(lower, "bd close"), "do not close beads in tester steps — report failure with bead IDs so the polecat fixes them"},
		{strings.Contains(lower, "bd delete"), "do not delete beads in tester steps"},
	}
	for _, f := range forbidden {
		if f.cond {
			return fmt.Errorf("%s", f.msg)
		}
	}
	if err := validateQAReadPath(cmd, townRoot); err != nil {
		return err
	}
	return nil
}

// listOpenImplementationBeadsHook is set by tests to avoid calling bd list.
var listOpenImplementationBeadsHook func(townRoot, rig string) ([]orchestrator.PlanBead, error)

// listImplementBeadsByStatusHook is set by tests to avoid calling bd list.
var listImplementBeadsByStatusHook func(townRoot, rig string, status string) ([]orchestrator.PlanBead, error)

func listOpenImplementationBeads(townRoot, rig string) ([]orchestrator.PlanBead, error) {
	if listOpenImplementationBeadsHook != nil {
		return listOpenImplementationBeadsHook(townRoot, rig)
	}
	beadsDir := config.ResolveBeadsDirForRig(townRoot, rig)
	orchestratedPrintf("[gt-agent] listOpenImplementationBeads: BEADS_DIR=%s", beadsDir)
	var result []orchestrator.PlanBead
	seen := map[string]bool{}
	for _, status := range []string{"open", "in_progress"} {
		args := beads.InjectFlatForListJSON([]string{"list", "--status=" + status, "--json", "--limit=0"})
		cmd := exec.Command("bd", args...)
		cmd.Env = withEnvKey(os.Environ(), "BEADS_DIR", beadsDir)
		cmd.Dir = rigMayorRigDir(townRoot, rig)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("bd list %s: %w: %s", status, err, strings.TrimSpace(string(out)))
		}
		out = beads.StripStdoutWarnings(out)
		orchestratedPrintf("[gt-agent] listOpenImplementationBeads %s: raw output length=%d", status, len(out))
		var rows []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		}
		if err := json.Unmarshal(out, &rows); err != nil {
			return nil, fmt.Errorf("parse %s beads: %w: raw=%s", status, err, string(out))
		}
		orchestratedPrintf("[gt-agent] listOpenImplementationBeads %s: %d rows parsed", status, len(rows))
		for _, r := range rows {
			id := strings.TrimSpace(beads.ExtractIssueID(r.ID))
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			orchestratedPrintf("[gt-agent]   bead %s title=%q", id, r.Title)
			result = append(result, orchestrator.PlanBead{ID: id, Title: strings.TrimSpace(r.Title)})
		}
	}
	return result, nil
}

func validatePlanReviewArtifacts(townRoot, rig string, hadCmdFailure, listOpenOK, didDelete bool, v orchestrator.WorkflowValidation) error {
	if didDelete {
		return fmt.Errorf("do not bd delete in plan_review then report success — use outcome failure so the Planner repairs beads and plan.md")
	}
	// Only treat non-zero exit as failure for commands that actually fail.
	// Grep's exit code 1 for "no matches" is expected behavior and should not be treated as command failure.
	if hadCmdFailure {
		return fmt.Errorf("plan review step had failed commands; fix errors before completing")
	}
	if !listOpenOK {
		return fmt.Errorf("run `bd list --status=open` from %s before reporting plan review outcome", rigMayorRigPath(rig))
	}
	if err := orchestrator.ValidatePlanningPhaseGate(townRoot, rig, "plan_review", v); err != nil {
		return err
	}
	return nil
}

func validateTestPlanArtifacts(townRoot, rig string, hadCmdFailure, testPlanWriteOK bool, v orchestrator.WorkflowValidation) error {
	if hadCmdFailure {
		return fmt.Errorf("test_plan step had failed commands; fix errors before completing")
	}
	// Phase-ID contract guard: TEST_PLAN sections must reference the CURRENT
	// delivery phase ids. Plans authored against an older profile revision
	// (spec-index --force regenerates ids) otherwise deadlock the pipeline —
	// Polecat can't bead files under unknown phase names.
	if bad := orchestrator.MismatchedTestPlanPhaseIDs(townRoot, rig, v); len(bad) > 0 {
		ids := make([]string, 0, len(v.DeliveryPhases))
		for _, p := range v.DeliveryPhases {
			ids = append(ids, p.ID)
		}
		return fmt.Errorf(
			"TEST_PLAN.md uses section headings %v that match no current delivery phase — "+
				"rewrite the plan using EXACTLY these ### section ids: %v. "+
				"(The profile was likely regenerated after the plan was written.)",
			bad, ids)
	}
	rigDir := rigMayorRigDir(townRoot, rig)
	if !orchestrator.TestPlanMeetsMinSize(rigDir, v) {
		return fmt.Errorf("TEST_PLAN.md must exist and be ≥ %d bytes (currently %d bytes at %s) — write it with a heredoc CMD in this session, then `wc -c TEST_PLAN.md`",
			orchestrator.EffectiveMinTestPlanBytes(v), testPlanBytes(rigDir), orchestrator.TestPlanPath(rigDir))
	}
	data, err := os.ReadFile(orchestrator.TestPlanPath(rigDir))
	if err != nil {
		return fmt.Errorf("read TEST_PLAN.md: %w", err)
	}
	if err := orchestrator.ValidateTestPlanSingleTestFilePerBlock(string(data)); err != nil {
		return err
	}
	blocks := orchestrator.ParseTestPlanBlocks(string(data))
	if len(blocks) == 0 {
		return fmt.Errorf("TEST_PLAN.md must contain at least one `### <req-id>` block (Requirement, Level, Test file, Bead ID, Scenarios, Assertions)")
	}
	var missingFields []string
	for _, b := range blocks {
		if b.ReqID == "" || b.Level == "" || b.TestFile == "" {
			missingFields = append(missingFields, b.ReqID)
		}
	}
	if len(missingFields) > 0 {
		return fmt.Errorf("TEST_PLAN.md blocks %v are missing required fields (Level, Test file) — every requirement row needs them", missingFields)
	}
	// Check for hallucinated requirements: TEST_PLAN.md should not have requirement IDs
	// that don't appear in SPEC.md or architecture.md.
	// Delivery phase IDs from the workflow profile are always valid.
	specDoc := orchestrator.ReadRigSpecText(rigDir)
	archDoc, _ := os.ReadFile(filepath.Join(rigDir, "architecture.md"))
	var phaseIDs []string
	for _, p := range v.DeliveryPhases {
		phaseIDs = append(phaseIDs, p.ID)
	}
	if hallucinated := orchestrator.HallucinatedTestPlanRequirements(string(data), specDoc, string(archDoc), phaseIDs...); len(hallucinated) > 0 {
		return fmt.Errorf("TEST_PLAN.md has requirement IDs not found in SPEC.md or architecture.md: %v — do NOT invent requirements; only plan tests for requirements that EXPLICITLY appear in SPEC.md", hallucinated)
	}
	// Phase-coverage guard: every TEST-CARRYING delivery phase must have at least
	// one requirement block in TEST_PLAN.md. This prevents the tester from
	// rewriting the entire file during rework and dropping phases that were
	// already planned. Setup-only phases (manifest/config-only, no automated
	// tests per their qa_verify_command) are EXEMPT — they have no test file and
	// must not be forced to invent a bogus requirement row, which is what causes
	// the Tester to mis-map a manifest like requirements.txt as a "Test file" and
	// spin on plan_gap.
	if v.HasPhasedDelivery() {
		phaseCovered := make(map[string]bool)
		for _, b := range blocks {
			if b.Phase != "" {
				phaseCovered[b.Phase] = true
			}
		}
		var missing []string
		for _, p := range v.DeliveryPhases {
			if v.PhaseRequiresTestPlanBlock(p) && !phaseCovered[p.ID] {
				missing = append(missing, p.ID)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf(
				"TEST_PLAN.md is missing requirement blocks for phases %v — "+
					"every test-carrying delivery phase must have at least one ### <req-id> block. "+
					"READ the existing TEST_PLAN.md first and use EDIT to modify only the changed sections; "+
					"do NOT use heredoc to rewrite the entire file (that drops other phase sections).",
				missing)
		}
	}
	// Check test file paths against workflow-profile.json required_files
	// (This mirrors the manager's validateTestPlan check so agent catches it locally)
	vRaw, _, err := orchestrator.LoadRawRigWorkflowProfile(townRoot, rig)
	if err == nil {
		if err := orchestrator.ValidateTestPlanPaths(vRaw, blocks); err != nil {
			return err
		}
	}
	// Bead-ID mapping: verify each cited bead that already exists actually owns the
	// row's Test file path. This mirrors the manager's validateTestPlan (run when the
	// tester reports success from test_plan). Without it the agent auto-completes a
	// plan the orchestrator rejects, looping test_plan forever. Unknown bead IDs are
	// ignored — implement beads may not exist yet when the plan is first written.
	if mismatches, mErr := orchestrator.TestPlanBeadMappingMismatches(townRoot, rig, v, blocks); mErr == nil && len(mismatches) > 0 {
		return fmt.Errorf("TEST_PLAN.md bead mapping errors: %v", mismatches)
	}
	return nil
}

func testPlanBytes(rigDir string) int64 {
	info, err := os.Stat(orchestrator.TestPlanPath(rigDir))
	if err != nil {
		return 0
	}
	return info.Size()
}

// validateTestPlanReviewArtifacts backs the QA test_plan_review state: when QA
// reports success, TEST_PLAN.md must still exist, be current-phase-aligned, and
// cite real bead IDs. This is the mechanical floor — semantic review is the QA
// agent's job. Unlike validateTestPlanArtifacts there is no write-this-run
// requirement (QA reviews the tester's artifact, it does not write it).
func validateTestPlanReviewArtifacts(townRoot, rig string, v orchestrator.WorkflowValidation) error {
	if bad := orchestrator.MismatchedTestPlanPhaseIDs(townRoot, rig, v); len(bad) > 0 {
		ids := make([]string, 0, len(v.DeliveryPhases))
		for _, p := range v.DeliveryPhases {
			ids = append(ids, p.ID)
		}
		return fmt.Errorf(
			"TEST_PLAN.md uses section headings %v that match no current delivery phase — "+
				"report failure so the tester rewrites the plan using EXACTLY these ### section ids: %v.",
			bad, ids)
	}
	rigDir := rigMayorRigDir(townRoot, rig)
	if !orchestrator.TestPlanMeetsMinSize(rigDir, v) {
		return fmt.Errorf("TEST_PLAN.md must exist and be ≥ %d bytes (currently %d bytes at %s) — report failure so the tester writes it",
			orchestrator.EffectiveMinTestPlanBytes(v), testPlanBytes(rigDir), orchestrator.TestPlanPath(rigDir))
	}
	data, err := os.ReadFile(orchestrator.TestPlanPath(rigDir))
	if err != nil {
		return fmt.Errorf("read TEST_PLAN.md: %w", err)
	}
	if err := orchestrator.ValidateTestPlanSingleTestFilePerBlock(string(data)); err != nil {
		return fmt.Errorf("%w — report failure so the tester rewrites it", err)
	}
	blocks := orchestrator.ParseTestPlanBlocks(string(data))
	if len(blocks) == 0 {
		return fmt.Errorf("TEST_PLAN.md must contain at least one `### <req-id>` block (Requirement, Level, Test file, Bead ID, Scenarios, Assertions) — report failure so the tester rewrites it")
	}
	var missingFields []string
	for _, b := range blocks {
		if b.ReqID == "" || b.Level == "" {
			missingFields = append(missingFields, b.ReqID)
			continue
		}
		if b.TestFile == "" && !testPlanBlockAllowsEmptyTestFile(v, b) {
			missingFields = append(missingFields, b.ReqID)
		}
	}
	if len(missingFields) > 0 {
		return fmt.Errorf("TEST_PLAN.md blocks %v are missing required fields (Level, Test file) — report failure so the tester fixes every requirement row", missingFields)
	}
	if err := validateTestPlanBeadIDs(townRoot, rig, v, blocks); err != nil {
		return fmt.Errorf("%w — report failure so the tester corrects the bead IDs", err)
	}
	return nil
}

func testPlanBlockAllowsEmptyTestFile(v orchestrator.WorkflowValidation, b orchestrator.TestPlanBlock) bool {
	if !v.HasPhasedDelivery() {
		return false
	}
	phaseID := strings.ToLower(strings.TrimSpace(b.Phase))
	if phaseID == "" {
		phaseID = strings.ToLower(strings.TrimSpace(b.ReqID))
	}
	for _, p := range v.DeliveryPhases {
		if strings.ToLower(strings.TrimSpace(p.ID)) != phaseID {
			continue
		}
		if !v.PhaseShipsAutomatedTests(p) {
			return true
		}
		hasTestFile := false
		for _, f := range p.RequiredFiles {
			if orchestrator.IsTestImplementPath(f) {
				hasTestFile = true
				break
			}
		}
		return !hasTestFile
	}
	return false
}

// validateTestPlanBeadIDs checks that bead IDs in TEST_PLAN.md blocks exist in bd
// list AND that each cited bead's title actually owns the row's Test file path —
// a row citing the right-prefix but wrong bead (e.g. te-7o7 = handlers.go for a
// handlers_test.go row) sends every rework bounce to a bead that never owned it.
func validateTestPlanBeadIDs(townRoot, rig string, v orchestrator.WorkflowValidation, blocks []orchestrator.TestPlanBlock) error {
	known, prefix, err := orchestrator.ListRigBeadIDSet(townRoot, rig)
	if err != nil {
		// If bd list fails, skip bead ID validation (beads may not be initialized yet).
		return nil
	}
	if prefix == "" {
		return nil
	}
	activePhase := ""
	if v.HasPhasedDelivery() {
		activePhase = strings.ToLower(strings.TrimSpace(v.ActivePhaseID()))
	}
	var invalid []string
	for _, b := range blocks {
		if activePhase != "" && strings.TrimSpace(b.Phase) != "" && strings.ToLower(strings.TrimSpace(b.Phase)) != activePhase {
			// Only the active delivery phase requires existing beads in bd list;
			// future phases do not have beads created yet, and completed phases may be closed/purged.
			continue
		}
		for _, beadID := range orchestrator.SplitTestPlanBeadIDs(b.BeadID) {
			// Skip placeholder bead IDs that don't match the rig's prefix pattern.
			if !strings.HasPrefix(strings.ToLower(beadID), strings.ToLower(prefix)+"-") {
				invalid = append(invalid, fmt.Sprintf("%s (wrong prefix; rig uses %s-*)", beadID, prefix))
				continue
			}
			if known != nil && !known[strings.ToLower(beadID)] {
				invalid = append(invalid, fmt.Sprintf("%s (not in bd list)", beadID))
			}
		}
	}
	if len(invalid) > 0 {
		return fmt.Errorf("TEST_PLAN.md has invalid bead IDs: %s — run `bd list --status=open,in_progress,closed --limit=0` and copy bead IDs exactly", strings.Join(invalid, ", "))
	}
	mismatches, mErr := orchestrator.TestPlanBeadMappingMismatches(townRoot, rig, v, blocks)
	if mErr == nil && len(mismatches) > 0 {
		return fmt.Errorf(
			"TEST_PLAN.md bead mappings do not match what each bead owns: %s — "+
				"fix each row's `Bead ID:` to the bead whose title names that Test file "+
				"(`bd list --flat --limit=0`), or use outcome plan_gap to rewrite TEST_PLAN.md",
			strings.Join(mismatches, "; "))
	}
	return nil
}

func validateTestReviewArtifacts(townRoot, rig, outcome string, hadCmdFailure, verifyOK bool, v orchestrator.WorkflowValidation) error {
	rigDir := rigMayorRigDir(townRoot, rig)
	sendToPolecat := outcome == "failure"
	sendToPlan := outcome == "plan_gap"
	sendToArchitect := outcome == "architecture_failure"

	if hadCmdFailure && !sendToPolecat && !sendToPlan && !sendToArchitect {
		return fmt.Errorf("test_review step had failed commands; fix errors before completing")
	}
	if !orchestrator.TestPlanMeetsMinSize(rigDir, v) {
		if sendToPlan {
			return nil // plan_gap is exactly for rewriting a missing/weak plan
		}
		return fmt.Errorf("TEST_PLAN.md must exist and be ≥ %d bytes before test_review success", orchestrator.EffectiveMinTestPlanBytes(v))
	}
	data, err := os.ReadFile(orchestrator.TestPlanPath(rigDir))
	if err != nil {
		return fmt.Errorf("read TEST_PLAN.md: %w", err)
	}
	testPlan := string(data)

	if sendToArchitect {
		orchestratedFprintfStderr("[gt-agent] architecture_failure: architect revising architecture.md — SPEC/architecture inconsistency detected\n")
		if !verifyOK {
			return fmt.Errorf("architecture_failure requires green %s in this session — use outcome failure for test failures", v.QAVerifyHint())
		}
		if err := orchestrator.ValidateWorkNotStubbed(rigDir, v); err != nil {
			return fmt.Errorf("stub/placeholder code cannot use architecture_failure — use outcome failure: %w", err)
		}
		orchestratedFprintfStderr("[gt-agent] architecture_failure: returning to architect with rework feedback\n")
		return nil
	}
	if sendToPlan {
		return nil // no hard artifact gate; the tester rewrites TEST_PLAN.md
	}
	if sendToPolecat {
		return nil // failure names bead IDs; polecat reworks implementation
	}

	missing := orchestrator.MissingPlannedTestFilesForPhases(rigDir, v.LayoutRoot, testPlan, phaseIDsForTestValidation(v))
	if len(missing) > 0 {
		var filtered []string
		futureFiles := make(map[string]bool)
		if v.HasPhasedDelivery() {
			activeAndPast := make(map[string]bool)
			for _, f := range v.RequiredFilesForCompletedAndActive() {
				activeAndPast[f] = true
			}
			for _, f := range v.UnionRequiredFiles() {
				if !activeAndPast[f] {
					futureFiles[f] = true
				}
			}
		}
		for _, f := range missing {
			if !futureFiles[f] {
				filtered = append(filtered, f)
			}
		}
		if len(filtered) > 0 {
			return fmt.Errorf("planned test files missing on disk: %s — run `cat TEST_PLAN.md` and confirm every `Test file:` exists, then use outcome failure with bead IDs", strings.Join(filtered, ", "))
		}
	}

	stubs := orchestrator.StubTestFilesForPhases(rigDir, v.LayoutRoot, v, testPlan, phaseIDsForTestValidation(v))
	if len(stubs) > 0 {
		var filteredStubs []string
		futureFiles := make(map[string]bool)
		if v.HasPhasedDelivery() {
			activeAndPast := make(map[string]bool)
			for _, f := range v.RequiredFilesForCompletedAndActive() {
				activeAndPast[f] = true
			}
			for _, f := range v.UnionRequiredFiles() {
				if !activeAndPast[f] {
					futureFiles[f] = true
				}
			}
		}
		for _, f := range stubs {
			if !futureFiles[f] {
				filteredStubs = append(filteredStubs, f)
			}
		}
		if len(filteredStubs) > 0 {
			return fmt.Errorf("planned test files look like stubs (no substantive assertions): %s — use outcome failure with bead IDs so the polecat strengthens them", strings.Join(filteredStubs, ", "))
		}
	}
	if strings.TrimSpace(v.ActivePhaseQAVerifyCommand()) != "" && !verifyOK {
		return fmt.Errorf("run `%s` green before test_review success", v.ActivePhaseQAVerifyCommand())
	}
	return nil
}

// phaseIDsForTestValidation returns phase IDs to validate: the active phase
// plus all completed phases (for regression checks). Future phases are skipped
// because their test files may not exist yet.
func phaseIDsForTestValidation(v orchestrator.WorkflowValidation) []string {
	var ids []string
	addIfTestCarrying := func(id string) {
		for _, p := range v.DeliveryPhases {
			if strings.TrimSpace(p.ID) != strings.TrimSpace(id) {
				continue
			}
			if v.PhaseShipsAutomatedTests(p) {
				ids = append(ids, id)
			}
			return
		}
	}
	if id := v.ActivePhaseID(); id != "" {
		addIfTestCarrying(id)
	}
	for _, id := range v.PriorCompletedPhaseIDs() {
		addIfTestCarrying(id)
	}
	return ids
}

func countOpenMatchingBeads(townRoot, rig string, v orchestrator.WorkflowValidation) (int, error) {
	if countOpenMatchingBeadsHook != nil {
		return countOpenMatchingBeadsHook(townRoot, rig, v)
	}
	active, err := orchestrator.ListImplementBeadsOpenOrInProgress(townRoot, rig, v)
	if err != nil {
		return 0, err
	}
	return len(active), nil
}

func beadIDExample(townRoot, rig string) string {
	prefix, err := orchestrator.RigIssuePrefix(townRoot, rig)
	if err != nil || prefix == "" {
		return "<id-from-bd-list>"
	}
	return prefix + "-xxx"
}

func validateQAArtifacts(townRoot, rig, outcome string, hadCmdFailure, bdListClosedOK, unittestOK, qaSmokeOK, qaFilesRead bool, v orchestrator.WorkflowValidation) error {
	if orchestrator.IsVerificationErrorOutcome(outcome) {
		return nil // Failed execution cannot satisfy success gates; retry stays in QA.
	}
	scoped := v.ForActivePhase()
	sendToImpl := outcome == "failure"
	sendToArchitect := outcome == "architecture_failure"
	// Only treat exit code 1 (grep no matches) as expected behavior in verification.
	// Grep's "no matches" failure should not be treated as a command failure.
	if hadCmdFailure && !sendToImpl && !sendToArchitect && !(v.HasPhasedDelivery() && (unittestOK || qaSmokeOK)) {
		return fmt.Errorf("QA step had failed commands; fix errors before completing")
	}
	if !bdListClosedOK {
		return fmt.Errorf("run `bd list --status=closed` from %s before reporting QA outcome", rigMayorRigPath(rig))
	}
	if sendToArchitect {
		orchestratedFprintfStderr("[gt-agent] QA architecture_failure: sending architect to revise architecture.md\n")
		if !unittestOK {
			return fmt.Errorf("architecture_failure requires green %s in this session — use outcome failure for test failures", scoped.QAVerifyHint())
		}
		if requiresQARuntimeSmoke(townRoot, rig, scoped) && qaSmokeOK {
			return fmt.Errorf("architecture_failure requires failed runtime smoke while unit tests pass — use all_passed if smoke passed")
		}
		if err := validateRequiredWorkFiles(townRoot, rig, scoped); err != nil {
			return err
		}
		if err := orchestrator.ValidateWorkNotStubbed(rigMayorRigDir(townRoot, rig), scoped); err != nil {
			return fmt.Errorf("stub/placeholder code cannot use architecture_failure — use outcome failure: %w", err)
		}
		return nil
	}
	if sendToImpl && unittestOK && requiresQARuntimeSmoke(townRoot, rig, scoped) && !qaSmokeOK {
		return fmt.Errorf("unit tests passed but runtime smoke failed — if implementation matches architecture.md, use outcome architecture_failure (architect revises design); use failure only for code bugs")
	}
	if !sendToImpl {
		verifyCmd := strings.TrimSpace(scoped.QAVerifyCommand)
		hasTest := verifyCmd != ""
		// Skip test requirement for setup-only phases with no-op verify commands
		// (e.g. "echo 'verify ok (no automated tests for this phase)'").
		isNoOpVerify := verifyCmd != "" && isNoOpVerifyCommand(verifyCmd)
		if hasTest && !isNoOpVerify && !unittestOK {
			return fmt.Errorf("run `%s` from %s before reporting QA outcome", scoped.QAVerifyHint(), rigMayorRigPath(rig))
		}
		effectiveHasTest := hasTest && !isNoOpVerify
		if !effectiveHasTest && !qaFilesRead && !qaSmokeOK {
			return fmt.Errorf("read at least one file (cat/head/ls/wc/grep) to confirm content before reporting QA outcome")
		}
		if err := validateRequiredWorkFiles(townRoot, rig, scoped); err != nil {
			return err
		}
		if err := orchestrator.ValidateWorkNotStubbed(rigMayorRigDir(townRoot, rig), scoped); err != nil {
			return fmt.Errorf("implementation files look like stubs (QA must use outcome failure): %w", err)
		}
		if err := validateWebStaticReferences(townRoot, rig, scoped); err != nil {
			return err
		}
		if requiresQARuntimeSmoke(townRoot, rig, scoped) && !qaSmokeOK {
			return fmt.Errorf("QA requires a successful runtime smoke CMD in this gt-agent session before all_passed (qa-review-progress.json does not count); probes come from SPEC/architecture only — no invented API routes")
		}
	}
	if sendToImpl {
		if err := validateRequiredWorkFiles(townRoot, rig, scoped); err != nil {
			return err
		}
	}
	switch outcome {
	case "all_passed", "task_passed":
		openImpl, err := countOpenMatchingBeads(townRoot, rig, scoped)
		if err != nil {
			return err
		}
		if outcome == "all_passed" && openImpl > 0 {
			return fmt.Errorf("cannot use all_passed: %d open implement bead(s) remain for active phase", openImpl)
		}
		if outcome == "task_passed" && openImpl == 0 {
			return fmt.Errorf("use all_passed when no open implement beads remain for active phase")
		}
		// Before QA declares all_passed (which advances the workflow to the next phase), ensure
		// no earlier completed phase silently lost its files. A phase can be marked complete but
		// its required files may be missing/stubbed on disk (e.g. never actually written). When
		// that happens, rewind active_phase_id to the earliest problematic completed phase so the
		// polecat repairs the files before the workflow advances. QA must route failure to the
		// polecat in that case (failure routes qa_review -> implementation).
		if rewindLog, rerr := orchestrator.MaybeRewindToProblemPhaseForQA(townRoot, rig, v); rerr != nil {
			orchestratedPrintf("[gt-agent] QA rewind: %s\n", rewindLog)
			return fmt.Errorf("%s. Send outcome failure so the polecat implements the missing/stubbed files in the rewound phase, then close the beads and re-run QA.", rewindLog)
		}
		// Security validation: scan for embedded secrets/credentials that must not
		// be committed. Gate QA success until findings are resolved or allow-listed.
		findings := orchestrator.ScanRigSecretsForWorkflow(townRoot, rig, v)
		if len(findings) > 0 {
			return fmt.Errorf("%s", orchestrator.FormatSecretFindings(findings))
		}
	}
	return nil
}

func requiresQARuntimeSmoke(townRoot, rig string, v orchestrator.WorkflowValidation) bool {
	return orchestrator.WorkflowNeedsQARuntimeSmoke(townRoot, rig, v)
}

func isQARuntimeSmokeCommandOK(cmd, townRoot, rig string, v orchestrator.WorkflowValidation) bool {
	if !requiresQARuntimeSmoke(townRoot, rig, v) {
		return false
	}
	if orchestrator.IsProfileDerivedSmokeCommand(cmd) {
		return true
	}
	lower := strings.ToLower(strings.Join(strings.Fields(cmd), " "))
	if orchestrator.WorkflowUsesPython(v) {
		if orchestrator.IsProfileDerivedSmokeCommand(cmd) {
			return true
		}
		return strings.Contains(lower, "curl ") &&
			(strings.Contains(lower, "localhost") || strings.Contains(lower, "127.0.0.1"))
	}
	// Accept both `go run` and `go build` + run binary patterns
	hasGoRun := strings.Contains(lower, "go run")
	hasGoBuildRun := strings.Contains(lower, "go build") && (strings.Contains(lower, "cmd/") || strings.Contains(lower, "./server"))
	hasServerPath := strings.Contains(lower, "cmd/") ||
		strings.Contains(lower, " .") ||
		strings.Contains(lower, " ./")
	if !(hasGoRun || hasGoBuildRun) || !hasServerPath {
		return false
	}
	if !strings.Contains(lower, "curl ") && !strings.Contains(lower, ".gt-smoke.pid") {
		return false
	}
	if !strings.Contains(lower, "localhost") && !strings.Contains(lower, "127.0.0.1") {
		return false
	}
	spec, _ := orchestrator.LoadAPISmokeSpecFromRig(townRoot, rig, v)
	if orchestrator.APISmokeHasHTTPAPI(spec) {
		// Only require /api/ POST if SPEC documents POST endpoints
		hasPost := false
		for _, p := range spec.Probes {
			if strings.EqualFold(p.Method, "POST") && p.Source == "api" {
				hasPost = true
				break
			}
		}
		if hasPost {
			if !strings.Contains(lower, " /api/") && !strings.Contains(lower, "/api/") {
				return false
			}
			if !strings.Contains(lower, "post") && !strings.Contains(lower, " -d ") && !strings.Contains(lower, " --data") {
				return false
			}
		}
	} else {
		// SPEC has no API table — do not count smoke that probes invented /api/ routes.
		if strings.Contains(lower, "/api/") {
			return false
		}
		if strings.Contains(lower, " -x post") || strings.Contains(lower, " -d ") || strings.Contains(lower, " --data") {
			return false
		}
	}
	return true
}

var htmlAttrRefRE = regexp.MustCompile(`(?i)\b(src|href)\s*=\s*["']([^"'#][^"']*)["']`)

func validateWebStaticReferences(townRoot, rig string, v orchestrator.WorkflowValidation) error {
	rigDir := rigMayorRigDir(townRoot, rig)
	staticMap := orchestrator.LoadWebStaticMappingFromRig(townRoot, rig, v)
	for _, rel := range webHTMLRequiredFiles(v) {
		abs := filepath.Join(rigDir, filepath.FromSlash(rel))
		body, err := os.ReadFile(abs)
		if err != nil {
			continue
		}
		webRoot := webRootForHTML(rigDir, rel, v)
		for _, m := range htmlAttrRefRE.FindAllStringSubmatch(string(body), -1) {
			attr := strings.ToLower(m[1])
			ref := strings.TrimSpace(m[2])
			if skipLocalHTMLRef(ref) {
				continue
			}
			if attr == "src" || strings.HasSuffix(strings.ToLower(ref), ".js") || strings.HasSuffix(strings.ToLower(ref), ".css") {
				if hint := staticMap.StaticRefMismatchHint(ref); hint != "" {
					return fmt.Errorf("HTML references %q from %s: %s", ref, rel, hint)
				}
				if !webRefExists(webRoot, rel, ref, staticMap) {
					return fmt.Errorf("HTML references missing static asset %q from %s; fix the path or add the file under web/", ref, rel)
				}
				continue
			}
			if attr == "href" && isLocalPageRef(ref) && !webPageRefExists(webRoot, rel, ref, staticMap) && !goServerDefinesRoute(rigDir, v, ref) {
				return fmt.Errorf("HTML link %q in %s has no matching static page or server route; use an in-page anchor for SPA sections", ref, rel)
			}
		}
	}
	if err := validateWebInteractiveUI(townRoot, rig, v); err != nil {
		return err
	}
	if err := validateJSDOMReferencesMatchHTML(rigDir, v); err != nil {
		return err
	}
	if err := validateFrontendJSIntegration(rigDir, v); err != nil {
		return err
	}
	return nil
}

func isWebTestOrConfigArtifact(rel string) bool {
	path := strings.ToLower(filepath.ToSlash(strings.TrimSpace(rel)))
	base := filepath.Base(path)
	if strings.Contains(base, ".config.") || strings.HasPrefix(base, "playwright.config.") ||
		strings.HasPrefix(base, "tailwind.") || strings.HasPrefix(base, "postcss.") ||
		strings.HasPrefix(base, "next.config.") || strings.HasPrefix(base, "vite.config.") ||
		strings.HasPrefix(base, "webpack.config.") {
		return true
	}
	if strings.HasSuffix(base, ".d.ts") {
		return true
	}
	switch {
	case strings.Contains(path, "/test/"),
		strings.Contains(path, "/tests/"),
		strings.Contains(path, "/e2e/"):
		return true
	}
	return strings.HasSuffix(base, ".spec.js") || strings.HasSuffix(base, ".spec.ts") ||
		strings.HasSuffix(base, ".spec.tsx") || strings.HasSuffix(base, ".test.js") ||
		strings.HasSuffix(base, ".test.ts") || strings.HasSuffix(base, ".test.tsx")
}

var interactiveUIIntentRE = regexp.MustCompile(`(?i)\b(dashboard|kanban|watchlist|trading|chat|assistant|portfolio|task\s*board|button|click|submit|create|add|remove|delete|edit|filter|select|toggle|form|input|interactive|workstation)\b`)

var webControlRE = regexp.MustCompile(`(?i)<\s*(button|input|select|textarea|form)\b|contenteditable|createElement\(\s*["'](?:button|input|select|textarea|form)["']\s*\)|\bon(?:click|change|submit|input)\s*=`)

var webBehaviorRE = regexp.MustCompile(`(?i)\.addEventListener\s*\(|\baddEventListener\s*\(|\bon(?:click|change|submit|input)\s*=|\bfetch\s*\(|\bXMLHttpRequest\b|\bEventSource\b|\buseState\s*\(|\buseEffect\s*\(|\buseReducer\s*\(|\bgetElementById\s*\(|\bquerySelector(?:All)?\s*\(`)

func isClientScriptArtifact(rel string) bool {
	if isWebTestOrConfigArtifact(rel) {
		return false
	}
	switch strings.ToLower(filepath.Ext(filepath.ToSlash(strings.TrimSpace(rel)))) {
	case ".js", ".jsx", ".ts", ".tsx":
		return true
	default:
		return false
	}
}

// clientBehaviorDeferredToFuturePhase reports whether a phased workflow ships
// only HTML shells in the active+completed phases while scheduling client-side
// JS/TS files in later delivery phases. In that case QA must not fail an early
// HTML shell for lacking client-side JS event/fetch behavior yet.
func clientBehaviorDeferredToFuturePhase(v orchestrator.WorkflowValidation) bool {
	if !v.HasPhasedDelivery() {
		return false
	}
	activeIdx := v.ActivePhaseIndex()
	if activeIdx < 0 || activeIdx >= len(v.DeliveryPhases)-1 {
		return false
	}
	for _, rel := range v.PhasedActiveAndPastRequiredFiles() {
		if isClientScriptArtifact(rel) {
			return false
		}
	}
	for i := activeIdx + 1; i < len(v.DeliveryPhases); i++ {
		for _, rel := range v.DeliveryPhases[i].RequiredFiles {
			if isClientScriptArtifact(rel) {
				return true
			}
		}
	}
	return false
}

func validateWebInteractiveUI(townRoot, rig string, v orchestrator.WorkflowValidation) error {
	rigDir := rigMayorRigDir(townRoot, rig)
	var sourceFiles []string
	var combined strings.Builder
	for _, rel := range v.PhasedActiveAndPastRequiredFiles() {
		rel = filepath.ToSlash(strings.TrimSpace(rel))
		if isWebTestOrConfigArtifact(rel) {
			continue
		}
		switch strings.ToLower(filepath.Ext(rel)) {
		case ".html", ".htm", ".js", ".jsx", ".ts", ".tsx":
		default:
			continue
		}
		body, err := os.ReadFile(filepath.Join(rigDir, filepath.FromSlash(rel)))
		if err != nil || len(strings.TrimSpace(string(body))) == 0 {
			continue
		}
		sourceFiles = append(sourceFiles, rel)
		combined.Write(body)
		combined.WriteString("\n")
	}
	if len(sourceFiles) == 0 || !workflowDeclaresInteractiveUI(townRoot, rig) {
		return nil
	}
	text := combined.String()
	hasControls := webControlRE.MatchString(text)
	behaviorDeferred := clientBehaviorDeferredToFuturePhase(v)
	hasBehavior := behaviorDeferred || webBehaviorRE.MatchString(text)
	if !hasControls || !hasBehavior {
		for _, rel := range sourceFiles {
			if ext := strings.ToLower(filepath.Ext(rel)); ext == ".html" || ext == ".htm" {
				dir := filepath.Dir(filepath.Join(rigDir, filepath.FromSlash(rel)))
				_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
					if err != nil || info.IsDir() || !strings.HasSuffix(strings.ToLower(p), ".js") {
						return nil
					}
					data, err := os.ReadFile(p)
					if err == nil {
						if !hasControls && webControlRE.Match(data) {
							hasControls = true
						}
						if !hasBehavior && webBehaviorRE.Match(data) {
							hasBehavior = true
						}
						if hasControls && hasBehavior {
							return filepath.SkipAll
						}
					}
					return nil
				})
				if hasControls && hasBehavior {
					break
				}
				parentDir := filepath.Dir(dir)
				for _, sub := range []string{"app", "src", "pages", "components"} {
					srcDir := filepath.Join(parentDir, sub)
					if _, err := os.Stat(srcDir); err == nil {
						_ = filepath.Walk(srcDir, func(p string, info os.FileInfo, err error) error {
							if err != nil || info.IsDir() {
								return nil
							}
							ext := strings.ToLower(filepath.Ext(p))
							if ext == ".tsx" || ext == ".jsx" || ext == ".ts" || ext == ".js" {
								data, err := os.ReadFile(p)
								if err == nil {
									if !hasControls && webControlRE.Match(data) {
										hasControls = true
									}
									if !hasBehavior && webBehaviorRE.Match(data) {
										hasBehavior = true
									}
									if hasControls && hasBehavior {
										return filepath.SkipAll
									}
								}
							}
							return nil
						})
					}
					if hasControls && hasBehavior {
						break
					}
				}
			}
		}
	}
	if hasControls && hasBehavior {
		return nil
	}
	missing := make([]string, 0, 2)
	if !hasControls {
		missing = append(missing, "interactive controls (button/input/form/select)")
	}
	if !hasBehavior {
		missing = append(missing, "client-side behavior (addEventListener/fetch/useState/useEffect)")
	}
	return fmt.Errorf("web UI files %s look static; QA cannot pass an interactive screen without %s", strings.Join(sourceFiles, ", "), strings.Join(missing, " and "))
}

func workflowDeclaresInteractiveUI(townRoot, rig string) bool {
	rigDir := rigMayorRigDir(townRoot, rig)
	for _, name := range []string{"SPEC.md", "architecture.md"} {
		body, err := os.ReadFile(filepath.Join(rigDir, name))
		if err == nil && interactiveUIIntentRE.Match(body) {
			return true
		}
	}
	return false
}

var jsGlobalFuncDefRE = regexp.MustCompile(`(?m)^function\s+([A-Z][A-Za-z0-9_]*)\s*\(`)
var jsGlobalFuncRefRE = regexp.MustCompile(`(?:window\.)?([A-Z][A-Za-z0-9_]*)\s*[\(\.]`)

func validateFrontendJSIntegration(rigDir string, v orchestrator.WorkflowValidation) error {
	defined := make(map[string]string)
	referenced := make(map[string]string)
	for _, rel := range v.ForActivePhase().RequiredFiles {
		rel = filepath.ToSlash(strings.TrimSpace(rel))
		if !strings.HasSuffix(strings.ToLower(rel), ".js") || !strings.Contains(rel, "/game/") {
			continue
		}
		abs := filepath.Join(rigDir, filepath.FromSlash(rel))
		body, err := os.ReadFile(abs)
		if err != nil {
			continue
		}
		text := string(body)
		for _, m := range jsGlobalFuncDefRE.FindAllStringSubmatch(text, -1) {
			if len(m) >= 2 {
				defined[m[1]] = rel
			}
		}
		for _, m := range jsGlobalFuncRefRE.FindAllStringSubmatch(text, -1) {
			name := m[1]
			if name != "Math" && name != "JSON" && name != "Object" && name != "Array" && name != "Date" &&
				!strings.Contains(text, "function "+name+"(") {
				if _, ok := referenced[name]; !ok {
					referenced[name] = rel
				}
			}
		}
	}
	var issues []string
	for name, refFile := range referenced {
		if _, ok := defined[name]; !ok {
			issues = append(issues, fmt.Sprintf("%s references %s() but no file defines function %s", refFile, name, name))
		}
	}
	if len(issues) > 0 {
		return fmt.Errorf("frontend JS integration: %s", strings.Join(issues, "; "))
	}
	return nil
}

var jsGetElementByIDRE = regexp.MustCompile(`(?i)getElementById\s*\(\s*["']([^"']+)["']\s*\)`)

func validateJSDOMReferencesMatchHTML(rigDir string, v orchestrator.WorkflowValidation) error {
	htmlIDs := make(map[string]string)
	for _, rel := range webHTMLRequiredFiles(v) {
		abs := filepath.Join(rigDir, filepath.FromSlash(rel))
		body, err := os.ReadFile(abs)
		if err != nil {
			continue
		}
		for _, m := range htmlIDRE.FindAllStringSubmatch(string(body), -1) {
			if len(m) >= 2 {
				htmlIDs[strings.TrimSpace(m[1])] = rel
			}
		}
	}
	for _, rel := range v.RequiredFilesForSmokeScope() {
		rel = filepath.ToSlash(strings.TrimSpace(rel))
		if !strings.HasSuffix(strings.ToLower(rel), ".js") || !strings.Contains(rel, "/web/") {
			continue
		}
		abs := filepath.Join(rigDir, filepath.FromSlash(rel))
		body, err := os.ReadFile(abs)
		if err != nil {
			continue
		}
		for _, m := range jsGetElementByIDRE.FindAllStringSubmatch(string(body), -1) {
			if len(m) >= 2 {
				id := strings.TrimSpace(m[1])
				if _, ok := htmlIDs[id]; !ok && len(htmlIDs) > 0 {
					return fmt.Errorf("%s references DOM id %q not found in any HTML file; check index.html for the correct id", rel, id)
				}
			}
		}
	}
	return nil
}

var htmlIDRE = regexp.MustCompile(`(?i)\bid\s*=\s*["']([^"']+)["']`)

func webHTMLRequiredFiles(v orchestrator.WorkflowValidation) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range v.RequiredFilesForSmokeScope() {
		f = filepath.ToSlash(strings.TrimSpace(f))
		if f == "" || seen[f] || !strings.HasSuffix(strings.ToLower(f), ".html") || !strings.Contains(f, "/web/") {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

func webRootForHTML(rigDir, htmlRel string, v orchestrator.WorkflowValidation) string {
	parts := strings.Split(filepath.ToSlash(htmlRel), "/web/")
	if len(parts) > 1 {
		return filepath.Join(rigDir, filepath.FromSlash(parts[0]), "web")
	}
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	if layout == "" || layout == "." {
		return filepath.Join(rigDir, "web")
	}
	return filepath.Join(rigDir, filepath.FromSlash(layout), "web")
}

func skipLocalHTMLRef(ref string) bool {
	lower := strings.ToLower(strings.TrimSpace(ref))
	return lower == "" || strings.HasPrefix(lower, "#") || strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "mailto:") || strings.HasPrefix(lower, "tel:") ||
		strings.HasPrefix(lower, "/api/")
}

func webRefExists(webRoot, htmlRel, ref string, m orchestrator.WebStaticMapping) bool {
	for _, path := range m.WebDiskPathsForURLRef(webRoot, htmlRel, ref) {
		info, err := os.Stat(path)
		if err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func webPageRefExists(webRoot, htmlRel, ref string, m orchestrator.WebStaticMapping) bool {
	for _, path := range m.WebDiskPathsForURLRef(webRoot, htmlRel, ref) {
		candidates := []string{path, path + ".html", filepath.Join(path, "index.html")}
		for _, candidate := range candidates {
			info, err := os.Stat(candidate)
			if err == nil && !info.IsDir() {
				return true
			}
		}
	}
	return false
}

func webRefPath(webRoot, htmlRel, ref string, m orchestrator.WebStaticMapping) string {
	return m.WebDiskPathForURLRef(webRoot, htmlRel, ref)
}

func isLocalPageRef(ref string) bool {
	if skipLocalHTMLRef(ref) || strings.HasPrefix(ref, "/#") {
		return false
	}
	lower := strings.ToLower(strings.Split(strings.Split(ref, "?")[0], "#")[0])
	return !strings.Contains(filepath.Base(lower), ".")
}

func goServerDefinesRoute(rigDir string, v orchestrator.WorkflowValidation, ref string) bool {
	path := "/" + strings.Trim(strings.Split(strings.Split(ref, "?")[0], "#")[0], "/")
	if path == "/" {
		return true
	}
	layout := strings.Trim(strings.TrimSpace(v.LayoutRoot), "/")
	root := rigDir
	if layout != "" && layout != "." {
		root = filepath.Join(rigDir, filepath.FromSlash(layout))
	}
	found := false
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || found {
			return nil
		}
		data, readErr := os.ReadFile(p)
		if readErr == nil && strings.Contains(string(data), `"`+path+`"`) {
			found = true
		}
		return nil
	})
	return found
}

func validateRequiredWorkFiles(townRoot, rig string, v orchestrator.WorkflowValidation) error {
	rigDir := rigMayorRigDir(townRoot, rig)
	for _, rel := range v.RequiredFiles {
		path := orchestrator.ResolveRequiredFileOnDisk(rigDir, rel, v.LayoutRoot)
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("missing %s (implement and commit before success)", path)
		}
		if info.Size() == 0 {
			return fmt.Errorf("%s is empty", path)
		}
		if strings.HasSuffix(filepath.ToSlash(rel), "/go.mod") || rel == "go.mod" {
			if err := orchestrator.ValidateGoModFileForBeadClose(rigDir, v); err != nil {
				return err
			}
		}
	}
	return nil
}

func rigMayorRigPath(rig string) string {
	rig = strings.TrimSpace(rig)
	if rig == "" {
		return "<rig>/mayor/rig"
	}
	return rig + "/mayor/rig"
}

// rigRootDisplay returns a human-friendly display name for the rig root dir.
func rigRootDisplay(rig string) string {
	rig = strings.TrimSpace(rig)
	if rig == "" {
		return "<rig>"
	}
	return rig
}

// commandRemovesRigRoot reports whether the command deletes the rig root
// directory itself (not files inside it). It matches the bare rig name as a
// path token, plus ./rig, absolute, and ~-prefixed forms. This closes the gap
// where "rm -rf pwtest" from the town root bypassed every existing guard
// (none of which contained ".beads", "mayor", "cmd", or ".go").
func commandRemovesRigRoot(cmd, rig string) bool {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	rig = strings.ToLower(strings.TrimSpace(rig))
	if rig == "" || rig == "<rig>" {
		return false
	}
	if !strings.Contains(lower, "rm ") && !strings.Contains(lower, "rm\t") {
		return false
	}
	// Extract every target token that follows an rm invocation and check its
	// basename. Targets are split on shell separators and other rm operands;
	// quoted paths have quotes stripped. Comparing basenames makes the check
	// robust to ./rig, ~/gt/rig, /abs/path/rig, and $GT_ROOT/rig spellings.
	for _, target := range extractRmTargets(lower) {
		base := strings.TrimSuffix(target, "/")
		if i := strings.LastIndex(base, "/"); i >= 0 {
			base = base[i+1:]
		}
		if base == rig {
			return true
		}
	}
	return false
}

// extractRmTargets returns the path operands of rm invocations in a command,
// handling multiple targets, chained commands, and quoted paths.
func extractRmTargets(lower string) []string {
	var targets []string
	// Split into command segments first (chain boundaries).
	segments := regexp.MustCompile(`\s*(?:;|&&|\|\||\n)\s*`).Split(lower, -1)
	rmSeg := regexp.MustCompile(`\brm\s+`)
	for _, seg := range segments {
		loc := rmSeg.FindStringIndex(seg)
		if loc == nil {
			continue
		}
		rest := strings.TrimSpace(seg[loc[1]:])
		// Strip rm flags up to the first bare operand.
		parts := strings.Fields(rest)
		i := 0
		for i < len(parts) && strings.HasPrefix(parts[i], "-") {
			if parts[i] == "--" {
				i++
				break
			}
			i++
		}
		for ; i < len(parts); i++ {
			tok := strings.Trim(parts[i], "'\"`")
			if tok == "" || strings.HasPrefix(tok, "-") {
				continue
			}
			if strings.HasSuffix(tok, ")") {
				tok = strings.TrimSuffix(tok, ")")
			}
			if strings.HasSuffix(tok, "&&") || strings.HasSuffix(tok, ";") {
				tok = strings.TrimSuffix(tok, "&&")
				tok = strings.TrimSuffix(tok, ";")
			}
			targets = append(targets, strings.TrimSpace(tok))
		}
	}
	return targets
}

// commandRemovesRigFromRegistry reports whether the command unregisters the rig
// via `gt rig remove`/`gt rig delete`. Unregistration wipes the registry entry
// (both mayor/rigs.json and the town-root copy) even though it leaves files on
// disk, so agents must never run it.
func commandRemovesRigFromRegistry(cmd, rig string) bool {
	lower := strings.ToLower(strings.TrimSpace(cmd))
	rig = strings.ToLower(strings.TrimSpace(rig))
	if rig == "" || rig == "<rig>" {
		return false
	}
	hasVerb := strings.Contains(lower, "gt rig remove") ||
		strings.Contains(lower, "gt rig delete") ||
		strings.Contains(lower, "gt rig rm ") ||
		strings.Contains(lower, "rigs remove")
	if !hasVerb {
		return false
	}
	// Ensure the rig name appears as a token after the verb.
	re := regexp.MustCompile(`rig\s+(remove|delete|rm)\s+` + regexp.QuoteMeta(rig) + `(\s|$|;|&&|\|\|)`)
	return re.MatchString(lower)
}

// validateAnalysisArtifacts checks that SPEC.md was written and meets minimum size.
func validateAnalysisArtifacts(townRoot, rig string) error {
	rigDir := rigMayorRigDir(townRoot, rig)
	specPath := filepath.Join(rigDir, "SPEC.md")
	info, err := os.Stat(specPath)
	if err != nil {
		return fmt.Errorf("SPEC.md missing at %s — analyst must write SPEC.md from REQUIREMENTS.md", specPath)
	}
	if info.Size() < 200 {
		return fmt.Errorf("SPEC.md too small (%d bytes); need ≥200 bytes. Expand with data models, API routes, file layout, phases, and testing strategy", info.Size())
	}
	return nil
}

func validateDesignArtifacts(townRoot, rig string, writtenThisRun bool, startedAt time.Time, v orchestrator.WorkflowValidation) error {
	if !writtenThisRun {
		return fmt.Errorf("architecture.md must be amended in this design attempt; read the full existing document and fix the reported defects with sed -i or patch (heredoc only for a missing document); stale writes from prior runs do not count")
	}
	rigDir := rigMayorRigDir(townRoot, rig)
	archPath := filepath.Join(rigDir, "architecture.md")
	data, readErr := os.ReadFile(archPath)
	if readErr == nil {
		if err := orchestrator.ValidateArchitectureStructure(string(data)); err != nil {
			return err
		}
	}
	info, err := os.Stat(archPath)
	if err != nil {
		return fmt.Errorf("architecture.md missing at %s", archPath)
	}
	if info.Size() < v.MinArchitectureBytes {
		short := v.MinArchitectureBytes - info.Size()
		return fmt.Errorf("architecture.md too small (%d bytes); need ≥%d (%d more). Run `CMD: wc -c %s/mayor/rig/architecture.md`, then add the missing substantive per-file detail (API tables, data model, acceptance) to the relevant sections before JSON success; preserve unrelated content", info.Size(), v.MinArchitectureBytes, short, rig)
	}

	// Deterministic requirement-ID guard: the Tester's anti-hallucination check
	// validates TEST_PLAN.md `### <req-id>` blocks against `### <id>` headings in
	// SPEC/architecture. An architecture.md whose headings don't cover the
	// delivery-phase IDs leaves the Tester nothing valid to anchor to and forces
	// a planning loop. Require a heading for EVERY phase ID — an unrelated
	// heading like "### HTTP API Table" must not satisfy this.
	if ids, idsErr := orchestrator.ArchitectureRequirementPhaseIDs(string(data), v); idsErr != nil {
		return idsErr
	} else if len(ids) > 0 {
		data, err := os.ReadFile(archPath)
		if err != nil {
			return fmt.Errorf("read architecture.md: %w", err)
		}
		if !orchestrator.HasRequirementHeadingsForIDs(string(data), ids) {
			return fmt.Errorf(
				"architecture.md is missing `### <req-id>` requirement headings for the delivery phases — "+
					"the Tester cannot plan tests without them and will reject invented IDs. "+
					"Add a '## Requirements' section with one `### <id>` heading per delivery phase (%s), "+
					"each followed by its requirement text; amend the existing document in place. See {{town_root}}/orchestrator/STANDARDS.md",
				strings.Join(ids, ", "))
		}
	}

	// Stale implementation files at mayor/rig root must not block design completion.
	for _, name := range v.ForbiddenRigRootBasenames() {
		if fileWrittenThisRun(rigDir, name, startedAt) {
			return fmt.Errorf("implementation file %q must not exist in mayor/rig/ (only architecture.md)", name)
		}
	}
	if err := orchestrator.ValidatePlanningPhaseGate(townRoot, rig, "design", v); err != nil {
		return err
	}
	return orchestrator.ValidateArchitectureDeliveryContract(townRoot, rig, v)
}

// fileWrittenThisRun reports whether the file at rigDir/name was modified at or
// after the given start time (i.e. created/touched by THIS attempt, not a stale
// file left over from a prior run). A small tolerance absorbs filesystem mtime
// clock skew relative to time.Now().
func fileWrittenThisRun(rigDir, name string, startedAt time.Time) bool {
	info, err := os.Stat(filepath.Join(rigDir, name))
	if err != nil {
		return false
	}
	const mtimeSkewTolerance = 2 * time.Second
	return !info.ModTime().Add(mtimeSkewTolerance).Before(startedAt)
}

func buildOrchestratedSystemPrompt(task *orchestrator.Task, townRoot string) string {
	vars := orchestratorPromptVars(task, townRoot)
	var b strings.Builder
	if task.SystemPrompt != "" {
		b.WriteString(strings.TrimSpace(task.SystemPrompt))
	}
	if !task.Hooks.OmitOrchestratorContext {
		if task.SystemPrompt != "" {
			b.WriteString("\n\n")
		}
		b.WriteString("## Orchestrator context\n")
		b.WriteString(fmt.Sprintf("- Workflow: %s (%s)\n", task.TemplateID, task.WorkflowID))
		b.WriteString(fmt.Sprintf("- State: %s\n", task.State))
		b.WriteString(fmt.Sprintf("- Role: %s\n", task.Role))
		if len(task.AllowedOutcomes) > 0 {
			b.WriteString(fmt.Sprintf("- Allowed outcomes: %s\n", strings.Join(task.AllowedOutcomes, ", ")))
		}
		b.WriteString("\nComplete **only this step**.\n")
		if section := task.Hooks.NativeEditPromptSection(); section != "" {
			b.WriteString("1. Edit source files with native tools (see below); use `CMD:` for bd/verify only.\n")
			b.WriteString("2. After work succeeds, send a **separate** message with JSON only (no CMD/native tools in that message):\n")
			b.WriteString(`{"outcome":"<one allowed outcome>","summary":"<brief result>"}`)
			b.WriteString("\n\n")
			b.WriteString(section)
			b.WriteString("\n")
		} else {
			b.WriteString("1. Run shell work as `CMD: <command>` lines (use a single heredoc CMD for multi-line files).\n")
			b.WriteString("2. After commands succeed, send a **separate** message with JSON only (no CMD lines in that message):\n")
			b.WriteString(`{"outcome":"<one allowed outcome>","summary":"<brief result>"}`)
			b.WriteString("\nDo not put JSON on the same line as CMD. Do not use `cat > file` without a heredoc body.\n")
		}
	}
	if footer := task.Hooks.SystemPromptFooterText(vars); footer != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(footer)
	}
	return b.String()
}

func orchestratorPromptVars(task *orchestrator.Task, townRoot string) map[string]string {
	vars := map[string]string{"rig": task.Rig}
	v := taskValidation(townRoot, task).ForActivePhase()
	for k, val := range v.PromptVars() {
		vars[k] = val
	}
	if townRoot != "" && task.Rig != "" {
		vars["qa_runtime_smoke_block"] = orchestrator.RigFlowQARuntimeSmokeBlock(townRoot, task.Rig, v)
	}
	if task.Rig != "" {
		for _, key := range []string{"unittest_command_hint", "phase_qa_verify_command", "qa_verify_command"} {
			if cmd, ok := vars[key]; ok {
				vars[key] = stripVerifyRigPrefix(cmd, task.Rig)
			}
		}
	}
	return vars
}

// stripVerifyRigPrefix removes leading cd <rig>/ or cd <rig> && from verify
// commands shown in prompts. The working directory is mayor/rig, not the rig
// root, so cd <rig>/... paths from the profile are wrong for CMD: lines.
func stripVerifyRigPrefix(cmd, rig string) string {
	rig = strings.TrimSpace(rig)
	if rig == "" {
		return cmd
	}
	// cd <rig>/<subdir> && → cd <subdir> &&
	pat := "cd " + rig + "/"
	if idx := strings.Index(cmd, pat); idx >= 0 {
		rest := cmd[idx+len(pat):]
		if sIdx := strings.Index(rest, " && "); sIdx >= 0 {
			return strings.TrimSpace(cmd[:idx] + "cd " + rest[:sIdx] + rest[sIdx:])
		}
		return strings.TrimSpace(cmd[:idx] + "cd " + rest)
	}
	// cd <rig> && → <rest>
	pat2 := "cd " + rig + " && "
	if idx := strings.Index(cmd, pat2); idx >= 0 {
		return strings.TrimSpace(cmd[:idx] + cmd[idx+len(pat2):])
	}
	return cmd
}

func buildOrchestratedUserPrompt(task *orchestrator.Task) string {
	body := task.Instructions
	if task.TaskPrompt != "" {
		body = task.TaskPrompt
	}
	if !task.Hooks.UserPromptWrapsWithCompleteStep() {
		return body
	}
	return "Complete this step only:\n\n" + body
}

func parseOrchestratedResult(response string, allowed []string) (outcome, summary string, ok bool) {
	if r, s, parsed := parseOrchestratedJSON(response); parsed {
		if normalizeOrchestratedOutcome(r, allowed) != "" {
			return normalizeOrchestratedOutcome(r, allowed), s, true
		}
	}
	if o := parseOutcomeLine(response); o != "" {
		if normalizeOrchestratedOutcome(o, allowed) != "" {
			return normalizeOrchestratedOutcome(o, allowed), "", true
		}
	}
	return "", "", false
}

func parseOrchestratedJSON(response string) (outcome, summary string, ok bool) {
	candidates := extractOrchestratedJSONObjects(response)
	if m := jsonBlockRE.FindStringSubmatch(response); len(m) > 1 {
		candidates = append(candidates, strings.TrimSpace(m[1]))
	}
	candidates = append(candidates, strings.TrimSpace(response))
	var last orchestratedTaskResult
	found := false
	for _, raw := range candidates {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var r orchestratedTaskResult
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			continue
		}
		if r.Outcome != "" {
			last = r
			found = true
		}
	}
	if !found {
		return "", "", false
	}
	if last.Outcome == "dependency_blocked" {
		var block orchestrator.DependencyBlock
		if len(last.Dependency) > 0 {
			if err := json.Unmarshal(last.Dependency, &block); err != nil {
				var depPath string
				if err2 := json.Unmarshal(last.Dependency, &depPath); err2 == nil {
					block = orchestrator.DependencyBlock{
						Consumer:   last.Consumer,
						Dependency: depPath,
						Evidence:   last.Evidence,
					}
				}
			}
		}
		if block.Consumer != "" || block.Dependency != "" || block.Evidence != "" {
			report, err := json.Marshal(block)
			if err != nil {
				return "", "", false
			}
			return last.Outcome, string(report), true
		}
	}
	if orchestrator.IsFailureOutcome(last.Outcome) && (len(last.RepairBeadIDs) > 0 || last.Evidence != "" || len(last.Findings) > 0) {
		report, err := json.Marshal(orchestrator.QAFailureReport{Summary: last.Summary, RepairBeadIDs: last.RepairBeadIDs, Evidence: last.Evidence, Findings: last.Findings})
		if err != nil {
			return "", "", false
		}
		return last.Outcome, string(report), true
	}
	return last.Outcome, last.Summary, true
}

func parseOrchestratedJSONLearnings(response string) []string {
	candidates := extractOrchestratedJSONObjects(response)
	if m := jsonBlockRE.FindStringSubmatch(response); len(m) > 1 {
		candidates = append(candidates, strings.TrimSpace(m[1]))
	}
	candidates = append(candidates, strings.TrimSpace(response))
	var out []string
	for _, raw := range candidates {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var r orchestratedTaskResult
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			continue
		}
		if strings.TrimSpace(r.Learning) != "" {
			out = append(out, strings.TrimSpace(r.Learning))
		}
		for _, l := range r.Learnings {
			if strings.TrimSpace(l) != "" {
				out = append(out, strings.TrimSpace(l))
			}
		}
	}
	return out
}

func (r *stateRunner) recordTerminalTaskLearnings(response, outcome string) {
	if r == nil || r.townRoot == "" || r.rig == "" {
		return
	}
	beadPath := r.activeImplementBeadPath()
	for _, rule := range parseOrchestratedJSONLearnings(response) {
		_ = orchestrator.RecordPolecatLearning(r.townRoot, r.rig, "", rule, "agent", beadPath, r.v)
	}
	if r.task != nil && r.task.State == "implementation" && isOrchestratedSuccessOutcome(outcome) && r.task.PendingRework != nil {
		if learned := orchestrator.ExtractQAReworkLearning(r.task.PendingRework.FromState, r.task.PendingRework.Summary); learned != "" {
			_ = orchestrator.RecordPolecatLearning(r.townRoot, r.rig, "", learned, "qa_rework", beadPath, r.v)
		}
	}
}

// extractOrchestratedJSONObjects finds inline {"outcome":...} objects; last one wins in parseOrchestratedJSON.
func extractOrchestratedJSONObjects(response string) []string {
	var objs []string
	for i := 0; i < len(response); i++ {
		if response[i] != '{' {
			continue
		}
		end, ok := jsonObjectEnd(response, i)
		if !ok {
			continue
		}
		raw := strings.TrimSpace(response[i : end+1])
		var r orchestratedTaskResult
		if err := json.Unmarshal([]byte(raw), &r); err != nil || r.Outcome == "" {
			continue
		}
		objs = append(objs, raw)
	}
	return objs
}

func jsonObjectEnd(s string, start int) (int, bool) {
	if start >= len(s) || s[start] != '{' {
		return 0, false
	}
	depth := 0
	inString := false
	escape := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			if escape {
				escape = false
				continue
			}
			if c == '\\' {
				escape = true
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return 0, false
}

func parseOutcomeLine(response string) string {
	for _, line := range strings.Split(response, "\n") {
		line = strings.TrimSpace(line)
		upper := strings.ToUpper(line)
		if strings.HasPrefix(upper, "OUTCOME:") {
			return strings.TrimSpace(line[len("OUTCOME:"):])
		}
	}
	// case-insensitive search in body
	lower := strings.ToLower(response)
	for _, key := range []string{"task_passed", "all_passed", "failure", "success", "fail"} {
		if strings.Contains(lower, "outcome: "+key) {
			return key
		}
	}
	if strings.Contains(response, "OUTCOME: success") {
		return "success"
	}
	if strings.Contains(response, "OUTCOME: fail") {
		return "fail"
	}
	return ""
}

func normalizeOrchestratedOutcome(outcome string, allowed []string) string {
	outcome = strings.TrimSpace(strings.ToLower(outcome))
	if outcome == "" {
		return ""
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, a := range allowed {
		allowedSet[strings.ToLower(a)] = struct{}{}
	}
	if _, ok := allowedSet[outcome]; ok {
		return outcome
	}
	if outcome == "fail" {
		if _, ok := allowedSet["failure"]; ok {
			return "failure"
		}
	}
	if outcome == "failure" {
		if _, ok := allowedSet["fail"]; ok {
			return "fail"
		}
	}
	// "blocked" means the bead cannot complete within scope — treat as failure
	// so the workflow routes back to planning/architect instead of looping forever.
	if outcome == "blocked" {
		if _, ok := allowedSet["failure"]; ok {
			return "failure"
		}
		if _, ok := allowedSet["fail"]; ok {
			return "fail"
		}
	}
	if len(allowed) == 0 {
		return outcome
	}
	if outcome == "success" {
		if _, ok := allowedSet["success"]; ok {
			return "success"
		}
	}
	return ""
}

func activePhaseUsesDockerVerify(v orchestrator.WorkflowValidation) bool {
	activeQA := strings.ToLower(strings.TrimSpace(v.ActivePhaseQAVerifyCommand()))
	if activeQA != "" {
		return strings.Contains(activeQA, "docker") || orchestrator.WorkflowUsesDockerCompose(v)
	}
	return strings.Contains(strings.ToLower(strings.TrimSpace(v.QAVerifyCommand)), "docker") ||
		orchestrator.WorkflowUsesDockerCompose(v)
}

func validateNodeImplementationCommand(cmd string, v orchestrator.WorkflowValidation) error {
	lower := strings.ToLower(cmd)
	if activePhaseUsesDockerVerify(v) && strings.Contains(lower, "playwright install") {
		return fmt.Errorf("do not install Playwright browsers or system dependencies on the host for a Docker workflow — the Playwright image supplies them; run the configured Docker Compose verify command instead")
	}
	if orchestrator.WorkflowUsesNodeJS(v) || commandIsDeclaredNodeVerify(cmd, v) || isAllowedNodeSyntaxCheck(lower, v) {
		return nil
	}
	for _, tok := range []string{"npm ", "node ", "yarn ", "pnpm ", "npx "} {
		if strings.Contains(lower, tok) {
			return fmt.Errorf("do not run Node.js toolchain (%s) — this rig has no frontend/Node dependency", strings.TrimSpace(tok))
		}
	}
	return nil
}

// isAllowedNodeSyntaxCheck permits a standalone `node --check` / `node -c` syntax
// verification when the active phase ships JavaScript files (or declares `node --check`
// in its verify command) and does NOT declare a separate `node <test-script>` test
// command that a partial `node --check` would bypass.
func isAllowedNodeSyntaxCheck(lowerCmd string, v orchestrator.WorkflowValidation) bool {
	if !strings.Contains(lowerCmd, "node --check") && !strings.Contains(lowerCmd, "node -c") {
		return false
	}
	// Reject commands that combine `node --check` with any other `node` invocation
	// or package manager command.
	for _, seg := range strings.Split(lowerCmd, "&&") {
		seg = strings.TrimSpace(seg)
		if strings.Contains(seg, "npm ") || strings.Contains(seg, "yarn ") || strings.Contains(seg, "pnpm ") || strings.Contains(seg, "npx ") {
			return false
		}
		if strings.Contains(seg, "node ") && !strings.Contains(seg, "node --check") && !strings.Contains(seg, "node -c") {
			return false
		}
	}
	// If the active phase declares a non-syntax `node <script>` verify command,
	// require the full declared verify command instead of a partial `node --check`.
	qaLower := strings.ToLower(v.ActivePhaseQAVerifyCommand())
	for _, seg := range strings.Split(qaLower, "&&") {
		seg = strings.TrimSpace(seg)
		if strings.Contains(seg, "node ") && !strings.Contains(seg, "node --check") && !strings.Contains(seg, "node -c") {
			return false
		}
	}
	if strings.Contains(qaLower, "node --check") || strings.Contains(qaLower, "node -c") {
		return true
	}
	for _, f := range v.ForActivePhase().RequiredFiles {
		lf := strings.ToLower(strings.TrimSpace(f))
		if strings.HasSuffix(lf, ".js") || strings.HasSuffix(lf, ".mjs") || strings.HasSuffix(lf, ".cjs") {
			return true
		}
	}
	return false
}

func commandIsDeclaredNodeVerify(cmd string, v orchestrator.WorkflowValidation) bool {
	declared := normalizedNodeVerifySegments(v.ActivePhaseQAVerifyCommand(), v.LayoutRoot)
	actual := normalizedNodeVerifySegments(cmd, v.LayoutRoot)
	if len(declared) == 0 || len(actual) != len(declared) {
		return false
	}
	for i := range declared {
		if actual[i] != declared[i] {
			return false
		}
	}
	return true
}

func normalizedNodeVerifySegments(cmd, layoutRoot string) []string {
	layout := strings.Trim(strings.TrimSpace(layoutRoot), "/")
	lower := strings.ToLower(strings.TrimSpace(cmd))
	segments := shellCommandOperatorRE.Split(lower, -1)
	operators := shellCommandOperatorRE.FindAllString(lower, -1)
	hadLayoutCD := false
	var normalized []string
	for i, segment := range segments {
		fields := strings.Fields(segment)
		if len(fields) == 0 {
			continue
		}
		if len(fields) >= 2 && fields[0] == "cd" {
			cdPath := strings.Trim(fields[1], `"'`)
			if layout != "" && (filepath.Base(cdPath) == layout || strings.HasSuffix(filepath.ToSlash(cdPath), "/"+layout)) {
				hadLayoutCD = true
			}
			continue
		}
		segment = strings.Join(fields, " ")
		if nodeToolchainSegmentRE.MatchString(segment) && hadLayoutCD {
			segment = prefixRelativeNodeVerifyPaths(segment, layout)
		}
		if len(normalized) > 0 && i-1 >= 0 && i-1 < len(operators) {
			normalized = append(normalized, operators[i-1])
		}
		normalized = append(normalized, segment)
	}
	return normalized
}

func prefixRelativeNodeVerifyPaths(segment, layout string) string {
	if layout == "" {
		return segment
	}
	fields := strings.Fields(segment)
	for i := 1; i < len(fields); i++ {
		token := strings.Trim(fields[i], `"'`)
		if strings.HasPrefix(token, "-") || strings.HasPrefix(token, "/") || strings.HasPrefix(token, "../") || strings.Contains(token, "://") {
			continue
		}
		if !nodeVerifyPathToken(token) || token == layout || strings.HasPrefix(token, layout+"/") {
			continue
		}
		token = strings.TrimPrefix(token, "./")
		if token == "" {
			continue
		}
		fields[i] = layout + "/" + token
	}
	return strings.Join(fields, " ")
}

func nodeVerifyPathToken(token string) bool {
	if strings.Contains(token, "/") {
		return true
	}
	for _, ext := range []string{".js", ".mjs", ".cjs", ".ts", ".tsx", ".json"} {
		if strings.HasSuffix(token, ext) {
			return true
		}
	}
	return false
}
