package agent

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"ageage/llm"
)

func TestBuildCallMessagesRefreshesTrailingSessionNotesOnly(t *testing.T) {
	tag := newLoopTestAgent(t, &fakeChatClient{}, nil)
	tag.Mode.InjectContext = true
	tag.SessionDir = filepath.Join(t.TempDir(), "session")
	if err := os.MkdirAll(tag.SessionDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tag.SessionDir, "CONTEXT.md"), []byte("session notes version one"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(tag.cfg.ContextMDPath()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tag.cfg.ContextMDPath(), []byte("wrong workspace notes"), 0600); err != nil {
		t.Fatal(err)
	}
	stored := []llm.Message{{Role: "system", Content: tag.BuildSystemPrompt()}, {Role: "user", Content: "remember this question"}, {Role: "assistant", Content: "saved answer"}}
	tag.SetMessages(stored)
	before := tag.Messages()
	first := tag.buildCallMessages()
	if !messagesContain(first, "user", "session notes version one") || !messagesContain(first, "user", filepath.Join(tag.SessionDir, "CONTEXT.md")) {
		t.Fatalf("session notes/path missing from trailing context: %#v", first)
	}
	if messagesContain(first, "user", "wrong workspace notes") {
		t.Fatalf("loaded notes from non-session path: %#v", first)
	}
	if strings.Contains(tag.BuildSystemPrompt(), "session notes version one") {
		t.Fatal("dynamic notes were injected into the stable system prompt")
	}
	if err := os.WriteFile(filepath.Join(tag.SessionDir, "CONTEXT.md"), []byte("session notes version two"), 0600); err != nil {
		t.Fatal(err)
	}
	second := tag.buildCallMessages()
	if !messagesContain(second, "user", "session notes version two") || messagesContain(second, "user", "session notes version one") {
		t.Fatalf("updated notes not refreshed in trailing context: %#v", second)
	}
	if len(first) != len(second) || len(first) < len(before) || !reflect.DeepEqual(first[:len(before)], second[:len(before)]) {
		t.Fatalf("changing notes changed the history prefix:\nfirst=%#v\nsecond=%#v", first, second)
	}
	if got := tag.Messages(); !reflect.DeepEqual(got, before) {
		t.Fatalf("building call messages mutated stored history:\nbefore=%#v\nafter=%#v", before, got)
	}
}

func TestBelowBudgetHistoryKeepsRawToolCalls(t *testing.T) {
	client := &fakeChatClient{steps: []fakeChatStep{
		{message: toolCallMessage("capture", `{"value":"first"}`, "first")},
		{message: toolCallMessage("capture", `{"value":"second"}`, "second")},
		{message: finishMessage("done")},
	}}
	ag := newLoopTestAgent(t, client, &loopCaptureTool{result: "short output"})
	ag.cfg.History.KeepRecentTurns = 1
	ag.cfg.Summarize.MaxContextTokens = 100000
	if _, err := ag.Run(context.Background(), "work", nil); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, m := range ag.Messages() {
		for _, call := range m.ToolCalls {
			if call.Function.Name == "capture" {
				count++
			}
		}
	}
	if count != 2 {
		t.Fatal("history was rewritten below the soft budget")
	}
}

func TestContextNotesBlockCapsLongNotes(t *testing.T) {
	tag := newLoopTestAgent(t, &fakeChatClient{}, nil)
	tag.SessionDir = filepath.Join(t.TempDir(), "session")
	if err := os.MkdirAll(tag.SessionDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tag.SessionDir, "CONTEXT.md"), []byte(strings.Repeat("x", 2100)), 0600); err != nil {
		t.Fatal(err)
	}
	block := tag.contextNotesBlock()
	if strings.Count(block, strings.Repeat("x", 2000)) != 1 || !strings.Contains(block, "[Notes truncated at 2000 characters;") {
		t.Fatalf("long notes were not capped with marker: x-count=%d block tail=%q", strings.Count(block, "x"), block[len(block)-100:])
	}
	if strings.Contains(block, strings.Repeat("x", 2001)) {
		t.Fatal("notes exceeded the 2000-character limit")
	}
}
