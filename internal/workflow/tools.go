package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"ageage/internal/policy"
)

type workflowTool struct {
	engine      *Engine
	dir         string
	knownTools  map[string]bool
	limits      Limits
	meta        policy.ToolMeta
	description string
	schema      json.RawMessage
	sources     map[string][]byte
}

var _ policy.Tool = workflowTool{}

func (e *Engine) Tools(directory string, knownTools map[string]bool, limits Limits) []policy.Tool {
	if limits.Timeout <= 0 {
		limits.Timeout = defaultTimeout
	}
	knownTools = maps.Clone(knownTools)
	return []policy.Tool{
		workflowTool{e, directory, knownTools, limits, policy.ToolMeta{Name: "workflow_list", Risk: policy.Low, ReadOnly: true, Idempotent: true}, "List available Starlark workflows.", json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{}}`), nil},
		workflowTool{e, directory, knownTools, limits, policy.ToolMeta{Name: "workflow_check", Risk: policy.Low, ReadOnly: true, Idempotent: true}, "Check a workflow for syntax, identifier, and tool errors.", json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name"],"properties":{"name":{"type":"string","minLength":1}}}`), nil},
		workflowTool{e, directory, knownTools, limits, policy.ToolMeta{Name: "workflow_run", Risk: policy.Medium, Timeout: limits.Timeout}, "Run a named Starlark workflow.", json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name"],"properties":{"name":{"type":"string","minLength":1},"input":{"type":"string"}}}`), nil},
	}
}

func (e *Engine) SnapshotTools(sources map[string][]byte, knownTools map[string]bool, limits Limits) []policy.Tool {
	registered := e.Tools("", knownTools, limits)
	for i, entry := range registered {
		t := entry.(workflowTool)
		t.sources = maps.Clone(sources)
		registered[i] = t
	}
	return registered
}

func (t workflowTool) Name() string          { return t.meta.Name }
func (t workflowTool) Meta() policy.ToolMeta { return t.meta }
func (t workflowTool) Description() string   { return t.description }
func (t workflowTool) Parameters() any       { return t.schema }

func (t workflowTool) Execute(ctx context.Context, raw json.RawMessage) (policy.ToolResult, error) {
	var args struct {
		Name  string
		Input *string
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if !json.Valid(raw) || !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		return policy.ToolResult{}, invalidArgs("Expected a JSON object.")
	}
	if err := decoder.Decode(&args); err != nil {
		return policy.ToolResult{}, invalidArgs(err.Error())
	}
	if t.Name() == "workflow_list" {
		if args.Name != "" || args.Input != nil {
			return policy.ToolResult{}, invalidArgs("This tool takes no arguments.")
		}
		if t.sources != nil {
			text, err := json.Marshal(slices.Sorted(maps.Keys(t.sources)))
			if len(t.sources) == 0 {
				text = []byte("[]")
			}
			return policy.ToolResult{Text: string(text)}, err
		}
		entries, err := os.ReadDir(t.dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return policy.ToolResult{}, err
		}
		names := make([]string, 0)
		for _, entry := range entries {
			if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".star") && !strings.HasPrefix(entry.Name(), ".") {
				names = append(names, strings.TrimSuffix(entry.Name(), ".star"))
			}
		}
		text, err := json.Marshal(names)
		return policy.ToolResult{Text: string(text)}, err
	}
	if args.Name == "" || strings.HasPrefix(args.Name, ".") || strings.ContainsAny(args.Name, "/\\\x00") {
		return policy.ToolResult{}, invalidArgs("Provide a workflow name without a directory.")
	}
	filename := args.Name
	if !strings.HasSuffix(filename, ".star") {
		filename += ".star"
	}
	if t.Name() == "workflow_check" && args.Input != nil {
		return policy.ToolResult{}, invalidArgs("This tool takes only a workflow name.")
	}
	if t.sources != nil {
		source, ok := t.sources[strings.TrimSuffix(filename, ".star")]
		if !ok {
			return policy.ToolResult{}, policy.ErrorEnvelope{Category: policy.NotFound, Message: "Workflow not found."}
		}
		return t.executeSource(ctx, filename, source, args.Input)
	}
	root, err := os.OpenRoot(t.dir)
	if err != nil {
		return policy.ToolResult{}, err
	}
	defer root.Close()
	info, err := root.Lstat(filename)
	if err != nil {
		return policy.ToolResult{}, err
	}
	if !info.Mode().IsRegular() {
		return policy.ToolResult{}, invalidArgs("The workflow must be a regular file.")
	}
	file, err := root.Open(filename)
	if err != nil {
		return policy.ToolResult{}, err
	}
	defer file.Close()
	const maxSource = 1 << 20
	source, err := io.ReadAll(io.LimitReader(file, maxSource+1))
	if err != nil {
		return policy.ToolResult{}, err
	}
	if len(source) > maxSource {
		return policy.ToolResult{}, invalidArgs("Workflow source exceeds 1 MiB.")
	}
	return t.executeSource(ctx, filepath.Join(t.dir, filename), source, args.Input)
}

func (t workflowTool) executeSource(ctx context.Context, path string, source []byte, argument *string) (policy.ToolResult, error) {
	if t.Name() == "workflow_check" {
		findings := check(path, source, t.knownTools)
		if findings == nil {
			findings = []CheckError{}
		}
		text, err := json.Marshal(findings)
		return policy.ToolResult{Text: string(text)}, err
	}
	input := ""
	if argument != nil {
		input = *argument
	}
	output, err := t.engine.run(ctx, path, source, input, t.limits)
	return policy.ToolResult{Text: output}, err
}

func invalidArgs(message string) error {
	return policy.ErrorEnvelope{Category: policy.InvalidArgs, Message: message}
}
