package main

import (
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/orchestrator"
)

func TestImplementationArtifactFailureExtra_allClosedAfterQA(t *testing.T) {
	task := &orchestrator.Task{
		State: "implementation",
		Hooks: orchestrator.StateHooks{Artifacts: "implementation"},
		PendingRework: &orchestrator.WorkflowRework{
			FromState: "qa_review",
			Summary:   "POST /api/links returned 405",
		},
	}
	r := newStateRunner(task, t.TempDir(), "mockrig")
	r.v = orchestrator.WorkflowValidation{BeadTitleContains: "Implement mock/"}
	err := validateImplementationArtifacts(r.townRoot, r.rig, true, false, false, r.v)
	msg := r.implementationArtifactFailureExtra(err)
	if !strings.Contains(msg, "All implement beads are closed") {
		t.Fatalf("want closed-bead guidance: %q", msg)
	}
	if !strings.Contains(msg, "Prior step failed") || !strings.Contains(msg, "bd update") {
		t.Fatalf("want QA rework reopen steps: %q", msg)
	}
}

func TestValidateOutcomeForTask_shellErrorNoLongerRejected(t *testing.T) {
	task := &orchestrator.Task{
		State: "qa_review",
		Hooks: orchestrator.StateHooks{BeadIDsInSummary: false},
	}
	// Shell-error summaries must NOT be rejected — the orchestrator handles them.
	for _, summary := range []string{
		"syntax error",
		"syntaxerror",
		"command not found",
		"no such file",
		"pytest failed with exit status 2, syntax error in command",
	} {
		if err := validateOutcomeForTask(task, t.TempDir(), "mockrig", "failure", summary); err != nil {
			t.Fatalf("summary %q must not be rejected: %v", summary, err)
		}
	}
}

func TestImplementationArtifactFailureExtra_notForPlanning(t *testing.T) {
	task := &orchestrator.Task{
		State: "planning",
		Hooks: orchestrator.StateHooks{Artifacts: "planning"},
	}
	r := newStateRunner(task, t.TempDir(), "mockrig")
	err := validateImplementationArtifacts(r.townRoot, r.rig, true, false, false, r.v)
	if msg := r.implementationArtifactFailureExtra(err); msg != "" {
		t.Fatalf("planning should not get implementation extra: %q", msg)
	}
}

func TestStateRunnerQAReworkWriteScope_ParsesStructuredJSONWithFeedback(t *testing.T) {
	task := &orchestrator.Task{
		State: "implementation",
		Hooks: orchestrator.StateHooks{Artifacts: "implementation"},
		PendingRework: &orchestrator.WorkflowRework{
			FromState: "qa_review",
			Outcome:   "failure",
			Summary:   `{"summary":"missing routes","findings":[{"summary":"api missing /api/projects","repair_bead_ids":["ta-0hk"],"evidence":"grep exit 1","paths":["taskboard/internal/web/api.go"]}]}`,
			Feedback:  "Repair ALL 1 QA findings below.\n\nFinding 1/1\n- Beads: ta-0hk\n- Paths: taskboard/internal/web/api.go",
		},
	}
	r := newStateRunner(task, t.TempDir(), "tasks")
	sc := r.qaReworkWriteScope()
	if sc == nil || !sc.QAReworkFromQAReview {
		t.Fatalf("expected QA rework write scope, got %+v", sc)
	}
	if !sc.BeadCited("ta-0hk") {
		t.Fatalf("expected ta-0hk in cited beads: %+v", sc)
	}
	if !sc.PathCited("taskboard/internal/web/api.go") {
		t.Fatalf("expected taskboard/internal/web/api.go in cited paths (was lost when Summary+Feedback were concatenated before JSON parse): %+v", sc)
	}
}

func TestBuildDoltCommitAfterCloseCmd_DropsPriorMutations(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		cmd  string
		want string
	}{
		{
			name: "drops_bd_update_in_progress_before_bd_close",
			cmd:  "cd tasks/mayor/rig && bd update ta-6us --status=in_progress && bd close ta-6us --dolt-auto-commit=on",
			want: `cd tasks/mayor/rig && bd dolt commit -m "auto-commit after bd close"`,
		},
		{
			name: "keeps_export_and_cd",
			cmd:  "export BEADS_DIR=/tmp/x && cd tasks/mayor/rig && bd close ta-6us",
			want: `export BEADS_DIR=/tmp/x && cd tasks/mayor/rig && bd dolt commit -m "auto-commit after bd close"`,
		},
		{
			name: "drops_go_test_between_cds",
			cmd:  "cd tasks/mayor/rig/taskboard && go test ./... && cd .. && bd close ta-6us",
			want: `cd tasks/mayor/rig/taskboard && cd .. && bd dolt commit -m "auto-commit after bd close"`,
		},
		{
			name: "bare_bd_close",
			cmd:  "bd close ta-6us",
			want: `bd dolt commit -m "auto-commit after bd close"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildDoltCommitAfterCloseCmd(tc.cmd)
			if got != tc.want {
				t.Fatalf("buildDoltCommitAfterCloseCmd(%q)\n got: %q\nwant: %q", tc.cmd, got, tc.want)
			}
		})
	}
}

func TestStateRunnerTruncationNudge_ImplementationSteersToSmallEdit(t *testing.T) {
	t.Parallel()
	r := newStateRunner(&orchestrator.Task{State: "implementation"}, t.TempDir(), "tasks")
	got := r.truncationNudge()
	if !strings.Contains(got, "Do NOT rewrite the whole file with WRITE:") || !strings.Contains(got, "EDIT:") {
		t.Fatalf("implementation truncationNudge should steer away from full-file WRITE to small EDIT, got: %q", got)
	}
	if strings.Contains(got, "JSON outcome") {
		t.Fatalf("implementation truncationNudge should not ask for JSON outcome mid-edit, got: %q", got)
	}
}
