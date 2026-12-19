package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseArgs(t *testing.T) {
	valid := "  " + `{"content":"items = [1,2,]","n":9007199254740993}` + "\n"
	got, err := ParseArgs(valid)
	if err != nil || string(got) != valid {
		t.Fatalf("ParseArgs = %s, %v", got, err)
	}
	var object map[string]any
	if err := RepairAndUnmarshal(valid, &object); err != nil {
		t.Fatal(err)
	}
	if object["content"] != "items = [1,2,]" || object["n"] != json.Number("9007199254740993") {
		t.Fatalf("decoded object = %#v", object)
	}
	repaired := "```json\n" + `{"items":["escaped \" [a,]", 2,],` + "\n```"
	if err := RepairAndUnmarshal(repaired, &object); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(object["items"], []any{`escaped " [a,]`, json.Number("2")}) {
		t.Fatalf("decoded items = %#v", object["items"])
	}
	for _, raw := range []string{`{"a":"unclosed`, `{"a":[1,2}`, `{"a":"b","c":`, `{"a":1} {}`, `[,]`, `[1,,]`} {
		var invalid *JSONError
		if _, err := ParseArgs(raw); !errors.As(err, &invalid) {
			t.Errorf("ParseArgs(%q) = %v", raw, err)
		}
	}
}

func TestSanitizeForGemini(t *testing.T) {
	image := func(url string) ContentPart {
		return ContentPart{Type: "image_url", ImageURL: &ImageURLPart{URL: url}}
	}
	signature := "opaque +/=="
	extra := &ToolCallExtraContent{Google: &ToolCallGoogleExtra{ThoughtSignature: signature}}
	msgs := []Message{
		{Role: "system", Content: "First"},
		{Role: "user", Content: "Look"},
		{Role: "user", Parts: []ContentPart{image("one")}, ResourceInput: true},
		{Role: "user", Parts: []ContentPart{image("two")}, ResourceInput: true},
		{Role: "system", Content: "Second"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "same", ExtraContent: extra}, {ID: "same"}, {ID: "third"}, {}}},
		{Role: "tool", ToolCallID: "third"},
		{Role: "tool", ToolCallID: "same"},
		{Role: "tool", ToolCallID: "same"},
		{Role: "tool"},
	}
	got := SanitizeForGemini(msgs)
	if len(got) != 7 || got[0].Content != "First\n\nSecond" {
		t.Fatalf("unexpected messages: %+v", got)
	}
	want := []ContentPart{{Type: "text", Text: "Look"}, image("one"), image("two")}
	if !reflect.DeepEqual(got[1].Parts, want) || got[1].ResourceInput {
		t.Fatalf("merged user = %+v", got[1])
	}
	calls := got[2].ToolCalls
	if calls[0].ExtraContent.Google.ThoughtSignature != signature {
		t.Fatal("thought signature changed")
	}
	seen := make(map[string]bool)
	for i, replyIndex := range []int{3, 4, 5, 6} {
		id := calls[i].ID
		if id == "" || seen[id] || got[replyIndex].ToolCallID != id {
			t.Errorf("call and reply IDs differ or duplicate: call %q, reply %q", id, got[replyIndex].ToolCallID)
		}
		seen[id] = true
	}
	got[1].Parts[1].ImageURL.URL = "modified"
	calls[0].ExtraContent.Google.ThoughtSignature = "modified"
	calls[0].ID = "modified"
	if msgs[2].Parts[0].ImageURL.URL != "one" || extra.Google.ThoughtSignature != signature ||
		msgs[5].ToolCalls[0].ID != "same" || msgs[9].ToolCallID != "" {
		t.Fatal("sanitizer modified its input")
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestCompleteRetriesAndTruncation(t *testing.T) {
	var requests atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test" {
			t.Errorf("unexpected request path or authorization")
		}
		var req ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "test-model" || len(req.Messages) != 1 {
			t.Errorf("unexpected request: %+v, %v", req, err)
		}
		switch requests.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
		case 2:
			w.WriteHeader(502)
		default:
			fmt.Fprint(w, `{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"<think>draft</think> <thought>private</thought> output <think>literal</think>","tool_calls":[{"function":{"name":"tool","arguments":"{\"text\":\"<think>keep</think>\"}"}}]}}],"usage":{"completion_tokens":8}}`)
		}
	})
	var attempts atomic.Int32
	transport := roundTripper(func(req *http.Request) (*http.Response, error) {
		if attempts.Add(1) == 1 {
			req.Body.Close()
			return nil, io.ErrUnexpectedEOF
		}
		defer req.Body.Close()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		return recorder.Result(), nil
	})
	tracker := &UsageTracker{}
	client, err := NewClient(Config{
		Provider: ProviderGemini, BaseURL: "https://example.test/v1", APIKey: "test", Model: "test-model",
		HTTPClient: &http.Client{Transport: transport}, RetryBase: time.Millisecond, Tracker: tracker,
	})
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Complete(t.Context(), ChatRequest{
		Messages: []Message{{Role: "user", Content: "part one"}, {Role: "user", Content: "part two"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !response.Truncated || response.Refusal || response.FinishReason != "length" ||
		response.Message.Content != "output <think>literal</think>" ||
		response.Message.ToolCalls[0].Function.Arguments != `{"text":"<think>keep</think>"}` ||
		attempts.Load() != 4 || response.Usage.PromptTokens <= 0 ||
		tracker.LastPromptTokens() != response.Usage.PromptTokens {
		t.Fatalf("unexpected response after %d attempts: %+v", attempts.Load(), response)
	}
}

func TestRefusalEmptyAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		refusal        bool
		wantErr        bool
	}{
		{"refusal", `{"choices":[{"message":{"refusal":"blocked","content":null},"finish_reason":"stop"}]}`, true, false},
		{"filter", `{"choices":[{"message":{},"finish_reason":"content_filter"}]}`, true, false},
		{"empty", `{"choices":[{"message":{"content":"  "},"finish_reason":"stop"}]}`, false, true},
		{"no choices", `{"choices":[]}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := NewClient(Config{Provider: ProviderOpenAI, Model: "model", HTTPClient: &http.Client{
				Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
					r.Body.Close()
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.response))}, nil
				}),
			}})
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.Complete(t.Context(), ChatRequest{})
			if tc.wantErr != (err != nil) || (err == nil && tc.refusal != result.Refusal) {
				t.Fatalf("Complete = %+v, %v", result, err)
			}
		})
	}
	client, err := NewClient(Config{Provider: ProviderOpenAI, Model: "model", HTTPClient: &http.Client{
		Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			return &http.Response{
				StatusCode: 429, Body: http.NoBody, Header: http.Header{"Retry-After": {"60"}},
			}, nil
		}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := client.Complete(ctx, ChatRequest{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Complete = %v", err)
	}
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if got := parseRetryAfter(now.Add(5*time.Second).Format(http.TimeFormat), now); got != 5*time.Second {
		t.Fatalf("Retry-After = %v", got)
	}
}

func TestUsageTracker(t *testing.T) {
	tracker := &UsageTracker{}
	cases := []struct {
		wire                             string
		prompt, cached, write, observed  int
		cacheReported, cacheReadReported bool
	}{
		{`{"prompt_tokens":10,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":0}}`, 10, 0, 0, 10, true, true},
		{`{"prompt_tokens":10,"completion_tokens":3,"prompt_cache_hit_tokens":6}`, 10, 6, 0, 10, true, true},
		{`{"input_tokens":2,"output_tokens":3,"cache_read_input_tokens":6,"cache_creation_input_tokens":2}`, 10, 6, 2, 10, true, true},
		{`{"input_tokens":4,"output_tokens":3,"cache_creation_input_tokens":6}`, 10, 0, 6, 0, true, false},
		{`{"prompt_tokens":20,"completion_tokens":3,"prompt_cache_miss_tokens":20}`, 20, 0, 0, 0, false, false},
	}
	for _, tc := range cases {
		var usage, restored Usage
		if err := json.Unmarshal([]byte(tc.wire), &usage); err != nil {
			t.Fatal(err)
		}
		if usage.PromptTokens != tc.prompt || usage.CachedPromptTokens != tc.cached ||
			usage.CacheWriteTokens != tc.write || usage.CacheObservedPromptTokens != tc.observed ||
			usage.TotalTokens != tc.prompt+3 || usage.CacheReported != tc.cacheReported ||
			usage.CacheReadReported != tc.cacheReadReported {
			t.Errorf("usage for %s = %+v", tc.wire, usage)
		}
		encoded, err := json.Marshal(usage)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(encoded, &restored); err != nil ||
			restored.CacheObservedPromptTokens != usage.CacheObservedPromptTokens {
			t.Fatalf("usage round trip = %+v, %v", restored, err)
		}
		tracker.Add(usage)
	}
	if ratio, ok := tracker.CacheHitRatio(); !ok || ratio != 0.4 {
		t.Fatalf("cache ratio = %v, %v", ratio, ok)
	}
	if total := tracker.Snapshot(); total.TotalTokens != 75 || tracker.LastPromptTokens() != 20 {
		t.Fatalf("usage total = %+v, last prompt = %d", total, tracker.LastPromptTokens())
	}
}

func TestEstimateTokens(t *testing.T) {
	ascii := []Message{{Role: "user", Content: "abcdefgh"}}
	wide := []Message{{Role: "user", Content: "\u65e5\u672c\u8a9e\u6587"}}
	image := []Message{{Role: "user", Parts: []ContentPart{{Type: "image_url", ImageURL: &ImageURLPart{URL: "data:image/png;base64,AAAA"}}}}}
	if EstimateTokens(ascii, nil) >= EstimateTokens(wide, nil) || EstimateTokens(wide, nil) >= EstimateTokens(image, nil) {
		t.Fatal("expected ASCII, multibyte text, and images to have increasing token estimates")
	}
}

func TestGeminiRepairsIncompleteToolTurn(t *testing.T) {
	got := SanitizeForGemini([]Message{
		{Role: "tool", ToolCallID: "orphan", Content: "discard"},
		{Role: "assistant", Content: "First"},
		{Role: "assistant", Content: "Second", ToolCalls: []ToolCall{{ID: "one"}, {ID: "two"}}},
		{Role: "tool", ToolCallID: "two", Content: "second result"},
		{Role: "tool", ToolCallID: "unmatched", Content: "also discard"},
	})
	if len(got) != 3 || got[0].Content != "First\n\nSecond" || got[0].ToolCalls[0].Function.Arguments != "{}" ||
		got[1].ToolCallID != "one" || got[1].Content == "" || got[2].Content != "second result" {
		t.Fatalf("sanitized messages: %+v", got)
	}
}

func TestRepairSingleLineFenceAndReportSyntax(t *testing.T) {
	got, err := ParseArgs("```json{\"a\":1,}```")
	if err != nil || string(got) != `{"a":1}` {
		t.Fatalf("args=%s error=%v", got, err)
	}
	_, err = ParseArgs(`{"a":?}`)
	if err == nil || !strings.Contains(err.Error(), "invalid character") {
		t.Fatalf("error=%v", err)
	}
}

func TestHTTPErrorExcerptAndTruncatedThought(t *testing.T) {
	client, err := NewClient(Config{Provider: ProviderOpenAI, Model: "model", HTTPClient: &http.Client{
		Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader("invalid tool schema"))}, nil
		}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Complete(t.Context(), ChatRequest{})
	if err == nil || !strings.Contains(err.Error(), "invalid tool schema") {
		t.Fatalf("error=%v", err)
	}
	response, err := client.finish(ChatRequest{}, ChatResponse{Choices: []ChatChoice{{FinishReason: "length", Message: Message{Content: "<think>truncated"}}}})
	if err != nil || !response.Truncated || response.Message.Content != "" {
		t.Fatalf("response=%+v error=%v", response, err)
	}
}
