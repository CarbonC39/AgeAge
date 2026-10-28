package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"ageage/llm"
)

// Result carries text and optional structured content from a tool invocation.
type Result struct {
	Text      string
	Parts     []llm.ContentPart
	Resources []string
}

// StructuredTool is an optional extension for tools that can return rich results.
type StructuredTool interface {
	ExecuteResult(context.Context, json.RawMessage) (Result, error)
}

// ExecuteResult executes a tool while preserving structured output when supported.
// Existing tools are wrapped as text-only results.
func (r *Registry) ExecuteResult(ctx context.Context, name string, args json.RawMessage) (Result, error) {
	t, ok := r.tools[name]
	if !ok {
		return Result{}, fmt.Errorf("unknown tool: %s", name)
	}
	if structured, ok := t.(StructuredTool); ok {
		return structured.ExecuteResult(ctx, args)
	}
	text, err := t.Execute(ctx, args)
	return Result{Text: text}, err
}
