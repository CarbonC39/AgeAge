package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"ageage/internal/llm"
	"ageage/internal/policy"
)

func TestToolHint(t *testing.T) {
	for _, tc := range []struct{ tool, args, want string }{
		{"bash", `{"command":"  /usr/bin/git -c token=secret status | head"}`, "git"},
		{"bash", `{"command":"go\nsecret command"}`, "go"},
		{"bash", `{"command":"cat<secret"}`, "cat"},
		{"bash", `{"command":"token=secret git status"}`, ""},
		{"bash", `{"command":"$(secret) other"}`, ""},
		{"file_read", `{"path":"/home/person/docs/report.md","content":"secret"}`, "report.md"},
		{"send_file", `{"path":"/home/person/docs/report.md","caption":"secret"}`, "report.md"},
		{"grep", `{"pattern":"TODO","path":"/private"}`, "TODO"},
		{"glob", `{"pattern":"**/*.go"}`, "**/*.go"},
		{"web_fetch", `{"url":"https://user:secret@example.org:8443/private?token=secret"}`, "example.org"},
		{"web_search", `{"query":"forecast","credential":"secret"}`, "forecast"},
		{"delegate", `{"task":"Review the tests"}`, "Review the tests"},
		{"mcp__server__lookup", `{"query":"secret"}`, "server/lookup"},
		{"unknown", `{"task":"secret"}`, ""},
		{"file_edit", `{"path":123}`, ""},
	} {
		if got := toolHint(tc.tool, tc.args); got != tc.want {
			t.Errorf("toolHint(%q, %s) = %q, want %q", tc.tool, tc.args, got, tc.want)
		}
	}
}

func TestSessionTodosAcrossTurns(t *testing.T) {
	db, session, _ := runtimeStore(t)
	turn, calls := 0, 0
	var originalTools string
	e := newTestEngine(t, EngineOptions{Store: db, Packs: lookupPack(db),
		Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
			calls++
			tools, err := json.Marshal(req.Tools)
			if err != nil {
				t.Fatal(err)
			}
			if originalTools == "" {
				originalTools = string(tools)
			}
			if !slices.Contains(toolNames(req), "update_todos") || originalTools != string(tools) {
				t.Fatal("todo tool schema changed or missing")
			}
			tail := req.Messages[len(req.Messages)-1].Content
			if strings.Contains(tail, todoReminder) {
				t.Fatal("untouched todo list prompted a nudge")
			}
			switch {
			case turn == 1 && calls == 1:
				return pendingPlanResponse(), nil
			case turn == 2 && calls == 1:
				if !strings.Contains(tail, "Write report") {
					t.Fatal("missing pending plan in follow-up turn")
				}
				return toolCalls(modelCall("lookup", "lookup", "{}")), nil
			case turn == 3 && calls == 1:
				return toolCalls(modelCall("plan", "update_todos", `{"items":[{"task":"Write report","status":"done"}]}`)), nil
			}
			return finalText("Finished turn"), nil
		})})
	checkStored := func(want string) {
		t.Helper()
		got, found, err := db.FindSession(t.Context(), session.ID)
		if err != nil || !found || got.TodosJSON != want {
			t.Fatalf("todos=%q found=%t err=%v; want %q", got.TodosJSON, found, err, want)
		}
	}
	for turn = 1; turn <= 3; turn++ {
		calls = 0
		_, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Continue",
			Progress: ProgressCallbacks{OnDone: func(ProgressEvent) {
				if turn == 3 {
					checkStored(`[{"task":"Write report","status":"done"}]`)
				}
			}}})
		if err != nil || calls != 2 {
			t.Fatalf("turn %d: calls=%d err=%v", turn, calls, err)
		}
		if turn < 3 {
			checkStored(`[{"task":"Write report","status":"pending"}]`)
		}
	}
	checkStored("[]")
}

func TestTodoNudgeQuestion(t *testing.T) {
	run := runState{todos: []TodoItem{{Task: "Write report", Status: "pending"}}, toolAfterPlan: true}
	for _, text := range []string{"Continue? ", "Continue？\n"} {
		if run.shouldNudge(text) {
			t.Errorf("question nudged: %q", text)
		}
	}
	if !run.shouldNudge("Continuing.") {
		t.Fatal("pending plan with subsequent tool execution did not nudge")
	}
	run.toolAfterPlan = false
	if run.shouldNudge("Continuing.") {
		t.Fatal("nudged without a tool executed after the plan update")
	}
}

func TestTodoNudgeRequiresExecutionAfterLatestUpdate(t *testing.T) {
	for _, tc := range []struct {
		name, tool, reply string
		refresh, nudge    bool
	}{
		{"unknown tool", "unknown", "Draft.", false, false},
		{"executed tool failed", "lookup", "Draft.", false, true},
		{"asked a question", "lookup", "Continue？ ", false, false},
		{"plan updated again", "lookup", "Draft.", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, session, _ := runtimeStore(t)
			lookup := readTool("lookup", func(context.Context, json.RawMessage) (policy.ToolResult, error) {
				return policy.ToolResult{}, errors.New("lookup failed")
			})
			packs := NewPackCatalog(PackCatalogOptions{Store: db, Always: map[string]Pack{"test": {Tools: []policy.Tool{lookup}}}})
			calls := 0
			e := newTestEngine(t, EngineOptions{Store: db, Packs: packs,
				Client: modelFunc(func(_ context.Context, req llm.ChatRequest) (*llm.Response, error) {
					calls++
					switch calls {
					case 1:
						return pendingPlanResponse(), nil
					case 2:
						calls := []llm.ToolCall{modelCall("work", tc.tool, "{}")}
						if tc.refresh {
							calls = append(calls, modelCall("refresh", "update_todos", `{"items":[{"task":"Updated task","status":"pending"}]}`))
						}
						return toolCalls(calls...), nil
					case 3:
						return finalText(tc.reply), nil
					default:
						if !strings.Contains(req.Messages[len(req.Messages)-1].Content, todoReminder) {
							t.Fatal("missing todo reminder")
						}
						return finalText("Nudged."), nil
					}
				})})
			result, err := e.RunTurn(t.Context(), TurnRequest{SessionID: session.ID, Text: "Continue"})
			want := 3
			if tc.nudge {
				want++
			}
			if err != nil || calls != want {
				t.Fatalf("result=%+v err=%v calls=%d, want %d", result, err, calls, want)
			}
		})
	}
}
