package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ageage/internal/policy"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestStdioHelper(t *testing.T) {
	marker := os.Getenv("MCP_TEST_MARKER")
	if marker == "" {
		return
	}
	if err := os.WriteFile(marker, []byte("started"), 0600); err != nil {
		os.Exit(2)
	}
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddTool(&sdk.Tool{Name: "some.tool", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		if crash := os.Getenv("MCP_TEST_CRASH_ONCE"); crash != "" {
			f, err := os.OpenFile(crash, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err == nil {
				_ = f.Close()
				os.Exit(3)
			}
		}
		return &sdk.CallToolResult{
			IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: "example failure"}},
		}, nil
	})
	if err := server.Run(context.Background(), &sdk.StdioTransport{}); err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func TestLazyOpenAndToolError(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "marker")
	manager, err := NewManager([]ServerConfig{{Name: "test.server", Command: executable, Args: []string{"-test.run=^TestStdioHelper$"}, Env: map[string]string{"MCP_TEST_MARKER": marker, "GORACE": "atexit_sleep_ms=0"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := manager.CloseAll(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("server started eagerly: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tools, err := manager.OpenServer(ctx, "test.server")
	if err != nil || len(tools) != 1 {
		t.Fatalf("tools=%v err=%v", tools, err)
	}
	tool := tools[0]
	if tool.Name() != "mcp__test_server__some_tool" || !tool.Meta().UntrustedMCP || tool.Meta().Timeout != 2*time.Minute {
		t.Fatalf("unexpected adapter metadata: %+v", tool.Meta())
	}
	result, err := tool.Execute(ctx, json.RawMessage(`{}`))
	var envelope policy.ErrorEnvelope
	if !errors.As(err, &envelope) || envelope.Category != policy.Internal || !strings.Contains(result.Text, "example failure") {
		t.Fatalf("unexpected result: %+v err=%v", result, err)
	}
}

func TestSchemaCleaning(t *testing.T) {
	input := json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","$id":"example","type":"object"}`)
	result, err := CleanSchema(input, 0)
	if err != nil || string(result) != `{"properties":{},"type":"object"}` {
		t.Fatalf("schema=%s err=%v", result, err)
	}
	if _, err := CleanSchema(input, 10); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("unexpected size error: %v", err)
	}
	recursive := json.RawMessage(`{"type":"object","properties":{"next":{"$ref":"#"}}}`)
	if _, err := CleanSchema(recursive, 0); err == nil || !strings.Contains(err.Error(), "$ref") {
		t.Fatalf("unexpected reference error: %v", err)
	}
	named := json.RawMessage(`{"type":"object","properties":{"$ref":{"type":"string","default":{"$id":"keep"}}}}`)
	if result, err := CleanSchema(named, 0); err != nil || !strings.Contains(string(result), `"$id":"keep"`) {
		t.Fatalf("property changed: %s %v", result, err)
	}
}

func TestStructuredAndMediaResult(t *testing.T) {
	result, err := convertResult(&sdk.CallToolResult{
		StructuredContent: map[string]any{"count": 1},
		Content: []sdk.Content{
			&sdk.ImageContent{Data: []byte("pixels"), MIMEType: "image/png"},
			&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: "resource://example", Text: "embedded"}},
		},
	})
	if err != nil || result.Text != "embedded\n{\"count\":1}" || len(result.Parts) != 1 || len(result.Resources) != 1 {
		t.Fatalf("unexpected result: %+v err=%v", result, err)
	}
}

func TestStructuredResultDoesNotDuplicateJSON(t *testing.T) {
	got, err := convertResult(&sdk.CallToolResult{
		StructuredContent: map[string]any{"a": 1, "b": true},
		Content:           []sdk.Content{&sdk.TextContent{Text: `{ "b": true, "a": 1 }`}, &sdk.TextContent{Text: "note"}},
	})
	if err != nil || got.Text != "note\n{\"a\":1,\"b\":true}" {
		t.Fatalf("result=%+v error=%v", got, err)
	}
}

func TestToolReconnectsAfterServerExit(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	manager, err := NewManager([]ServerConfig{{
		Name: "crash", Command: executable, Args: []string{"-test.run=^TestStdioHelper$"},
		Env: map[string]string{"MCP_TEST_MARKER": filepath.Join(dir, "started"), "MCP_TEST_CRASH_ONCE": filepath.Join(dir, "crashed"), "GORACE": "atexit_sleep_ms=0"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.CloseAll() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tools, err := manager.OpenServer(ctx, "crash")
	if err != nil || len(tools) != 1 {
		t.Fatalf("tools=%v error=%v", tools, err)
	}
	if _, err := tools[0].Execute(ctx, json.RawMessage("{}")); err == nil {
		t.Fatal("expected connection error")
	}
	got, err := tools[0].Execute(ctx, json.RawMessage("{}"))
	if err == nil || !strings.Contains(got.Text, "example failure") || manager.Health()[0].State != "connected" {
		t.Fatalf("result=%+v error=%v health=%+v", got, err, manager.Health())
	}
}
