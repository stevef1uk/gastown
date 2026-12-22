package main

import (
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/orchestrator"
)

func TestOrchestratedCommandTimeoutForTrack_qaSmokeShorterThanPolecat(t *testing.T) {
	qaCmd := "cd rig/mayor/rig/app && go run ./cmd/server & sleep 2"
	polecatCmd := "cd rig/mayor/rig/app && go run ./cmd/server & sleep 2 && curl -sf http://127.0.0.1:8080/"
	qa := orchestratedCommandTimeoutForTrack("qa", qaCmd)
	polecat := orchestratedCommandTimeoutForTrack("implementation", polecatCmd)
	if qa != 45*time.Second {
		t.Fatalf("qa smoke timeout = %v, want 45s (dash-safe probe; fail fast)", qa)
	}
	if polecat != 3*time.Minute {
		t.Fatalf("polecat smoke timeout = %v, want 3m", polecat)
	}
}

func TestOrchestratedCommandTimeoutForTrack_chainedPytestPlaywright(t *testing.T) {
	cmd := "cd fin/mayor/rig && (cd finally/backend && LLM_MOCK=true uv run pytest -q) && (cd finally/test && npm install --ignore-scripts && npx playwright test --project=chromium)"
	if got := orchestratedCommandTimeoutForTrack("test_review", cmd); got != 5*time.Minute {
		t.Fatalf("test_review chained pytest+playwright timeout = %v, want 5m", got)
	}
	if got := orchestratedCommandTimeoutForTrack("test_review", "cd finally/backend && uv run pytest -q"); got != 2*time.Minute {
		t.Fatalf("test_review bare pytest timeout = %v, want 2m", got)
	}
}

func TestStateRunner_effectiveCommandTimeoutSec_qaUsesTrackDefault(t *testing.T) {
	task := &orchestrator.Task{
		State: "qa_review",
		Hooks: orchestrator.StateHooks{Track: "qa"},
	}
	r := newStateRunner(task, t.TempDir(), "testrig")
	cmd := "go run ./cmd/server & curl -sf http://127.0.0.1:8080/api/x"
	if got := r.effectiveCommandTimeoutSec(cmd); got != 45 {
		t.Fatalf("effective timeout = %d, want 45", got)
	}
}

func TestStateRunner_effectiveCommandTimeoutSec_yamlOverrideWins(t *testing.T) {
	task := &orchestrator.Task{
		State: "qa_review",
		Hooks: orchestrator.StateHooks{Track: "qa", CmdTimeoutSeconds: 45},
	}
	r := newStateRunner(task, t.TempDir(), "testrig")
	cmd := "go run ./cmd/server & curl -sf http://127.0.0.1:8080/"
	if got := r.effectiveCommandTimeoutSec(cmd); got != 45 {
		t.Fatalf("effective timeout = %d, want 45 from yaml", got)
	}
}

func TestAppendQAFailureReportNudge_includesFailureJSON(t *testing.T) {
	var b strings.Builder
	appendQAFailureReportNudge(&b, "go run ./cmd/server & curl -sf http://127.0.0.1:8080/", errQACommandTimeout)
	out := b.String()
	if !strings.Contains(out, `"outcome":"failure"`) {
		t.Fatalf("nudge should suggest failure JSON: %q", out)
	}
	if !strings.Contains(out, "Do **not** repeat") {
		t.Fatalf("nudge should discourage retry: %q", out)
	}
}

var errQACommandTimeout = &timeoutError{msg: "command exceeded 45s"}

type timeoutError struct{ msg string }

func (e *timeoutError) Error() string { return e.msg }
