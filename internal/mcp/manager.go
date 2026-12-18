package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ageage/internal/policy"
	"ageage/internal/sandbox"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultTimeout = 2 * time.Minute

type ServerConfig struct {
	Name, Command  string
	Args           []string
	Env            map[string]string
	Trusted        bool
	Timeout        time.Duration
	MaxSchemaBytes int
}

type Manager struct {
	servers map[string]*server
}

type server struct {
	config  ServerConfig
	gate    chan struct{}
	session *sdk.ClientSession
	tools   []*MCPTool
	stderr  *stderrTail
	health  atomic.Pointer[ServerHealth]
}

// NewManager records server configuration without launching any subprocesses.
func NewManager(configs []ServerConfig) (*Manager, error) {
	m := &Manager{servers: make(map[string]*server, len(configs))}
	names := make(map[string]bool, len(configs))
	for _, cfg := range configs {
		if strings.TrimSpace(cfg.Name) == "" || strings.TrimSpace(cfg.Command) == "" {
			return nil, errors.New("MCP server name and command are required")
		}
		name := segment(cfg.Name)
		if names[name] {
			return nil, fmt.Errorf("duplicate MCP server namespace %q", name)
		}
		names[name] = true
		if cfg.Timeout <= 0 {
			cfg.Timeout = defaultTimeout
		}
		cfg.Args = slices.Clone(cfg.Args)
		cfg.Env = maps.Clone(cfg.Env)
		m.servers[cfg.Name] = &server{config: cfg, gate: make(chan struct{}, 1)}
	}
	return m, nil
}

func segment(name string) string {
	var out strings.Builder
	for _, ch := range name {
		if ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-' {
			out.WriteRune(ch)
		} else if last := out.String(); !strings.HasSuffix(last, "_") {
			out.WriteByte('_')
		}
	}
	// Keep the double underscore reserved for namespace separators.
	if value := strings.Trim(out.String(), "_"); value != "" {
		return value
	}
	return "unnamed"
}

func (s *server) lock(ctx context.Context) error {
	select {
	case s.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			s.unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *server) unlock() { <-s.gate }

func (m *Manager) OpenServer(ctx context.Context, name string) ([]policy.Tool, error) {
	s, ok := m.servers[name]
	if !ok {
		return nil, fmt.Errorf("unknown MCP server %q", name)
	}
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer s.unlock()
	if s.session == nil {
		s.health.Store(&ServerHealth{name, "connecting", ""})
		if err := s.open(ctx); err != nil {
			s.health.Store(&ServerHealth{name, "error", err.Error()})
			return nil, err
		}
		s.health.Store(&ServerHealth{name, "connected", ""})
	}
	tools := make([]policy.Tool, len(s.tools))
	for i, tool := range s.tools {
		tools[i] = tool
	}
	return tools, nil
}

func (s *server) open(ctx context.Context) error {
	s.stderr = &stderrTail{}
	cmd := exec.Command(s.config.Command, s.config.Args...)
	cmd.Env = sandbox.SafeEnv(s.config.Env, nil)
	cmd.Stderr = s.stderr
	cmd.WaitDelay = 500 * time.Millisecond
	transport := &sdk.CommandTransport{Command: cmd, TerminateDuration: 500 * time.Millisecond}
	client := sdk.NewClient(&sdk.Implementation{Name: "AgeAge", Version: "3"}, nil)
	connectCtx, cancel := context.WithTimeout(ctx, s.config.Timeout)
	session, err := connectClient(connectCtx, client, transport)
	cancel()
	if err != nil {
		return s.diagnostic("connect", err)
	}
	listCtx, cancel := context.WithTimeout(ctx, s.config.Timeout)
	tools, err := s.list(listCtx, session)
	cancel()
	if err != nil {
		go func() { _ = session.Close() }()
		return s.diagnostic("list tools", err)
	}
	s.session, s.tools = session, tools
	return nil
}

func connectClient(ctx context.Context, client *sdk.Client, transport sdk.Transport) (*sdk.ClientSession, error) {
	type outcome struct {
		session *sdk.ClientSession
		err     error
	}
	done := make(chan outcome)
	go func() {
		session, err := client.Connect(ctx, transport, nil)
		select {
		case done <- outcome{session, err}:
		case <-ctx.Done():
			if session != nil {
				_ = session.Close()
			}
		}
	}()
	select {
	case value := <-done:
		return value.session, value.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *server) list(ctx context.Context, session *sdk.ClientSession) ([]*MCPTool, error) {
	var tools []*MCPTool
	seen, cursors := make(map[string]bool), make(map[string]bool)
	params := &sdk.ListToolsParams{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := session.ListTools(ctx, params)
		if err != nil {
			return nil, err
		}
		for _, definition := range page.Tools {
			if definition == nil || strings.TrimSpace(definition.Name) == "" {
				return nil, errors.New("server returned a tool without a name")
			}
			name := "mcp__" + segment(s.config.Name) + "__" + segment(definition.Name)
			if seen[name] {
				return nil, fmt.Errorf("duplicate namespaced tool %q", name)
			}
			seen[name] = true
			schema, err := CleanSchema(definition.InputSchema, s.config.MaxSchemaBytes)
			if err != nil {
				return nil, fmt.Errorf("tool %q: %w", definition.Name, err)
			}
			meta := policy.ToolMeta{Name: name, Risk: policy.High, Network: true, Timeout: s.config.Timeout, UntrustedMCP: !s.config.Trusted}
			if annotation := definition.Annotations; s.config.Trusted && annotation != nil {
				meta.ReadOnly = annotation.ReadOnlyHint
				meta.Idempotent = meta.ReadOnly || annotation.IdempotentHint
				meta.Network = annotation.OpenWorldHint == nil || *annotation.OpenWorldHint
				if meta.ReadOnly {
					meta.Risk = policy.Low
				} else if annotation.DestructiveHint != nil && !*annotation.DestructiveHint {
					meta.Risk = policy.Medium
				}
			}
			tools = append(tools, &MCPTool{server: s, session: session, stderr: s.stderr, original: definition.Name, description: definition.Description, schema: schema, meta: meta})
		}
		if page.NextCursor == "" {
			return tools, nil
		}
		if cursors[page.NextCursor] {
			return nil, errors.New("server repeated a tool list cursor")
		}
		cursors[page.NextCursor] = true
		params.Cursor = page.NextCursor
	}
}

func (s *server) diagnostic(operation string, err error) error {
	return diagnostic(s.config.Name, operation, err, s.stderr)
}

func diagnostic(serverName, operation string, err error, stderr *stderrTail) error {
	if tail := strings.TrimSpace(stderr.String()); tail != "" {
		return fmt.Errorf("MCP server %q %s: %w (stderr: %s)", serverName, operation, err, tail)
	}
	return fmt.Errorf("MCP server %q %s: %w", serverName, operation, err)
}

func (m *Manager) Close(name string) error {
	s, ok := m.servers[name]
	if !ok {
		return fmt.Errorf("unknown MCP server %q", name)
	}
	_ = s.lock(context.Background())
	defer s.unlock()
	if s.session == nil {
		return nil
	}
	err := s.session.Close()
	s.session, s.tools = nil, nil
	s.health.Store(nil)
	if err != nil {
		return s.diagnostic("close", err)
	}
	return nil
}

func (m *Manager) CloseAll() error {
	errs := make(chan error, len(m.servers))
	for name := range m.servers {
		go func() { errs <- m.Close(name) }()
	}
	var result error
	for range m.servers {
		result = errors.Join(result, <-errs)
	}
	return result
}

type stderrTail struct {
	mu         sync.Mutex
	data       [8192]byte
	next, size int
}

func (b *stderrTail) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if n >= len(b.data) {
		copy(b.data[:], p[n-len(b.data):])
		b.next, b.size = 0, len(b.data)
		return n, nil
	}
	first := copy(b.data[b.next:], p)
	copy(b.data[:], p[first:])
	b.next = (b.next + n) % len(b.data)
	b.size = min(len(b.data), b.size+n)
	return n, nil
}

func (b *stderrTail) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	start := (b.next - b.size + len(b.data)) % len(b.data)
	if start+b.size <= len(b.data) {
		return string(b.data[start : start+b.size])
	}
	return string(b.data[start:]) + string(b.data[:b.next])
}

type MCPTool struct {
	server                *server
	session               *sdk.ClientSession
	stderr                *stderrTail
	original, description string
	schema                json.RawMessage
	meta                  policy.ToolMeta
}

var _ policy.Tool = (*MCPTool)(nil)

func (t *MCPTool) Name() string { return t.meta.Name }
func (t *MCPTool) Description() string {
	if t.description != "" {
		return t.description
	}
	return "Call the " + t.original + " MCP tool."
}
func (t *MCPTool) Meta() policy.ToolMeta { return t.meta }
func (t *MCPTool) Parameters() any       { return slices.Clone(t.schema) }

func (t *MCPTool) Execute(ctx context.Context, args json.RawMessage) (policy.ToolResult, error) {
	if !json.Valid(args) || !strings.HasPrefix(strings.TrimSpace(string(args)), "{") {
		return policy.ToolResult{}, policy.ErrorEnvelope{Category: policy.InvalidArgs, Message: "MCP tool arguments must be a JSON object."}
	}
	ctx, cancel := context.WithTimeout(ctx, t.meta.Timeout)
	defer cancel()
	response, err := t.session.CallTool(ctx, &sdk.CallToolParams{Name: t.original, Arguments: args})
	if err != nil {
		category := policy.Internal
		if errors.Is(err, context.DeadlineExceeded) {
			category = policy.Timeout
		}
		return policy.ToolResult{}, policy.ErrorEnvelope{Category: category, Message: diagnostic(t.server.config.Name, "call tool", err, t.stderr).Error()}
	}
	return convertResult(response)
}

func convertResult(response *sdk.CallToolResult) (policy.ToolResult, error) {
	var result policy.ToolResult
	var text []string
	for _, item := range response.Content {
		switch item := item.(type) {
		case *sdk.TextContent:
			text = append(text, item.Text)
		case *sdk.ImageContent:
			result.Parts = append(result.Parts, policy.ImagePart{Data: item.Data, MIMEType: item.MIMEType})
		case *sdk.EmbeddedResource:
			if resource := item.Resource; resource != nil {
				if resource.URI != "" {
					result.Resources = append(result.Resources, resource.URI)
				}
				if resource.Text != "" {
					text = append(text, resource.Text)
				}
				if resource.Blob != nil && strings.HasPrefix(resource.MIMEType, "image/") {
					result.Parts = append(result.Parts, policy.ImagePart{Data: resource.Blob, MIMEType: resource.MIMEType})
				}
			}
		}
	}
	if response.StructuredContent != nil {
		data, err := json.Marshal(response.StructuredContent)
		if err != nil {
			return result, err
		}
		text = append(text, string(data))
	}
	result.Text = strings.Join(text, "\n")
	if response.IsError {
		message := result.Text
		if message == "" {
			message = "The MCP server reported a tool error."
		}
		return result, policy.ErrorEnvelope{Category: policy.Internal, Message: message}
	}
	return result, nil
}

type ServerHealth struct{ Server, State, LastError string }

func (m *Manager) Health() []ServerHealth {
	result := make([]ServerHealth, 0, len(m.servers))
	for _, name := range slices.Sorted(maps.Keys(m.servers)) {
		if value := m.servers[name].health.Load(); value != nil {
			result = append(result, *value)
		} else {
			result = append(result, ServerHealth{name, "idle", ""})
		}
	}
	return result
}
