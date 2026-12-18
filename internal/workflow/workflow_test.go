package workflow

import (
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
    return retry(tool, "example", times=2, backoff=0)
`)
	if _, err := engine.RunFile(t.Context(), path, "", Limits{}); err == nil || calls != 0 {
		t.Fatalf("non-idempotent tool ran: calls=%d err=%v", calls, err)
	}
	engine.IsIdempotent = func(string) bool { return true }
	if output, err := engine.RunFile(t.Context(), path, "", Limits{}); err != nil || output != "ok" || calls != 2 {
		t.Fatalf("output=%q calls=%d err=%v", output, calls, err)
	}
}
