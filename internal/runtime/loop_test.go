package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"ageage/internal/config"
	"ageage/internal/llm"
	"ageage/internal/policy"
	"ageage/internal/store"
)

func assertTodoHistory(t *testing.T, db *store.Store, sessionID string, want []string) {
	t.Helper()
	rows, err := db.ListMessages(t.Context(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	history, err := readHistory(rows)
	if err != nil {
		t.Fatal(err)
	}
	var replies []string
	for _, record := range history {
		if strings.Contains(record.row.PayloadJSON, todoReminder) || strings.Contains(record.row.PayloadJSON, "<todos>") {
			t.Fatalf("request-only todo state persisted: %+v", record.row)
		}
		if record.msg.Role == "assistant" && len(record.msg.ToolCalls) == 0 {
			replies = append(replies, messageText(record.msg))
		}
	}
	if !slices.Equal(replies, want) {
		t.Fatalf("persisted replies %q, want %q", replies, want)
	}
}

func lookupPack(db *store.Store) *PackCatalog {
	return NewPackCatalog(PackCatalogOptions{Store: db, Always: map[string]Pack{
		"test": {Tools: []policy.Tool{textTool("lookup", "Found it")}},
	}})
}

func pendingPlanResponse() *llm.Response {
	return toolCalls(modelCall("plan", "update_todos", `{"items":[{"task":"Write report","status":"pending"}]}`))
}

func TestRuntimeTodoFollowUpFailureSavesCandidate(t *testing.T) {
	networkError := errors.New("model connection failed")
	for _, tc := range []struct {
		name  string
		want  error
		calls int
	}{
		{"network", networkError, 4},
		{"budget admission", ErrRunTokens, 3},
		{"over-budget tool response", ErrRunTokens, 4},
		{"cancellation", context.Canceled, 4},
		{"canceled with response", context.Canceled, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, session, _ := runtimeStore(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls, thinking, toolStarts := 0, 0, 0
			e := newTestEngine(t, EngineOptions{Store: db, Packs: lookupPack(db),
				Config: config.Config{Limits: config.LimitsConfig{MaxRunTokens: 10000}},
				Client: modelFunc(func(ctx context.Context, req llm.ChatRequest) (*llm.Response, error) {
					calls++
					switch calls {
					case 1:
						resp := pendingPlanResponse()
						resp.Usage = llm.Usage{PromptTokens: 500, CompletionTokens: 100}
						return resp, nil
					case 2:
						resp := toolCalls(modelCall("lookup", "lookup", "{}"))
						resp.Usage = llm.Usage{PromptTokens: 500, CompletionTokens: 100}
						return resp, nil
					case 3:
						resp := finalText("Keep this candidate")
						if tc.calls == 3 {
							resp.Usage = llm.Usage{PromptTokens: 8500, CompletionTokens: 290}
						}
						return resp, nil
					default:
						if !strings.Contains(req.Messages[len(req.Messages)-1].Content, todoReminder) {
							t.Fatal("follow-up request omitted the reminder")
						}
						assertTodoHistory(t, db, session.ID, nil)
						switch tc.name {
						case "over-budget tool response":
							resp := pendingPlanResponse()
							resp.Usage = llm.Usage{PromptTokens: 10000, CompletionTokens: 1}
							return resp, nil
						case "cancellation":
							cancel()
							return nil, ctx.Err()
						case "canceled with response":
							cancel()
							return finalText("Canceled answer"), nil
						default:
							return nil, networkError
						}
					}
				})})
			result, err := e.RunTurn(ctx, TurnRequest{SessionID: session.ID, Text: "Write a report", Progress: ProgressCallbacks{
				OnPhase: func(event ProgressEvent) {
					if event.Label == "Thinking" {
						thinking++
					}
				},
				OnToolStart: func(ProgressEvent) { toolStarts++ },
			}})
			if !errors.Is(err, tc.want) || calls != tc.calls || result.Iterations != calls || thinking != 0 || toolStarts != 2 {
				t.Fatalf("result=%+v error=%v calls=%d thinking=%d tool starts=%d", result, err, calls, thinking, toolStarts)
			}
			assertTodoHistory(t, db, session.ID, []string{"Keep this candidate"})
		})
	}
}

func TestRuntimeTodoSteeringTakesPriority(t *testing.T) {
	db, session, _ := runtimeStore(t)
	var e *Engine
	calls := 0
	reserved := make(chan struct{})
	release := make(chan struct{})
	prepared := make(chan bool, 1)
	e = newTestEngine(t, EngineOptions{Store: db, Packs: lookupPack(db),
		Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
			calls++
			switch calls {
			case 1:
				return pendingPlanResponse(), nil
			case 2:
				return toolCalls(modelCall("lookup", "lookup", "{}")), nil
			case 3:
				go func() {
					prepared <- e.PrepareSteering(session.ID, func(ctx context.Context) SteeringInput {
						close(reserved)
						select {
						case <-release:
						case <-ctx.Done():
						}
						return SteeringInput{Text: "Please add the date.", EventID: "follow-up"}
					})
				}()
				select {
				case <-reserved:
				case <-t.Context().Done():
					t.Fatal("steering reservation was not made")
				}
				return finalText("First answer"), nil
			default:
				assertTodoHistory(t, db, session.ID, []string{"First answer"})
				if req.Messages[len(req.Messages)-3].Content != "First answer" ||
					req.Messages[len(req.Messages)-2].Content != "Please add the date." ||
					strings.Contains(req.Messages[len(req.Messages)-1].Content, todoReminder) {
					t.Fatalf("wrong ordering for steering and todo tail: %+v", req.Messages)
				}
				return finalText("Updated answer"), nil
			}
		})})
	result, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Write a report", MaxIterations: 4,
		Progress: ProgressCallbacks{OnWaiting: func(ProgressEvent) { close(release) }},
	})
	if err != nil || result.Text != "Updated answer" || calls != 4 || !<-prepared {
		t.Fatalf("result=%+v err=%v calls=%d", result, err, calls)
	}
	assertTodoHistory(t, db, session.ID, []string{"First answer", "Updated answer"})
}

func TestRuntimeTodoSkipsNudgeOnLastIteration(t *testing.T) {
	db, session, _ := runtimeStore(t)
	calls := 0
	e := newTestEngine(t, EngineOptions{Store: db, Packs: lookupPack(db),
		Client: modelFunc(func(_ context.Context, _ llm.ChatRequest) (*llm.Response, error) {
			calls++
			if calls == 1 {
				return pendingPlanResponse(), nil
			}
			if calls == 2 {
				return toolCalls(modelCall("lookup", "lookup", "{}")), nil
			}
			return finalText("Last answer"), nil
		})})
	result, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Write a report", MaxIterations: 3})
	if err != nil || result.Text != "Last answer" || calls != 3 {
		t.Fatalf("result=%+v err=%v calls=%d", result, err, calls)
	}
	assertTodoHistory(t, db, session.ID, []string{"Last answer"})
}

func TestRuntimeTokenBudgetAdmissionAndSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, wantText string
		limit          int
		toolCall       bool
		wantErr        error
		wantCalls      int
	}{
		{"rejected at admission", "", 1, false, ErrRunTokens, 0},
		{"paid final reply", "Paid answer", 10000, false, nil, 1},
		{"paid tool call blocked", "", 10000, true, ErrRunTokens, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, session, _ := runtimeStore(t)
			calls, thinking, toolStarts := 0, 0, 0
			tool := readTool("lookup", func(context.Context, json.RawMessage) (policy.ToolResult, error) {
				t.Fatal("over-budget tool executed")
				return policy.ToolResult{}, nil
			})
			e := newTestEngine(t, EngineOptions{Store: db,
				Packs:  NewPackCatalog(PackCatalogOptions{Store: db, Always: map[string]Pack{"read": {Tools: []policy.Tool{tool}}}}),
				Config: config.Config{Limits: config.LimitsConfig{MaxRunTokens: tc.limit}},
				Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
					calls++
					if req.MaxTokens >= tc.limit {
						t.Fatalf("output capped at %d with total limit %d", req.MaxTokens, tc.limit)
					}
					resp := finalText("Paid answer")
					if tc.toolCall {
						resp = toolCalls(modelCall("one", "lookup", "{}"))
					}
					resp.Usage = llm.Usage{PromptTokens: 10000, CompletionTokens: 1}
					return resp, nil
				})})
			result, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Do work", Progress: ProgressCallbacks{
				OnPhase: func(event ProgressEvent) {
					if event.Label == "Thinking" {
						thinking++
					}
				},
				OnToolStart: func(ProgressEvent) { toolStarts++ },
			}})
			if !errors.Is(err, tc.wantErr) || result.Text != tc.wantText || toolStarts != 0 ||
				calls != tc.wantCalls || result.Iterations != calls || thinking != 0 ||
				result.Tokens != tc.wantCalls*10001 || result.Usage.TotalTokens != tc.wantCalls*10001 {
				t.Fatalf("result=%+v error=%v calls=%d thinking=%d tool starts=%d", result, err, calls, thinking, toolStarts)
			}
		})
	}
}

func TestRuntimeCompactionUsesPaidSummary(t *testing.T) {
	db, session, _ := runtimeStore(t)
	e := newTestEngine(t, EngineOptions{Store: db,
		Config: config.Config{Limits: config.LimitsConfig{MaxRunTokens: 10000}},
		Client: modelFunc(func(context.Context, llm.ChatRequest) (*llm.Response, error) {
			return finalText("Original answer"), nil
		}),
		SummaryClient: modelFunc(func(context.Context, llm.ChatRequest) (*llm.Response, error) {
			resp := finalText("Paid summary")
			resp.Usage = llm.Usage{PromptTokens: 10000, CompletionTokens: 1}
			return resp, nil
		})})
	if _, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Summarize this later"}); err != nil {
		t.Fatal(err)
	}
	if summary, err := e.SummarizeNow(t.Context(), session.ID); err != nil || summary != "Paid summary" {
		t.Fatalf("summary=%q err=%v", summary, err)
	}
}

func TestFilterTools(t *testing.T) {
	active := map[string]mountedTool{"one": {}, "two": {}}
	for _, tc := range []struct {
		name    string
		allowed []string
		want    []string
	}{
		{"inherit", nil, []string{"one", "two"}},
		{"empty", []string{}, nil},
		{"partial", []string{"two", "missing"}, []string{"two"}},
		{"unmatched", []string{"missing"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := slices.Sorted(maps.Keys(filterTools(active, tc.allowed)))
			if !slices.Equal(got, tc.want) || len(active) != 2 {
				t.Fatalf("filtered tools %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRuntimeEmptyResponseStages(t *testing.T) {
	assistant := historyRecord{msg: llm.Message{Role: "assistant", Content: "private draft"}}
	for _, tc := range []struct {
		stage, lastRole, finishReason string
		history                       []historyRecord
		response                      *llm.Response
		calls                         int
	}{
		{"history_tail", "assistant", "", []historyRecord{assistant}, nil, 0},
		{"prompt_tail", "assistant", "", []historyRecord{assistant, {msg: llm.Message{Role: "tool", Content: "orphaned reply"}}}, nil, 0},
		{"nil_response", "", "", nil, nil, 1},
		{"empty_final_text", "", "stop", nil, finalText(" "), 1},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			db, _, _ := runtimeStore(t)
			calls := 0
			e := newTestEngine(t, EngineOptions{Store: db, Client: modelFunc(func(context.Context, llm.ChatRequest) (*llm.Response, error) {
				calls++
				return tc.response, nil
			})})
			run := e.newRun(policy.DispatchRequest{}, ProgressCallbacks{})
			run.history = tc.history
			_, err := run.loop(t.Context(), 1, map[string]mountedTool{})
			var detail *EmptyResponseError
			if !errors.Is(err, ErrEmptyResponse) || !errors.As(err, &detail) ||
				detail.Stage != tc.stage || detail.Iteration != 1 || detail.LastRole != tc.lastRole ||
				detail.FinishReason != tc.finishReason || calls != tc.calls || strings.Contains(err.Error(), "private draft") {
				t.Fatalf("error=%+v details=%+v calls=%d", err, detail, calls)
			}
		})
	}
}
