package agent

import (
	"context"
	"strings"
	"testing"

	"ageage/config"
	"ageage/llm"
)

func summaryFake(content string, err error) *fakeChatClient {
	return &fakeChatClient{steps: []fakeChatStep{{message: llm.Message{Role: "assistant", Content: content}, err: err}}}
}

func TestEstimateContextTokensUsesPartsInsteadOfMirroredContent(t *testing.T) {
	text := strings.Repeat("context ", 100)
	plain := llm.Message{Role: "user", Content: text}
	withParts := llm.Message{Role: "user", Content: text, Parts: []llm.ContentPart{{Type: "text", Text: text}, {Type: "image_url", ImageURL: &llm.ImageURLPart{URL: "data:image/png;base64,ignored"}}}}
	partsOnly := withParts
	partsOnly.Content = ""
	got, want := estimateContextTokens([]llm.Message{withParts}), estimateContextTokens([]llm.Message{partsOnly})
	if got != want {
		t.Fatalf("mirrored Content counted twice: with Content=%d, parts only=%d", got, want)
	}
	if got <= estimateContextTokens([]llm.Message{plain}) {
		t.Fatalf("image fixed cost was not included: multimodal=%d plain=%d", got, estimateContextTokens([]llm.Message{plain}))
	}
}

func TestSummarizerBudgetAndToolBatchAnchor(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Summarize.Enabled = true
	cfg.Summarize.Threshold = 100
	cfg.Summarize.KeepRecent = 4
	cfg.Summarize.MaxContextTokens = 100
	msgs := []llm.Message{{Role: "user", Content: "Do the important task"}}
	for i := 0; i < 6; i++ {
		id := string(rune('a' + i))
		msgs = append(msgs, llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Type: "function", Function: llm.FunctionCall{Name: "work", Arguments: `{"n":1}`}}}}, llm.Message{Role: "tool", ToolCallID: id, Content: "done"})
	}
	client := summaryFake("Task: Do the important task. Six operations completed.", nil)
	s := NewSummarizer(cfg, client, false)
	s.clientFactory = func(_, _, _ string, _ bool, max int) ChatClient {
		if max != 1024 {
			t.Errorf("summary max tokens=%d", max)
		}
		return client
	}
	if !s.ShouldSummarize(msgs) {
		t.Fatal("budget should trigger despite low assistant threshold")
	}
	out, err := s.Summarize(context.Background(), msgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) >= len(msgs) {
		t.Fatalf("history did not shrink: %d -> %d", len(msgs), len(out))
	}
	if !strings.Contains(out[1].TextContent(), "Do the important task") {
		t.Fatalf("task anchor missing: %#v", out)
	}
	for i, m := range out {
		if m.Role == "tool" && (i == 0 || len(out[i-1].ToolCalls) == 0) {
			t.Fatalf("orphan tool response at %d", i)
		}
	}
}

func TestSummarizerFailurePreservesInput(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Summarize.KeepRecent = 2
	msgs := []llm.Message{{Role: "user", Content: "task"}, {Role: "assistant", Content: "old"}, {Role: "assistant", Content: "new"}, {Role: "user", Content: "next"}}
	for _, tc := range []struct {
		content string
		err     error
	}{{"   ", nil}, {"unused", context.Canceled}} {
		s := NewSummarizer(cfg, summaryFake(tc.content, tc.err), false)
		fake := s.client.(*fakeChatClient)
		s.clientFactory = func(_, _, _ string, _ bool, _ int) ChatClient { return fake }
		got, err := s.Summarize(context.Background(), msgs)
		if err == nil {
			t.Fatal("expected summarization failure")
		}
		if len(got) != len(msgs) {
			t.Fatal("input changed on failure")
		}
	}
}

func TestSummarizerRetainsAttachmentReferences(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Summarize.KeepRecent = 2
	ref := "attachment:att-0123456789abcdef0123456789abcdef"
	msgs := []llm.Message{{Role: "user", Content: "Inspect " + ref}, {Role: "assistant", Content: "I will inspect it."}, {Role: "assistant", Content: "more"}, {Role: "user", Content: "Continue"}}
	fake := summaryFake("The attachment needs inspection.", nil)
	s := NewSummarizer(cfg, fake, false)
	s.clientFactory = func(_, _, _ string, _ bool, _ int) ChatClient { return fake }
	out, err := s.Summarize(context.Background(), msgs)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range out {
		if strings.Contains(m.TextContent(), ref) {
			found = true
		}
	}
	if !found {
		t.Fatal("attachment reference lost")
	}
}

func TestSummarizerCutKeepsCompleteToolBatchAndDoesNotSplitFrameworkMessages(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Summarize.KeepRecent = 3
	msgs := []llm.Message{
		{Role: "user", Content: "Start task"},
		{Role: "assistant", Content: "earlier work"},
		{Role: "user", Content: "answer", InputReply: true},
		{Role: "user", Content: "resource", ResourceInput: true},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call-a", Type: "function", Function: llm.FunctionCall{Name: "a", Arguments: "{}"}}, {ID: "call-b", Type: "function", Function: llm.FunctionCall{Name: "b", Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: "call-a", Content: "result a"},
		{Role: "tool", ToolCallID: "call-b", Content: "result b"},
		{Role: "assistant", Content: "batch complete"},
		{Role: "user", Content: "Continue"},
	}
	fake := summaryFake("Prior task and framework inputs were processed.", nil)
	s := NewSummarizer(cfg, fake, false)
	s.clientFactory = func(_, _, _ string, _ bool, _ int) ChatClient { return fake }
	out, err := s.Summarize(context.Background(), msgs)
	if err != nil {
		t.Fatal(err)
	}
	callIDs := map[string]bool{}
	for i, m := range out {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			callIDs = map[string]bool{}
			for _, call := range m.ToolCalls {
				callIDs[call.ID] = true
			}
		}
		if m.Role != "tool" {
			continue
		}
		if i == 0 || !callIDs[m.ToolCallID] {
			t.Fatalf("orphan tool result at %d: %#v", i, out)
		}
	}
	if len(out) < 4 || len(out[1].ToolCalls) != 2 || out[1].ToolCalls[0].ID != "call-a" {
		t.Fatalf("suffix does not begin at complete batch boundary: %#v", out)
	}
}
