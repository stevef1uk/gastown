package orchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/events"
)

// ErrWorkflowPaused is returned when an operation requires a running workflow.
var ErrWorkflowPaused = fmt.Errorf("workflow is paused")

// ErrWorkflowNotPaused is returned when resume is called on a non-paused instance.
var ErrWorkflowNotPaused = fmt.Errorf("workflow is not paused")

func isWorkflowTerminalStatus(status string) bool {
	switch status {
	case "completed", "failed":
		return true
	default:
		return false
	}
}

func isWorkflowRunningStatus(status string) bool {
	return status == "" || status == "running"
}

// PauseWorkflow marks an instance paused so fetch_task stops dispatching work.
func (m *Manager) PauseWorkflow(workflowID string, reasons ...string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, ok := m.instances[workflowID]
	if !ok {
		return "", fmt.Errorf("workflow instance %q not found", workflowID)
	}
	if isWorkflowTerminalStatus(inst.Status) {
		return "", fmt.Errorf("workflow %q is %s (cannot pause)", workflowID, inst.Status)
	}
	if len(reasons) > 0 && strings.TrimSpace(reasons[0]) != "" {
		inst.PauseReason = strings.TrimSpace(reasons[0])
	}
	if inst.Status == "paused" {
		if err := m.persistLocked(); err != nil {
			return "", err
		}
		rig := rigFromInst(inst)
		return rig, nil
	}
	inst.Status = "paused"
	if inst.PauseReason == "" {
		inst.PauseReason = "Paused by operator."
	}
	if err := m.persistLocked(); err != nil {
		return "", fmt.Errorf("persist instances: %w", err)
	}
	rig := rigFromInst(inst)
	m.logWorkflowFeed(events.TypeWorkflowTransition, workflowID, inst.TemplateID, inst.CurrentState, inst.CurrentState, "paused", "", rig)
	return rig, nil
}

// ResumeWorkflow marks a paused instance running again.
func (m *Manager) ResumeWorkflow(workflowID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, ok := m.instances[workflowID]
	if !ok {
		return fmt.Errorf("workflow instance %q not found", workflowID)
	}
	if inst.Status != "paused" {
		return fmt.Errorf("%w (status=%q)", ErrWorkflowNotPaused, inst.Status)
	}
	rig := rigFromInst(inst)
	// Do not auto-advance the active phase out from under an in-progress
	// verification/review state (qa_review, test_review): all files for the
	// active phase are already on disk awaiting QA sign-off, so normalizing
	// would skip QA for that phase and fail immediately on the next unbuilt phase.
	inVerificationReview := inst.CurrentState == "qa_review" || inst.CurrentState == "test_review"
	if rig != "" && !inVerificationReview {
		profile, found, err := LoadRawRigWorkflowProfile(m.townRoot, rig)
		if err != nil {
			return fmt.Errorf("load rig workflow profile before resume: %w", err)
		}
		if found && profile.HasPhasedDelivery() &&
			len(profile.CompletedPhaseIDsField) == 0 &&
			strings.TrimSpace(profile.RewoundFromPhaseIDField) == "" {
			if _, err := NormalizeRigWorkflowProfile(m.townRoot, rig); err != nil {
				return fmt.Errorf("reconcile legacy rig phase before resume: %w", err)
			}
		}
	}
	resumeSummary := ""
	if inst.PendingRework != nil && inst.CurrentState == "design" {
		inst.PendingRework = nil
		resumeSummary = "cleared superseded design rework feedback on explicit resume"
	} else if inst.PendingRework != nil && inst.CurrentState == "planning" &&
		inst.PendingRework.FromState == "planning" && inst.PendingRework.Outcome == "timeout" {
		enteredAt, err := time.Parse(time.RFC3339, inst.StateEnteredAt)
		if err == nil {
			planPath := filepath.Join(m.townRoot, rig, "mayor", "rig", "plan.md")
			if planInfo, statErr := os.Stat(planPath); statErr == nil && planInfo.ModTime().After(enteredAt) {
				inst.PendingRework = nil
				resumeSummary = "cleared superseded planning-timeout feedback because plan.md was updated while paused"
			}
		}
	}
	inst.Status = "running"
	inst.PauseReason = ""
	// Reset wall-clock timeout window on explicit resume so time spent paused
	// never triggers an immediate state timeout on the first FetchTask.
	inst.touchStateEnteredAt()
	if inst.ReviewProgress != nil {
		delete(inst.ReviewProgress, inst.CurrentState)
	}
	inst.ReviewFailures = nil
	inst.ContractMismatchFailures = nil
	inst.ReviewEscalations = nil
	inst.ReviewRecoveryBudgetStarted = nil
	inst.VerificationErrors = nil
	inst.TruncationErrors = nil
	inst.PhaseRewinds = nil
	if err := m.persistLocked(); err != nil {
		return fmt.Errorf("persist instances: %w", err)
	}
	m.logWorkflowFeed(events.TypeWorkflowTransition, workflowID, inst.TemplateID, inst.CurrentState, inst.CurrentState, "resumed", resumeSummary, rig)
	return nil
}

// PauseRunningWorkflowsForRig pauses all non-terminal, non-paused instances for rig.
func (m *Manager) PauseRunningWorkflowsForRig(rig string, reasons ...string) ([]string, error) {
	if rig == "" {
		return nil, fmt.Errorf("rig name required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	var ids []string
	for id, inst := range m.instances {
		if isWorkflowTerminalStatus(inst.Status) || inst.Status == "paused" {
			continue
		}
		if rigFromInst(inst) != rig {
			continue
		}
		inst.Status = "paused"
		if len(reasons) > 0 && strings.TrimSpace(reasons[0]) != "" {
			inst.PauseReason = strings.TrimSpace(reasons[0])
		}
		if inst.PauseReason == "" {
			inst.PauseReason = "Paused by operator."
		}
		ids = append(ids, id)
		m.logWorkflowFeed(events.TypeWorkflowTransition, id, inst.TemplateID, inst.CurrentState, inst.CurrentState, "paused", "", rig)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no running workflows for rig %q", rig)
	}
	if err := m.persistLocked(); err != nil {
		return nil, fmt.Errorf("persist instances: %w", err)
	}
	return ids, nil
}

func rigFromInst(inst *WorkflowInstance) string {
	if inst == nil || inst.Variables == nil {
		return ""
	}
	return inst.Variables["rig"]
}
