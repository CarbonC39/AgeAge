package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"ageage/internal/policy"
	"ageage/internal/store"
)

type MemoryOptions struct {
	DataDir         string
	Store           *store.Store
	Preload         bool
	MaxBytes        int
	ContextMaxChars int
	Mutex           *sync.Mutex
}

type memoryState struct {
	options MemoryOptions
	mu      *sync.Mutex
}

type memoryReadArgs struct {
	Target string
}

type memoryWriteArgs struct {
	Target  string `json:"target"`
	Mode    string `json:"mode"`
	Search  string `json:"search,omitempty"`
	Content string `json:"content"`
}

// NewMemoryTools shares a lock across the memory tools for one instance.
func NewMemoryTools(options MemoryOptions) []policy.Tool {
	if options.MaxBytes <= 0 || options.MaxBytes > 6144 {
		options.MaxBytes = 6144
	}
	if options.ContextMaxChars <= 0 || options.ContextMaxChars > 2000 {
		options.ContextMaxChars = 2000
	}
	if options.Mutex == nil {
		options.Mutex = &sync.Mutex{}
	}
	memory := &memoryState{options: options, mu: options.Mutex}
	meta := policy.ToolMeta{Name: "memory_write", Risk: policy.Medium}
	target := described("Persistent memory or current session context.", choice("memory", "context"))
	write := classifiedTool[memoryWriteArgs]{
		tool: tool[memoryWriteArgs]{meta, "Edit or replace persistent memory or session context.",
			object(schema{"target": target, "mode": described("Append text, replace the target, or edit an exact match.", choice("append", "edit", "replace")), "search": described("Exact text to locate for an edit.", nonempty()), "content": described("Text to write.", str())}, "target", "mode", "content"),
			memory.write},
		classify: func(args memoryWriteArgs) (policy.ActionInfo, error) {
			if args.Mode == "edit" && args.Search == "" {
				return policy.ActionInfo{}, fail(policy.InvalidArgs, "Edit mode requires a nonempty search string.")
			}
			if args.Mode != "edit" && args.Search != "" {
				return policy.ActionInfo{}, fail(policy.InvalidArgs, "search applies to edit mode.")
			}
			meta := meta
			meta.Idempotent = args.Mode == "replace"
			return action(meta, args.Target+"/"+args.Mode, args.Target, "Update "+args.Target), nil
		},
	}
	if options.Preload {
		return []policy.Tool{write}
	}
	return []policy.Tool{write, tool[memoryReadArgs]{readMeta("memory_read"), "Read persistent memory or session context.",
		object(schema{"target": target}), memory.read}}
}

func (m *memoryState) read(ctx context.Context, args memoryReadArgs) (policy.ToolResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if args.Target == "context" {
		session, err := sessionFor(ctx, m.options.Store)
		return policy.ToolResult{Text: session.ContextMD}, err
	}
	root, err := m.openMemoryRoot()
	if err != nil {
		return policy.ToolResult{}, err
	}
	defer root.Close()
	p := rootedPath{root: root, name: "MEMORY.md", path: "MEMORY.md"}
	text, _, err := readMemoryFile(p, true)
	return policy.ToolResult{Text: text}, err
}

func (m *memoryState) write(ctx context.Context, args memoryWriteArgs) (policy.ToolResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if args.Target == "context" {
		session, err := sessionFor(ctx, m.options.Store)
		if err != nil {
			return policy.ToolResult{}, err
		}
		content, err := memoryUpdate(session.ContextMD, args)
		if err != nil {
			return policy.ToolResult{}, err
		}
		size := utf8.RuneCountInString(content)
		if err := checkMemoryLimit(size, m.options.ContextMaxChars, "runes"); err != nil {
			return policy.ToolResult{}, err
		}
		err = m.options.Store.UpdateContextMD(ctx, session.ID, content)
		return policy.ToolResult{Text: fmt.Sprintf("Updated session context (%d runes).", size)}, err
	}
	root, err := m.openMemoryRoot()
	if err != nil {
		return policy.ToolResult{}, err
	}
	defer root.Close()
	p := rootedPath{root: root, name: "MEMORY.md", path: "MEMORY.md"}
	old, before, err := readMemoryFile(p, args.Mode != "replace")
	if err != nil {
		return policy.ToolResult{}, err
	}
	content, err := memoryUpdate(old, args)
	if err != nil {
		return policy.ToolResult{}, err
	}
	if err := checkMemoryLimit(len(content), m.options.MaxBytes, "bytes"); err != nil {
		return policy.ToolResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return policy.ToolResult{}, err
	}
	if _, err := p.write(content, before); err != nil {
		return policy.ToolResult{}, err
	}
	return policy.ToolResult{Text: fmt.Sprintf("Updated persistent memory (%d bytes).", len(content))}, nil
}

func (m *memoryState) openMemoryRoot() (*os.Root, error) {
	if m.options.DataDir == "" {
		return nil, fail(policy.PermissionDenied, "The memory data directory is unavailable.")
	}
	return os.OpenRoot(m.options.DataDir)
}

func readMemoryFile(p rootedPath, read bool) (string, os.FileInfo, error) {
	before, err := p.stat()
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil || !read {
		return "", before, err
	}
	file, info, err := p.open()
	if err != nil {
		return "", nil, err
	}
	defer file.Close()
	data, err := readBounded(file, commandCaptureLimit)
	return string(data), info, err
}

func memoryUpdate(old string, args memoryWriteArgs) (string, error) {
	if args.Mode == "append" {
		return old + args.Content, nil
	}
	if args.Mode == "replace" {
		if args.Search != "" {
			return "", fail(policy.InvalidArgs, "search applies to edit mode.")
		}
		return args.Content, nil
	}
	if args.Search == "" {
		return "", fail(policy.InvalidArgs, "Edit mode requires a nonempty search string.")
	}
	switch strings.Count(old, args.Search) {
	case 0:
		return "", fail(policy.NotFound, "No exact memory match found.")
	case 1:
		return strings.Replace(old, args.Search, args.Content, 1), nil
	default:
		return "", retry(policy.Conflict, "Memory edit requires a unique match.")
	}
}

func checkMemoryLimit(size, limit int, unit string) error {
	if size > limit {
		return fail("limit_exceeded", fmt.Sprintf("Resulting size is %d %s and the maximum is %d %s.", size, unit, limit, unit))
	}
	return nil
}

func sessionFor(ctx context.Context, storage *store.Store) (store.Session, error) {
	scope := ScopeFromContext(ctx)
	if storage == nil || scope.SessionID == "" {
		return store.Session{}, fail(policy.PermissionDenied, "An active session is required.")
	}
	session, ok, err := storage.FindSession(ctx, scope.SessionID)
	if err != nil {
		return store.Session{}, err
	}
	if !ok {
		return store.Session{}, store.ErrNotFound
	}
	if scope.RoomID != "" && (session.RoomID != scope.RoomID || session.ThreadID != scope.ThreadID) {
		return store.Session{}, fail(policy.PermissionDenied, "The session does not match the current conversation.")
	}
	return session, nil
}

// NewContextUpdate exposes session context updates through the memory tool.
func NewContextUpdate(memory policy.Tool) policy.Tool {
	type args struct{ Mode, Content string }
	meta := policy.ToolMeta{Name: "context_update", Risk: policy.Medium}
	return tool[args]{meta, "Update the current session context.",
		object(schema{"mode": described("Append text, replace the target, or edit an exact match.", choice("append", "replace")), "content": described("Text to write.", str())}, "content"),
		func(ctx context.Context, args args) (policy.ToolResult, error) {
			if args.Mode == "" {
				args.Mode = "replace"
			}
			payload, err := json.Marshal(memoryWriteArgs{Target: "context", Mode: args.Mode, Content: args.Content})
			if err != nil {
				return policy.ToolResult{}, err
			}
			return memory.Execute(ctx, payload)
		}}
}
