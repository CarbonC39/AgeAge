package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"ageage/llm"
	"ageage/security"
)

type resultTestTool struct{ result Result }

func (t resultTestTool) Name() string                       { return "structured" }
func (t resultTestTool) Description() string                { return "test" }
func (t resultTestTool) Parameters() map[string]interface{} { return map[string]interface{}{} }
func (t resultTestTool) Execute(context.Context, json.RawMessage) (string, error) {
	return "plain", nil
}
func (t resultTestTool) ExecuteResult(context.Context, json.RawMessage) (Result, error) {
	return t.result, nil
}

func TestRegistryExecuteResult(t *testing.T) {
	r := NewRegistry()
	r.Register(resultTestTool{result: Result{Text: "rich", Resources: []string{"r1"}}})
	r.Register(resultOnlyTool{})
	got, err := r.ExecuteResult(context.Background(), "structured", nil)
	if err != nil || got.Text != "rich" || len(got.Resources) != 1 {
		t.Fatalf("structured result: %#v, %v", got, err)
	}
	got, err = r.ExecuteResult(context.Background(), "plain", nil)
	if err != nil || got.Text != "plain" || len(got.Parts) != 0 {
		t.Fatalf("fallback result: %#v, %v", got, err)
	}
}

type resultOnlyTool struct{}

func (resultOnlyTool) Name() string                                             { return "plain" }
func (resultOnlyTool) Description() string                                      { return "test" }
func (resultOnlyTool) Parameters() map[string]interface{}                       { return map[string]interface{}{} }
func (resultOnlyTool) Execute(context.Context, json.RawMessage) (string, error) { return "plain", nil }

func TestFileReadStructuredAndLineGuard(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(path, []byte("one\ntwo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tool := &FileReadTool{Security: security.NewChecker(dir, nil, nil, nil)}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"sample.txt","start_line":3,"end_line":1}`)); err == nil {
		t.Fatal("expected invalid line range error")
	}

	wantPart := llm.ContentPart{Type: "image_url", ImageURL: &llm.ImageURLPart{URL: "data:image/png;base64,AA=="}}
	tool.ResourceReader = func(_ context.Context, gotPath string, start, end int) (Result, bool, error) {
		if gotPath != "attachment://image" || start != 0 || end != 0 {
			t.Fatalf("callback args: %q %d %d", gotPath, start, end)
		}
		return Result{Text: "caption", Parts: []llm.ContentPart{wantPart}, Resources: []string{"image"}}, true, nil
	}
	got, err := tool.ExecuteResult(context.Background(), json.RawMessage(`{"path":"attachment://image"}`))
	if err != nil || got.Text != "caption" || len(got.Parts) != 1 || got.Parts[0].ImageURL.URL != wantPart.ImageURL.URL {
		t.Fatalf("multimodal result: %#v, %v", got, err)
	}
	plain, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"attachment://image"}`))
	if err != nil || plain != "caption" {
		t.Fatalf("legacy execution: %q, %v", plain, err)
	}
}

func TestFileReadWithoutResourceReader(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.txt"), []byte("hello\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tool := &FileReadTool{Security: security.NewChecker(dir, nil, nil, nil)}
	got, err := tool.ExecuteResult(context.Background(), json.RawMessage(`{"path":"sample.txt"}`))
	if err != nil || got.Text != "hello\n" {
		t.Fatalf("plain read: %#v, %v", got, err)
	}
}
