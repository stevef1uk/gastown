package main

import (
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/orchestrator"
)

func TestRejectTestPlanContradictorySuccess(t *testing.T) {
	r := &stateRunner{hooks: orchestrator.StateHooks{Artifacts: "test_plan"}}

	msg, reject := r.rejectTestPlanContradictorySuccess("success", "TEST_PLAN.md is still open and should be re-run with the rewrite applied")
	if !reject {
		t.Fatal("expected contradictory success to be rejected")
	}
	if !strings.Contains(strings.ToLower(msg), "success rejected") {
		t.Fatalf("unexpected message: %q", msg)
	}
}

func TestRejectTestPlanContradictorySuccess_AllowsCleanSummary(t *testing.T) {
	r := &stateRunner{hooks: orchestrator.StateHooks{Artifacts: "test_plan"}}

	for _, summary := range []string{
		"TEST_PLAN.md rewritten and validated for active phase",
		"TEST_PLAN.md updated to cover all still open implement beads in phase 2",
	} {
		if msg, reject := r.rejectTestPlanContradictorySuccess("success", summary); reject {
			t.Fatalf("unexpected reject for clean summary %q: %q", summary, msg)
		}
	}
}

func TestValidateTestPlanRequiresWriteDuringRework(t *testing.T) {
	r := &stateRunner{
		task:  &orchestrator.Task{State: "test_plan_rework"},
		hooks: orchestrator.StateHooks{Artifacts: "test_plan"},
		track: &cmdTracker{testPlanWriteOK: false},
	}

	err := artifactValidators["test_plan"](r, "success")
	if err == nil || !strings.Contains(err.Error(), "requires updating TEST_PLAN.md") {
		t.Fatalf("expected rework write requirement error, got: %v", err)
	}
}
