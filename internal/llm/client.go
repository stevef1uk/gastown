package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// maxResponseBodyBytes limits LLM HTTP response bodies to prevent OOM crashes
// from large model outputs (e.g. when the agent embeds store.go content).
const maxResponseBodyBytes = 10 << 20 // 10 MB

// Client is a simple HTTP client for OpenAI-compatible LLM APIs.
type Client struct {
	endpoint         string
	model            string
	role             string
	client           *http.Client
	MaxTokens        int               // per-client output cap; LLM_MAX_TOKENS overrides it
	LastModel        string            // actual model used per the last response
	LastFinishReason string            // provider finish_reason from the last response
	BeforeRequest    func(int64) error // admission for every HTTP attempt, including retries
	TaskHeaders      map[string]string
	LastUsage        Usage
}

// Endpoint returns the configured chat-completions URL.
func (c *Client) Endpoint() string {
	if c == nil {
		return ""
	}
	return c.endpoint
}

// Role returns the agent role used on requests from this client.
func (c *Client) Role() string {
	if c == nil {
		return ""
	}
	return c.role
}

// HealthCheckURL derives a lightweight GET URL from an OpenAI-compatible chat endpoint.
func HealthCheckURL(chatEndpoint string) string {
	chatEndpoint = strings.TrimSpace(chatEndpoint)
	if chatEndpoint == "" {
		return ""
	}
	u, err := url.Parse(chatEndpoint)
	if err != nil {
		return ""
	}
	path := u.Path
	switch {
	case strings.HasSuffix(path, "/chat/completions"):
		u.Path = strings.TrimSuffix(path, "/chat/completions") + "/models"
	case path == "" || path == "/":
		u.Path = "/v1/models"
	default:
		u.Path = strings.TrimRight(path, "/") + "/models"
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// Ping checks that the LLM HTTP server accepts connections before a long agent loop.
func (c *Client) Ping(ctx context.Context) error {
	if c == nil || strings.TrimSpace(c.endpoint) == "" {
		return fmt.Errorf("LLM endpoint not configured")
	}
	checkURL := HealthCheckURL(c.endpoint)
	if checkURL == "" {
		return fmt.Errorf("invalid LLM endpoint %q", c.endpoint)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checkURL, nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w (GET %s)", err, checkURL)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 200 && resp.StatusCode < 500 {
		return nil
	}
	return fmt.Errorf("status %d from GET %s", resp.StatusCode, checkURL)
}

// NewClient creates a new LLM client.
func NewClient(endpoint, model, role string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	return &Client{
		endpoint: endpoint,
		model:    model,
		role:     role,
		client:   &http.Client{Timeout: timeout},
	}
}

// Message is a chat message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// CompletionResponse is an OpenAI-compatible chat completion response.
type Usage struct {
	PromptTokens            int64                   `json:"prompt_tokens"`
	CompletionTokens        int64                   `json:"completion_tokens"`
	TotalTokens             int64                   `json:"total_tokens"`
	Cost                    float64                 `json:"cost,omitempty"`
	CompletionTokensDetails CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
}

// CompletionTokensDetails reports provider-specific output token accounting.
type CompletionTokensDetails struct {
	ReasoningTokens int64 `json:"reasoning_tokens,omitempty"`
}

type CompletionResponse struct {
	Usage   Usage  `json:"usage"`
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// IsTruncatedFinishReason reports whether the provider stopped because the
// output token budget was exhausted.
func IsTruncatedFinishReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "length", "max_tokens", "max_output_tokens":
		return true
	default:
		return false
	}
}

// Complete sends a prompt to the LLM and returns the response.
func (c *Client) Complete(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	messages := []Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: userPrompt},
	}
	return c.CompleteMessages(ctx, messages)
}

// maxRetries is the number of retry attempts for transient LLM API failures.
const maxRetries = 4

// retryableStatusCodes are HTTP status codes that warrant a retry.
var retryableStatusCodes = map[int]bool{
	http.StatusTooManyRequests:     true,
	http.StatusInternalServerError: true,
	http.StatusBadGateway:          true,
	http.StatusServiceUnavailable:  true,
	http.StatusGatewayTimeout:      true,
}

// isRetryableErr returns true for network errors that may succeed on retry.
func isRetryableErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "connection reset") ||
		strings.Contains(s, "connection refused") ||
		strings.Contains(s, "broken pipe") ||
		strings.Contains(s, "i/o timeout") ||
		strings.Contains(s, "no such host") ||
		strings.Contains(s, "temporary failure") ||
		strings.Contains(s, "EOF")
}

// doRequestWithRetries performs an LLM API request with exponential backoff retries.
func (c *Client) doRequestWithRetries(ctx context.Context, jsonData []byte, outputTokens int) (string, error) {
	start := time.Now()
	var lastErr error
	var retryAfter time.Duration

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(1<<(attempt-1)) * time.Second
			if retryAfter > backoff {
				backoff = retryAfter
			}
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return "", fmt.Errorf("%w after %d attempts: %v", ctx.Err(), attempt, lastErr)
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(jsonData))
		if err != nil {
			return "", fmt.Errorf("creating request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		for key, value := range c.TaskHeaders {
			req.Header.Set(key, value)
		}
		if c.BeforeRequest != nil {
			// Serialized input bytes overestimate ordinary tokenization. The
			// output allowance is also explicitly sent to the provider below.
			if outputTokens <= 0 {
				outputTokens = 8192
			}
			if err := c.BeforeRequest(int64(len(jsonData)) + int64(outputTokens)); err != nil {
				return "", err
			}
		}
		if c.role != "" {
			req.Header.Set("X-GasTown-Role", c.role)
		}

		resp, err := c.client.Do(req)
		if err != nil {
			if isRetryableErr(err) {
				lastErr = fmt.Errorf("HTTP request failed: %w", err)
				continue
			}
			return "", fmt.Errorf("HTTP request failed: %w", err)
		}

		// Limit response body to prevent OOM crashes from large LLM output.
		resp.Body = http.MaxBytesReader(nil, resp.Body, maxResponseBodyBytes)

		if retryableStatusCodes[resp.StatusCode] {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			lastErr = fmt.Errorf("LLM API error (status %d): %s", resp.StatusCode, string(body))
			lower := strings.ToLower(string(body))
			if strings.Contains(lower, "insufficient_quota") || strings.Contains(lower, "credits") || strings.Contains(lower, "billing") {
				return "", lastErr
			}
			retryAfter = llmRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			continue
		}

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return "", fmt.Errorf("LLM API error (status %d): %s", resp.StatusCode, string(body))
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("reading response: %w", err)
			continue
		}

		var result CompletionResponse
		if err := json.Unmarshal(body, &result); err != nil {
			resp.Body.Close()
			return "", fmt.Errorf("parsing response: %w", err)
		}

		c.LastUsage = result.Usage
		c.LastModel = result.Model
		if c.LastModel == "" {
			c.LastModel = c.model
		}
		c.LastFinishReason = ""
		if len(result.Choices) > 0 {
			c.LastFinishReason = result.Choices[0].FinishReason
		}
		fmt.Printf("[llm] response received: status=%d duration=%s bytes=%d model=%s finish_reason=%s prompt_tokens=%d completion_tokens=%d reasoning_tokens=%d cost=%g workflow=%s rig=%s\n", resp.StatusCode, time.Since(start).Round(time.Millisecond), len(body), c.LastModel, c.LastFinishReason, result.Usage.PromptTokens, result.Usage.CompletionTokens, result.Usage.CompletionTokensDetails.ReasoningTokens, result.Usage.Cost, c.TaskHeaders["X-GasTown-Workflow"], c.TaskHeaders["X-GasTown-Rig"])

		if len(result.Choices) == 0 {
			lastErr = fmt.Errorf("empty completion (no choices in response): requested=%s actual=%s", c.model, c.LastModel)
			continue
		}
		return result.Choices[0].Message.Content, nil
	}

	return "", fmt.Errorf("LLM API error after %d attempts: %v", maxRetries+1, lastErr)
}

// CompleteMessages sends a sequence of messages to the LLM with retries.
func (c *Client) CompleteMessages(ctx context.Context, messages []Message) (string, error) {
	fmt.Printf("[llm] request start: model=%s messages=%d endpoint=%s\n", c.model, len(messages), c.endpoint)

	// Default to unlimited (0 = omit max_tokens so the provider uses the model's
	// full output window). Configurable per state via client.MaxTokens (hooks.max_tokens)
	// or globally via LLM_MAX_TOKENS (positive int, or "0"/"unlimited"/"none").
	maxTokens := 0
	if c.MaxTokens > 0 {
		maxTokens = c.MaxTokens
	}
	if envMax := strings.TrimSpace(os.Getenv("LLM_MAX_TOKENS")); envMax != "" {
		lower := strings.ToLower(envMax)
		if lower == "0" || lower == "unlimited" || lower == "none" {
			maxTokens = 0
		} else if v, err := strconv.Atoi(envMax); err == nil && v > 0 {
			maxTokens = v
		}
	}

	reqBody := map[string]interface{}{
		"model":    c.model,
		"messages": messages,
		"stream":   false,
	}
	if maxTokens > 0 {
		reqBody["max_tokens"] = maxTokens
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("marshaling request: %w", err)
	}

	if c.TaskHeaders["X-GasTown-Workflow"] != "" {
		messageSizes := make([]string, len(messages))
		for i, message := range messages {
			messageSizes[i] = fmt.Sprintf("%q:%d", message.Role, len(message.Content))
		}
		fmt.Printf("[llm] request prepared: workflow=%s rig=%s state=%s role=%s max_tokens=%d request_bytes=%d message_count=%d message_bytes=[%s]\n",
			c.TaskHeaders["X-GasTown-Workflow"], c.TaskHeaders["X-GasTown-Rig"], c.TaskHeaders["X-GasTown-State"], c.role, maxTokens, len(jsonData), len(messages), strings.Join(messageSizes, ","))
	}

	admissionOutputBudget := maxTokens
	if admissionOutputBudget <= 0 {
		admissionOutputBudget = 8192
	}
	return c.doRequestWithRetries(ctx, jsonData, admissionOutputBudget)
}

func llmRetryAfter(raw string, now time.Time) time.Duration {
	var delay time.Duration
	if seconds, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && seconds > 0 {
		delay = time.Duration(seconds) * time.Second
	} else if when, err := http.ParseTime(raw); err == nil {
		delay = when.Sub(now)
	}
	if delay < 0 {
		return 0
	}
	if delay > 2*time.Minute {
		return 2 * time.Minute
	}
	return delay
}
