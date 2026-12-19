package llm

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Provider string

const (
	ProviderOpenAI Provider = "openai"
	ProviderGemini Provider = "gemini"
)

type Message struct {
	Role          string
	Content       string
	Parts         []ContentPart
	ToolCalls     []ToolCall
	ToolCallID    string
	Refusal       string
	ResourceInput bool
}

type ContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *ImageURLPart `json:"image_url,omitempty"`
}

type ImageURLPart struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type messageWire struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Refusal    string          `json:"refusal,omitempty"`
}

func (m Message) MarshalJSON() ([]byte, error) {
	wire := messageWire{Role: m.Role, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID, Refusal: m.Refusal}
	var err error
	switch {
	case len(m.Parts) > 0:
		wire.Content, err = json.Marshal(m.Parts)
	case m.Content != "" || len(m.ToolCalls) == 0:
		wire.Content, err = json.Marshal(m.Content)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(wire)
}

func (m *Message) UnmarshalJSON(data []byte) error {
	var wire messageWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*m = Message{Role: wire.Role, ToolCalls: wire.ToolCalls, ToolCallID: wire.ToolCallID, Refusal: wire.Refusal}
	if len(wire.Content) == 0 {
		return nil
	}
	if wire.Content[0] == '[' {
		return json.Unmarshal(wire.Content, &m.Parts)
	}
	return json.Unmarshal(wire.Content, &m.Content)
}

type ToolCall struct {
	ID           string                `json:"id"`
	Type         string                `json:"type"`
	Function     FunctionCall          `json:"function"`
	ExtraContent *ToolCallExtraContent `json:"extra_content,omitempty"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolCallExtraContent struct {
	Google *ToolCallGoogleExtra `json:"google,omitempty"`
}

type ToolCallGoogleExtra struct {
	ThoughtSignature string `json:"thought_signature,omitempty"`
}

type ToolDef struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

type FunctionDef struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters"`
}

type ResponseFormat struct {
	Type       string `json:"type"`
	JSONSchema any    `json:"json_schema,omitempty"`
}

type ChatRequest struct {
	Model          string          `json:"model"`
	Messages       []Message       `json:"messages"`
	Tools          []ToolDef       `json:"tools,omitempty"`
	ToolChoice     any             `json:"tool_choice,omitempty"`
	ResponseFormat *ResponseFormat `json:"response_format,omitempty"`
	MaxTokens      int             `json:"max_tokens,omitempty"`
	Temperature    *float64        `json:"temperature,omitempty"`
}

type ChatChoice struct {
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

type ChatResponse struct {
	Choices []ChatChoice `json:"choices"`
	Usage   Usage        `json:"usage"`
}

type Response struct {
	Message      Message
	FinishReason string
	Usage        Usage
	Refusal      bool
	Truncated    bool
}

type Config struct {
	Provider   Provider
	BaseURL    string
	APIKey     string
	Model      string
	HTTPClient *http.Client
	Tracker    *UsageTracker
	// MaxAttempts includes the initial call. Zero uses four attempts.
	MaxAttempts int
	// RetryBase is the initial backoff. Zero uses 250 milliseconds.
	RetryBase time.Duration
}

type Client struct {
	config   Config
	endpoint string
	http     http.Client
}

func NewClient(cfg Config) (*Client, error) {
	switch cfg.Provider {
	case ProviderOpenAI:
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://api.openai.com/v1"
		}
	case ProviderGemini:
		if cfg.BaseURL == "" {
			cfg.BaseURL = "https://generativelanguage.googleapis.com/v1beta/openai"
		}
	default:
		return nil, errors.New("LLM provider must be openai or gemini")
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return nil, errors.New("invalid LLM base URL")
	}
	u = u.JoinPath("chat/completions")
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 4
	}
	if cfg.RetryBase <= 0 {
		cfg.RetryBase = 250 * time.Millisecond
	}
	client := http.Client{Timeout: 2 * time.Minute}
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	if client.CheckRedirect == nil {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return &Client{config: cfg, endpoint: u.String(), http: client}, nil
}

// RequestError keeps provider diagnostics available for logging while exposing
// only a fixed operation description to downstream consumers.
type RequestError struct {
	Description string
	Retryable   bool
	cause       error
}

func (e *RequestError) Error() string {
	if e.cause == nil {
		return e.Description
	}
	return e.Description + ": " + e.cause.Error()
}

func (e *RequestError) Unwrap() error { return e.cause }

type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500 && e.StatusCode < 600
}

func (e *HTTPError) Error() string {
	message := fmt.Sprintf("LLM request failed with HTTP status %d", e.StatusCode)
	if e.Body != "" {
		message += ": " + e.Body
	}
	return message
}

// Complete requests a full response before exposing any tool calls.
func (c *Client) Complete(ctx context.Context, req ChatRequest) (*Response, error) {
	if req.Model == "" {
		req.Model = c.config.Model
	}
	if req.Model == "" {
		return nil, errors.New("LLM model is required")
	}
	if c.config.Provider == ProviderGemini {
		req.Messages = SanitizeForGemini(req.Messages)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode LLM request: %w", err)
	}
	backoff := min(c.config.RetryBase, 10*time.Second)
	for attempt := 1; ; attempt++ {
		resp, retry, retryAfter, err := c.completeOnce(ctx, body)
		if err == nil {
			return c.finish(req, resp)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !retry || attempt >= c.config.MaxAttempts {
			return nil, err
		}
		if deadline, ok := ctx.Deadline(); ok && retryAfter > time.Until(deadline) {
			return nil, errors.Join(err, context.DeadlineExceeded)
		}
		delay := max(backoff/2+time.Duration(rand.Int64N(int64(backoff))), min(retryAfter, 60*time.Second))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff = min(2*backoff, 10*time.Second)
	}
}

func (c *Client) completeOnce(ctx context.Context, body []byte) (ChatResponse, bool, time.Duration, error) {
	var result ChatResponse
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return result, false, 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	if c.config.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+c.config.APIKey)
	}
	response, err := c.http.Do(request)
	if err != nil {
		failure := &RequestError{Description: "Failed to send LLM request", Retryable: transient(err), cause: err}
		return result, failure.Retryable, 0, failure
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		status := response.StatusCode
		data, readErr := io.ReadAll(io.LimitReader(response.Body, (4<<10)+1))
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 16<<10))
		excerpt := strings.Join(strings.Fields(string(data[:min(len(data), 4<<10)])), " ")
		if readErr != nil {
			excerpt += " [error reading response body]"
		} else if len(data) > 4<<10 {
			excerpt += " [response body truncated]"
		}
		if c.config.APIKey != "" {
			excerpt = strings.ReplaceAll(excerpt, c.config.APIKey, "[redacted]")
		}
		failure := &HTTPError{StatusCode: status, Body: excerpt}
		return result, failure.Retryable(), parseRetryAfter(response.Header.Get("Retry-After"), time.Now()), failure
	}
	const maxResponseBytes = 32 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		failure := &RequestError{Description: "Failed to read LLM response", Retryable: transient(err), cause: err}
		return result, failure.Retryable, 0, failure
	}
	if len(data) > maxResponseBytes {
		return result, false, 0, &RequestError{Description: "LLM response exceeded the size limit"}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return result, true, 0, &RequestError{Description: "LLM returned an empty response", Retryable: true, cause: io.EOF}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return result, false, 0, &RequestError{Description: "Failed to decode LLM response", cause: err}
	}
	return result, false, 0, nil
}

func (c *Client) finish(req ChatRequest, response ChatResponse) (*Response, error) {
	usage := response.Usage
	if !usage.promptReported {
		usage.PromptTokens = EstimateTokens(req.Messages, req.Tools)
		if !usage.totalReported {
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		}
	}
	if c.config.Tracker != nil {
		c.config.Tracker.Add(usage)
	}
	if len(response.Choices) == 0 {
		return nil, &RequestError{Description: "LLM response contained no choices"}
	}
	choice := response.Choices[0]
	choice.Message.Content = stripLeadingThought(choice.Message.Content)
	result := &Response{
		Message: choice.Message, FinishReason: choice.FinishReason, Usage: usage,
		Refusal:   choice.Message.Refusal != "" || choice.FinishReason == "content_filter",
		Truncated: choice.FinishReason == "length",
	}
	if !result.Refusal && !result.Truncated && !hasOutput(result.Message) {
		return nil, &RequestError{Description: "LLM response contained no message content or tool calls"}
	}
	return result, nil
}

func hasOutput(message Message) bool {
	if strings.TrimSpace(message.Content) != "" || len(message.ToolCalls) > 0 {
		return true
	}
	for _, part := range message.Parts {
		if strings.TrimSpace(part.Text) != "" || part.ImageURL != nil {
			return true
		}
	}
	return false
}

func stripLeadingThought(content string) string {
	for {
		trimmed := strings.TrimLeft(content, " \r\n\t")
		var stripped bool
		for _, tag := range []string{"think", "thought"} {
			if rest, ok := strings.CutPrefix(trimmed, "<"+tag+">"); ok {
				if _, tail, ok := strings.Cut(rest, "</"+tag+">"); ok {
					content = strings.TrimLeft(tail, " \r\n\t")
					stripped = true
					break
				}
				return ""
			}
		}
		if !stripped {
			return content
		}
	}
}

func transient(err error) bool {
	var netErr net.Error
	var recordErr tls.RecordHeaderError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		connectionInterrupted(err) ||
		(errors.As(err, &netErr) && netErr.Timeout()) ||
		(errors.As(err, &recordErr) && recordErr.Conn == nil)
}

func parseRetryAfter(header string, now time.Time) time.Duration {
	const maxSeconds = int64((1<<63 - 1) / time.Second)
	header = strings.TrimSpace(header)
	if seconds, err := strconv.ParseInt(header, 10, 64); err == nil && seconds >= 0 {
		return time.Duration(min(seconds, maxSeconds)) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil {
		return max(date.Sub(now), 0)
	}
	return 0
}
