package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/llm"
	"github.com/steveyegge/gastown/internal/orchestrator"
)

func truncationTestTask(rig string, maxTurns int, nudge string) *orchestrator.Task {
	return &orchestrator.Task{
		WorkflowID: "wf-qa-truncation", State: "qa-fixture", Rig: rig,
		Hooks: orchestrator.StateHooks{
			Track: "qa", VerificationErrorLimit: 3, MaxCmdTurns: maxTurns,
			TruncationNudge: nudge,
		},
		AllowedOutcomes: []string{"failure", "verification_error"},
	}
}

func TestQAExecution_TruncatedResponseRetriesWithCompactNudge(t *testing.T) {
	town := t.TempDir()
	rig := "sample"
	dir := rigMayorRigDir(town, rig)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SPEC.md"), []byte("fixture"), 0644); err != nil {
		t.Fatal(err)
	}
	budgetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"accounted_cost_usd":0,"rig_accounted_cost_usd":0,"accounting":"no completed priced calls","dollar_coverage_complete":true}`))
	}))
	defer budgetServer.Close()
	t.Setenv("GT_BUDGET_STATUS_URL", budgetServer.URL+"/api/budgets")

	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		if calls == 2 {
			var body struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode retry request: %v", err)
			}
			for i := 1; i < len(body.Messages); i++ {
				if body.Messages[i].Role == "user" && body.Messages[i-1].Role == "user" {
					t.Errorf("retry produced consecutive user messages at %d", i)
				}
			}
			last := body.Messages[len(body.Messages)-1].Content
			if !strings.Contains(last, "COMPACT REPORT") {
				t.Errorf("retry did not receive truncation nudge: %q", last)
			}
		}
		content := `{"outcome":"failure","summary":"Task routes missing","findings":[{"summary":"one"`
		finish := "length"
		if calls > 1 {
			content = `{"outcome":"failure","summary":"Task routes missing","repair_bead_ids":["b-main"],"evidence":"GET /api/tasks returned 404"}`
			finish = "stop"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]string{"content": content},
				"finish_reason": finish,
			}},
		})
	}))
	defer server.Close()

	task := truncationTestTask(rig, 3, "COMPACT REPORT: return at most 8 findings and finish the JSON.")
	client := llm.NewClient(server.URL, "test", "qa", time.Second)
	outcome, summary, _, err := executeOrchestratedTask(context.Background(), client, town, rig, "", task, nil)
	if err != nil || outcome != "failure" || !strings.Contains(summary, "Task routes missing") || calls != 2 {
		t.Fatalf("outcome=%q summary=%q calls=%d err=%v", outcome, summary, calls, err)
	}
}

func TestQAExecution_TruncatedResponseReportsAccurateFailure(t *testing.T) {
	town := t.TempDir()
	rig := "sample"
	dir := rigMayorRigDir(town, rig)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SPEC.md"), []byte("fixture"), 0644); err != nil {
		t.Fatal(err)
	}
	budgetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"accounted_cost_usd":0,"rig_accounted_cost_usd":0,"accounting":"no completed priced calls","dollar_coverage_complete":true}`))
	}))
	defer budgetServer.Close()
	t.Setenv("GT_BUDGET_STATUS_URL", budgetServer.URL+"/api/budgets")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]string{"content": `{"outcome":"failure","summary":"Task routes missing","findings":[{"summary":"one"`},
				"finish_reason": "length",
			}},
		})
	}))
	defer server.Close()

	task := truncationTestTask(rig, 1, "")
	client := llm.NewClient(server.URL, "test", "qa", time.Second)
	outcome, summary, _, err := executeOrchestratedTask(context.Background(), client, town, rig, "", task, nil)
	if err == nil || outcome != "fail" {
		t.Fatalf("outcome=%q err=%v", outcome, err)
	}
	if !strings.Contains(summary, "truncated at token limit") || !strings.Contains(summary, "finish_reason=length") {
		t.Fatalf("summary = %q", summary)
	}
	if strings.Contains(summary, "non-terminal") {
		t.Fatalf("truncation was misclassified: %q", summary)
	}
}

func TestQAExecution_IgnoresPrematureVerificationErrorAlongsideCMD(t *testing.T) {
	town := t.TempDir()
	rig := "sample"
	dir := rigMayorRigDir(town, rig)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SPEC.md"), []byte("fixture"), 0644); err != nil {
		t.Fatal(err)
	}
	budgetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"accounted_cost_usd":0,"rig_accounted_cost_usd":0,"accounting":"no completed priced calls","dollar_coverage_complete":true}`))
	}))
	defer budgetServer.Close()
	t.Setenv("GT_BUDGET_STATUS_URL", budgetServer.URL+"/api/budgets")

	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var content string
		if calls == 1 {
			// Model emits both a CMD and a premature verification_error in turn 1
			// before seeing the command output.
			content = "CMD: echo VERIFY_OK\n\n{\"outcome\":\"verification_error\",\"summary\":\"no command output available\"}"
		} else {
			content = `{"outcome":"all_passed","summary":"Verified VERIFY_OK output cleanly."}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]string{"content": content},
				"finish_reason": "stop",
			}},
		})
	}))
	defer server.Close()

	task := truncationTestTask(rig, 3, "")
	task.AllowedOutcomes = []string{"all_passed", "failure", "verification_error"}
	client := llm.NewClient(server.URL, "test", "qa", time.Second)
	outcome, summary, _, err := executeOrchestratedTask(context.Background(), client, town, rig, "", task, nil)
	if err != nil || outcome != "all_passed" || calls != 2 || !strings.Contains(summary, "VERIFY_OK") {
		t.Fatalf("outcome=%q summary=%q calls=%d err=%v", outcome, summary, calls, err)
	}
}
