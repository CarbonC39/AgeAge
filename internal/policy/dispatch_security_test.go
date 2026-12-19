package policy

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestBashRequiresExplicitLiteralRule(t *testing.T) {
	cfg := testConfig(t)
	cfg.ConfigDir = t.TempDir()
	cfg.Rules = []Rule{
		{Tool: "**", Action: Allow}, {Tool: "bash", Action: Allow}, {Tool: "bash", Command: "git *", Action: Allow},
		{Tool: "bash", Command: "git status", Action: Allow}, {Tool: "bash", Action: Deny},
	}
	d := dispatcher(t, cfg, testTool{name: "bash"})
	for _, command := range []string{"git status > out", "git -c alias.foo=bar foo", "git status $OPTIONS", "git status\ntrue", "git status", "echo ok"} {
		raw, _ := json.Marshal(map[string]string{"command": command})
		_, err := d.Dispatch(t.Context(), dispatchRequest("bash", string(raw)))
		if command == "git status" {
			if err != nil {
				t.Fatal(err)
			}
		} else {
			envelope(t, err, PermissionDenied)
		}
	}
}

func TestDispatchPanicDiagnostics(t *testing.T) {
	for _, stage := range []string{"execution", "argument parsing", "result redaction"} {
		cfg := testConfig(t)
		cfg.ConfigDir = t.TempDir()
		tool := testTool{name: "read", meta: ToolMeta{ReadOnly: true}, execute: func(context.Context, json.RawMessage) (ToolResult, error) {
			if stage == "execution" {
				panic("private")
			}
			return ToolResult{Text: "private"}, nil
		}}
		switch stage {
		case "argument parsing":
			cfg.ParseArgs = func(string) (json.RawMessage, error) { panic("private") }
		case "result redaction":
			cfg.Scrub = func(string) string { panic("private") }
		}
		result, err := dispatcher(t, cfg, tool).Dispatch(t.Context(), dispatchRequest("read", "{}"))
		e := envelope(t, err, Internal)
		if result.Text != "" || e.Retryable || strings.Contains(e.Message, "private") || !strings.Contains(e.Message, stage) || !strings.Contains(e.Message, "dispatch_security_test.go:") {
			t.Fatalf("%s: %+v %+v", stage, result, e)
		}
	}
}

func TestUpdateRevokesBoundToolSet(t *testing.T) {
	cfg := testConfig(t)
	parent := dispatcher(t, cfg)
	bound, err := parent.WithTools(testTool{name: "read", meta: ToolMeta{ReadOnly: true}})
	if err != nil {
		t.Fatal(err)
	}
	cfg.PolicyVersion = "v2"
	cfg.Rules = []Rule{{Tool: "read", Action: Deny}}
	if err := parent.UpdatePolicy(cfg); err != nil {
		t.Fatal(err)
	}
	_, err = bound.Dispatch(t.Context(), dispatchRequest("read", "{}"))
	envelope(t, err, ApprovalDenied)
}
