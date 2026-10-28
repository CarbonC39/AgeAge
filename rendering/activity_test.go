package rendering

import (
	"encoding/json"
	"strings"
	"testing"

	"ageage/config"
	"ageage/conversation"
	"ageage/event"
)

func TestToolActivityShowsNameAndArguments(t *testing.T) {
	tests := []struct {
		name string
		args map[string]any
		want []string
	}{
		{"shell", map[string]any{"command": "go test ./...", "workdir": "/tmp"}, []string{"shell", "go test ./...", "/tmp"}},
		{"mcp_github_search_issues", map[string]any{"query": "IM progress", "limit": 5}, []string{"mcp_github_search_issues", "IM progress", "5"}},
		{"file_read", map[string]any{"path": "rendering/run.go", "start_line": 200, "end_line": 285}, []string{"file_read", "rendering/run.go", "200", "285"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			surface := &fakeSurface{target: conversation.Target{ChannelType: "matrix", ChannelID: tc.name}, edit: true}
			run := NewRun(surface, config.DefaultNotificationConfig())
			defer run.Close()
			argJSON, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if err := run.Handle(event.Event{Kind: event.ToolStarted, Name: tc.name, Arguments: string(argJSON)}); err != nil {
				t.Fatal(err)
			}
			if err := run.reporter.Flush(); err != nil {
				t.Fatal(err)
			}
			if len(surface.sent) != 1 {
				t.Fatalf("progress card count = %d", len(surface.sent))
			}
			card := surface.sent[0]
			for _, want := range tc.want {
				if !strings.Contains(card, want) {
					t.Errorf("activity card %q does not contain %q", card, want)
				}
			}
			for _, forbidden := range []string{"Agent", "Last activity:", "Running " + tc.name, "Finished " + tc.name} {
				if strings.Contains(card, forbidden) {
					t.Errorf("activity card %q contains invented heading %q", card, forbidden)
				}
			}
		})
	}
}

func TestToolActivityRetainsRecentCompletedCalls(t *testing.T) {
	surface := &fakeSurface{target: conversation.Target{ChannelType: "matrix", ChannelID: "room"}, edit: true}
	run := NewRun(surface, config.DefaultNotificationConfig())
	defer run.Close()
	calls := []struct{ name, args string }{
		{"shell", `{"command":"first command"}`},
		{"mcp_search", `{"query":"second query"}`},
		{"file_read", `{"path":"third.go"}`},
		{"file_write", `{"path":"fourth.go"}`},
		{"browser", `{"url":"fifth.example"}`},
	}
	for _, call := range calls {
		if err := run.Handle(event.Event{Kind: event.ToolStarted, Name: call.name, Arguments: call.args}); err != nil {
			t.Fatal(err)
		}
		if err := run.Handle(event.Event{Kind: event.ToolCompleted, Name: call.name, Arguments: call.args}); err != nil {
			t.Fatal(err)
		}
	}
	// Starting another tool renders the retained history together with the new call.
	if err := run.Handle(event.Event{Kind: event.ToolStarted, Name: "shell", Arguments: `{"command":"current command"}`}); err != nil {
		t.Fatal(err)
	}
	if err := run.reporter.Flush(); err != nil {
		t.Fatal(err)
	}
	card := surface.updated[len(surface.updated)-1]
	for _, want := range []string{"second query", "third.go", "fourth.go", "fifth.example", "current command"} {
		if !strings.Contains(card, want) {
			t.Errorf("recent activity card %q missing %q", card, want)
		}
	}
	if strings.Contains(card, "first command") {
		t.Errorf("activity history retained more than four completed calls: %q", card)
	}
	for _, forbidden := range []string{"Agent", "Last activity:", "Running shell", "Finished shell"} {
		if strings.Contains(card, forbidden) {
			t.Errorf("activity card %q contains forbidden label %q", card, forbidden)
		}
	}
}

func TestPlanActivityPreservesLineBreaks(t *testing.T) {
	surface := &fakeSurface{target: conversation.Target{ChannelType: "matrix", ChannelID: "room"}, edit: true}
	run := NewRun(surface, config.DefaultNotificationConfig())
	defer run.Close()
	plan := "1. Inspect the code\n2. Update the renderer\n3. Review the result"
	if err := run.Handle(event.Event{Kind: event.PlanUpdated, Text: plan}); err != nil {
		t.Fatal(err)
	}
	if err := run.reporter.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(surface.sent) != 1 {
		t.Fatalf("progress card count = %d", len(surface.sent))
	}
	if !strings.Contains(surface.sent[0], plan) {
		t.Fatalf("plan line breaks were not preserved: %q", surface.sent[0])
	}
}

func TestSuccessfulQuietCompletionSendsOnlyFinalResult(t *testing.T) {
	surface := &fakeSurface{target: conversation.Target{ChannelType: "matrix", ChannelID: "room"}, edit: true}
	policy := config.DefaultNotificationConfig()
	policy.Preset = config.ProgressPresetQuiet
	run := NewRun(surface, policy)
	if err := run.Complete("The requested work is done.", nil); err != nil {
		t.Fatal(err)
	}
	if len(surface.sent) != 1 || surface.sent[0] != "The requested work is done." {
		t.Fatalf("final output = %#v", surface.sent)
	}
	for _, forbidden := range []string{"Agent", "Completed"} {
		if strings.Contains(surface.sent[0], forbidden) {
			t.Errorf("final output contains %q: %q", forbidden, surface.sent[0])
		}
	}
}

func TestParallelCallsWithSameNameRetainCorrectArguments(t *testing.T) {
	surface := &fakeSurface{target: conversation.Target{ChannelType: "matrix", ChannelID: "room"}, edit: true}
	run := NewRun(surface, config.DefaultNotificationConfig())
	defer run.Close()
	for _, ev := range []event.Event{
		{Kind: event.ToolStarted, Name: "file_read", CallID: "first", Arguments: `{"path":"first.go"}`},
		{Kind: event.ToolStarted, Name: "file_read", CallID: "second", Arguments: `{"path":"second.go"}`},
		{Kind: event.ToolCompleted, Name: "file_read", CallID: "second"},
	} {
		if err := run.Handle(ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := run.reporter.Flush(); err != nil {
		t.Fatal(err)
	}
	card := surface.updated[len(surface.updated)-1]
	parts := strings.SplitN(card, "Recent activity", 2)
	if len(parts) != 2 || !strings.Contains(parts[0], "first.go") || strings.Contains(parts[0], "second.go") || !strings.Contains(parts[1], "second.go") {
		t.Fatalf("parallel calls were mismatched: %q", card)
	}
}

func TestArgumentContentBoundsLargeUnicodeAndPreservesNestedJSON(t *testing.T) {
	got := argumentContent(`{"options":{"query":"two  spaces"},"query":"hello"}`)
	if !strings.Contains(got, `"two  spaces"`) {
		t.Fatalf("nested string changed: %q", got)
	}
	args, err := json.Marshal(map[string]string{"content": strings.Repeat("界", 2000)})
	if err != nil {
		t.Fatal(err)
	}
	got = argumentContent(string(args))
	if !strings.Contains(got, "…") || len([]rune(got)) > 1100 {
		t.Fatalf("unbounded content: %d runes", len([]rune(got)))
	}
}
