package workflow

import (
	"ageage/internal/docs"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sourceFile(t *testing.T, source string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "example.star")
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAttemptAndLLMJSON(t *testing.T) {
	engine := &Engine{CallLLM: func(_ context.Context, prompt, tier string, jsonMode bool) (any, error) {
		if prompt != "input" || tier != "base" || !jsonMode {
			t.Errorf("unexpected arguments: %q %q %v", prompt, tier, jsonMode)
		}
		return `{"numbers":[42]}`, nil
	}}
	path := sourceFile(t, `def run(input):
    result = attempt(fail, "broken")
    return llm(input, json=True)["numbers"][0] if not result.ok else 0
`)
	output, err := engine.RunFile(t.Context(), path, "input", Limits{})
	if err != nil || output != "42" {
		t.Fatalf("output=%q err=%v", output, err)
	}
}

func TestPmap(t *testing.T) {
	engine := &Engine{}
	path := sourceFile(t, `def run(input):
    return pmap([1, 0, 5], lambda x: 10 // x, ignore_errors=True)
`)
	output, err := engine.RunFile(t.Context(), path, "", Limits{})
	if err != nil || output != "[10,null,2]" {
		t.Fatalf("output=%q err=%v", output, err)
	}
	path = sourceFile(t, `def run(input):
    return pmap([1], lambda x: pmap([x], lambda y: y))
`)
	if _, err := engine.RunFile(t.Context(), path, "", Limits{}); err == nil || !strings.Contains(err.Error(), "nested pmap") {
		t.Fatalf("unexpected result: %v", err)
	}
}

func TestExecutionLimitAndCancel(t *testing.T) {
	engine := &Engine{}
	path := sourceFile(t, `def run(input):
    for x in range(1000000000):
        pass
`)
	if _, err := engine.RunFile(t.Context(), path, "", Limits{MaxSteps: 50}); err == nil || !strings.Contains(err.Error(), "example.star:") || !strings.Contains(err.Error(), "too many steps") {
		t.Fatalf("unexpected result: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	engine.CallTool = func(ctx context.Context, _ string, _ map[string]any) (any, error) {
		cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	path = sourceFile(t, `def run(input):
    return pmap([1], lambda x: tool("dummy"))
`)
	if _, err := engine.RunFile(ctx, path, "", Limits{Timeout: time.Second}); !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected cancellation result: %v", err)
	}
}

func TestCheckFile(t *testing.T) {
	for _, test := range []struct {
		source, expected string
		line, col        int32
	}{
		{"def run(:\n", "got", 1, 10},
		{"def run(input):\n    return missing\n", "undefined", 2, 12},
		{"def run(input):\n    return tool(\"missing\")\n", "unknown tool", 2, 17},
	} {
		path := sourceFile(t, test.source)
		findings := CheckFile(path, map[string]bool{"available": true})
		if len(findings) != 1 || findings[0].File != path || findings[0].Line != test.line || findings[0].Column != test.col || !strings.Contains(findings[0].Message, test.expected) {
			t.Errorf("unexpected findings: %+v", findings)
		}
	}
}

func TestRetryIdempotence(t *testing.T) {
	calls := 0
	engine := &Engine{CallTool: func(context.Context, string, map[string]any) (any, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("temporary failure")
		}
		return "ok", nil
	}}
	path := sourceFile(t, `def run(input):
    return retry(tool, "example", mode="read", times=2, backoff=0)
`)
	if _, err := engine.RunFile(t.Context(), path, "", Limits{}); err == nil || calls != 0 {
		t.Fatalf("non-idempotent tool ran: calls=%d err=%v", calls, err)
	}
	engine.IsIdempotent = func(_ context.Context, name string, args map[string]any) bool {
		return name == "example" && args["mode"] == "read"
	}
	if output, err := engine.RunFile(t.Context(), path, "", Limits{}); err != nil || output != "ok" || calls != 2 {
		t.Fatalf("output=%q calls=%d err=%v", output, calls, err)
	}
	source := []byte(`def run(input):
    denied = attempt(retry, tool, "example", mode="write", times=2, backoff=0)
    if denied.ok:
        return "unauthorized retry"
    return retry(tool, "example", mode="read", times=2, backoff=0)
`)
	if output, err := engine.RunSource(t.Context(), "retry.star", source, "", Limits{MaxCalls: 1}); err != nil || output != "ok" || calls != 3 {
		t.Fatalf("rejected retry spent a call: output=%q calls=%d err=%v", output, calls, err)
	}
}

func TestDocumentedWorkflowExample(t *testing.T) {
	document, _ := docs.Read("workflow.md")
	_, code, found := strings.Cut(document, "```python\n")
	if !found {
		t.Fatal("workflow example is missing")
	}
	code, _, _ = strings.Cut(code, "```")
	engine := &Engine{
		CallTool: func(_ context.Context, name string, args map[string]any) (any, error) {
			if name != "web_fetch" || len(args) != 1 || args["url"] != "https://example.org" {
				t.Fatalf("invalid documented call to %s: %v", name, args)
			}
			return "page content", nil
		},
		IsIdempotent: func(_ context.Context, name string, _ map[string]any) bool { return name == "web_fetch" },
		CallLLM: func(_ context.Context, prompt, tier string, jsonMode bool) (any, error) {
			if !strings.HasSuffix(prompt, "page content") || !jsonMode {
				t.Fatalf("invalid documented LLM call: %s", prompt)
			}
			return `{"takeaway":"example"}`, nil
		},
		NotifyContext: func(context.Context, string) error { return nil },
	}
	output, err := engine.RunSource(t.Context(), "example.star", []byte(code), "https://example.org", Limits{})
	if err != nil || output != `[{"takeaway":"example"}]` {
		t.Fatalf("output=%s err=%v", output, err)
	}
}

func TestRetryForwardsNumericPositionals(t *testing.T) {
	source := []byte(`
def pair(a, b):
    return [a, b]
def run(input):
    return retry(pair, 7, 9)
`)
	out, err := (&Engine{}).RunSource(t.Context(), "numeric.star", source, "", Limits{})
	if err != nil || out != "[7,9]" {
		t.Fatalf("output=%q error=%v", out, err)
	}
}

func TestCheckRequiresTopLevelRun(t *testing.T) {
	findings := CheckSource("missing.star", []byte("def helper(input):\n    return input\n"), nil)
	if len(findings) != 1 || !strings.Contains(findings[0].Message, "top-level def run") {
		t.Fatalf("findings=%+v", findings)
	}
}
