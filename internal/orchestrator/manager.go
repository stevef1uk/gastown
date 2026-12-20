package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/events"
	"github.com/steveyegge/gastown/internal/refinery"
	"github.com/steveyegge/gastown/internal/session"
	"github.com/steveyegge/gastown/internal/telemetry"
	"gopkg.in/yaml.v3"
)

// ErrNoTask indicates no workflow task matches this agent.
var ErrNoTask = fmt.Errorf("no task available")

// ErrWorkflowAlreadyActive is returned when StartWorkflow would duplicate a running instance.
var ErrWorkflowAlreadyActive = fmt.Errorf("workflow already active for this template and rig")

// Manager coordinates workflows and templates.
type Manager struct {
	townRoot  string
	templates map[string]*WorkflowTemplate
	instances map[string]*WorkflowInstance
	nextSeq   int
	mu        sync.RWMutex
}

// NewManager creates a new Orchestrator Manager.
func NewManager(townRoot string) *Manager {
	m := &Manager{
		townRoot:  townRoot,
		templates: make(map[string]*WorkflowTemplate),
		instances: make(map[string]*WorkflowInstance),
	}
	_ = m.LoadInstances()
	return m
}

// LoadTownTemplates loads workflow templates from {townRoot}/orchestrator/templates.
func (m *Manager) LoadTownTemplates() error {
	if m.townRoot == "" {
		return nil
	}
	return m.LoadTemplatesFromDir(filepath.Join(m.townRoot, "orchestrator", "templates"))
}

// LoadTemplatesFromDir loads all .yaml templates from a directory.
func (m *Manager) LoadTemplatesFromDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".yaml" {
			continue
		}

		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}

		var tpl WorkflowTemplate
		if err := yaml.Unmarshal(data, &tpl); err != nil {
			fmt.Printf("[Manager] Warning: skip template %s: %v\n", entry.Name(), err)
			continue
		}
		if tpl.ID == "" {
			fmt.Printf("[Manager] Warning: skip template %s: missing id\n", entry.Name())
			continue
		}
		if warn := validateTemplateSchema(&tpl, entry.Name()); warn != "" {
			fmt.Printf("[Manager] Warning: %s\n", warn)
		}

		m.LoadTemplate(&tpl)
	}
	return nil
}

// LoadTemplate adds a workflow template to the manager.
func (m *Manager) LoadTemplate(t *WorkflowTemplate) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.templates[t.ID] = t
}

// StartWorkflow creates a new workflow instance from a template.
func (m *Manager) StartWorkflow(templateID string, vars map[string]string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	tpl, ok := m.templates[templateID]
	if !ok {
		return "", fmt.Errorf("template %q not found", templateID)
	}
	if vars == nil {
		vars = map[string]string{}
	}
	rig := vars["rig"]
	if m.hasActiveWorkflowLocked(templateID, rig) {
		return "", ErrWorkflowAlreadyActive
	}
	if rig != "" {
		// A new workflow must not inherit the previous run's delivery-phase progress;
		// otherwise it fast-forwards straight to the final phase. Re-resolve the active
		// phase from disk (first phase needing work) and clear completed/rewound state.
		if err := ResetRigPhaseForNewWorkflow(m.townRoot, rig); err != nil {
			fmt.Printf("[Manager] Warning: reset delivery phase for new workflow: %v\n", err)
		}
	}

	id := m.allocateWorkflowID()
	instance := &WorkflowInstance{
		ID:           id,
		TemplateID:   templateID,
		CurrentState: tpl.InitialState,
		Variables:    vars,
		Status:       "running",
	}
	instance.touchStateEnteredAt()
	m.instances[id] = instance
	if err := m.persistLocked(); err != nil {
		return "", fmt.Errorf("persist instances: %w", err)
	}
	role := ""
	if state, ok := tpl.States[tpl.InitialState]; ok {
		role = state.Role
	}
	m.logWorkflowFeed(events.TypeWorkflowStart, id, templateID, "", tpl.InitialState, "", role, rig)
	return id, nil
}

func (m *Manager) FetchTask(agentID string) (map[string]interface{}, error) {
	fmt.Printf("[Manager] FetchTask for agent: %q\n", agentID)
	for {
		instID, timedOut := m.findTaskInstanceID(agentID)
		if instID == "" {
			return nil, fmt.Errorf("%w for agent %q", ErrNoTask, agentID)
		}
		if timedOut {
			if _, err := m.applyStateTimeout(instID); err != nil {
				fmt.Printf("[Manager] Warning: state timeout %s: %v\n", instID, err)
			}
			continue
		}
		payload, err := m.buildTaskPayloadForInstance(instID)
		if err != nil {
			fmt.Printf("[Manager] Warning: build payload failed for %s: %v\n", instID, err)
			return nil, fmt.Errorf("build payload failed: %w", err)
		}
		return payload, nil
	}
}

func (m *Manager) findTaskInstanceID(agentID string) (instID string, timedOut bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := time.Now().UTC()
	for _, inst := range m.instances {
		if isWorkflowTerminalStatus(inst.Status) || inst.Status == "paused" {
			continue
		}
		tpl := m.templates[inst.TemplateID]
		if tpl == nil {
			continue
		}
		state, _ := inst.GetCurrentTask(tpl)
		if state.Role == "" {
			continue
		}
		fmt.Printf("[Manager] Checking WF %s state %s role %s against %s\n",
			inst.ID, inst.CurrentState, state.Role, agentID)
		if !AgentMatchesTask(agentID, state.Role, inst.Variables) {
			continue
		}
		if strings.TrimSpace(inst.StateEnteredAt) == "" {
			inst.touchStateEnteredAt()
		}
		if stateTimedOut(inst, state, now) {
			return inst.ID, true
		}
		return inst.ID, false
	}
	return "", false
}

// reloadInstancesFromDisk merges instances from disk into memory without
// overwriting existing in-memory state. This recovers from external edits to
// instances.json (e.g. from another process or CLI) without restarting.
func (m *Manager) reloadInstancesFromDisk() {
	snap, err := LoadInstancesSnapshot(m.townRoot)
	if err != nil || snap == nil {
		return
	}
	for _, candidate := range snap.Instances {
		if candidate == nil || candidate.ID == "" {
			continue
		}
		if _, exists := m.instances[candidate.ID]; !exists {
			cp := *candidate
			if cp.Variables == nil {
				cp.Variables = map[string]string{}
			}
			m.instances[candidate.ID] = &cp
		}
	}
	if snap.NextSeq > m.nextSeq {
		m.nextSeq = snap.NextSeq
	}
}

func (m *Manager) buildTaskPayloadForInstance(instID string) (map[string]interface{}, error) {
	m.mu.Lock()
	inst := m.instances[instID]
	if inst == nil {
		m.reloadInstancesFromDisk()
		inst = m.instances[instID]
	}
	if inst == nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("workflow instance %q not found", instID)
	}
	tpl := m.templates[inst.TemplateID]
	if tpl == nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("template %q not found", inst.TemplateID)
	}
	state, _ := inst.GetCurrentTask(tpl)
	payload, err := m.BuildTaskPayload(inst, tpl, state)
	m.mu.Unlock()
	return payload, err
}

const maxWorkflowReworkSummary = 2000
const maxWorkflowReworkFeedback = 6000

// ensureTesterAgent starts the tester agent for a rig if the tester is not already running.
// Called after state transitions to ensure the tester agent is running when needed.
func (m *Manager) ensureTesterAgent(rig string, currentState string) error {
	if rig == "" {
		return nil
	}

	rigPath := filepath.Join(m.townRoot, rig)
	rigConfigPath := filepath.Join(rigPath, "config.json")
	if _, err := os.Stat(rigConfigPath); os.IsNotExist(err) {
		return nil // rig not found
	}

	// Check if tester session already exists
	sessionID := session.TesterSessionName(session.PrefixFor(rig), rig)
	sp := session.GetDefaultProvider(m.townRoot)
	ctx := context.Background()
	exists, _ := sp.Exists(ctx, sessionID)
	if exists {
		return nil // already running
	}

	// Start tester session - always start if rig config exists and tester not already running

	// Start tester session
	testerDir := filepath.Join(rigPath, constants.DirTester)
	if err := os.MkdirAll(testerDir, 0755); err != nil {
		return err
	}

	orchRunning, _, _ := IsRunning(m.townRoot)
	wantOrch := OrchestratedForRole(orchRunning, constants.RoleTester)

	topic := "startup"
	if wantOrch {
		topic = "orchestrated"
	}

	_, err := session.StartSession(ctx, sp, &session.SessionConfig{
		SessionID:    sessionID,
		WorkDir:      testerDir,
		Role:         constants.RoleTester,
		TownRoot:     m.townRoot,
		RigPath:      rigPath,
		RigName:      rig,
		Orchestrated: wantOrch,
		Beacon:       session.BeaconConfig{Recipient: constants.RoleTester, Sender: "daemon", Topic: topic},
		WaitForAgent: true,
		WaitFatal:    true,
		ReadyDelay:   true,
		AutoRespawn:  true,
	})
	return err
}

// CompleteTask transitions a workflow to the next state.
// When agentID is non-empty, it must match the role for the workflow's current state.
// summary and feedback are stored on cross-state failure for the next agent (e.g. QA → polecat).
func (m *Manager) CompleteTask(workflowID string, outcome string, agentID, summary, feedback string, variables map[string]string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, ok := m.instances[workflowID]
	if !ok {
		return "", fmt.Errorf("workflow instance %q not found", workflowID)
	}
	if inst.Status == "paused" {
		return "", fmt.Errorf("%w %q", ErrWorkflowPaused, workflowID)
	}

	tpl := m.templates[inst.TemplateID]
	if tpl == nil {
		return "", fmt.Errorf("template %q not found for workflow %q", inst.TemplateID, workflowID)
	}

	state, _ := inst.GetCurrentTask(tpl)
	if state.Hooks.ReviewFailureLimit > 0 && state.Hooks.ReviewRecoveryState != "" {
		recovery, ok := tpl.States[state.Hooks.ReviewRecoveryState]
		if !ok || recovery.Role != constants.RoleMayor {
			return "", fmt.Errorf("review recovery state %q for %q must exist and be assigned to mayor", state.Hooks.ReviewRecoveryState, inst.CurrentState)
		}
	}
	if agentID != "" && state.Role != "" && !AgentMatchesTask(agentID, state.Role, inst.Variables) {
		return "", fmt.Errorf("agent %q cannot complete state %q (role %q)",
			agentID, inst.CurrentState, state.Role)
	}
	if state.Role != "" && !state.AcceptsOutcome(outcome) {
		return "", fmt.Errorf("outcome %q not allowed for state %q (allowed: %s)",
			outcome, inst.CurrentState, strings.Join(state.AllowedOutcomes(), ", "))
	}

	fromState := inst.CurrentState
	rig := ""
	if inst.Variables != nil {
		rig = inst.Variables["rig"]
	}
	activeTestRepair := inst.ActiveTestRepair
	if activeTestRepair == nil && inst.PendingRework != nil && inst.PendingRework.FromState == "test_review" {
		activeTestRepair = inst.PendingRework
	}
	if rig != "" && outcome == "success" && activeTestRepair != nil {
		rigDir := filepath.Join(m.townRoot, rig, "mayor", "rig")
		v := m.workflowValidationFor(inst, tpl)
		repairFiles := FilterTestRepairFilesToPhase(v, activeTestRepair.TestRepairFiles)
		if fromState == "implementation" {
			if err := ValidateTestRepairChanges(rigDir, repairFiles, ""); err != nil {
				return "", err
			}
		} else if fromState == "test_review" {
			if err := ValidateTestRepairChanges(rigDir, repairFiles, ""); err != nil {
				return "", err
			}
			if err := ValidateTestRepairEvidence(rigDir, repairFiles); err != nil {
				return "", err
			}
		}
	}
	if rig != "" && fromState == "test_review" && outcome == "success" {
		phase := m.workflowValidationFor(inst, tpl).ActivePhaseID()
		if deferred, ok := inst.DeferredTestReviews[phase]; ok {
			if err := ValidateTestRepairEvidence(filepath.Join(m.townRoot, rig, "mayor", "rig"), deferred.TestRepairFiles); err != nil {
				return "", fmt.Errorf("deferred test finding: %w", err)
			}
		}
	}
	if state.Hooks.VerificationErrorLimit > 0 {
		outcome, summary = normalizeVerificationReviewResult(m.townRoot, rig, m.workflowValidationFor(inst, tpl), outcome, summary)
		if !state.AcceptsOutcome(outcome) {
			return "", fmt.Errorf("verification review requires a configured %q transition", outcome)
		}
	}
	// A raw LLM output truncation on a review gate is a model/transport limit,
	// not a rejection of the upstream artifact. Keep the workflow in the review
	// state (bounded by recordTruncationError) instead of bouncing backward to
	// the producer or clearing review flags.
	rawTruncationRetry := IsFailureOutcome(outcome) && isLLMTruncationSummary(summary) &&
		state.Hooks.ReviewFailureLimit > 0 && state.Hooks.VerificationErrorLimit == 0
	if state.Hooks.DependencyReview && rig != "" {
		v := m.workflowValidationFor(inst, tpl)
		var problems []string
		if outcome == "dependency_blocked" {
			problem, err := dependencyReportProblem(v, summary)
			if err != nil {
				return "", err
			}
			problems = append(problems, problem)
		} else if outcome == "success" || IsFailureOutcome(outcome) || IsTimeoutOutcome(outcome) {
			problems = DeliveryDependencyProblems(filepath.Join(m.townRoot, rig, "mayor", "rig"), v)
		}
		if len(problems) > 0 {
			if !state.AcceptsOutcome("dependency_blocked") {
				return "", fmt.Errorf("delivery dependency validation: %s", strings.Join(problems, "; "))
			}
			if outcome != "dependency_blocked" && state.AcceptsOutcome("plan_dependency_blocked") && len(DeliveryDependencyProblems("", v)) == 0 {
				outcome = "plan_dependency_blocked"
				summary = "Plan dependency repair required: " + strings.Join(problems, "; ")
				feedback = planDependencyRepairFeedback(problems) + "\n\n" + feedback
			} else {
				outcome = "dependency_blocked"
				summary = "Delivery dependency repair required: " + strings.Join(problems, "; ")
				feedback = dependencyRepairFeedback(problems) + "\n\n" + feedback
			}
		}
	}
	if IsPlanningGateSuccessOutcome(outcome) && IsPlanningGateState(fromState) && rig != "" {
		prof, hasProf, perr := LoadRigWorkflowProfileFile(m.townRoot, rig)
		if perr != nil {
			return "", fmt.Errorf("load rig workflow profile: %w", perr)
		}
		if hasProf && len(prof.ForActivePhase().RequiredFiles) > 0 {
			v := m.workflowValidationFor(inst, tpl)
			switch fromState {
			case "planning", "plan_review", "project_setup":
				if _, err := SyncPlanningArtifacts(m.townRoot, rig, v, false); err != nil {
					if planningSyncNeedsArchitect(err, m.townRoot, rig, v) {
						next, _ := inst.Transition(tpl, "architecture_failure")
						if next == "" {
							next = "design"
						}
						inst.CurrentState = next
						inst.touchStateEnteredAt()
						inst.PendingRework = &WorkflowRework{
							FromState: fromState,
							Outcome:   "architecture_failure",
							Summary:   truncateWorkflowText("plan.md could not be generated — architecture.md is misaligned with SPEC.md", maxWorkflowReworkSummary),
							Feedback:  fmt.Sprintf("The orchestrator could not generate plan.md because architecture.md does not match SPEC.md.\n\nPlease revise architecture.md to align with SPEC.md, then re-run planning.\n\nError: %v", err),
						}
						if perr := m.persistLocked(); perr != nil {
							return "", fmt.Errorf("persist after architecture redirect: %w", perr)
						}
						return next, nil
					}
					return "", fmt.Errorf("sync planning before %s success: %w", fromState, err)
				}
			}
			if err := ValidatePlanningPhaseGate(m.townRoot, rig, fromState, v); err != nil {
				if planningGateNeedsArchitect(err, rig, v, fromState) {
					next, _ := inst.Transition(tpl, "architecture_failure")
					if next == "" {
						next = "design"
					}
					inst.CurrentState = next
					inst.touchStateEnteredAt()
					inst.PendingRework = &WorkflowRework{
						FromState: fromState,
						Outcome:   "architecture_failure",
						Summary:   truncateWorkflowText("planning gate blocked — architecture.md is misaligned with SPEC.md", maxWorkflowReworkSummary),
						Feedback:  fmt.Sprintf("The planning phase gate failed because architecture.md does not match SPEC.md.\n\nPlease revise architecture.md to align with SPEC.md.\n\nError: %v", err),
					}
					if perr := m.persistLocked(); perr != nil {
						return "", fmt.Errorf("persist after architecture redirect: %w", perr)
					}
					return next, nil
				}
				return "", err
			}
		}
	}
	// Re-derive the workflow profile from SPEC.md + architecture.md on design success.
	// spec-index runs at rig creation before architecture.md exists, so its LLM-guessed
	// required_files can hallucinate files (e.g. config.py) or emit wildcards
	// (@app.get/post/...). Syncing here makes planning create beads only for real paths.
	if fromState == "design" && outcome == "success" && rig != "" {
		log.Printf("[Manager] CompleteTask: syncing profile after design success for %s", rig)
		synced, syncErr := SyncRigWorkflowProfileFromArchitecture(m.townRoot, rig)
		if syncErr != nil {
			log.Printf("[Manager] CompleteTask: sync profile failed for %s: %v", rig, syncErr)
			return "", fmt.Errorf("sync profile after design success: %w", syncErr)
		}
		log.Printf("[Manager] CompleteTask: sync profile for %s synced=%v", rig, synced)
	}
	// Mark TEST_PLAN.md as reviewed when the tester agent succeeds from test_plan state.
	// This prevents redundant re-validation on subsequent workflow entries.
	// Validate TEST_PLAN.md first to ensure it aligns with workflow-profile.json.
	if (fromState == "test_plan" || fromState == "test_plan_review") && outcome == "success" && rig != "" {
		if err := validateTestPlan(m.townRoot, rig); err != nil {
			log.Printf("[Manager] %s validation failed for %s: %v", fromState, rig, err)
			return "", fmt.Errorf("test plan validation failed: %w", err)
		}
		if err := SetTestPlanReviewed(m.townRoot, rig, true); err != nil {
			log.Printf("[Manager] Warning: failed to set test_plan_reviewed for %s: %v", rig, err)
		}
	}
	// QA rejected TEST_PLAN.md in the test_plan_review gate: the tester must
	// rewrite it. Clear both flags so re-entry into test_plan re-runs the
	// tester instead of auto-completing, and plan rework stays possible.
	if !rawTruncationRetry && fromState == "test_plan_review" && IsFailureOutcome(outcome) && rig != "" {
		if err := SetTestPlanReviewed(m.townRoot, rig, false); err != nil {
			log.Printf("[Manager] Warning: failed to clear test_plan_reviewed for %s: %v", rig, err)
		}
		if err := SetTestPlanFrozen(m.townRoot, rig, false); err != nil {
			log.Printf("[Manager] Warning: failed to clear test_plan_frozen for %s: %v", rig, err)
		}
	}
	// Any review/implementation state escalating to architecture rework makes
	// TEST_PLAN.md stale: it was written against the architecture being replaced.
	// Clear both flags so the tester regenerates the plan from the new
	// architecture and QA re-reviews it (restart skip stays off until then).
	if !rawTruncationRetry && (IsArchitectureReworkOutcome(outcome) || (fromState == "design_review" && IsFailureOutcome(outcome))) && rig != "" {
		if err := SetTestPlanReviewed(m.townRoot, rig, false); err != nil {
			log.Printf("[Manager] Warning: failed to clear test_plan_reviewed for %s on architecture rework: %v", rig, err)
		}
		if err := SetTestPlanFrozen(m.townRoot, rig, false); err != nil {
			log.Printf("[Manager] Warning: failed to clear test_plan_frozen for %s on architecture rework: %v", rig, err)
		}
	}
	if fromState == "qa_review" && IsFailureOutcome(outcome) && rig != "" {
		if reason := rejectSpuriousQAFailure(m.townRoot, rig, summary, feedback); reason != "" {
			return "", fmt.Errorf("qa verification needs retry: %s", reason)
		}
	}
	testerRepairPrepared := false
	var testRepairFiles map[string]map[string]string
	var deferredTestRepairs map[string]map[string][]string
	if !rawTruncationRetry && fromState == "test_review" && IsFailureOutcome(outcome) && rig != "" && state.Transitions[outcome].To == "implementation" {
		v := m.workflowValidationFor(inst, tpl)
		reopened, baseline, deferred, repairErr := reopenImplementationBeadsAfterTestFailureWithBaseline(m.townRoot, rig, v, summary)
		var gap *testReviewPlanGap
		if errors.As(repairErr, &gap) {
			if _, ok := state.Transitions["plan_gap"]; !ok {
				return "", repairErr
			}
			outcome = "plan_gap"
			summary = strings.TrimSpace(summary + "\n\nRepair ownership gap: " + gap.Error())
			feedback = strings.TrimSpace(feedback + "\n\nCorrect TEST_PLAN.md requirement scope, test paths, and implementation bead ownership before retrying Polecat. " + gap.Error())
			if err := SetTestPlanReviewed(m.townRoot, rig, false); err != nil {
				return "", err
			}
			if err := SetTestPlanFrozen(m.townRoot, rig, false); err != nil {
				return "", err
			}
		} else if repairErr != nil {
			return "", fmt.Errorf("prepare Tester repair: %w", repairErr)
		} else if len(reopened) > 0 {
			testRepairFiles = baseline
			deferredTestRepairs = deferred
			summary = strings.TrimSpace("Repair implementation beads: " + strings.Join(reopened, ", ") + "\n\n" + summary)
			testerRepairPrepared = true
		}
	}
	if outcome == "plan_gap" && rig != "" && (fromState == "test_review" || (fromState == "implementation" && activeTestRepair != nil)) {
		if activeTestRepair != nil {
			feedback = strings.TrimSpace(feedback + "\n\nOriginal test finding:\n" + activeTestRepair.Summary)
		}
		if deferred, ok := inst.DeferredTestReviews[m.workflowValidationFor(inst, tpl).ActivePhaseID()]; ok {
			feedback = strings.TrimSpace(feedback + "\n\nOther deferred findings for this phase:\n" + deferred.Summary)
		}
	}
	var next string
	if rawTruncationRetry {
		next = fromState
		inst.CurrentState = fromState
		inst.touchStateEnteredAt()
	} else {
		var err error
		next, err = inst.Transition(tpl, outcome)
		if err != nil {
			log.Printf("[Manager] CompleteTask: transition failed from=%s outcome=%s err=%v", fromState, outcome, err)
			return "", err
		}
	}
	log.Printf("[Manager] CompleteTask: after Transition, workflow=%s fromState=%s outcome=%s next=%s inst.CurrentState=%s", workflowID, fromState, outcome, next, inst.CurrentState)
	// Persist task variables from the completing agent (e.g., designArchWritten)
	if variables != nil && len(variables) > 0 {
		if inst.Variables == nil {
			inst.Variables = make(map[string]string)
		}
		for k, v := range variables {
			inst.Variables[k] = v
		}
	}
	// Broken-earlier-phase safety: when the polecat's implementation fails but the real blocker
	// is that a completed earlier phase was marked done without its required files ever being
	// written (e.g. a backend-store's store/schema files are missing on disk while a later phase
	// depends on them), bouncing failure straight to planning just reloops polecat -> planning ->
	// ... -> polecat forever: the planner is active-phase-scoped and won't create those files,
	// and qa_review (which would rewind them) is unreachable because implementation never
	// succeeds. So before letting implementation failure fall through to planning, check for a
	// completed-phase file gap and, if found, rewind the active phase to the earliest problematic
	// completed phase and route the polecat back to implementation to actually write the files.
	const maxImplementationPhaseRewinds = 3
	implementationRewound := false
	if fromState == "implementation" && next == "planning" && outcome != "plan_dependency_blocked" && rig != "" {
		v := m.workflowValidationFor(inst, tpl)
		originPhase := reviewPhaseKey(v.ActivePhaseID())
		if inst.PhaseRewinds[originPhase] < maxImplementationPhaseRewinds {
			if repairLog, rerr := MaybeRewindToProblemPhaseForImplementation(m.townRoot, rig, v, summary, feedback); rerr != nil && repairLog != "" {
				log.Printf("[Manager] implementation failure recovery for %s (phase %s; returning to implementation): %s", rig, v.ActivePhaseID(), repairLog)
				if inst.PhaseRewinds == nil {
					inst.PhaseRewinds = map[string]int{}
				}
				inst.PhaseRewinds[originPhase]++
				next = "implementation"
				inst.CurrentState = next
				inst.touchStateEnteredAt()
				implementationRewound = true
				feedback = strings.TrimSpace(rerr.Error() + "\n\n" + feedback)
				if strings.TrimSpace(summary) == "" {
					summary = repairLog
				} else {
					summary = repairLog + "\n" + summary
				}
			}
		} else {
			log.Printf("[Manager] skipping implementation phase rewind for %s (phase %s reached rewind cap %d; letting review recovery handle it)", rig, originPhase, maxImplementationPhaseRewinds)
		}
	} else if fromState == "review_recovery" && outcome == "implementation_rework" && next == "implementation" && rig != "" {
		v := m.workflowValidationFor(inst, tpl)
		if repairLog, rerr := RewindForCitedEarlierPhaseProvider(m.townRoot, rig, v, summary); rerr != nil && repairLog != "" {
			log.Printf("[Manager] review_recovery earlier-phase rewind for %s (phase %s): %s", rig, v.ActivePhaseID(), repairLog)
			implementationRewound = true
			feedback = strings.TrimSpace(rerr.Error() + "\n\n" + feedback)
			if strings.TrimSpace(summary) == "" {
				summary = repairLog
			} else {
				summary = repairLog + "\n" + summary
			}
		}
	}
	// Ensure tester agent is running when entering test_plan, test_plan_rework, or test_review states
	if rig != "" && (next == "test_plan" || next == "test_plan_rework" || next == "test_review") {
		// Skip re-validating TEST_PLAN.md if already reviewed — auto-complete the state.
		// But first validate the existing TEST_PLAN.md to ensure it still matches the profile.
		if next == "test_plan" && IsTestPlanReviewed(m.townRoot, rig) {
			if err := validateTestPlan(m.townRoot, rig); err != nil {
				log.Printf("[Manager] TestPlanReviewed=true but validation failed for %s: %v — forcing tester rework", rig, err)
				// Clear reviewed and frozen flags so tester runs and fixes the plan
				_ = SetTestPlanReviewed(m.townRoot, rig, false)
				_ = SetTestPlanFrozen(m.townRoot, rig, false)
			} else {
				log.Printf("[Manager] TestPlanReviewed=true for %s, validation passed, auto-completing test_plan", rig)
				autoNext, aerr := inst.Transition(tpl, "success")
				if aerr == nil && autoNext != "" {
					if autoNext == "test_plan_review" {
						if afterReview, rerr := inst.Transition(tpl, "success"); rerr == nil && afterReview != "" {
							autoNext = afterReview
						}
					}
					inst.CurrentState = autoNext
					inst.touchStateEnteredAt()
					if perr := m.persistLocked(); perr != nil {
						log.Printf("[Manager] Warning: persist after test_plan auto-complete: %v", perr)
					}
					log.Printf("[Manager] test_plan auto-completed for %s, next=%s", rig, autoNext)
					return autoNext, nil
				}
				log.Printf("[Manager] Warning: test_plan auto-complete failed for %s: %v, falling through to tester", rig, aerr)
			}
		}
		// Skip test_plan_rework if TEST_PLAN.md is frozen (already validated once).
		// The plan cannot be rewritten — route back to implementation instead.
		// Exception: when plan_gap comes from test_review (grounded in executed test results),
		// clear the frozen flag so the rework actually runs.
		if next == "test_plan_rework" && IsTestPlanFrozen(m.townRoot, rig) {
			if outcome == "plan_gap" && (fromState == "test_review" || (fromState == "implementation" && activeTestRepair != nil)) {
				log.Printf("[Manager] TestPlanFrozen=true but plan_gap from test_review for %s — clearing freeze for grounded rework", rig)
				if err := SetTestPlanFrozen(m.townRoot, rig, false); err != nil {
					return "", fmt.Errorf("unfreeze test plan for rework: %w", err)
				}
				if err := SetTestPlanReviewed(m.townRoot, rig, false); err != nil {
					return "", fmt.Errorf("clear test plan review for rework: %w", err)
				}
			} else {
				log.Printf("[Manager] TestPlanFrozen=true for %s, skipping test_plan_rework — routing to implementation", rig)
				autoNext, aerr := inst.Transition(tpl, "failure")
				if aerr == nil && autoNext != "" {
					inst.CurrentState = autoNext
					inst.touchStateEnteredAt()
					if perr := m.persistLocked(); perr != nil {
						log.Printf("[Manager] Warning: persist after test_plan_rework skip: %v", perr)
					}
					log.Printf("[Manager] test_plan_rework skipped for %s, routed to %s", rig, autoNext)
					return autoNext, nil
				}
				log.Printf("[Manager] Warning: test_plan_rework skip failed for %s: %v, falling through to tester", rig, aerr)
			}
		}
		if err := m.ensureTesterAgent(rig, next); err != nil {
			log.Printf("[Manager] Warning: failed to start tester agent for %s: %v", rig, err)
		}
	}
	// Ensure workflow-profile.json exists before entering design (spec_review -> design).
	// The spec_review agent runs gt rig spec-index which may take 30+ seconds.
	if fromState == "spec_review" && outcome == "success" && next == "design" && rig != "" {
		// Trigger spec-index asynchronously so workflow can proceed while profile is built.
		// Profile path: <townRoot>/<rig>/mayor/rig/.gastown/workflow-profile.json
		// NOTE: --force is required here — a stale profile may already exist (created at
		// rig-add time, by a prior run, or by the spec_review agent itself), and the
		// non-force path fails with "profile already exists (use --force to overwrite)".
		// CombinedOutput is captured so a real failure is diagnosable from the log.
		go func(townRoot, rigName string) {
			cmd := exec.Command("gt", "rig", "spec-index", "--force", rigName)
			cmd.Dir = townRoot
			out, err := cmd.CombinedOutput()
			if err != nil {
				log.Printf("[req-flow] spec-index after spec_review failed: %v; output: %s", err, strings.TrimSpace(string(out)))
			} else {
				log.Printf("[req-flow] workflow-profile.json generated for %s; output: %s", rigName, strings.TrimSpace(string(out)))
			}
		}(m.townRoot, rig)
		// Wait for profile file to exist (up to 120s).
		profilePath := filepath.Join(m.townRoot, rig, "mayor", "rig", ".gastown", "workflow-profile.json")
		deadline := time.Now().Add(120 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(profilePath); err == nil {
				break
			}
			time.Sleep(2 * time.Second)
		}
		if _, err := os.Stat(profilePath); err != nil {
			return "", fmt.Errorf("workflow-profile.json not created after spec_review (timed out): %w", err)
		}
	}
	if fromState == "qa_review" && IsArchitectureReworkOutcome(outcome) && next == "design" && rig != "" {
		if reason := rejectSpuriousArchitectureRework(m.townRoot, rig, summary); reason != "" {
			return "", fmt.Errorf("architecture_failure rejected: %s", reason)
		}
	}
	if fromState == "plan_review" && IsFailureOutcome(outcome) && PlanReviewFailureNeedsArchitect(summary) {
		next = "design"
		inst.CurrentState = next
		inst.touchStateEnteredAt()
	}
	if next == "implementation" && rig != "" && fromState != "implementation" && !testerRepairPrepared {
		if err := m.prepareImplementationPhase(rig, inst, tpl); err != nil {
			return "", err
		}
	}
	var phaseAdvance *WorkflowRework
	if next == "advance_phase" || (next == "completed" && fromState == "qa_review" && outcome == "all_passed") {
		// Transition has already changed the live instance. A profile I/O failure
		// must leave QA retryable, rather than treating it as the final phase.
		phaseAdvanceError := func(err error) (string, error) {
			inst.CurrentState = fromState
			inst.Status = "running"
			inst.touchStateEnteredAt()
			return "", fmt.Errorf("delivery phase advance: %w", err)
		}
		advRig := ""
		if inst.Variables != nil {
			advRig = inst.Variables["rig"]
		}
		if advRig != "" {
			full, ok, profileErr := LoadRigWorkflowProfileFile(m.townRoot, advRig)
			if profileErr != nil {
				return phaseAdvanceError(profileErr)
			}
			if ok && full.HasPhasedDelivery() {
				currentPhase := full.ActivePhaseID()
				if currentPhase != "" {
					if err := AddRigCompletedPhase(m.townRoot, advRig, currentPhase); err != nil {
						return phaseAdvanceError(err)
					}
				}
			}
			redirected, fromPhase, toPhase, logLine, advErr := TryAdvanceDeliveryPhaseAfterQA(m.townRoot, advRig)
			if advErr != nil {
				if !redirected {
					return phaseAdvanceError(advErr)
				}
				fmt.Printf("[Manager] Warning: delivery phase advance: %v\n", advErr)
			}
			if redirected {
				next = "planning"
				inst.CurrentState = next
				inst.Status = "running"
				inst.touchStateEnteredAt()
				if logLine != "" {
					summary = strings.TrimSpace(logLine + "\n\n" + summary)
				}
				full, ok, _ := LoadRigWorkflowProfileFile(m.townRoot, advRig)
				if ok {
					full.ActivePhaseIDField = toPhase
					phaseAdvance = &WorkflowRework{
						FromState: fromState,
						Outcome:   outcome,
						Summary:   truncateWorkflowText(summary, maxWorkflowReworkSummary),
						Feedback:  truncateWorkflowText(preparePhaseAdvanceToPlanningFeedback(fromPhase, toPhase, full.ForActivePhase()), maxWorkflowReworkFeedback),
					}
				}
				// Fast-forward: if we advanced a phase, check if further phases
				// have no open beads and jump directly to the furthest ready phase.
				if phaseAdvance != nil {
					full, ok, _ := LoadRigWorkflowProfileFile(m.townRoot, advRig)
					if ok && full.HasPhasedDelivery() {
						ffPhase, ffErr := TryFastForwardDeliveryPhase(m.townRoot, advRig, full)
						if ffErr != nil {
							fmt.Printf("[Manager] Warning: fast-forward delivery phase: %v\n", ffErr)
						} else if ffPhase != "" && ffPhase != toPhase {
							inst.CurrentState = "planning"
							inst.Status = "running"
							inst.touchStateEnteredAt()
							full.ActivePhaseIDField = ffPhase
							phaseAdvance = &WorkflowRework{
								FromState: fromState,
								Outcome:   outcome,
								Summary:   truncateWorkflowText(summary, maxWorkflowReworkSummary),
								Feedback:  truncateWorkflowText(preparePhaseAdvanceToPlanningFeedback(fromPhase, ffPhase, full.ForActivePhase()), maxWorkflowReworkFeedback),
							}
						}
					}
				}
			}
		}
		if next == "advance_phase" {
			// No more phases (or no rig variable) — complete the workflow.
			next = "completed"
			inst.CurrentState = next
			inst.Status = "completed"
		}
	}
	activePhaseID := m.workflowValidationFor(inst, tpl).ActivePhaseID()
	if fromState == "implementation" && !IsFailureOutcome(outcome) && !IsCheckpointOutcome(outcome) {
		delete(inst.PhaseRewinds, reviewPhaseKey(activePhaseID))
	}
	reviewAction := reviewFailureContinue
	// States with a dedicated VerificationErrorLimit bound in-state
	// verification_error retries via recordVerificationError; do not double-count
	// those retries against ReviewFailures so the first real code/test failure
	// still routes to implementation instead of skipping straight to recovery.
	if !implementationRewound && !rawTruncationRetry && !(IsVerificationErrorOutcome(outcome) && state.Hooks.VerificationErrorLimit > 0) {
		reviewAction = inst.recordReviewFailure(fromState, activePhaseID, outcome, state.Hooks.ReviewFailureLimit, state.Hooks.ReviewRecoveryState)
	}
	reviewRecovery := strings.TrimSpace(state.Hooks.ReviewRecoveryState)
	recoveryPause := fromState == "review_recovery" && outcome == "pause"
	specReviewPause := fromState == "spec_review" && outcome == "pause"
	if reviewAction == reviewFailureEscalate {
		next = reviewRecovery
		inst.CurrentState = next
		inst.Status = "running"
		inst.touchStateEnteredAt()
	} else if reviewAction == reviewFailurePause {
		if reviewRecovery != "" {
			next = reviewRecovery
			inst.CurrentState = next
			inst.touchStateEnteredAt()
		}
		inst.Status = "paused"
		key := fromState + ":" + reviewPhaseKey(activePhaseID)
		if IsContractMismatchOutcome(outcome) {
			count := inst.ContractMismatchFailures[key]
			if count == 0 {
				count = inst.ReviewFailures[key]
			}
			inst.PauseReason = fmt.Sprintf("contract_mismatch repeated %d times in delivery phase %q after a source repair; the green tests contradict SPEC.md and the named production fix did not resolve it. Inspect the SPEC quote, assertion, and source evidence before resuming", count, activePhaseID)
		} else {
			inst.PauseReason = fmt.Sprintf("%s was rejected %d times in delivery phase %q, including after Mayor diagnosis/recovery; inspect the retained findings and fix before resuming", fromState, inst.ReviewFailures[key], activePhaseID)
		}
	}
	if recoveryPause || specReviewPause {
		inst.Status = "paused"
		inst.PauseReason = strings.TrimSpace(summary)
		if inst.PauseReason == "" {
			if specReviewPause {
				inst.PauseReason = "SPEC review required: human review and corrections required for SPEC.md"
			} else {
				inst.PauseReason = "Mayor paused review recovery for human diagnosis"
			}
		}
	}
	// Timeout keeps PendingRework even on same-state transitions (planning → planning).
	var previousTestRepair *WorkflowRework
	if activeTestRepair != nil && len(activeTestRepair.TestRepairFiles) > 0 {
		previousTestRepair = activeTestRepair
	}
	recoveryHandoff := fromState == "review_recovery" && !recoveryPause
	setRework := implementationRewound || recoveryHandoff || (next != fromState && IsCrossStateReworkOutcome(outcome)) || outcome == "plan_dependency_blocked" || IsTimeoutOutcome(outcome) || IsVerificationErrorOutcome(outcome)
	if setRework && next != "" {
		v := m.workflowValidationFor(inst, tpl)
		reworkFeedback := PrepareWorkflowReworkFeedback(fromState, next, summary, feedback, outcome, v, tpl.ReworkFeedback)
		if reviewAction == reviewFailureEscalate {
			reworkFeedback = reviewRecoveryFeedback(fromState, summary, feedback, v)
		} else if reviewAction == reviewFailurePause {
			if IsContractMismatchOutcome(outcome) {
				reworkFeedback = reviewContractMismatchPauseFeedback(fromState, summary, feedback)
			} else {
				reworkFeedback = reviewRecoveryPauseFeedback(fromState, summary, feedback)
			}
		}
		if IsVerificationErrorOutcome(outcome) {
			reworkFeedback = verificationRetryFeedback(v, feedback)
		}
		if (outcome == "dependency_blocked" || outcome == "plan_dependency_blocked") && reviewAction == reviewFailureContinue {
			reworkFeedback = truncateWorkflowText(feedback, maxWorkflowReworkFeedback)
		}
		rig := ""
		if inst.Variables != nil {
			rig = inst.Variables["rig"]
		}
		// Loop safety: after tester.max_review_retries consecutive test_review rejections,
		// escalate to test_plan_rework (TEST_PLAN/bead mapping wrong) or design (SPEC/
		// architecture contradiction) instead of spinning test_review ↔ implementation
		// forever (docs/design/tester-agent.md §8 "Loop safety").
		if fromState == "test_review" && next == "implementation" && IsFailureOutcome(outcome) && !IsContractMismatchOutcome(outcome) {
			inst.TestReviewFailures++
			if inst.TestReviewFailures >= MaxReviewRetries(v) && phaseAdvance == nil {
				escalateTo := "test_plan_rework"
				escalateWhy := "TEST_PLAN.md"
				lowerSummary := strings.ToLower(summary)
				if strings.Contains(lowerSummary, "spec") || strings.Contains(lowerSummary, "architecture") {
					escalateTo = "design"
					escalateWhy = "architecture.md/SPEC.md"
				}
				fmt.Printf("[Manager] test_review rejected implementation %d times — escalating to %s\n", inst.TestReviewFailures, escalateTo)
				findings := strings.TrimSpace(summary + "\n" + feedback)
				if findings == "" {
					findings = "(no details reported)"
				}
				reworkFeedback = fmt.Sprintf("Tester rejected implementation %d times for the same work — auto-escalating instead of looping.\n\nLast tester findings:\n%s\n\nFix %s so planned tests, beads, and implementation agree; the polecat will redo affected files afterwards.",
					inst.TestReviewFailures, findings, escalateWhy)
				next = escalateTo
				inst.CurrentState = next
				inst.touchStateEnteredAt()
				inst.TestReviewFailures = 0
			}
		} else if !IsTimeoutOutcome(outcome) && !IsFailureOutcome(outcome) && !IsContractMismatchOutcome(outcome) && !IsArchitectureReworkOutcome(outcome) && (fromState == "test_review" || (fromState == "implementation" && activeTestRepair == nil)) {
			inst.TestReviewFailures = 0
		}
		// Loop safety for the tester ↔ planner cycle: if the tester keeps failing
		// test_plan and the workflow bounces back to planning, the planner and QA
		// re-approve the same plan and it spins test_plan ↔ planning forever (e.g.
		// the tester never manages to write TEST_PLAN.md). After tester.max_review_retries
		// consecutive failures, escalate to design so the architect re-examines
		// SPEC/architecture instead of looping.
		if fromState == "test_plan" && next == "planning" && IsFailureOutcome(outcome) {
			inst.TestPlanFailures++
			if inst.TestPlanFailures >= MaxReviewRetries(v) {
				fmt.Printf("[Manager] test_plan failed %d times — escalating to design instead of looping\n", inst.TestPlanFailures)
				findings := strings.TrimSpace(summary + "\n" + feedback)
				if findings == "" {
					findings = "(no details reported)"
				}
				reworkFeedback = fmt.Sprintf("Tester could not produce a valid TEST_PLAN.md %d times — auto-escalating to design instead of looping.\n\nLast tester findings:\n%s\n\nEnsure SPEC.md and architecture.md define every delivery phase's testable surface (route table, test files from required_files) so test_plan can succeed.",
					inst.TestPlanFailures, findings)
				next = "design"
				inst.CurrentState = next
				inst.touchStateEnteredAt()
				inst.TestPlanFailures = 0
			}
		} else if fromState == "test_plan" {
			inst.TestPlanFailures = 0
		}
		if (fromState == "qa_review" || fromState == "test_review" || fromState == "review_recovery") && next == "implementation" && rig != "" && phaseAdvance == nil {
			if fromState == "qa_review" {
				if rewindLog, rerr := RewindToEarlierPhaseForQAFailure(m.townRoot, rig, v, summary); rerr != nil {
					inst.CurrentState = fromState
					inst.Status = "running"
					inst.touchStateEnteredAt()
					return "", fmt.Errorf("rewind to QA repair phase: %w", rerr)
				} else if rewindLog != "" {
					fmt.Printf("[Manager] QA repair phase rewind: %s\n", rewindLog)
					reloaded, ok, rerr := LoadRigWorkflowProfileFile(m.townRoot, rig)
					if rerr != nil || !ok {
						inst.CurrentState = fromState
						inst.Status = "running"
						inst.touchStateEnteredAt()
						if rerr == nil {
							rerr = fmt.Errorf("workflow profile not found")
						}
						return "", fmt.Errorf("reload workflow profile after QA repair rewind: %w", rerr)
					}
					v = reloaded
					reworkFeedback = strings.TrimSpace(reworkFeedback + "\n\n" + rewindLog)
				}
			}
			reopenText := summary // Raw command output can list every closed bead; it is not a repair instruction.
			if _, ok := ParseQAFailureReport(summary); !ok && inst.PendingRework != nil && inst.PendingRework.Summary != "" {
				reopenText = reopenText + "\n" + inst.PendingRework.Summary
			}
			if reopened, rerr := ReopenImplementationBeadsAfterQAFailure(m.townRoot, rig, v, reopenText); rerr != nil {
				fmt.Printf("[Manager] Warning: reopen implement beads after %s failure: %v\n", fromState, rerr)
			} else if len(reopened) > 0 {
				reworkFeedback = strings.TrimSpace(reworkFeedback + "\n\nAuto-reopened closed implement beads: " + strings.Join(reopened, ", "))
			}
		}
		// Also reopen implement beads on ANY backward bounce that lands on
		// design or planning — otherwise previously-closed beads stay closed
		// and the pipeline deadlocks when planning tries to validate them.
		if rig != "" && phaseAdvance == nil && next == "planning" && outcome != "plan_dependency_blocked" &&
			(fromState == "qa_review" || fromState == "test_review" || fromState == "plan_review" || fromState == "implementation") {
			v := m.workflowValidationFor(inst, tpl)
			if reopened, rerr := ReopenImplementationBeadsAfterQAFailure(m.townRoot, rig, v, summary); rerr != nil {
				fmt.Printf("[Manager] Warning: reopen implement beads after %s failure: %v\n", fromState, rerr)
			} else if len(reopened) > 0 {
				fmt.Printf("[Manager] Reopened %d closed implement bead(s) after backward bounce to planning\n", len(reopened))
			}
		}
		if fromState == "test_review" && next == "implementation" && len(deferredTestRepairs) > 0 {
			if inst.DeferredTestReviews == nil {
				inst.DeferredTestReviews = map[string]WorkflowRework{}
			}
			for phase, beads := range deferredTestRepairs {
				deferred := inst.DeferredTestReviews[phase]
				deferred.FromState = "test_review"
				deferred.Outcome = "failure"
				deferred.Summary = truncateWorkflowText(strings.TrimSpace(deferred.Summary+"\n"+summary), maxWorkflowReworkSummary)
				if deferred.TestRepairFiles == nil {
					deferred.TestRepairFiles = map[string]map[string]string{}
				}
				for id, paths := range beads {
					if deferred.TestRepairFiles[id] == nil {
						deferred.TestRepairFiles[id] = map[string]string{}
					}
					for _, path := range paths {
						deferred.TestRepairFiles[id][path] = ""
					}
				}
				inst.DeferredTestReviews[phase] = deferred
			}
		}
		originFromState := fromState
		originTestRepairFiles := testRepairFiles
		if recoveryHandoff && inst.PendingRework != nil {
			if inst.PendingRework.FromState != "" {
				originFromState = inst.PendingRework.FromState
			}
			if len(originTestRepairFiles) == 0 && len(inst.PendingRework.TestRepairFiles) > 0 {
				originTestRepairFiles = inst.PendingRework.TestRepairFiles
			}
		}
		inst.PendingRework = &WorkflowRework{
			FromState:       originFromState,
			Outcome:         outcome,
			Summary:         truncateWorkflowSummary(summary, maxWorkflowReworkSummary),
			Feedback:        reworkFeedback,
			AgentID:         agentID,
			TestRepairFiles: originTestRepairFiles,
		}
		if (fromState == "test_review" || (recoveryHandoff && originFromState == "test_review")) && next == "implementation" && len(originTestRepairFiles) > 0 {
			inst.ActiveTestRepair = inst.PendingRework
		}
		if IsTimeoutOutcome(outcome) && next == fromState && previousTestRepair != nil {
			inst.PendingRework = previousTestRepair
		}
	} else if !recoveryPause && !specReviewPause && !IsCheckpointOutcome(outcome) && !IsTimeoutOutcome(outcome) && !IsFailureOutcome(outcome) && !IsArchitectureReworkOutcome(outcome) {
		// Success clears QA/plan-review rework for the next agent.
		if !(fromState == "implementation" && next == "test_review" && activeTestRepair != nil && len(activeTestRepair.TestRepairFiles) > 0) {
			inst.PendingRework = nil
			inst.TestReviewFailures = 0
		}
		inst.TestPlanFailures = 0
	}
	if phaseAdvance != nil {
		inst.PendingRework = phaseAdvance
	}
	if fromState == "spec_analysis" && next == "spec_review" && outcome == "success" {
		inst.PendingRework = &WorkflowRework{
			FromState: fromState,
			Outcome:   outcome,
			Summary:   truncateWorkflowText(summary, maxWorkflowReworkSummary),
			Feedback:  truncateWorkflowText(summary, maxWorkflowReworkFeedback),
			AgentID:   agentID,
		}
	}
	if specReviewPause {
		inst.PendingRework = &WorkflowRework{
			FromState: fromState,
			Outcome:   outcome,
			Summary:   truncateWorkflowText(summary, maxWorkflowReworkSummary),
			Feedback:  truncateWorkflowText(summary, maxWorkflowReworkFeedback),
			AgentID:   agentID,
		}
	}
	if fromState == "spec_analysis" || fromState == "spec_review" {
		m.recordSpecAuditLog(rig, fromState, outcome, agentID, summary)
	}
	if (fromState == "test_review" && (outcome == "success" || outcome == "plan_gap" || IsArchitectureReworkOutcome(outcome))) || (fromState == "implementation" && (outcome == "plan_gap" || IsArchitectureReworkOutcome(outcome))) {
		inst.ActiveTestRepair = nil
	}
	if (fromState == "test_review" && (outcome == "success" || outcome == "plan_gap")) || (fromState == "implementation" && outcome == "plan_gap" && previousTestRepair != nil) {
		delete(inst.DeferredTestReviews, m.workflowValidationFor(inst, tpl).ActivePhaseID())
	}
	inst.recordReviewProgress(m.townRoot, rig, fromState, outcome, summary, state.Hooks)
	inst.recordVerificationError(fromState, outcome, state.Hooks.VerificationErrorLimit)
	inst.recordTruncationError(fromState, outcome, summary)
	log.Printf("[Manager] CompleteTask: before persist, workflow=%s next=%s inst.CurrentState=%s", workflowID, next, inst.CurrentState)
	if err := m.persistLocked(); err != nil {
		log.Printf("[Manager] CompleteTask: persist error for %s: %v", workflowID, err)
		return next, fmt.Errorf("persist instances: %w", err)
	}
	if rig == "" && inst.Variables != nil {
		rig = inst.Variables["rig"]
	}
	if cerr := refinery.CommitMayorRigOrchestratorCheckpoint(m.townRoot, rig, workflowID, inst.TemplateID, fromState, next, outcome); cerr != nil {
		fmt.Printf("[Manager] Warning: rig-flow mayor/rig git (commit/push): %v\n", cerr)
	}
	m.logWorkflowFeed(events.TypeWorkflowTransition, workflowID, inst.TemplateID, fromState, next, outcome, state.Role, rig)
	telemetry.RecordWorkflowStateChange(context.Background(), rig, workflowID, fromState, next, nil)
	return next, nil
}

// ResetWorkflow rewinds a workflow instance to an earlier FSM state (default design).
// Use when artifacts were removed or a step needs to be redone.
func (m *Manager) ResetWorkflow(workflowID, toState string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, ok := m.instances[workflowID]
	if !ok {
		return "", fmt.Errorf("workflow instance %q not found", workflowID)
	}
	tpl := m.templates[inst.TemplateID]
	if tpl == nil {
		return "", fmt.Errorf("template %q not found for workflow %q", inst.TemplateID, workflowID)
	}
	if toState == "" {
		toState = "design"
	}
	if _, ok := tpl.States[toState]; !ok {
		return "", fmt.Errorf("state %q not in template %q", toState, inst.TemplateID)
	}

	fromState := inst.CurrentState
	inst.CurrentState = toState
	inst.Status = "running"
	inst.PauseReason = ""
	inst.ReviewProgress = nil
	inst.ReviewFailures = nil
	inst.ContractMismatchFailures = nil
	inst.ReviewEscalations = nil
	inst.ReviewRecoveryBudgetStarted = nil
	inst.VerificationErrors = nil
	inst.TruncationErrors = nil
	inst.PhaseRewinds = nil
	inst.PendingRework = nil
	inst.touchStateEnteredAt()
	if err := m.persistLocked(); err != nil {
		return "", fmt.Errorf("persist instances: %w", err)
	}
	rig := ""
	if inst.Variables != nil {
		rig = inst.Variables["rig"]
	}
	// Clear test_plan_reviewed on reset so TEST_PLAN.md is re-validated.
	if rig != "" {
		if err := SetTestPlanReviewed(m.townRoot, rig, false); err != nil {
			log.Printf("[Manager] Warning: failed to clear test_plan_reviewed for %s on reset: %v", rig, err)
		}
	}
	role := ""
	if state, _ := inst.GetCurrentTask(tpl); state.Role != "" {
		role = state.Role
	}
	m.logWorkflowFeed(events.TypeWorkflowTransition, workflowID, inst.TemplateID, fromState, toState, "reset", role, rig)
	telemetry.RecordWorkflowStateChange(context.Background(), rig, workflowID, fromState, toState, nil)
	return toState, nil
}

// DeleteWorkflow removes a workflow instance entirely.
func (m *Manager) DeleteWorkflow(workflowID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, ok := m.instances[workflowID]
	if !ok {
		return fmt.Errorf("workflow instance %q not found", workflowID)
	}
	delete(m.instances, workflowID)
	if err := m.persistLocked(); err != nil {
		return fmt.Errorf("persist instances: %w", err)
	}
	rig := ""
	if inst.Variables != nil {
		rig = inst.Variables["rig"]
	}
	m.logWorkflowFeed(events.TypeWorkflowTransition, workflowID, inst.TemplateID, inst.CurrentState, "deleted", "deleted", "", rig)
	return nil
}

func truncateWorkflowText(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || len(s) <= max {
		return s
	}
	return "...(truncated)\n" + s[len(s)-max:]
}

// truncateWorkflowSummary preserves structured QAFailureReport JSON instead of
// head-slicing raw bytes (which corrupts JSON and drops early findings' bead IDs/paths).
func truncateWorkflowSummary(s string, max int) string {
	trimmed := strings.TrimSpace(s)
	report, ok := ParseQAFailureReport(trimmed)
	if !ok {
		return truncateWorkflowText(trimmed, max)
	}
	limit := maxWorkflowReworkFeedback
	if max > limit {
		limit = max
	}
	if len(trimmed) <= limit {
		return trimmed
	}
	// Compact verbose evidence/summary text while preserving every finding's
	// repair_bead_ids and paths in valid JSON.
	trimField := func(val string, capLen int) string {
		val = strings.TrimSpace(val)
		if len(val) <= capLen {
			return val
		}
		if capLen <= 3 {
			return val[:capLen]
		}
		return strings.TrimSpace(val[:capLen-3]) + "..."
	}
	for _, budgets := range [][2]int{{200, 180}, {120, 100}, {80, 60}, {40, 0}} {
		compacted := report
		compacted.Summary = trimField(report.Summary, budgets[0])
		compacted.Evidence = trimField(report.Evidence, budgets[1])
		if len(report.Findings) > 0 {
			compacted.Findings = make([]QAFinding, len(report.Findings))
			for i, f := range report.Findings {
				f.Summary = trimField(f.Summary, budgets[0])
				if budgets[1] == 0 {
					f.Evidence = ""
				} else {
					f.Evidence = trimField(f.Evidence, budgets[1])
				}
				compacted.Findings[i] = f
			}
		}
		if data, err := json.Marshal(compacted); err == nil && len(data) <= limit {
			return string(data)
		}
	}
	if data, err := json.Marshal(QAFailureReport{
		Summary:       trimField(report.Summary, 240),
		RepairBeadIDs: qaFailureRepairBeadIDs(report),
	}); err == nil {
		return string(data)
	}
	return truncateWorkflowText(trimmed, max)
}

func (m *Manager) logWorkflowFeed(eventType, workflowID, templateID, fromState, toState, outcome, role, rig string) {
	if m.townRoot == "" {
		return
	}
	actor := "orchestrator"
	if rig != "" {
		actor = rig + "/orchestrator"
	}
	var payload map[string]interface{}
	if eventType == events.TypeWorkflowStart {
		payload = events.WorkflowStartPayload(workflowID, templateID, toState, role, rig)
	} else {
		payload = events.WorkflowTransitionPayload(workflowID, templateID, fromState, toState, outcome, role, rig)
	}
	_ = events.LogFeedAt(m.townRoot, eventType, actor, payload)
}

// WorkflowStatus is a snapshot of one workflow instance for operators and MCP.
type WorkflowStatus struct {
	PauseReason  string            `json:"pause_reason,omitempty"`
	ID           string            `json:"id"`
	TemplateID   string            `json:"template_id"`
	CurrentState string            `json:"current_state"`
	Status       string            `json:"status"`
	Role         string            `json:"role"`
	Variables    map[string]string `json:"variables"`
}

// GetWorkflowStatus returns status for one workflow, or all when workflowID is empty.
func (m *Manager) GetWorkflowStatus(workflowID string) ([]WorkflowStatus, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var out []WorkflowStatus
	for id, inst := range m.instances {
		if workflowID != "" && id != workflowID {
			continue
		}
		role := ""
		if tpl := m.templates[inst.TemplateID]; tpl != nil {
			if state, _ := inst.GetCurrentTask(tpl); state.Role != "" {
				role = state.Role
			}
		}
		vars := inst.Variables
		if vars == nil {
			vars = map[string]string{}
		}
		out = append(out, WorkflowStatus{
			ID:           inst.ID,
			TemplateID:   inst.TemplateID,
			CurrentState: inst.CurrentState,
			Status:       inst.Status,
			PauseReason:  inst.PauseReason,
			Role:         role,
			Variables:    vars,
		})
	}
	if workflowID != "" && len(out) == 0 {
		return nil, fmt.Errorf("workflow instance %q not found", workflowID)
	}
	return out, nil
}

// HasActiveWorkflow reports whether a non-terminal workflow exists for templateID and rig.
func (m *Manager) HasActiveWorkflow(templateID, rig string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.hasActiveWorkflowLocked(templateID, rig)
}

func (m *Manager) hasActiveWorkflowLocked(templateID, rig string) bool {
	for _, inst := range m.instances {
		if !isWorkflowRunningStatus(inst.Status) {
			continue
		}
		if templateID != "" && inst.TemplateID != templateID {
			continue
		}
		if rig != "" && inst.Variables["rig"] != rig {
			continue
		}
		return true
	}
	return false
}

func (m *Manager) workflowValidationFor(inst *WorkflowInstance, tpl *WorkflowTemplate) WorkflowValidation {
	vars := inst.Variables
	if vars == nil {
		vars = map[string]string{}
	}
	v := DefaultWorkflowValidation()
	if tpl != nil {
		v = mergeValidationFields(v, tpl.Validation.SubstituteVars(vars))
	}
	if rig := vars["rig"]; rig != "" {
		if prof, ok, err := LoadRigWorkflowProfileFile(m.townRoot, rig); err == nil && ok {
			v = mergeValidationFields(v, prof)
		}
		mayorDir := filepath.Join(m.townRoot, rig, "mayor", "rig")
		v = EnrichWorkflowValidationFromArchitecture(v, mayorDir)
	}
	v = v.WithDefaults()
	return v.ForActivePhase()
}

// prepareImplementationPhase canonicalizes plan.md and implement beads before the polecat runs.
// Planners often rewrite plan.md with flattened paths; sync + doc alignment prevents implementation drift.
func (m *Manager) prepareImplementationPhase(rig string, inst *WorkflowInstance, tpl *WorkflowTemplate) error {
	prof, ok, err := LoadRigWorkflowProfileFile(m.townRoot, rig)
	if err != nil {
		return fmt.Errorf("load rig workflow profile: %w", err)
	}
	if !ok || len(prof.ForActivePhase().RequiredFiles) == 0 {
		return nil
	}
	v := m.workflowValidationFor(inst, tpl)
	if _, err := SyncPlanningArtifacts(m.townRoot, rig, v, false); err != nil {
		return fmt.Errorf("sync planning before implementation: %w", err)
	}
	rigDir := filepath.Join(m.townRoot, rig, "mayor", "rig")
	if err := ValidatePlanningDocAlignment(m.townRoot, rigDir, v); err != nil {
		return fmt.Errorf("implementation entry blocked: %w", err)
	}
	if _, err := EnforceSingleImplementInProgress(m.townRoot, rig, v); err != nil {
		return fmt.Errorf("implement bead queue before implementation: %w", err)
	}
	return nil
}

func validateTemplateSchema(tpl *WorkflowTemplate, filename string) string {
	var missing []string
	for name, st := range tpl.States {
		if st.Role == "" && st.PromptFile != "" {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("template %q (%s): states missing role: %s (use role:, not agent_role:)",
		tpl.ID, filename, strings.Join(missing, ", "))
}

func (m *Manager) recordSpecAuditLog(rig, state, outcome, agentID, summary string) {
	if rig == "" || strings.TrimSpace(summary) == "" {
		return
	}
	rigDir := filepath.Join(m.townRoot, rig, "mayor", "rig")
	if _, err := os.Stat(rigDir); err != nil {
		return
	}
	auditPath := filepath.Join(rigDir, "SPEC_AUDIT.md")
	f, err := os.OpenFile(auditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()

	timestamp := time.Now().UTC().Format("2006-01-02 15:04:05 UTC")
	entry := fmt.Sprintf("\n## [%s] %s (%s)\n- **Outcome:** %s\n- **Agent:** %s\n- **Summary:** %s\n",
		timestamp, state, outcome, outcome, agentID, strings.TrimSpace(summary))
	_, _ = f.WriteString(entry)
}
