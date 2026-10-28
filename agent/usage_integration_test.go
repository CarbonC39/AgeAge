package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"ageage/llm"
)

type childRunTool struct {
	child  *Agent
	parent *Agent
}

func (t *childRunTool) Name() string        { return "run_subagent" }
func (t *childRunTool) Description() string { return "run a child agent" }
func (t *childRunTool) Parameters() map[string]interface{} {
	return map[string]interface{}{"type": "object"}
}
func (t *childRunTool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	result, err := t.child.RunWithParts(ctx, "child task", nil, nil)
	// The initial history summary has been accounted. Prevent unrelated later
	// loop checkpoints from triggering another summary in this focused test.
	t.parent.cfg.Summarize.Enabled = false
	return result, err
}

func usageForTest(prompt, completion, cached int, cacheReported bool) *llm.Usage {
	u := &llm.Usage{PromptTokens: prompt, CompletionTokens: completion, TotalTokens: prompt + completion, CachedPromptTokens: cached, CacheReported: cacheReported, CacheReadReported: cacheReported}
	if cacheReported {
		u.CacheObservedPromptTokens = prompt
	}
	return u
}

func TestRunUsageAggregatesExecutionSubagentAndSummary(t *testing.T) {
	childClient := &fakeChatClient{steps: []fakeChatStep{{message: finishMessage("child done"), usage: usageForTest(20, 3, 8, true)}}}
	child := newLoopTestAgent(t, childClient, nil)
	child.Mode.IsSubAgent = true
	parentClient := &fakeChatClient{steps: []fakeChatStep{
		{message: toolCallMessage("run_subagent", `{}`, "call-child"), usage: usageForTest(10, 2, 4, true)},
		{message: finishMessage("parent done"), usage: usageForTest(12, 4, 0, false)},
	}}
	parent := newLoopTestAgent(t, parentClient, nil)
	parent.registry.Register(&childRunTool{child: child, parent: parent})
	parent.cfg.Summarize.Enabled = true
	parent.cfg.Summarize.Threshold = 0
	parent.cfg.Summarize.KeepRecent = 2
	summaryClient := &fakeChatClient{steps: []fakeChatStep{{message: llm.Message{Role: "assistant", Content: "brief summary"}, usage: usageForTest(30, 5, 10, true)}}}
	parent.summarizer = NewSummarizer(parent.cfg, parent.client, false)
	parent.summarizer.clientFactory = func(string, string, string, bool, int) ChatClient {
		parent.cfg.Summarize.Threshold = 1000
		return summaryClient
	}
	parent.SetMessages([]llm.Message{
		{Role: "system", Content: "system"},
		{Role: "user", Content: "old question"},
		{Role: "assistant", Content: "old answer one"},
		{Role: "user", Content: "another old question"},
		{Role: "assistant", Content: "old answer two"},
	})

	got, err := parent.Run(context.Background(), "new question", nil)
	if err != nil || got != "parent done" {
		t.Fatalf("Run=(%q,%v)", got, err)
	}
	if len(summaryClient.calls) != 1 {
		t.Fatalf("summary calls=%d, want 1", len(summaryClient.calls))
	}
	byScope := parent.LastRunUsageByScope()
	for scope, wantPrompt := range map[string]int{"summary": 30, "execution": 22, "subagent": 20} {
		if got := byScope[scope].PromptTokens; got != wantPrompt {
			t.Errorf("%s prompt tokens=%d, want %d (usage=%+v)", scope, got, wantPrompt, byScope[scope])
		}
	}
	if got := parent.LastRunUsage(); got.PromptTokens != 72 || got.CompletionTokens != 14 || got.TotalTokens != 86 || got.CachedPromptTokens != 22 {
		t.Fatalf("run total counted incorrectly: %+v", got)
	}
	if got := byScope["execution"]; !got.CachePartial || got.CacheObservedPromptTokens != 10 {
		t.Fatalf("missing cache report vs explicit zero was not retained: %+v", got)
	}
}

func TestRunUsageIncludesRouterRequests(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request llm.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		message := finishMessage("done")
		prompt := 17
		if request.ResponseFormat != nil {
			prompt = 13
			message = llm.Message{Role: "assistant", Content: `{"skill":"","required_tools":[],"checks":{"needs_tools":false,"needs_multiple_calls":false,"needs_synthesis":false,"is_recurring_workflow":false}}`}
		}
		_ = json.NewEncoder(w).Encode(llm.ChatResponse{Choices: []llm.Choice{{Message: message}}, Usage: &llm.Usage{PromptTokens: prompt, CompletionTokens: 1, TotalTokens: prompt + 1}})
	}))
	defer server.Close()
	client := llm.NewClient("", server.URL, "fake", false, 0)
	ag := newLoopTestAgent(t, client, nil)
	ag.cfg.LLM.Model = "fake"
	ag.router = NewRouter(ag.cfg, client, nil, false)
	if _, err := ag.Run(context.Background(), "hello", nil); err != nil {
		t.Fatal(err)
	}
	if got := ag.LastRunUsage(); got.PromptTokens != 30 || got.TotalTokens != 32 {
		t.Fatalf("router usage missing: %+v", got)
	}
	if scopes := ag.LastRunUsageByScope(); scopes["router"].PromptTokens != 13 || scopes["execution"].PromptTokens != 17 {
		t.Fatalf("wrong scopes: %+v", scopes)
	}
}
