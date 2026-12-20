package orchestrator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecordReviewFailure_contractMismatchPausesImmediatelyAfterRepeat(t *testing.T) {
	inst := &WorkflowInstance{}
	for i, want := range []reviewFailureAction{reviewFailureContinue, reviewFailurePause} {
		got := inst.recordReviewFailure("test_review", "phase-1", "contract_mismatch", 3, "review_recovery")
		if got != want {
			t.Fatalf("attempt %d: action=%v want=%v", i+1, got, want)
		}
	}
	if got := inst.ContractMismatchFailures["test_review:phase-1"]; got != contractMismatchReviewLimit {
		t.Fatalf("failures=%d want=%d", got, contractMismatchReviewLimit)
	}
}

func TestRecordReviewFailure_priorGenericFailureDoesNotPrematurelyPauseContractMismatch(t *testing.T) {
	inst := &WorkflowInstance{}
	// Generic review failure (e.g. missing test file)
	got := inst.recordReviewFailure("test_review", "phase-1", "failure", 3, "review_recovery")
	if got != reviewFailureContinue {
		t.Fatalf("generic failure: got %v want %v", got, reviewFailureContinue)
	}
	// First contract_mismatch should still allow 1 repair attempt (reviewFailureContinue)!
	got = inst.recordReviewFailure("test_review", "phase-1", "contract_mismatch", 3, "review_recovery")
	if got != reviewFailureContinue {
		t.Fatalf("first contract_mismatch: got %v want %v", got, reviewFailureContinue)
	}
	// Second contract_mismatch pauses!
	got = inst.recordReviewFailure("test_review", "phase-1", "contract_mismatch", 3, "review_recovery")
	if got != reviewFailurePause {
		t.Fatalf("second contract_mismatch: got %v want %v", got, reviewFailurePause)
	}
}

func TestReviewNoProgressIgnoresLLMTruncation(t *testing.T) {
	town, rig := t.TempDir(), "example"
	dir := filepath.Join(town, rig, "mayor", "rig", ".gastown")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(dir, "workflow-profile.json")
	if err := os.WriteFile(profile, []byte(`{"delivery_phases":[]}`), 0644); err != nil {
		t.Fatal(err)
	}
	hooks := StateHooks{NoProgressLimit: 3, ProgressFiles: []string{".gastown/workflow-profile.json"}}
	inst := WorkflowInstance{Status: "running"}
	truncation := "LLM response truncated at token limit (finish_reason=length, model=test); reduce the response size or raise max_tokens"
	for i := 0; i < 5; i++ {
		inst.recordReviewProgress(town, rig, "design", "failure", truncation, hooks)
	}
	if inst.Status != "running" || len(inst.ReviewProgress) != 0 {
		t.Fatalf("truncation burned the no-progress budget: %+v", inst)
	}
}

func TestTruncationErrorPausesWithAccurateReason(t *testing.T) {
	inst := WorkflowInstance{Status: "running"}
	truncation := "LLM response truncated at token limit (finish_reason=length, model=test); reduce the response size or raise max_tokens"
	for i := 1; i < truncationErrorLimit; i++ {
		inst.recordTruncationError("design", "failure", truncation)
		if inst.Status != "running" {
			t.Fatalf("paused before the configured truncation budget at attempt %d", i)
		}
	}
	inst.recordTruncationError("design", "failure", truncation)
	if inst.Status != "paused" || !strings.Contains(inst.PauseReason, "truncated at the output token limit") {
		t.Fatalf("truncation cap did not pause with an accurate reason: %+v", inst)
	}
	inst.Status = "running"
	inst.recordTruncationError("design", "failure", "architecture review failed")
	if len(inst.TruncationErrors) != 0 {
		t.Fatalf("non-truncation outcome did not reset truncation budget: %+v", inst.TruncationErrors)
	}
}

func TestReviewGateTruncationStaysInStateAndResumeClearsBudget(t *testing.T) {
	town := t.TempDir()
	tpl := &WorkflowTemplate{
		ID:           "trunc-review",
		InitialState: "design_review",
		States: map[string]State{
			"design": {
				Role:        "architect",
				Transitions: map[string]Transition{"success": {To: "design_review"}, "failure": {To: "design"}},
			},
			"design_review": {
				Role:        "qa",
				Hooks:       StateHooks{ReviewFailureLimit: 3, ReviewRecoveryState: "review_recovery"},
				Transitions: map[string]Transition{"success": {To: "done"}, "failure": {To: "design"}},
			},
			"review_recovery": {Role: "mayor"},
			"done":            {},
		},
	}
	m := NewManager(town)
	m.LoadTemplate(tpl)
	id, err := m.StartWorkflow(tpl.ID, map[string]string{"rig": "example"})
	if err != nil {
		t.Fatal(err)
	}
	truncation := "LLM response truncated at token limit (finish_reason=length, model=test); reduce the response size or raise max_tokens"
	for attempt := 1; attempt <= truncationErrorLimit; attempt++ {
		next, err := m.CompleteTask(id, "fail", "example/qa", truncation, "", nil)
		if err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		if next != "design_review" {
			t.Fatalf("attempt %d: truncation bounced review to %q, want design_review", attempt, next)
		}
		inst := m.instances[id]
		if len(inst.ReviewFailures) != 0 {
			t.Fatalf("attempt %d: truncation burned review_failures: %+v", attempt, inst.ReviewFailures)
		}
		if attempt < truncationErrorLimit && inst.Status != "running" {
			t.Fatalf("attempt %d: paused early", attempt)
		}
	}
	if m.instances[id].Status != "paused" {
		t.Fatalf("expected paused after %d truncations, got %q", truncationErrorLimit, m.instances[id].Status)
	}
	if err := m.ResumeWorkflow(id); err != nil {
		t.Fatal(err)
	}
	if len(m.instances[id].TruncationErrors) != 0 {
		t.Fatalf("ResumeWorkflow did not clear TruncationErrors: %+v", m.instances[id].TruncationErrors)
	}
}

func TestReviewNoProgressPersistsAndPauses(t *testing.T) {
	town, rig := t.TempDir(), "example"
	dir := filepath.Join(town, rig, "mayor", "rig", ".gastown")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(dir, "workflow-profile.json")
	if err := os.WriteFile(profile, []byte(`{"delivery_phases":[]}`), 0644); err != nil {
		t.Fatal(err)
	}
	hooks := StateHooks{NoProgressLimit: 3, ProgressFiles: []string{".gastown/workflow-profile.json"}}
	inst := WorkflowInstance{Status: "running", PendingRework: &WorkflowRework{Summary: "incomplete profile"}}
	for i := 0; i < 3; i++ {
		// Simulate orchestrator restart between reviews.
		raw, _ := json.Marshal(inst)
		if err := json.Unmarshal(raw, &inst); err != nil {
			t.Fatal(err)
		}
		inst.recordReviewProgress(town, rig, "review", "failure", "review failed", hooks)
		if i < 2 && inst.Status != "running" {
			t.Fatal("paused before the configured retry budget")
		}
	}
	if inst.Status != "paused" || !strings.Contains(inst.PendingRework.Feedback, "without changing") {
		t.Fatalf("unchanged contract kept looping: %+v", inst)
	}
	if !strings.Contains(inst.PauseReason, "review failed 3 times without changing") {
		t.Fatalf("pause reason missing no-progress cause: %q", inst.PauseReason)
	}
	inst.Status = "running"
	if err := os.WriteFile(profile, []byte(`{"delivery_phases":[{"id":"core"}]}`), 0644); err != nil {
		t.Fatal(err)
	}
	inst.recordReviewProgress(town, rig, "review", "failure", "review failed", hooks)
	if inst.Status != "running" || inst.ReviewProgress["review"].Failures != 1 {
		t.Fatal("real contract progress did not reset the budget")
	}
	inst.recordReviewProgress(town, rig, "review", "success", "", hooks)
	if len(inst.ReviewProgress) != 0 {
		t.Fatal("successful review retained failure budget")
	}
}
