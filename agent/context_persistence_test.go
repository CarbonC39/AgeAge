package agent

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"ageage/config"
	"ageage/llm"
	"ageage/tools"
)

const persistedAttachmentRef = "attachment:att-0123456789abcdef0123456789abcdef"

func contextSummaryClient(content string, count int) *fakeChatClient {
	steps := make([]fakeChatStep, count)
	for i := range steps {
		steps[i] = fakeChatStep{message: llm.Message{Role: "assistant", Content: content}}
	}
	return &fakeChatClient{steps: steps}
}

func newContextTestAgent(t *testing.T, cfg *config.Config, client ChatClient) *Agent {
	t.Helper()
	cfg.Workspace = t.TempDir()
	cfg.WorkDir = cfg.Workspace
	registry := tools.NewRegistry()
	finish := &tools.FinishTool{}
	registry.Register(finish)
	ag := NewAgent(cfg, client, registry, finish, nil, false)
	ag.Mode.InjectContext = false
	return ag
}

func TestContextSummaryPersistsAndSurvivesRepeatedSummarization(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Summarize.Enabled = true
	cfg.Summarize.KeepRecent = 2
	cfg.Summarize.Threshold = 100
	primary := &fakeChatClient{}
	ag := newContextTestAgent(t, cfg, primary)
	summaryClient := contextSummaryClient("KEEP_FACT remains a critical constraint.", 4)
	ag.summarizer.clientFactory = func(_, _, _ string, _ bool, _ int) ChatClient { return summaryClient }
	ag.SetMessages([]llm.Message{
		{Role: "user", Content: "Original task includes " + persistedAttachmentRef},
		{Role: "assistant", Content: "Found KEEP_FACT."},
		{Role: "assistant", Content: "More old work."},
		{Role: "user", Content: "Current task anchor."},
	})
	if _, err := ag.ForceSummarize(); err != nil {
		t.Fatal(err)
	}
	first := ag.Messages()
	if len(first) < 3 || !isContextSummary(first[1]) {
		t.Fatalf("first summary history=%#v", first)
	}
	if !messagesContain(first, "user", persistedAttachmentRef) {
		t.Fatal("attachment reference inventory was lost")
	}

	manager := NewSessionManager(t.TempDir())
	if err := manager.SaveHistory("summary-session", first); err != nil {
		t.Fatal(err)
	}
	loaded, err := manager.LoadHistory("summary-session")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) == 0 || !isContextSummary(loaded[0]) {
		t.Fatalf("loaded summary=%#v", loaded)
	}
	raw, err := os.ReadFile(manager.HistoryPath("summary-session"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"context_summary":true`) {
		t.Fatalf("local summary marker missing from history: %s", raw)
	}
	wire, err := json.Marshal(loaded[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(wire)), "contextsummary") {
		t.Fatalf("local flag leaked into provider message JSON: %s", wire)
	}

	restored := newContextTestAgent(t, cfg, primary)
	restored.summarizer.clientFactory = func(_, _, _ string, _ bool, _ int) ChatClient { return summaryClient }
	restored.SetMessages(loaded)
	got := restored.Messages()
	if len(got) < 2 || got[0].Role != "system" || isContextSummary(got[0]) || !strings.Contains(got[0].Content, "You are") {
		t.Fatalf("fresh base prompt was not prepended: %#v", got)
	}
	if !isContextSummary(got[1]) || !strings.Contains(got[1].Content, "KEEP_FACT") {
		t.Fatalf("persisted summary missing: %#v", got)
	}
	if !messagesContain(got, "user", persistedAttachmentRef) {
		t.Fatal("restored attachment reference inventory was lost")
	}

	// Push the prior summary into the next summarized prefix and verify the
	// summarizer sees its fact and the independent attachment inventory again.
	restored.conv.Append(
		llm.Message{Role: "assistant", Content: "New work one."},
		llm.Message{Role: "assistant", Content: "New work two."},
		llm.Message{Role: "user", Content: "Second current task."},
	)
	if _, err := restored.ForceSummarize(); err != nil {
		t.Fatal(err)
	}
	if len(summaryClient.calls) < 2 {
		t.Fatalf("summary calls=%d", len(summaryClient.calls))
	}
	secondInput := summaryClient.calls[1].messages
	if !messagesContain(secondInput, "user", "KEEP_FACT") || !messagesContain(secondInput, "user", persistedAttachmentRef) {
		t.Fatalf("second summary input dropped previous fact or attachment reference: %#v", secondInput)
	}
}

func TestSetMessagesAndForceSummarizeRebuildPendingToolIndices(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Summarize.Enabled = true
	cfg.Summarize.KeepRecent = 2
	primary := &fakeChatClient{}
	ag := newContextTestAgent(t, cfg, primary)
	call := llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "current-call", Type: "function", Function: llm.FunctionCall{Name: "capture", Arguments: `{}`}}}}
	newHistory := []llm.Message{
		{Role: "user", Content: "Current history"},
		call,
		{Role: "tool", ToolCallID: "current-call", Content: "current result"},
	}
	ag.pendingTurns = []turnRecord{{msgStart: 99, msgCount: 100, toolResults: []string{"stale"}}}
	ag.SetMessages(newHistory)
	if len(ag.pendingTurns) != 1 || ag.pendingTurns[0].msgStart != 2 || ag.pendingTurns[0].msgCount != 2 || ag.pendingTurns[0].toolResults[0] != "current result" {
		t.Fatalf("SetMessages retained stale records: %#v / %#v", ag.pendingTurns, ag.Messages())
	}

	// Add enough history to force a real summary while leaving the tool batch
	// in the recent suffix, then make sure its rebuilt indices still address it.
	ag.conv.Reset([]llm.Message{
		{Role: "system", Content: "base"},
		{Role: "user", Content: "task"},
		{Role: "assistant", Content: "old narrative"},
		{Role: "assistant", Content: "more narrative"},
		{Role: "user", Content: "Current history"},
		call,
		{Role: "tool", ToolCallID: "current-call", Content: "current result"},
	})
	summaryClient := contextSummaryClient("Old work summarized.", 1)
	ag.summarizer.clientFactory = func(_, _, _ string, _ bool, _ int) ChatClient { return summaryClient }
	if _, err := ag.ForceSummarize(); err != nil {
		t.Fatal(err)
	}
	if len(ag.pendingTurns) != 1 {
		t.Fatalf("pending turns after ForceSummarize=%#v", ag.pendingTurns)
	}
	record := ag.pendingTurns[0]
	msgs := ag.Messages()
	if record.msgStart < 0 || record.msgStart+1 >= len(msgs) || msgs[record.msgStart].Role != "assistant" || len(msgs[record.msgStart].ToolCalls) != 1 || msgs[record.msgStart].ToolCalls[0].ID != "current-call" || msgs[record.msgStart+1].ToolCallID != "current-call" {
		t.Fatalf("ForceSummarize left stale pending indices: record=%#v messages=%#v", record, msgs)
	}
}

func TestRunSummarizesBeforeNextCallAtContextBudget(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Summarize.Enabled = true
	cfg.Summarize.Threshold = 100
	cfg.Summarize.KeepRecent = 2
	cfg.Summarize.MaxContextTokens = 1
	cfg.History.CompressToolTurns = false
	primary := &fakeChatClient{steps: []fakeChatStep{
		{message: toolCallMessage("capture", `{}`, "call-one")},
		{message: toolCallMessage("capture", `{}`, "call-two")},
		{message: finishMessage("finished")},
	}}
	capture := &loopCaptureTool{result: "tool output"}
	ag := newContextTestAgent(t, cfg, primary)
	ag.registry.Register(capture)
	summaryClient := contextSummaryClient("KEEP_FACT survives compression.", 8)
	ag.summarizer.clientFactory = func(_, _, _ string, _ bool, _ int) ChatClient { return summaryClient }
	result, err := ag.Run(context.Background(), "ACTIVE_TASK_ANCHOR", nil)
	if err != nil || result != "finished" {
		t.Fatalf("Run=(%q,%v)", result, err)
	}
	if len(primary.calls) != 3 {
		t.Fatalf("primary model calls=%d", len(primary.calls))
	}
	third := primary.calls[2].messages
	if !messagesContain(third, "system", "KEEP_FACT") || !messagesContain(third, "user", "ACTIVE_TASK_ANCHOR") {
		t.Fatalf("third call lost summary or task anchor: %#v", third)
	}
	calls := map[string]bool{}
	results := map[string]bool{}
	for _, m := range third {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				calls[tc.ID] = true
			}
		}
		if m.Role == "tool" {
			results[m.ToolCallID] = true
		}
	}
	for id := range results {
		if !calls[id] {
			t.Fatalf("orphan tool result %q in third request: %#v", id, third)
		}
	}
	for id := range calls {
		if !results[id] {
			t.Fatalf("tool call %q missing response in third request: %#v", id, third)
		}
	}
}
