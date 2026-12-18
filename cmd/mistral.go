package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

// defaultMistralBaseURL is the Mistral API endpoint. It is a constant in code
// (not a secret); only the API key is sensitive and comes from the config.
const defaultMistralBaseURL = "https://api.mistral.ai/v1"

// ChatClient is the seam between the agent loop and the LLM API. Tests inject
// a fake implementation; production uses MistralClient.
type ChatClient interface {
	Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error)
}

// ChatRequest is a single chat-completions call.
type ChatRequest struct {
	Model       string
	Messages    []ChatMessage
	Tools       []ToolSpec
	Temperature float64
}

// Content is a chat message content that accepts both wire formats the
// Mistral API uses: a plain string ("content": "hello") and an array of
// content parts ("content": [{"type":"text","text":"hello"}]). Newer
// models return the array form; the agent always works with the flattened
// string. Marshaling always emits the plain string form.
type Content string

// contentPart is one element of the array content form.
type contentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// UnmarshalJSON accepts either a JSON string or an array of content parts.
// For the array form, the text of all parts with type "text" is concatenated
// (other part types, e.g. images, are ignored).
func (c *Content) UnmarshalJSON(data []byte) error {
	// Try the plain string form first.
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*c = Content(s)
		return nil
	}
	// Fall back to the array-of-parts form.
	var parts []contentPart
	if err := json.Unmarshal(data, &parts); err != nil {
		return fmt.Errorf("content is neither string nor array of parts: %w", err)
	}
	var sb strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			sb.WriteString(p.Text)
		}
	}
	*c = Content(sb.String())
	return nil
}

// MarshalJSON always emits the plain string form.
func (c Content) MarshalJSON() ([]byte, error) {
	return json.Marshal(string(c))
}

// ChatMessage is one message in the conversation. It mirrors the Mistral
// (OpenAI-compatible) chat message shape, including tool calls and tool
// results.
type ChatMessage struct {
	Role       string     `json:"role"`
	Content    Content    `json:"content,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolCall is a single tool invocation requested by the model.
type ToolCall struct {
	ID       string          `json:"id"`
	Type     string          `json:"type"`
	Function ToolCallRequest `json:"function"`
}

// ToolCallRequest carries the tool name and its arguments as a JSON string.
type ToolCallRequest struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolSpec advertises a tool to the model.
type ToolSpec struct {
	Type     string         `json:"type"` // always "function"
	Function ToolSpecDetail `json:"function"`
}

// ToolSpecDetail is the function declaration inside a ToolSpec.
type ToolSpecDetail struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ChatResponse is the parsed chat-completions response.
type ChatResponse struct {
	Choices []ChatChoice `json:"choices"`
	Usage   ChatUsage    `json:"usage"`
}

// ChatChoice is one completion choice.
type ChatChoice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

// ChatUsage reports token consumption for logging.
type ChatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// mistralAPIRequest is the wire format sent to /chat/completions.
type mistralAPIRequest struct {
	Model             string        `json:"model"`
	Messages          []ChatMessage `json:"messages"`
	Tools             []ToolSpec    `json:"tools,omitempty"`
	ToolChoice        string        `json:"tool_choice,omitempty"`
	ParallelToolCalls bool          `json:"parallel_tool_calls"`
	Temperature       float64       `json:"temperature"`
}

// mistralMaxAttempts bounds the retries of one Chat call on transient
// failures (HTTP 429/5xx and network errors). A daily run must not die on a
// single transient API error.
const mistralMaxAttempts = 3

// MistralClient talks to the Mistral chat completions API.
type MistralClient struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
	logger     *logrus.Logger
	// backoffBase is the base delay for retries (attempt n waits
	// n*backoffBase); 429 responses use the server-advised Retry-After
	// instead. A field so tests can shrink it.
	backoffBase time.Duration
}

// NewMistralClient creates a client. An empty baseURL falls back to the public
// Mistral API; a nil httpClient gets a default with a generous timeout (LLM
// calls with tool loops can take a while).
func NewMistralClient(apiKey, baseURL string, httpClient *http.Client, logger *logrus.Logger) *MistralClient {
	if baseURL == "" {
		baseURL = defaultMistralBaseURL
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 180 * time.Second}
	}
	if logger == nil {
		logger = logrus.New()
	}
	return &MistralClient{
		apiKey:      apiKey,
		baseURL:     strings.TrimRight(baseURL, "/"),
		httpClient:  httpClient,
		logger:      logger,
		backoffBase: 2 * time.Second,
	}
}

// mistralAPIError is a non-200 Mistral API response with a short body snippet.
type mistralAPIError struct {
	statusCode int
	body       string
	retryAfter time.Duration // from the Retry-After header, when present
}

func (e *mistralAPIError) Error() string {
	return fmt.Sprintf("Mistral API returned status %d: %s", e.statusCode, strings.TrimSpace(e.body))
}

// retryable reports whether the status is worth retrying (rate limit or
// server-side error). Client errors (400/401/403/...) are permanent.
func (e *mistralAPIError) retryable() bool {
	switch e.statusCode {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	}
	return false
}

// Chat performs one chat-completions call with tool support enabled, retrying
// transient failures (HTTP 429/5xx, network errors) up to mistralMaxAttempts
// times with backoff.
func (c *MistralClient) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	var lastErr error
	for attempt := 1; attempt <= mistralMaxAttempts; attempt++ {
		resp, err := c.chatOnce(ctx, req)
		if err == nil {
			return resp, nil
		}
		lastErr = err

		var apiErr *mistralAPIError
		var netErr *url.Error
		var retryable bool
		switch {
		case errors.As(err, &apiErr):
			retryable = apiErr.retryable()
		case errors.As(err, &netErr):
			// Network-level failure: retry transient ones, but never when
			// the caller's context is done (the select below returns
			// ctx.Err()) or on permanent TLS certificate errors — retrying
			// those never helps. A client-side timeout (ctx still alive)
			// counts as transient and is retried.
			retryable = ctx.Err() == nil && !isPermanentTLSError(err)
		}
		if !retryable {
			return nil, err
		}

		delay := time.Duration(attempt) * c.backoffBase
		if errors.As(err, &apiErr) && apiErr.retryAfter > 0 {
			delay = apiErr.retryAfter
		}
		c.logger.WithFields(logrus.Fields{
			"attempt": attempt,
			"delay":   delay,
			"err":     err,
		}).Warn("Mistral API request failed transiently, retrying")
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	return nil, lastErr
}

// isPermanentTLSError reports whether err is a TLS certificate validation
// failure (unknown authority, hostname mismatch, invalid certificate) —
// retrying those never helps.
func isPermanentTLSError(err error) bool {
	var unknownAuth x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var certInvalid x509.CertificateInvalidError
	return errors.As(err, &unknownAuth) || errors.As(err, &hostname) || errors.As(err, &certInvalid)
}

// chatOnce performs a single chat-completions call.
func (c *MistralClient) chatOnce(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	apiReq := mistralAPIRequest{
		Model:             req.Model,
		Messages:          req.Messages,
		Tools:             req.Tools,
		ToolChoice:        "auto",
		ParallelToolCalls: true,
		Temperature:       req.Temperature,
	}
	body, err := json.Marshal(apiReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("Mistral API request failed: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		apiErr := &mistralAPIError{statusCode: resp.StatusCode, body: string(snippet)}
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			// Retry-After can be integer seconds or an HTTP date (RFC 9110).
			if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
				apiErr.retryAfter = time.Duration(secs) * time.Second
			} else if t, err := http.ParseTime(ra); err == nil {
				if d := time.Until(t); d > 0 {
					apiErr.retryAfter = d
				}
			}
		}
		return nil, apiErr
	}

	var chatResp ChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&chatResp); err != nil {
		return nil, fmt.Errorf("failed to parse Mistral API response: %w", err)
	}
	return &chatResp, nil
}
