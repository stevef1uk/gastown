package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func completionServer(t *testing.T, capture func(map[string]any)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if capture != nil {
			capture(body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "test-model",
			"choices": []any{map[string]any{
				"message":       map[string]string{"content": "ok"},
				"finish_reason": "stop",
			}},
		})
	}))
}

func TestCompleteMessages_QAUsesDefaultOutputBudget(t *testing.T) {
	t.Setenv("LLM_MAX_TOKENS", "")
	var hasMaxTokens bool
	var got any
	srv := completionServer(t, func(body map[string]any) {
		got, hasMaxTokens = body["max_tokens"]
	})
	defer srv.Close()

	client := NewClient(srv.URL, "test", "qa", time.Second)
	if _, err := client.CompleteMessages(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if hasMaxTokens {
		t.Fatalf("qa max_tokens = %v, want omitted (unlimited default)", got)
	}
}

func TestCompleteMessages_ClientMaxTokensOverridesDefault(t *testing.T) {
	t.Setenv("LLM_MAX_TOKENS", "")
	var got any
	srv := completionServer(t, func(body map[string]any) { got = body["max_tokens"] })
	defer srv.Close()

	client := NewClient(srv.URL, "test", "qa", time.Second)
	client.MaxTokens = 12000
	if _, err := client.CompleteMessages(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if got != float64(12000) {
		t.Fatalf("max_tokens = %v, want 12000", got)
	}
}

func TestCompleteMessages_EnvMaxTokensTakesPrecedence(t *testing.T) {
	t.Setenv("LLM_MAX_TOKENS", "4096")
	var got any
	srv := completionServer(t, func(body map[string]any) { got = body["max_tokens"] })
	defer srv.Close()

	client := NewClient(srv.URL, "test", "qa", time.Second)
	client.MaxTokens = 12000
	if _, err := client.CompleteMessages(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if got != float64(4096) {
		t.Fatalf("max_tokens = %v, want env override 4096", got)
	}
}

func TestCompleteMessages_EnvMaxTokensUnlimitedOverridesClientCap(t *testing.T) {
	for _, val := range []string{"0", "unlimited", "none"} {
		t.Run(val, func(t *testing.T) {
			t.Setenv("LLM_MAX_TOKENS", val)
			var hasMaxTokens bool
			srv := completionServer(t, func(body map[string]any) { _, hasMaxTokens = body["max_tokens"] })
			defer srv.Close()

			client := NewClient(srv.URL, "test", "qa", time.Second)
			client.MaxTokens = 12000
			if _, err := client.CompleteMessages(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
				t.Fatal(err)
			}
			if hasMaxTokens {
				t.Fatalf("LLM_MAX_TOKENS=%q should omit max_tokens", val)
			}
		})
	}
}

func TestCompleteMessages_AdmissionUsesConfiguredOutputBudget(t *testing.T) {
	t.Setenv("LLM_MAX_TOKENS", "")
	srv := completionServer(t, nil)
	defer srv.Close()

	client := NewClient(srv.URL, "test", "qa", time.Second)
	client.MaxTokens = 12000
	var reserved int64
	client.BeforeRequest = func(tokens int64) error {
		reserved = tokens
		return nil
	}
	if _, err := client.CompleteMessages(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if reserved <= 12000 {
		t.Fatalf("reserved tokens = %d, want input plus 12000 output allowance", reserved)
	}
}

func TestCompleteMessages_CapturesFinishReasonAndReasoningTokens(t *testing.T) {
	t.Setenv("LLM_MAX_TOKENS", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
			"model":"actual",
			"choices":[{"message":{"content":"cut"},"finish_reason":"length"}],
			"usage":{"completion_tokens":1024,"completion_tokens_details":{"reasoning_tokens":1023}}
		}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "test", "qa", time.Second)
	if _, err := client.CompleteMessages(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	if client.LastFinishReason != "length" {
		t.Fatalf("finish_reason = %q, want length", client.LastFinishReason)
	}
	if client.LastUsage.CompletionTokensDetails.ReasoningTokens != 1023 {
		t.Fatalf("reasoning tokens = %d, want 1023", client.LastUsage.CompletionTokensDetails.ReasoningTokens)
	}
}

func TestIsTruncatedFinishReason(t *testing.T) {
	for _, tc := range []struct {
		reason string
		want   bool
	}{
		{"length", true},
		{"MAX_TOKENS", true},
		{"max_output_tokens", true},
		{"stop", false},
		{"", false},
	} {
		if got := IsTruncatedFinishReason(tc.reason); got != tc.want {
			t.Errorf("IsTruncatedFinishReason(%q) = %v, want %v", tc.reason, got, tc.want)
		}
	}
}
