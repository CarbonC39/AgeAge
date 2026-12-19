package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"ageage/internal/config"
	"ageage/internal/llm"
	"ageage/internal/policy"
	"ageage/internal/sandbox"
	"ageage/internal/store"
	"ageage/internal/tools"
)

type modelFunc func(context.Context, llm.ChatRequest) (*llm.Response, error)

func (f modelFunc) Complete(ctx context.Context, req llm.ChatRequest) (*llm.Response, error) {
	return f(ctx, req)
}

type testTool struct {
	name string
	meta policy.ToolMeta
	run  func(context.Context, json.RawMessage) (policy.ToolResult, error)
}

func (t testTool) Name() string        { return t.name }
func (t testTool) Description() string { return "Run the test tool." }
func (t testTool) Meta() policy.ToolMeta {
	meta := t.meta
	meta.Name = t.name
	return meta
}
func (t testTool) Parameters() any {
	return json.RawMessage(`{"type":"object","additionalProperties":false}`)
}
func (t testTool) Execute(ctx context.Context, args json.RawMessage) (policy.ToolResult, error) {
	return t.run(ctx, args)
}

func readTool(name string, run func(context.Context, json.RawMessage) (policy.ToolResult, error)) testTool {
	return testTool{name: name, meta: policy.ToolMeta{ReadOnly: true, Idempotent: true}, run: run}
}

func textTool(name, text string) testTool {
	return readTool(name, func(context.Context, json.RawMessage) (policy.ToolResult, error) {
		return policy.ToolResult{Text: text}, nil
	})
}

func finalText(text string) *llm.Response {
	return &llm.Response{Message: llm.Message{Content: text}, FinishReason: "stop"}
}

func modelCall(id, name, args string) llm.ToolCall {
	return llm.ToolCall{ID: id, Function: llm.FunctionCall{Name: name, Arguments: args}}
}

func toolCalls(calls ...llm.ToolCall) *llm.Response {
	return &llm.Response{Message: llm.Message{ToolCalls: calls}, FinishReason: "tool_calls"}
}

func runtimeStore(t *testing.T) (*store.Store, store.Session, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "ageage.db"), filepath.Join(dir, "staged"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	session, err := s.GetOrCreateActiveSession(t.Context(), "!room:example.org", "")
	if err != nil {
		t.Fatal(err)
	}
	return s, session, dir
}

func newTestEngine(t *testing.T, opts EngineOptions) *Engine {
	t.Helper()
	engine, err := NewEngine(opts)
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func toolNames(req llm.ChatRequest) []string {
	var names []string
	for _, tool := range req.Tools {
		names = append(names, tool.Function.Name)
	}
	return names
}

func TestRuntimeNaturalExitAndTerminalResponses(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		response   *llm.Response
		want       error
	}{
		{"natural", "Complete", finalText("Complete"), nil},
		{"truncated", "Partial", &llm.Response{Message: llm.Message{Content: "Partial", ToolCalls: []llm.ToolCall{modelCall("x", "open_pack", "{}")}}, Truncated: true}, ErrTruncated},
		{"length finish reason", "Partial", &llm.Response{Message: llm.Message{Content: "Partial"}, FinishReason: "length"}, ErrTruncated},
		{"refusal", "I cannot help with that.", &llm.Response{Message: llm.Message{Refusal: "I cannot help with that."}, Refusal: true}, ErrRefusal},
		{"empty", "", finalText("  "), ErrEmptyResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, session, _ := runtimeStore(t)
			calls, done := 0, 0
			e := newTestEngine(t, EngineOptions{Store: s, Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
				calls++
				if slices.Contains(toolNames(req), "finish_task") {
					t.Fatal("finish_task was offered")
				}
				return tc.response, nil
			})})
			result, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Run the task", Progress: ProgressCallbacks{
				OnToolStart: func(ProgressEvent) { t.Error("unexpected tool execution") },
				OnDone:      func(ProgressEvent) { done++ },
			}})
			if !errors.Is(err, tc.want) || result.Text != tc.text || calls != 1 || done != 1 {
				t.Fatalf("result=%+v error=%v calls=%d done=%d", result, err, calls, done)
			}
		})
	}
}

func TestRuntimeNudgesOnlyOpenTodos(t *testing.T) {
	for _, status := range []string{"pending", "in_progress", "done"} {
		t.Run(status, func(t *testing.T) {
			s, session, _ := runtimeStore(t)
			calls, plans := 0, 0
			catalog := NewPackCatalog(PackCatalogOptions{Store: s, Always: map[string]Pack{"interact": {}}})
			e := newTestEngine(t, EngineOptions{Store: s, Packs: catalog, Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
				calls++
				if _, err := json.Marshal(req); err != nil {
					t.Fatalf("invalid model request: %v", err)
				}
				if calls == 1 {
					return toolCalls(modelCall("plan", "update_todos", `{"items":[{"task":"Write report","status":"`+status+`"}]}`)), nil
				}
				if !strings.Contains(req.Messages[len(req.Messages)-1].Content, "<todos>") {
					t.Fatal("missing todo tail")
				}
				if calls > 2 {
					tail := req.Messages[len(req.Messages)-1]
					draft := req.Messages[len(req.Messages)-2]
					if tail.Role != "user" || !strings.Contains(tail.Content, todoReminder) ||
						draft.Role != "assistant" || draft.Content != fmt.Sprintf("Candidate %d", calls-1) {
						t.Fatalf("incorrect request-only continuation: draft=%+v tail=%+v", draft, tail)
					}
					assertTodoHistory(t, s, session.ID, nil)
				}
				return finalText(fmt.Sprintf("Candidate %d", calls)), nil
			})})
			result, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Make a plan", Progress: ProgressCallbacks{
				OnPlanUpdated: func(event ProgressEvent) {
					plans++
					if len(event.Todos) != 1 || event.Todos[0].Status != status {
						t.Errorf("unexpected progress event: %+v", event)
					}
				},
			}})
			want := 4
			if status == "done" {
				want = 2
			}
			if err != nil || result.Text != fmt.Sprintf("Candidate %d", want) || calls != want || plans != 1 {
				t.Fatalf("result=%+v error=%v calls=%d plans=%d", result, err, calls, plans)
			}
			assertTodoHistory(t, s, session.ID, []string{result.Text})
		})
	}
}

func TestRuntimeKeepsPrefixAndEnvelopeStable(t *testing.T) {
	storage, session, dir := runtimeStore(t)
	memory := filepath.Join(dir, "MEMORY.md")
	if err := os.WriteFile(memory, []byte("Original memory"), 0600); err != nil {
		t.Fatal(err)
	}
	edit := readTool("test_memory_edit", func(ctx context.Context, _ json.RawMessage) (policy.ToolResult, error) {
		if tools.ScopeFromContext(ctx).SessionID != session.ID {
			t.Error("tool did not receive its session scope")
		}
		return policy.ToolResult{Text: "Memory edited"}, os.WriteFile(memory, []byte("Updated memory"), 0600)
	})
	catalog := NewPackCatalog(PackCatalogOptions{
		Store: storage, Always: map[string]Pack{"test": {Tools: []policy.Tool{edit}}},
	})
	var prefix, envelope string
	calls := 0
	opts := EngineOptions{Store: storage, Packs: catalog, MemoryPath: memory, Prompt: PromptSnapshot{MemoryPreload: true}}
	opts.Client = modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
		calls++
		content := req.Messages[1].Content
		if calls == 1 {
			prefix, envelope = req.Messages[0].Content, content
			if !strings.Contains(prefix, "Original memory") || !strings.Contains(envelope, "<room_context") {
				t.Fatalf("missing static or envelope context: %+v", req.Messages)
			}
			return toolCalls(modelCall("edit", edit.Name(), "{}")), nil
		}
		if req.Messages[0].Content != prefix || content != envelope {
			t.Fatal("cached prefix or saved envelope changed")
		}
		if calls == 2 {
			return toolCalls(modelCall("edit-again", edit.Name(), "{}")), nil
		}
		response := finalText("Finished")
		response.Usage = llm.Usage{PromptTokens: 600, CompletionTokens: 2, CacheReported: true, CacheReadReported: true, CachedPromptTokens: 300, CacheObservedPromptTokens: 600}
		return response, nil
	})
	e := newTestEngine(t, opts)
	req := TurnRequest{
		SessionID: session.ID, Text: "Keep this envelope", Context: TurnContext{
			StartedAt: time.Unix(100, 0).UTC(), RoomLog: []RoomContextEntry{{SenderName: "Reader", Body: "Previous message"}},
		},
	}
	if _, err := e.RunTurn(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if ratio, reported, last := e.UsageStats(); ratio != 0.5 || !reported || last != 600 {
		t.Fatalf("unexpected usage stats: %f %t %d", ratio, reported, last)
	}
	restarted := newTestEngine(t, opts)
	if _, err := restarted.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Next turn"}); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeToolOutputBudgetsAndVision(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	page := strings.Repeat("r", filePageBytes)
	raw := "exit_code: 7\nbeginning\n" + strings.Repeat("b", 30<<10) + "\nStandard error:\nending"
	work := t.TempDir()
	roots, err := tools.NewRootSet(tools.RootOptions{RW: []string{work}, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close()
	bash := tools.NewBash(sandbox.Config{Backend: "none"}, roots)
	image := readTool("mcp__test__image", func(context.Context, json.RawMessage) (policy.ToolResult, error) {
		return policy.ToolResult{Parts: []policy.ImagePart{{MIMEType: "image/png", Data: []byte("pixels")}}}, nil
	})
	catalog := NewPackCatalog(PackCatalogOptions{Store: storage, Always: map[string]Pack{"test": {
		Tools: []policy.Tool{textTool("file_read", page), bash, image},
	}}})
	var replies []llm.Message
	e := newTestEngine(t, EngineOptions{
		Store: storage, Packs: catalog, Policy: policy.Config{WorkDir: work, RW: []string{work}, Rules: []policy.Rule{{Tool: "bash", Command: "printf 'beginning\n'; head -c 30720 /dev/zero | tr '\\000' b; printf ending >&2; exit 7", Action: policy.Allow}, {Tool: image.Name(), Action: policy.Allow}}},
		Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
			if len(req.Messages) == 2 {
				return toolCalls(modelCall("read", "file_read", "{}"), modelCall("archive", "bash", `{"command":"printf 'beginning\n'; head -c 30720 /dev/zero | tr '\\000' b; printf ending >&2; exit 7"}`), modelCall("vision", image.Name(), "{}")), nil
			}
			for _, message := range req.Messages {
				if message.Role == "tool" {
					replies = append(replies, message)
				}
				for _, part := range message.Parts {
					if part.ImageURL != nil {
						t.Error("image reached a model with vision disabled")
					}
				}
			}
			return finalText("Done"), nil
		}),
	})
	if _, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Read and inspect"}); err != nil {
		t.Fatal(err)
	}
	if len(replies) != 3 || replies[0].Content != page || replies[2].Content != visionOffNotice {
		t.Fatalf("unexpected tool results: count=%d", len(replies))
	}
	preview := replies[1].Content
	ref := strings.TrimPrefix(attachmentPattern.FindString(preview), attachmentPrefix)
	if len(preview) > toolInlineBytes || !strings.Contains(preview, "exit_code: 7\nbeginning") || !strings.Contains(preview, "ending") || ref == "" {
		t.Fatalf("invalid archived output preview (%d bytes, ref %q)", len(preview), ref)
	}
	f, archived, err := storage.OpenStaged(t.Context(), session.ID, ref)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(data, []byte(raw)) || archived.Kind != "tool_output" || filepath.Base(filepath.Dir(archived.Path)) != "staged" {
		t.Fatalf("archive metadata=%+v bytes=%d error=%v", archived, len(data), err)
	}

	storage.SetStagedMaxBytes(1)
	failed := truncateResult(t.Context(), storage, session.ID, "bash", policy.ToolResult{Text: raw}, visionOffNotice)
	if len(failed.Text) > toolInlineBytes || !strings.Contains(failed.Text, "could not be archived: staging quota") || !strings.Contains(failed.Text, visionOffNotice) {
		t.Fatal("archive failure discarded the warning or exceeded the inline budget")
	}
	header := "eof=false total_bytes=40000 next_start_byte=20480\n"
	paged := truncateResult(t.Context(), storage, session.ID, "file_read", policy.ToolResult{Text: header + page})
	if paged.Text != header+page {
		t.Fatal("file page cursor or body changed")
	}
}

func TestVisionCountsDecodedBytesAndImages(t *testing.T) {
	g := newVisionGuard(true, 4, 6)
	image := policy.ImagePart{URL: "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("abcd"))}
	if data, _, notice := g.take(image); string(data) != "abcd" || notice != "" {
		t.Fatalf("valid data URI omitted: %q", notice)
	}
	if _, _, notice := g.take(image); !strings.Contains(notice, "limit exceeded") {
		t.Fatalf("expected total byte limit, got %q", notice)
	}
	g = newVisionGuard(true, 4, 100)
	image = policy.ImagePart{MIMEType: "image/png", Data: []byte{1}}
	for i := 0; i < maxTurnImages; i++ {
		if _, _, notice := g.take(image); notice != "" {
			t.Fatal(notice)
		}
	}
	if _, _, notice := g.take(image); !strings.Contains(notice, "limit exceeded") {
		t.Fatalf("expected image count limit, got %q", notice)
	}
}

func TestPruneHysteresisAndProtectedContent(t *testing.T) {
	ref := "att-example"
	entry := func(turn, kind, role, content, call string) historyRecord {
		return historyRecord{row: store.Message{TurnID: turn, Kind: kind}, msg: llm.Message{Role: role, Content: content, ToolCallID: call}}
	}
	image := entry("old", "resource", "user", "", "")
	image.row.Refs = []string{ref}
	image.msg.Parts = []llm.ContentPart{imageContent([]byte("image"), "image/png")}
	large := strings.Repeat("x", 70000) + " attachment:" + ref
	rows := []historyRecord{
		entry("old", "tool_result", "tool", large, "old-result"),
		entry("old", "tool_result", "tool", "File updated.", "receipt"),
		entry("old", "tool_result", "tool", large, "active-skill"),
		image,
		entry("new", "tool_result", "tool", large, "recent"),
	}
	exempt := map[string]bool{"active-skill": true}
	if got := pruneHistory(rows, 71000, 100000, 1, exempt); got.reclaimed != 0 {
		t.Fatal("pruned below the preflight threshold")
	}
	small := slices.Clone(rows)
	small[0].msg.Content = strings.Repeat("x", 6000)
	if got := pruneHistory(small, 72000, 100000, 1, exempt); got.reclaimed != 0 {
		t.Fatal("pruned below the minimum savings threshold")
	}
	if got := pruneHistory(small, 85000, 100000, 1, exempt); got.reclaimed == 0 {
		t.Fatal("hard limit did not permit a smaller prune")
	}
	got := pruneHistory(rows, 75000, 100000, 1, exempt)
	if got.reclaimed < 15000 || !slices.Equal(got.refs, []string{"attachment:" + ref}) {
		t.Fatalf("reclaimed=%d refs=%v", got.reclaimed, got.refs)
	}
	if !strings.Contains(got.history[0].msg.Content, "[Tool output pruned") ||
		!strings.Contains(got.history[3].msg.Parts[0].Text, "[Image pruned; ref: attachment:"+ref) {
		t.Fatal("large output or old image was not replaced by a stub")
	}
	for _, i := range []int{1, 2, 4} {
		if got.history[i].msg.Content != rows[i].msg.Content {
			t.Fatalf("protected content %d changed", i)
		}
	}
	for i := range rows {
		if rows[i].msg.Role != got.history[i].msg.Role {
			t.Fatalf("role changed on history row %d", i)
		}
	}
	if rows[3].msg.Parts[0].ImageURL == nil {
		t.Fatal("pruning mutated the original image")
	}
}

func insertHistory(t *testing.T, storage *store.Store, session string, records ...historyRecord) {
	t.Helper()
	for _, record := range records {
		row, err := record.encode()
		if err != nil {
			t.Fatal(err)
		}
		row.SessionID = session
		if _, err := storage.AppendMessage(t.Context(), row); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSummaryHotPacksSignaturesAndUndo(t *testing.T) {
	for _, name := range []string{"summary", "offline", "length", "over_budget"} {
		failSummary := name != "summary"
		t.Run(name, func(t *testing.T) {
			storage, session, _ := runtimeStore(t)
			catalog := NewPackCatalog(PackCatalogOptions{Store: storage, MaxOpenPacks: 2, OnDemand: map[string]Pack{
				"cold": {}, "hot": {},
			}})
			for _, name := range []string{"cold", "hot"} {
				if _, err := catalog.OpenPack(t.Context(), session.ID, name); err != nil {
					t.Fatal(err)
				}
			}
			summary := "## User Intent & Constraints\nKeep the report factual.\n## Established Context\nReport started.\n## Active References\nNone.\n## Open Loops\nReview the report."
			summaryCalls := 0
			e := newTestEngine(t, EngineOptions{Store: storage, Packs: catalog, Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
				return finalText("Done"), nil
			}), SummaryClient: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
				summaryCalls++
				if len(req.Messages) != 2 || req.Messages[0].Content != BuildCompactionPrompt() || req.MaxTokens != 1024 ||
					!strings.Contains(req.Messages[1].Content, "previous summary text") ||
					!strings.Contains(req.Messages[1].Content, "source-one") ||
					strings.Contains(req.Messages[1].Content, "source-two") {
					t.Fatalf("unexpected summary request: %+v", req)
				}
				switch name {
				case "offline":
					return nil, errors.New("summary service offline")
				case "length":
					short := finalText("Incomplete")
					short.FinishReason = "length"
					return short, nil
				}
				return finalText(summary), nil
			})})
			old := historyRecord{row: store.Message{Kind: "summary", TurnID: "legacy-summary"}, msg: llm.Message{Role: "user", Content: "previous summary text"}}
			call := modelCall("latest", "lookup", "{}")
			call.ExtraContent = &llm.ToolCallExtraContent{Google: &llm.ToolCallGoogleExtra{ThoughtSignature: "provider-signature"}}
			insertHistory(t, storage, session.ID, old)
			for i, turn := range []string{"one", "two", "three", "four"} {
				insertHistory(t, storage, session.ID, historyRecord{
					row: store.Message{TurnID: turn, Kind: "user_input"}, msg: llm.Message{Role: "user", Content: "source-" + turn},
				})
				assistant := historyRecord{row: store.Message{TurnID: turn, Kind: "assistant"}, msg: llm.Message{Role: "assistant", Content: "answer-" + turn}}
				if i == 0 {
					assistant.UsedPacks = []string{"cold"}
					if name == "over_budget" {
						assistant.msg.Content += strings.Repeat("x", e.contextWindow*5)
					}
				}
				if i == 3 {
					assistant.UsedPacks = []string{"hot"}
					assistant.msg.ToolCalls = []llm.ToolCall{call}
				}
				insertHistory(t, storage, session.ID, assistant)
				if i == 3 {
					insertHistory(t, storage, session.ID, historyRecord{
						row: store.Message{TurnID: turn, Kind: "tool_result"}, msg: llm.Message{Role: "tool", ToolCallID: "latest", Content: "lookup result"},
					})
				}
			}
			text, err := e.SummarizeNow(t.Context(), session.ID)
			wantCalls := 1
			if name == "over_budget" {
				wantCalls = 0
			}
			if err != nil || text == "" || summaryCalls != wantCalls {
				t.Fatalf("summarize output=%q error=%v calls=%d", text, err, summaryCalls)
			}
			if !failSummary && text != summary {
				t.Fatal("summary text changed")
			}
			if opened, err := catalog.sessionPacks(t.Context(), session.ID); err != nil || !slices.Equal(opened, []string{"hot"}) {
				t.Fatalf("opened=%v error=%v", opened, err)
			}
			history, err := e.loadHistory(t.Context(), session.ID)
			if err != nil {
				t.Fatal(err)
			}
			projected := projectedHistory(history)
			if len(projected) < 2 || projected[len(projected)-2].ToolCalls[0].ExtraContent.Google.ThoughtSignature != "provider-signature" ||
				projected[len(projected)-1].ToolCallID != "latest" {
				t.Fatal("compaction broke the retained tool group")
			}
			encoded, _ := json.Marshal(projected)
			if failSummary && (!strings.Contains(text, "retryable=") || !strings.Contains(string(encoded), "[Compaction fallback:") || !strings.Contains(string(encoded), "answer-one")) {
				t.Fatal("fallback omitted excerpts")
			}
			if !failSummary && strings.Contains(string(encoded), "source-one") {
				t.Fatal("overflow remained in the model prompt")
			}
			var users, summaries int
			for _, record := range history {
				switch record.row.Kind {
				case "summary":
					summaries++
				case "user_input":
					users++
				}
			}
			if users != 4 || summaries != 1 {
				t.Fatalf("user inputs=%d summaries=%d", users, summaries)
			}
			if removed, err := e.UndoLastTurn(t.Context(), session.ID); err != nil || removed != 3 {
				t.Fatalf("undo removed=%d error=%v", removed, err)
			}
			history, err = e.loadHistory(t.Context(), session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(history, func(r historyRecord) bool { return r.row.TurnID == "four" }) ||
				!slices.ContainsFunc(history, func(r historyRecord) bool { return r.row.Kind == "summary" }) {
				t.Fatal("undo targeted the wrong history")
			}
		})
	}
}

func TestOpenPackSkillRequiresSuggestionsAndLimit(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	body := "# Inspect a report\n" + strings.Repeat("Follow the report checklist.\n", 500)
	opens := 0
	catalog := NewPackCatalog(PackCatalogOptions{
		Store: storage, MaxOpenPacks: 1,
		OnDemand: map[string]Pack{
			"reports": {Description: "Look up reports.", Open: func(context.Context) ([]policy.Tool, error) {
				opens++
				return []policy.Tool{textTool("report_lookup", "Report found")}, nil
			}},
			"browser": {},
		},
		Skills:    map[string]config.Skill{"inspect": {Body: body, Description: "Inspect a report.", Requires: []string{"reports"}}},
		Workflows: map[string]config.WorkflowMeta{"digest": {Filename: "digest.star", Description: "Build a digest."}},
	})
	if entries := catalog.BuildPackIndex(); len(entries) != 4 {
		t.Fatalf("pack index: %+v", entries)
	}
	if _, err := catalog.OpenPack(t.Context(), session.ID, "repots"); err == nil || !strings.Contains(err.Error(), "reports") {
		t.Fatalf("unexpected typo response: %v", err)
	}
	workflow, err := catalog.OpenPack(t.Context(), session.ID, "workflow:digest")
	if err != nil || !strings.Contains(workflow.Result.Text, "digest.star") {
		t.Fatalf("unexpected workflow response: %+v, %v", workflow, err)
	}
	calls := 0
	e := newTestEngine(t, EngineOptions{Store: storage, Packs: catalog, Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
		calls++
		switch calls {
		case 1:
			if slices.Contains(toolNames(req), "report_lookup") {
				t.Fatal("lazy pack was offered before open_pack")
			}
			return toolCalls(modelCall("skill", "open_pack", `{"name":"skill:inspect"}`)), nil
		case 2:
			if !slices.Contains(toolNames(req), "report_lookup") || req.Messages[len(req.Messages)-1].Content != body {
				t.Fatal("required tools or the complete skill body were missing")
			}
			return toolCalls(modelCall("over-limit", "open_pack", `{"name":"browser"}`)), nil
		default:
			result := req.Messages[len(req.Messages)-1].Content
			if !strings.Contains(result, `"category":"limit_exceeded"`) || !strings.Contains(result, "open pack limit") {
				t.Fatalf("unexpected pack limit response: %s", result)
			}
			return finalText("Report inspected"), nil
		}
	})})
	if _, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Inspect the report"}); err != nil {
		t.Fatal(err)
	}
	if opened, err := catalog.sessionPacks(t.Context(), session.ID); err != nil || !slices.Equal(opened, []string{"reports"}) || opens != 1 {
		t.Fatalf("opened=%v opens=%d error=%v", opened, opens, err)
	}
}

func TestRunHandleOrderingAndCancellation(t *testing.T) {
	h, claimed := Claim(t.Context(), "ordered-session")
	if !claimed {
		t.Fatal("session claim failed")
	}
	defer h.Close()
	if existing, claimed := Claim(t.Context(), "ordered-session"); existing != h || claimed {
		t.Fatal("second claimant acquired an active session")
	}
	firstStarted, releaseFirst, firstDone := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
	go func() {
		firstDone <- h.Prepare(func(context.Context) SteeringInput {
			close(firstStarted)
			<-releaseFirst
			return SteeringInput{Text: "first"}
		})
	}()
	<-firstStarted
	if !h.Prepare(func(context.Context) SteeringInput { return SteeringInput{Text: "second"} }) || h.TryFinish() {
		t.Fatal("admission ignored a reserved slot")
	}
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if got := h.Drain(short); len(got) != 0 {
		t.Fatalf("drain overtook the first reservation: %+v", got)
	}
	close(releaseFirst)
	if !<-firstDone {
		t.Fatal("first input was rejected")
	}
	got := h.Drain(t.Context())
	if len(got) != 2 || got[0].Text != "first" || got[1].Text != "second" || !h.TryFinish() ||
		h.Prepare(func(context.Context) SteeringInput { return SteeringInput{Text: "late"} }) {
		t.Fatalf("unexpected inbox ordering or seal: %+v", got)
	}

	blocked, claimed := Claim(t.Context(), "canceled-session")
	if !claimed {
		t.Fatal("cancellation session claim failed")
	}
	defer blocked.Close()
	started, release, prepared := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
	defer close(release)
	go func() {
		prepared <- blocked.Prepare(func(context.Context) SteeringInput {
			close(started)
			<-release
			return SteeringInput{Text: "canceled"}
		})
	}()
	<-started
	drained := make(chan []SteeringInput, 1)
	go func() { drained <- blocked.Drain(t.Context()) }()
	if !Stop("canceled-session") {
		t.Fatal("stop did not find the active run")
	}
	select {
	case got := <-drained:
		if len(got) != 0 {
			t.Fatalf("canceled input was returned: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("drain waited for canceled preparation")
	}
	// Retaining the canceled handle until Close prevents overlapping persistence.
	if _, claimed := Claim(t.Context(), "canceled-session"); claimed {
		t.Fatal("canceled session was reclaimed before close")
	}
	blocked.Close()
	if Stop("canceled-session") {
		t.Fatal("closed run was still registered")
	}
}

func TestRunHandleReleasesFailedReservation(t *testing.T) {
	h, claimed := Claim(t.Context(), "failed-preparation")
	if !claimed {
		t.Fatal("claim failed")
	}
	defer h.Close()
	func() {
		defer func() { recover() }()
		h.Prepare(func(context.Context) SteeringInput { panic("staging failed") })
	}()
	if !h.TryFinish() {
		t.Fatal("failed preparation left an inbox slot reserved")
	}
}

func TestRuntimeConsumesSteeringBeforeFinishing(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	var e *Engine
	calls := 0
	e = newTestEngine(t, EngineOptions{Store: storage, Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
		calls++
		if calls == 1 {
			if !e.PrepareSteering(session.ID, func(context.Context) SteeringInput {
				return SteeringInput{Text: "Please include the date.", EventID: "follow-up"}
			}) {
				t.Fatal("follow-up was rejected during the run")
			}
			return finalText("First answer"), nil
		}
		if req.Messages[len(req.Messages)-1].Content != "Please include the date." {
			t.Fatalf("steering missing from next request: %+v", req.Messages)
		}
		return finalText("Updated answer"), nil
	})})
	result, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Prepare a report"})
	if err != nil || result.Text != "Updated answer" || calls != 2 {
		t.Fatalf("result=%+v error=%v calls=%d", result, err, calls)
	}
	if removed, err := e.UndoLastTurn(t.Context(), session.ID); removed != 4 || err != nil {
		t.Fatalf("steering was not part of the original turn: removed=%d error=%v", removed, err)
	}
}

func TestSubAgentPromptAuthorizationAndDepth(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	catalog := NewPackCatalog(PackCatalogOptions{Store: storage, Always: map[string]Pack{"base": {
		Tools: []policy.Tool{textTool("lookup", "Found it"), textTool("write", "Unexpected write")},
	}}})
	calls := 0
	e := newTestEngine(t, EngineOptions{
		Store: storage, Packs: catalog, Config: config.Config{Limits: config.LimitsConfig{MaxDelegateDepth: 1}},
		Prompt: sampleSnapshot(),
		Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
			calls++
			prefix := req.Messages[0].Content
			if prefix != BuildSubAgentSystemPrompt("Repository context", []string{"lookup"}) || !slices.Equal(toolNames(req), []string{"lookup"}) {
				t.Fatalf("unexpected sub-agent prompt or tools: %s %v", prefix, toolNames(req))
			}
			if calls == 1 {
				return toolCalls(modelCall("denied", "write", "{}"), modelCall("allowed", "lookup", "{}")), nil
			}
			if !strings.Contains(req.Messages[3].Content, "unavailable") || req.Messages[4].Content != "Found it" {
				t.Fatalf("unexpected child tool replies: %+v", req.Messages)
			}
			return finalText("Child completed"), nil
		}),
	})
	request := SubAgentRequest{
		SessionID: session.ID, Task: "Find the report", TaskContext: "Repository context",
		ParentTools: []string{"lookup"}, AllowedTools: []string{"lookup", "write"},
	}
	if text, err := e.RunSubAgent(t.Context(), request); err != nil || text != "Child completed" {
		t.Fatalf("sub-agent text=%q error=%v", text, err)
	}
	request.Depth = 2
	if _, err := e.RunSubAgent(t.Context(), request); !errors.Is(err, ErrDelegateDepth) || calls != 2 {
		t.Fatalf("depth cap failed: error=%v calls=%d", err, calls)
	}
	if history, err := storage.ListMessages(t.Context(), session.ID); err != nil || len(history) != 0 {
		t.Fatalf("child persisted private history: %+v %v", history, err)
	}
}

func TestRuntimeParallelReadsJoinBeforeMutation(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	var mu sync.Mutex
	running, peak := 0, 0
	mutated := false
	started, release := make(chan struct{}, 2), make(chan struct{})
	read := readTool("read", func(ctx context.Context, _ json.RawMessage) (policy.ToolResult, error) {
		mu.Lock()
		running++
		peak = max(peak, running)
		mu.Unlock()
		started <- struct{}{}
		select {
		case <-ctx.Done():
			return policy.ToolResult{}, ctx.Err()
		case <-release:
		}
		mu.Lock()
		running--
		mu.Unlock()
		return policy.ToolResult{Text: "Read"}, nil
	})
	write := testTool{name: "mutate", run: func(context.Context, json.RawMessage) (policy.ToolResult, error) {
		mu.Lock()
		defer mu.Unlock()
		if running != 0 {
			t.Error("mutation overlapped a read-only batch")
		}
		mutated = true
		return policy.ToolResult{Text: "Wrote"}, nil
	}}
	catalog := NewPackCatalog(PackCatalogOptions{Store: storage, Always: map[string]Pack{"test": {Tools: []policy.Tool{read, write}}}})
	e := newTestEngine(t, EngineOptions{
		Store: storage, Packs: catalog, Policy: policy.Config{Rules: []policy.Rule{{Tool: "mutate", Action: policy.Allow}}},
		Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
			if len(req.Messages) == 2 {
				return toolCalls(modelCall("first", "read", "{}"), modelCall("second", "read", "{}"), modelCall("third", "mutate", "{}")), nil
			}
			return finalText("Done"), nil
		}),
	})
	completed := make(chan error, 1)
	go func() {
		_, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Read then write"})
		completed <- err
	}()
	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			close(release)
			t.Fatal("read tools did not run in parallel")
		}
	}
	close(release)
	if err := <-completed; err != nil || peak != 2 || !mutated {
		t.Fatalf("parallel run: error=%v peak=%d mutated=%t", err, peak, mutated)
	}
}

func TestRuntimePreflightCompactsBeforeCallingMainModel(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	insertHistory(t, storage, session.ID, historyRecord{
		row: store.Message{TurnID: "earlier", Kind: "user_input"},
		msg: llm.Message{Role: "user", Content: "Earlier work " + strings.Repeat("x", 40000)},
	})
	summaryCalled := false
	e := newTestEngine(t, EngineOptions{
		Store: storage, Config: config.Config{LLM: config.LLMConfig{ContextWindow: 12000, MaxTokens: 512}},
		SummaryClient: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
			summaryCalled = true
			if !strings.Contains(req.Messages[1].Content, "Earlier work") || strings.Contains(req.Messages[1].Content, "Current question") {
				t.Fatal("summary included retained history or omitted overflow")
			}
			return finalText("Earlier work was summarized."), nil
		}),
		Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
			if !summaryCalled || !strings.Contains(req.Messages[1].Content, "[Conversation summary]") ||
				!strings.Contains(req.Messages[2].Content, "Current question") {
				t.Fatalf("main model saw uncompacted history: %d messages", len(req.Messages))
			}
			return finalText("Current answer"), nil
		}),
	})
	if _, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Current question"}); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeStopsAfterThreeIdenticalFailures(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	tool := readTool("missing", func(context.Context, json.RawMessage) (policy.ToolResult, error) {
		return policy.ToolResult{}, errors.New("resource missing")
	})
	catalog := NewPackCatalog(PackCatalogOptions{Store: storage, Always: map[string]Pack{"test": {Tools: []policy.Tool{tool}}}})
	e := newTestEngine(t, EngineOptions{Store: storage, Packs: catalog, Client: modelFunc(func(context.Context, llm.ChatRequest) (*llm.Response, error) {
		return toolCalls(modelCall("problem", "missing", "{}")), nil
	})})
	result, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Find resource"})
	if !errors.Is(err, ErrRepeatedTool) || result.Iterations != 3 {
		t.Fatalf("result=%+v error=%v", result, err)
	}
}

func TestDelegatedApprovalKeepsParentScopeAndCancels(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	approver := "@owner:example.org"
	approvals := policy.NewApprovalManager([]string{approver})
	waiting := make(chan policy.ApprovalRequest, 1)
	write := testTool{name: "confirm_change", run: func(context.Context, json.RawMessage) (policy.ToolResult, error) {
		t.Error("canceled approval executed a write")
		return policy.ToolResult{}, nil
	}}
	catalog := NewPackCatalog(PackCatalogOptions{Store: storage, Always: map[string]Pack{
		"delegate": {}, "test": {Tools: []policy.Tool{write}},
	}})
	e := newTestEngine(t, EngineOptions{
		Store: storage, Packs: catalog,
		Policy: policy.Config{
			Rules:     []policy.Rule{{Tool: "delegate", Action: policy.Allow}},
			Approvals: approvals,
			SendApproval: func(_ context.Context, req policy.ApprovalRequest) (string, error) {
				waiting <- req
				return "$approval", nil
			},
		},
		Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
			if strings.HasPrefix(req.Messages[0].Content, "You are a delegated sub-agent") {
				return toolCalls(modelCall("child-write", write.Name(), "{}")), nil
			}
			return toolCalls(modelCall("parent-delegate", "delegate", `{"task":"Change the report","allowed_packs":["test"]}`)), nil
		}),
	})
	finished := make(chan error, 1)
	go func() {
		_, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Delegate the change", ApproverID: approver})
		finished <- err
	}()
	select {
	case request := <-waiting:
		if request.Tool != write.Name() || request.RoomID != session.RoomID || request.SessionID != session.ID || request.ApproverID != approver {
			t.Errorf("approval lost parent scope: %+v", request)
		}
	case <-time.After(time.Second):
		t.Error("child did not request approval")
	}
	if !e.Stop(session.ID) {
		t.Error("parent run was not active")
	}
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stopping parent did not cancel child: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("child approval did not unblock on cancellation")
	}
}

func TestGeminiEnvelopeTextSurvivesDynamicTailCoalescing(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	if err := storage.UpdateContextMD(t.Context(), session.ID, "Context note"); err != nil {
		t.Fatal(err)
	}
	var first string
	catalog := NewPackCatalog(PackCatalogOptions{
		Store: storage, Always: map[string]Pack{"test": {Tools: []policy.Tool{textTool("test_read", "Receipt")}}},
	})
	e := newTestEngine(t, EngineOptions{
		Store: storage, Packs: catalog, Config: config.Config{LLM: config.LLMConfig{Provider: "gemini"}},
		Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
			wire := llm.SanitizeForGemini(req.Messages)
			if len(wire[1].Parts) == 0 {
				t.Fatalf("turn envelope has no dedicated text part: %+v", wire[1])
			}
			envelope := wire[1].Parts[0].Text
			if first == "" {
				first = envelope
				if len(wire[1].Parts) != 2 || !strings.Contains(wire[1].Parts[1].Text, "Context note") {
					t.Fatal("dynamic tail was not represented as a separate text part")
				}
				return toolCalls(modelCall("one", "test_read", "{}")), nil
			}
			if first != envelope {
				t.Fatal("Gemini coalescing changed the original user envelope")
			}
			return finalText("Done"), nil
		}),
	})
	if _, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Inspect the report"}); err != nil {
		t.Fatal(err)
	}
}

func TestCompactionLinksRetainedArchiveReferences(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	stage := func(text string) store.StagedFile {
		t.Helper()
		file, err := storage.StageStream(t.Context(), session.ID, "tool_output", "output.txt", "text/plain", strings.NewReader(text), int64(len(text)))
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	keep, discard := stage("Keep this archive"), stage("Discard this archive")
	insertHistory(t, storage, session.ID,
		historyRecord{row: store.Message{TurnID: "old", Kind: "user_input"}, msg: llm.Message{Role: "user", Content: "Earlier work"}},
		historyRecord{row: store.Message{TurnID: "old", Kind: "tool_result", Refs: []string{keep.Ref, discard.Ref}}, msg: llm.Message{Role: "tool", Content: "Old output"}},
		historyRecord{row: store.Message{TurnID: "new", Kind: "user_input"}, msg: llm.Message{Role: "user", Content: "Current work"}},
		historyRecord{row: store.Message{TurnID: "new", Kind: "assistant"}, msg: llm.Message{Role: "assistant", Content: "Inspect attachment:" + keep.Ref}},
	)
	e := newTestEngine(t, EngineOptions{
		Store: storage, Client: modelFunc(func(context.Context, llm.ChatRequest) (*llm.Response, error) {
			return finalText("Done"), nil
		}),
	})
	if _, err := e.SummarizeNow(t.Context(), session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.GC(t.Context(), -1, 0); err != nil {
		t.Fatal(err)
	}
	file, _, err := storage.OpenStaged(t.Context(), session.ID, keep.Ref)
	if err != nil {
		t.Fatalf("referenced archive was reclaimed: %v", err)
	}
	file.Close()
	if _, err := os.Stat(discard.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreferenced archive still exists: %v", err)
	}
}

func TestAppendOnlyHysteresis(t *testing.T) {
	state := runState{engine: &Engine{contextWindow: 10000}}
	if changed, err := state.compactPrompt(t.Context(), 8000); changed || err != nil {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
}

func TestSingleTurnCompactionProtectsLatestExchange(t *testing.T) {
	call := func(id string) llm.Message {
		return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id}}}
	}
	history := []historyRecord{
		{row: store.Message{TurnID: "active", Kind: "user_input"}, msg: llm.Message{Role: "user", Content: "input"}},
		{row: store.Message{TurnID: "active"}, msg: call("older")},
		{row: store.Message{TurnID: "active"}, msg: llm.Message{Role: "tool", ToolCallID: "older", Content: "earlier diagnostic"}},
		{row: store.Message{TurnID: "active"}, msg: call("latest")},
		{row: store.Message{TurnID: "active"}, msg: llm.Message{Role: "tool", ToolCallID: "latest", Content: strings.Repeat("x", 12000)}},
	}
	if pruned := pruneHistory(history, 950, 1000, 3, nil); pruned.reclaimed != 0 {
		t.Fatal("active turn was pruned")
	}
	split := splitForCompaction(history, 950, 1000, 3, "active", true)
	if len(split.overflow) != 2 || split.overflow[1].msg.ToolCallID != "older" || len(split.retained) != 3 ||
		split.retained[0].row.Kind != "user_input" || split.retained[2].msg.ToolCallID != "latest" {
		t.Fatal("compaction split the active exchange")
	}
	if !strings.Contains(fallbackSummary(split), "earlier diagnostic") {
		t.Fatal("fallback lost the completed exchange")
	}
}

func TestTruncationWithLongNoticeArchivesOutput(t *testing.T) {
	db, session, _ := runtimeStore(t)
	output := "exit_code: 7\n" + strings.Repeat("stdout\n", 2000) + "stderr"
	result := truncateResult(t.Context(), db, session.ID, "bash", policy.ToolResult{Text: output}, strings.Repeat("n", toolInlineBytes+1))
	if len(result.Resources) != 1 {
		t.Fatalf("archive missing: %v", result.Resources)
	}
	file, _, err := db.OpenStaged(t.Context(), session.ID, strings.TrimPrefix(result.Resources[0], attachmentPrefix))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil || string(data) != output {
		t.Fatalf("archive differs: %v", err)
	}
}

func TestEngineClaimsAreIndependent(t *testing.T) {
	var first, second Engine
	a, claimed := first.Claim(t.Context(), "shared")
	if !claimed {
		t.Fatal("first engine could not claim session")
	}
	defer a.Close()
	b, claimed := second.Claim(t.Context(), "shared")
	if !claimed {
		t.Fatal("second engine could not claim session")
	}
	defer b.Close()
	if !first.Stop("shared") || a.Context().Err() == nil || b.Context().Err() != nil {
		t.Fatal("stopping the first engine affected the wrong run")
	}
}

func TestDelegatesRunTogetherWithoutSpendingParentIterations(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	catalog := NewPackCatalog(PackCatalogOptions{Store: storage, Always: map[string]Pack{"delegate": {}}})
	arrived := make(chan struct{}, 2)
	proceed := make(chan struct{})
	go func() {
		for range 2 {
			select {
			case <-arrived:
			case <-t.Context().Done():
				return
			}
		}
		close(proceed)
	}()
	engine := newTestEngine(t, EngineOptions{Store: storage, Packs: catalog,
		Config: config.Config{Limits: config.LimitsConfig{MaxIterations: 2}},
		Policy: policy.Config{Rules: []policy.Rule{{Tool: "delegate", Action: policy.Allow}}},
		Client: modelFunc(func(ctx context.Context, req llm.ChatRequest) (*llm.Response, error) {
			if strings.HasPrefix(req.Messages[0].Content, "You are a delegated sub-agent") {
				arrived <- struct{}{}
				select {
				case <-proceed:
					return finalText("child done"), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			if req.Messages[len(req.Messages)-1].Role == "tool" {
				for _, msg := range req.Messages[len(req.Messages)-2:] {
					if msg.Content != "child done" {
						t.Errorf("unexpected delegate result %q", msg.Content)
					}
				}
				return finalText("parent done"), nil
			}
			return toolCalls(modelCall("one", "delegate", `{"task":"One"}`), modelCall("two", "delegate", `{"task":"Two"}`)), nil
		}),
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result, err := engine.RunTurn(ctx, TurnRequest{SessionID: session.ID, Text: "Delegate twice"})
	if err != nil || result.Text != "parent done" || result.Iterations != 2 {
		t.Fatalf("result=%+v, err=%v", result, err)
	}
}

func TestWorkflowToolRespectsCallerActiveTools(t *testing.T) {
	var engine Engine
	ctx := context.WithValue(t.Context(), toolContextKey{}, &toolContext{run: &runState{}, active: map[string]mountedTool{}})
	_, err := engine.DispatchWorkflowTool(ctx, policy.DispatchRequest{}, "file_read", "{}")
	var envelope *policy.ErrorEnvelope
	if !errors.As(err, &envelope) || envelope.Category != policy.PermissionDenied {
		t.Fatalf("error=%v", err)
	}
}

func TestTerminalDoesNotDuplicateAssistant(t *testing.T) {
	run := runState{history: []historyRecord{{msg: llm.Message{Role: "assistant", Content: "Already persisted"}}}}
	if err := run.saveTerminal(t.Context(), "", ErrTruncated); !errors.Is(err, ErrTruncated) || len(run.history) != 1 {
		t.Fatalf("history=%+v, err=%v", run.history, err)
	}
}

func TestPackCatalogDefaultsAndWorkflowNames(t *testing.T) {
	storage, session, _ := runtimeStore(t)
	catalog := NewPackCatalog(PackCatalogOptions{Store: storage,
		Always: map[string]Pack{"base": {}}, OnDemand: map[string]Pack{"one": {}, "two": {}, "three": {}},
		Workflows: map[string]config.WorkflowMeta{"report": {}},
	})
	for name, want := range map[string]string{"base": "already active", "report": "report.star", "workflow:report": "report.star", "one": "Opened", "two": "Opened"} {
		got, err := catalog.OpenPack(t.Context(), session.ID, name)
		if err != nil || !strings.Contains(got.Result.Text, want) {
			t.Fatalf("open %q = %+v, %v", name, got, err)
		}
	}
	_, err := catalog.OpenPack(t.Context(), session.ID, "three")
	var envelope *policy.ErrorEnvelope
	if !errors.As(err, &envelope) || envelope.Category != "limit_exceeded" {
		t.Fatalf("third pack error=%v", err)
	}
}
