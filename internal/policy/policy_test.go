package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const approver = "@approver:example.org"

type testTool struct {
	name    string
	meta    ToolMeta
	execute func(context.Context, json.RawMessage) (ToolResult, error)
}

func (t testTool) Name() string        { return t.name }
func (t testTool) Description() string { return "Test tool" }
func (t testTool) Parameters() any     { return map[string]any{"type": "object"} }
func (t testTool) Meta() ToolMeta      { return t.meta }

func (t testTool) Execute(ctx context.Context, args json.RawMessage) (ToolResult, error) {
	if t.execute != nil {
		return t.execute(ctx, args)
	}
	return ToolResult{Text: string(args)}, nil
}

type compositeTool struct {
	testTool
	classify func(json.RawMessage) (ActionInfo, error)
}

func (t compositeTool) ClassifyAction(args json.RawMessage) (ActionInfo, error) {
	return t.classify(args)
}

func testConfig(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	return Config{
		PolicyVersion: "v1", WorkDir: root, HomeDir: root, RW: []string{root},
		ConfigDir: filepath.Join(root, "config"),
		ParseArgs: func(raw string) (json.RawMessage, error) {
			if !json.Valid([]byte(raw)) {
				return nil, errors.New("invalid JSON")
			}
			return json.RawMessage(raw), nil
		},
	}
}

func dispatchRequest(tool, args string) DispatchRequest {
	return DispatchRequest{
		Tool: tool, Args: args, RoomID: "!room", ThreadID: "$thread", SessionID: "session",
		RunID: "run", ApproverID: approver,
	}
}

func envelope(t *testing.T, err error, category string) *ErrorEnvelope {
	t.Helper()
	var result *ErrorEnvelope
	if !errors.As(err, &result) || result.Category != category {
		t.Fatalf("error = %#v, want category %q", err, category)
	}
	return result
}

func dispatcher(t *testing.T, cfg Config, tools ...Tool) *ToolDispatcher {
	t.Helper()
	d, err := NewToolDispatcher(cfg, tools...)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDispatcherCeilingAndIntersection(t *testing.T) {
	cfg := testConfig(t)
	readOnly := filepath.Join(cfg.WorkDir, "reference")
	if err := os.Mkdir(readOnly, 0700); err != nil {
		t.Fatal(err)
	}
	cfg.RO = []string{readOnly}
	cfg.Rules = []Rule{{Tool: "**", Action: Allow}}
	var parseCalls int
	parse := cfg.ParseArgs
	cfg.ParseArgs = func(raw string) (json.RawMessage, error) {
		parseCalls++
		return parse(strings.ReplaceAll(raw, ",}", "}"))
	}
	d := dispatcher(t, cfg,
		testTool{name: "file_read", meta: ToolMeta{ReadOnly: true}},
		testTool{name: "file_write"},
	)
	for _, tc := range []struct{ tool, args string }{
		{"file_read", `{"path":"../escape"}`},
		{"file_read", `{"path":"notes/.git/HEAD"}`},
		{"file_read", `{"path":"config"}`},
		{"file_read", `{"path":"config/master.key"}`},
		{"file_read", `{"path":"config/credentials.toml"}`},
		{"file_read", `{"path":"config/config.toml"}`},
		{"file_write", `{"path":"reference/new-file"}`},
	} {
		req := dispatchRequest(tc.tool, tc.args)
		req.ParentTools = []string{}
		_, err := d.Dispatch(t.Context(), req)
		if got := envelope(t, err, PermissionDenied); strings.Contains(got.Message, "tool set") {
			t.Fatalf("tool-set check ran before the ceiling for %s", tc.args)
		}
	}
	if parseCalls != 0 {
		t.Fatalf("parser called before ceiling and tool-set checks: %d", parseCalls)
	}
	if runtimeSymlink(t, filepath.Join(t.TempDir(), "private"), filepath.Join(cfg.WorkDir, "link")) {
		_, err := d.Dispatch(t.Context(), dispatchRequest("file_read", `{"path":"link"}`))
		envelope(t, err, PermissionDenied)
	}
	req := dispatchRequest("file_read", `{"path":"notes/test","number":9007199254740993,}`)
	req.AllowedTools, req.ParentTools = []string{"file_read"}, []string{"file_write"}
	_, err := d.Dispatch(t.Context(), req)
	envelope(t, err, PermissionDenied)
	req.ParentTools = []string{"file_read"}
	result, err := d.Dispatch(t.Context(), req)
	if err != nil || !strings.Contains(result.Text, "9007199254740993") || !strings.Contains(result.Text, "notes/test") {
		t.Fatalf("normalized dispatch = %+v, %v", result, err)
	}
	_, err = d.Dispatch(t.Context(), dispatchRequest("file_read", `{"path":"../outside",}`))
	envelope(t, err, PermissionDenied)
	_, err = d.Dispatch(t.Context(), dispatchRequest("file_read", `{"path":"ok","path":"other"}`))
	envelope(t, err, InvalidArgs)
	_, err = d.Dispatch(t.Context(), dispatchRequest("file_read", `[]`))
	envelope(t, err, InvalidArgs)
}

func runtimeSymlink(t *testing.T, target, path string) bool {
	t.Helper()
	if err := os.WriteFile(target, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Logf("symlink unavailable: %v", err)
		return false
	}
	return true
}

func TestDispatcherClassificationAndFirstMatch(t *testing.T) {
	cfg := testConfig(t)
	cfg.PathFields = map[string][]PathField{"file_ops": {{Name: "path"}}}
	cfg.Rules = []Rule{
		{Tool: "file_*", Path: "~/notes/private/**", Action: Deny},
		{Tool: "file_*", Path: "~/notes/**", Action: Allow},
		{Tool: "mcp__**", Action: Allow},
	}
	composite := compositeTool{testTool: testTool{name: "file_ops"}, classify: func(args json.RawMessage) (ActionInfo, error) {
		if strings.Contains(string(args), "inspect") {
			return ActionInfo{Meta: ToolMeta{ReadOnly: true, Risk: Low}, ActionKey: "inspect"}, nil
		}
		return ActionInfo{Meta: ToolMeta{Risk: High}, ActionKey: "edit"}, nil
	}}
	d := dispatcher(t, cfg, composite, testTool{name: "mcp__untrusted__read", meta: ToolMeta{ReadOnly: true, UntrustedMCP: true}},
		testTool{name: "web_fetch", meta: ToolMeta{ReadOnly: true, Network: true}})
	for _, tc := range []struct{ tool, args, category string }{
		{"file_ops", `{"action":"inspect","path":"notes/regular"}`, ""},
		{"file_ops", `{"action":"edit","path":"notes/regular"}`, ""},
		{"file_ops", `{"action":"inspect","path":"notes/private/doc"}`, PermissionDenied},
		{"file_ops", `{"action":"inspect","path":"regular"}`, ""},
		{"file_ops", `{"action":"edit","path":"regular"}`, ApprovalDenied},
		{"mcp__untrusted__read", `{}`, ApprovalDenied},
		{"web_fetch", `{}`, ApprovalDenied},
	} {
		t.Run(tc.tool+tc.args, func(t *testing.T) {
			req := dispatchRequest(tc.tool, tc.args)
			req.Unattended = true
			_, err := d.Dispatch(t.Context(), req)
			if tc.category != "" {
				envelope(t, err, tc.category)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	cfg.PolicyVersion, cfg.DenyNetwork = "v2", true
	if err := d.UpdatePolicy(cfg); err != nil {
		t.Fatal(err)
	}
	_, err := d.Dispatch(t.Context(), dispatchRequest("web_fetch", "{}"))
	envelope(t, err, NetworkBlocked)
}

func TestApprovalResolution(t *testing.T) {
	manager := NewApprovalManager([]string{approver, "@other:example.org"})
	base := ApprovalRequest{
		ApproverID: approver, RoomID: "!room", ThreadID: "$thread", SessionID: "session",
		RunID: "run", PolicyVersion: "v1", ArgsHash: "hash", Tool: "file_write",
		ActionKey: "file_write", CanonicalScope: "/notes/file",
	}
	untrusted := base
	untrusted.ApproverID = "@stranger:example.org"
	_, err := manager.Register(untrusted)
	envelope(t, err, ApprovalDenied)
	register := func(event string, request ApprovalRequest) ApprovalRequest {
		t.Helper()
		req, err := manager.Register(request)
		if err != nil {
			t.Fatal(err)
		}
		if err := manager.BindEvent(req, event); err != nil {
			t.Fatal(err)
		}
		return req
	}
	first := register("$first", base)
	base.AllowAlways = true
	second := register("$second", base)
	reply := ApprovalReply{RoomID: "!room", ThreadID: "$thread", SessionID: "session", SenderID: "@stranger:example.org", Body: "y"}
	envelope(t, manager.Resolve(reply), ApprovalDenied)
	reply.SenderID = "@other:example.org"
	if got := envelope(t, manager.Resolve(reply), ApprovalDenied); !strings.Contains(got.Hint, "Reply directly") {
		t.Fatalf("unexpected ambiguity hint: %+v", got)
	}
	reply.ReplyToEventID, reply.Body = "$unknown", "y "+first.RequestID
	envelope(t, manager.Resolve(reply), NotFound)
	reply.ReplyToEventID, reply.Body = "$first", "y"
	envelope(t, manager.Resolve(reply), ApprovalDenied)
	reply.SenderID = approver
	reply.Body = "a"
	envelope(t, manager.Resolve(reply), ApprovalDenied)
	reply.ThreadID, reply.Body = "$wrong", "y"
	envelope(t, manager.Resolve(reply), NotFound)
	reply.ThreadID, reply.SessionID = "$thread", "wrong"
	envelope(t, manager.Resolve(reply), NotFound)
	reply.SessionID = "session"
	if err := manager.Resolve(reply); err != nil {
		t.Fatal(err)
	}
	envelope(t, manager.Resolve(reply), NotFound)
	tampered := first
	tampered.ArgsHash = "different"
	envelope(t, manager.Await(t.Context(), tampered), ApprovalDenied)
	var successes atomic.Int32
	var wait sync.WaitGroup
	for range 2 {
		wait.Go(func() {
			if manager.Await(t.Context(), first) == nil {
				successes.Add(1)
			}
		})
	}
	wait.Wait()
	if successes.Load() != 1 {
		t.Fatalf("successful consumers = %d", successes.Load())
	}
	reply.ReplyToEventID, reply.Body = "", "a "+second.RequestID
	if err := manager.Resolve(reply); err != nil {
		t.Fatal(err)
	}
	resolved := second
	resolved.ApproverID = reply.SenderID
	if err := manager.Await(t.Context(), second); err != nil || !manager.HasGrant(resolved) {
		t.Fatalf("grant missing: %v", err)
	}
	for _, mutate := range []func(*ApprovalRequest){
		func(r *ApprovalRequest) { r.RoomID = "another" },
		func(r *ApprovalRequest) { r.ThreadID = "another" },
		func(r *ApprovalRequest) { r.Tool = "another" },
	} {
		other := resolved
		mutate(&other)
		if manager.HasGrant(other) {
			t.Fatal("grant crossed room, thread or tool boundary")
		}
	}
	crossScope, crossApprover, crossVersion := resolved, second, resolved
	crossApprover.ApproverID = "@other:example.org"
	crossScope.CanonicalScope, crossVersion.PolicyVersion = "/notes/other", "v2"
	if manager.HasGrant(crossScope) || manager.HasGrant(crossApprover) || manager.HasGrant(crossVersion) {
		t.Fatal("grant escaped its binding")
	}
	manager.RevokeForPolicyVersion("v1")
	if manager.HasGrant(resolved) {
		t.Fatal("grant survived policy revocation")
	}
}

func TestDispatcherApprovalLifecycle(t *testing.T) {
	cfg := testConfig(t)
	cfg.Approvals = NewApprovalManager([]string{approver})
	cfg.ApprovalTimeout = 2 * time.Second
	cards := make(chan ApprovalRequest, 1)
	cfg.SendApproval = func(_ context.Context, req ApprovalRequest) (string, error) {
		cards <- req
		return req.RequestID, nil
	}
	var executions atomic.Int32
	d := dispatcher(t, cfg, testTool{name: "file_write", execute: func(_ context.Context, args json.RawMessage) (ToolResult, error) {
		executions.Add(1)
		return ToolResult{Text: string(args)}, nil
	}})
	req := dispatchRequest("file_write", `{"path":"note","content":"first"}`)
	req.Unattended = true
	_, err := d.Dispatch(t.Context(), req)
	envelope(t, err, ApprovalDenied)
	if len(cards) != 0 || executions.Load() != 0 {
		t.Fatal("unattended call sent a card or executed")
	}
	req.Unattended = false
	run := func(req DispatchRequest) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := d.Dispatch(t.Context(), req)
			done <- err
		}()
		return done
	}
	answer := func(card ApprovalRequest, body string) {
		t.Helper()
		reply := ApprovalReply{
			RoomID: req.RoomID, ThreadID: req.ThreadID, SessionID: req.SessionID, SenderID: approver,
			ReplyToEventID: card.RequestID, Body: body,
		}
		until := time.Now().Add(time.Second)
		for time.Now().Before(until) {
			err := cfg.Approvals.Resolve(reply)
			if err == nil {
				return
			}
			envelope(t, err, NotFound)
			time.Sleep(time.Millisecond)
		}
		t.Fatal("could not answer the approval card")
	}
	done := run(req)
	card := <-cards
	if !card.AllowAlways || len(card.ArgsHash) != 64 || card.CanonicalScope != filepath.Join(cfg.WorkDir, "note") {
		t.Fatalf("unexpected card = %+v", card)
	}
	answer(card, "a")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	req.Args = `{"content":"second","path":"note"}`
	if _, err := d.Dispatch(t.Context(), req); err != nil || len(cards) != 0 || executions.Load() != 2 {
		t.Fatalf("cached approval failed: %v, executions = %d", err, executions.Load())
	}
	cfg.PolicyVersion = "v2"
	if err := d.UpdatePolicy(cfg); err != nil {
		t.Fatal(err)
	}
	done = run(req)
	updated := <-cards
	if cfg.Approvals.HasGrant(card) || updated.PolicyVersion != "v2" || updated.ArgsHash == card.ArgsHash {
		t.Fatalf("approval under updated policy = %+v", updated)
	}
	cfg.PolicyVersion = "v3"
	if err := d.UpdatePolicy(cfg); err != nil {
		t.Fatal(err)
	}
	envelope(t, <-done, ApprovalDenied)
	if executions.Load() != 2 {
		t.Fatal("stale approval executed")
	}
}

func TestScopedCredentialsAndScrubbing(t *testing.T) {
	cfg := testConfig(t)
	cfg.ConfigDir = t.TempDir()
	cfg.Rules = []Rule{{Tool: "bash", Command: "echo {{cred:service}}", Action: Allow}, {Tool: "**", Action: Allow}}
	cfg.Credentials = []CredentialRule{
		{Tool: "remote", ActionKey: "remote/send", CanonicalScope: "https://service.example.org", Field: "token", Name: "service"},
		{Tool: "bash", ActionKey: "bash", CanonicalScope: "anything", Field: "command", Name: "service"},
	}
	var lookups int
	cfg.LookupCredential = func(_ context.Context, name string) (string, error) {
		lookups++
		if name != "service" {
			t.Fatalf("looked up unauthorized credential %q", name)
		}
		return "secret-value", nil
	}
	cfg.Scrub = func(s string) string { return strings.ReplaceAll(s, "stored-secret", "[REDACTED]") }
	remote := compositeTool{
		testTool: testTool{name: "remote", execute: func(_ context.Context, args json.RawMessage) (ToolResult, error) {
			if !strings.Contains(string(args), "secret-value") {
				t.Fatalf("tool missing explicitly scoped credential: %s", args)
			}
			return ToolResult{
					Text: "secret-value stored-secret", Resources: []string{"secret-value"},
					Parts: []ImagePart{{URL: "secret-value", MIMEType: "stored-secret", Data: []byte("secret-value")}},
				}, fmt.Errorf("tool failed: %w", ErrorEnvelope{
					Category: Conflict, Retryable: true, Message: "secret-value", Hint: "stored-secret",
				})
		}},
		classify: func(args json.RawMessage) (ActionInfo, error) {
			var fields struct{ URL string }
			if err := json.Unmarshal(args, &fields); err != nil {
				return ActionInfo{}, err
			}
			return ActionInfo{Meta: ToolMeta{Network: true}, CanonicalScope: fields.URL, ActionKey: "send"}, nil
		},
	}
	d := dispatcher(t, cfg, remote, testTool{name: "bash"})
	for _, req := range []DispatchRequest{
		dispatchRequest("remote", `{"token":"{{cred:service}}","url":"https://other.example.org"}`),
		dispatchRequest("remote", `{"token":"{{cred:other}}","url":"https://service.example.org"}`),
		dispatchRequest("remote", `{"token":{"value":"{{cred:service}}"},"url":"https://service.example.org"}`),
	} {
		_, err := d.Dispatch(t.Context(), req)
		envelope(t, err, PermissionDenied)
	}
	if _, err := d.Dispatch(t.Context(), dispatchRequest("bash", `{"command":"echo {{cred:service}}"}`)); err != nil {
		t.Fatal(err)
	}
	if lookups != 0 {
		t.Fatalf("blocked calls loaded %d credentials", lookups)
	}
	result, err := d.Dispatch(t.Context(), dispatchRequest("remote", `{"token":"{{cred:service}}","url":"https://service.example.org"}`))
	failure := envelope(t, err, Conflict)
	encoded, marshalErr := json.Marshal(failure)
	if marshalErr != nil || !strings.Contains(string(encoded), `"error":{"category":"conflict","retryable":true`) {
		t.Fatalf("error JSON = %s, %v", encoded, marshalErr)
	}
	for _, value := range []string{result.Text, result.Resources[0], result.Parts[0].URL, result.Parts[0].MIMEType, failure.Message, failure.Hint} {
		if strings.Contains(value, "secret") {
			t.Fatalf("credential leaked: %s", value)
		}
	}
	if string(result.Parts[0].Data) != "secret-value" {
		t.Fatal("binary payload changed")
	}
	if lookups != 1 {
		t.Fatalf("credential lookups = %d", lookups)
	}
}

func TestApprovalTimeoutAndToolDeadline(t *testing.T) {
	manager := NewApprovalManager([]string{approver})
	request, err := manager.Register(ApprovalRequest{
		RoomID: "!room", SessionID: "s", RunID: "r", ApproverID: approver,
		PolicyVersion: "v1", Tool: "write", ArgsHash: "hash",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	envelope(t, manager.Await(ctx, request), ApprovalTimeout)
	if err := manager.BindEvent(request, "$late"); err == nil {
		t.Fatal("timed out card could still be bound")
	}

	cfg := testConfig(t)
	d := dispatcher(t, cfg, testTool{
		name: "wait", meta: ToolMeta{ReadOnly: true, Timeout: 5 * time.Millisecond},
		execute: func(ctx context.Context, _ json.RawMessage) (ToolResult, error) {
			<-ctx.Done()
			return ToolResult{}, ctx.Err()
		},
	})
	_, err = d.Dispatch(t.Context(), dispatchRequest("wait", "{}"))
	if failure := envelope(t, err, Timeout); !failure.Retryable {
		t.Fatal("timeout should be retryable")
	}
}

func TestDispatcherDisablesAlwaysForSensitiveActions(t *testing.T) {
	cfg := testConfig(t)
	cfg.ConfigDir = t.TempDir()
	cfg.Credentials = []CredentialRule{{Tool: "remote", ActionKey: "remote/read", CanonicalScope: "service", Field: "token", Name: "some-token"}}
	cfg.LookupCredential = func(context.Context, string) (string, error) { return "secret", nil }
	manager := NewApprovalManager([]string{approver})
	cfg.Approvals = manager
	var cards []ApprovalRequest
	cfg.SendApproval = func(_ context.Context, req ApprovalRequest) (string, error) {
		cards = append(cards, req)
		return "", errors.New("card delivery failed")
	}
	d := dispatcher(t, cfg,
		testTool{name: "bash", meta: ToolMeta{Risk: High}},
		testTool{name: "file_delete", meta: ToolMeta{Risk: High}},
		testTool{name: "browser_action", meta: ToolMeta{Risk: High}},
		testTool{name: "mcp__foreign__read", meta: ToolMeta{ReadOnly: true, Risk: Low, UntrustedMCP: true}},
		compositeTool{
			testTool: testTool{name: "send"},
			classify: func(json.RawMessage) (ActionInfo, error) {
				return ActionInfo{ActionKey: "send", CanonicalScope: "other-domain", CrossDomain: true}, nil
			},
		},
		compositeTool{
			testTool: testTool{name: "remote"},
			classify: func(json.RawMessage) (ActionInfo, error) {
				return ActionInfo{ActionKey: "read", Meta: ToolMeta{ReadOnly: true}, CanonicalScope: "service"}, nil
			},
		},
	)
	requests := []DispatchRequest{
		dispatchRequest("bash", `{"command":"rm -rf test"}`),
		dispatchRequest("send", `{}`),
		dispatchRequest("file_delete", `{"path":"test.txt"}`),
		dispatchRequest("browser_action", `{}`),
		dispatchRequest("mcp__foreign__read", `{}`),
		dispatchRequest("remote", `{"token":"{{cred:some-token}}"}`),
	}
	for _, req := range requests {
		_, err := d.Dispatch(t.Context(), req)
		envelope(t, err, ApprovalDenied)
	}
	if len(cards) != len(requests) {
		t.Fatalf("sent %d cards, want %d", len(cards), len(requests))
	}
	for _, card := range cards {
		if card.AllowAlways {
			t.Errorf("card for %s allowed a session grant", card.Tool)
		}
		envelope(t, manager.Await(t.Context(), card), ApprovalDenied)
	}
}

func TestMemoryWriteDefaultAndOverride(t *testing.T) {
	cfg := testConfig(t)
	write := testTool{name: "memory_write"}
	req := dispatchRequest("memory_write", `{"target":"context","mode":"replace","content":"notes"}`)
	req.Unattended = true
	if _, err := dispatcher(t, cfg, write).Dispatch(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	cfg.Rules = []Rule{{Tool: "memory_write", Action: Deny}}
	_, err := dispatcher(t, cfg, write).Dispatch(t.Context(), req)
	envelope(t, err, PermissionDenied)
}

func TestScrubbingPreservesErrorCategories(t *testing.T) {
	for _, category := range []string{"limit_exceeded", "upstream_error"} {
		_, err := scrubResult(ToolResult{}, failure(category, "message"), nil, nil)
		envelope(t, err, category)
	}
}

func TestMultiApproverSessionGrantReuseAndRevocation(t *testing.T) {
	manager := NewApprovalManager([]string{"@a:example.org", "@b:example.org"})
	cfg := testConfig(t)
	cfg.Approvals = manager
	sent := 0
	cfg.SendApproval = func(_ context.Context, req ApprovalRequest) (string, error) {
		sent++
		go func() {
			for range 100 {
				if manager.Resolve(ApprovalReply{
					RoomID: req.RoomID, ThreadID: req.ThreadID, SessionID: req.SessionID,
					SenderID: "@b:example.org", Body: "a " + req.RequestID,
				}) == nil {
					return
				}
				time.Sleep(time.Millisecond)
			}
			t.Error("could not resolve approval")
		}()
		return "$card" + string(rune('0'+sent)), nil
	}
	tool := compositeTool{
		testTool: testTool{name: "file_write", meta: ToolMeta{Name: "file_write", Risk: Medium}},
		classify: func(json.RawMessage) (ActionInfo, error) {
			return ActionInfo{
				Meta: ToolMeta{Name: "file_write", Risk: Medium}, ActionKey: "write",
				CanonicalScope: cfg.RW[0], Summary: "write",
			}, nil
		},
	}
	d := dispatcher(t, cfg, tool)
	req := dispatchRequest("file_write", `{"path":"note.txt"}`)
	req.ApproverID = "" // non-approver triggered run
	if _, err := d.Dispatch(t.Context(), req); err != nil {
		t.Fatalf("first dispatch failed: %v", err)
	}
	if _, err := d.Dispatch(t.Context(), req); err != nil {
		t.Fatalf("second dispatch failed: %v", err)
	}
	if sent != 1 {
		t.Fatalf("expected 1 approval card (reusing @b's 'a' grant), got %d", sent)
	}
	// Revoking @b must immediately invalidate @b's grant.
	manager.SetApproverUsers([]string{"@a:example.org"})
	if manager.HasGrant(ApprovalRequest{
		RoomID: req.RoomID, ThreadID: req.ThreadID, Tool: req.Tool, SessionID: req.SessionID, PolicyVersion: cfg.PolicyVersion,
		ActionKey: "file_write/write", CanonicalScope: cfg.RW[0], AllowAlways: true,
	}) {
		t.Fatal("revoked approver's grant should no longer match")
	}
}

func TestPolicyCanonicalRulesAndDefaultPaths(t *testing.T) {
	cfg := testConfig(t)
	cfg.ConfigDir = ""
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(cfg.WorkDir, alias); err != nil {
		t.Fatal(err)
	}
	cfg.WorkDir, cfg.HomeDir = alias, alias
	cfg.Rules = []Rule{{Path: "~/**", Action: Deny}}
	d := dispatcher(t, cfg, testTool{name: "bash"}, testTool{name: "grep"}, testTool{name: "glob"})
	for _, tool := range []string{"bash", "grep", "glob"} {
		_, err := d.Dispatch(t.Context(), dispatchRequest(tool, "{}"))
		if denial := envelope(t, err, PermissionDenied); !strings.Contains(denial.Message, "policy denies") {
			t.Fatalf("%s: %v", tool, err)
		}
	}
}

func TestPolicyMultiPathQuantifiers(t *testing.T) {
	paths := []checkedPath{{path: "/work/public"}, {path: "/work/private/doc"}}
	info := ActionInfo{Meta: ToolMeta{Name: "copy"}}
	for _, action := range []Action{Allow, Ask, Deny} {
		cfg := Config{Rules: []Rule{{Path: "/work/private/**", Action: action}}}
		want := action
		if action == Allow {
			want = Ask
		}
		if got := cfg.evaluate(info, paths, ""); got != want {
			t.Errorf("%s yielded %s, want %s", action, got, want)
		}
	}
}

func TestPolicyCommandPatterns(t *testing.T) {
	for _, tc := range []struct {
		action           Action
		pattern, command string
		want             bool
	}{
		{Deny, "rm *", "rm -rf /home/u/notes", true},
		{Deny, "*", "", false},
		{Ask, "git ?tatus", "git status", true},
		{Allow, "git *", "git status", false},
		{Allow, "git status; true", "git status; true", true},
	} {
		if got := commandMatches(Rule{Action: tc.action, Command: tc.pattern}, tc.command); got != tc.want {
			t.Errorf("%+v: got %t", tc, got)
		}
	}
	for _, separator := range []string{";", "&&", "||", "|", "`", "$(", "\n", "\r"} {
		if commandMatches(Rule{Action: Allow, Command: "git *"}, "git status"+separator+" true") {
			t.Errorf("wildcard allow accepted separator %q", separator)
		}
	}
}

func TestRemotePathArgumentsAreOpaque(t *testing.T) {
	for _, name := range []string{"mcp__remote__read", "web_fetch", "browser_action"} {
		d := dispatcher(t, testConfig(t), testTool{name: name, meta: ToolMeta{ReadOnly: true}})
		const raw = `{"cwd":42,"path":"/foreign/instance.lock"}`
		got, err := d.Dispatch(t.Context(), dispatchRequest(name, raw))
		if err != nil || got.Text != raw {
			t.Fatalf("%s: %+v, %v", name, got, err)
		}
	}
}

func TestStalePolicyCannotRegisterApproval(t *testing.T) {
	cfg := testConfig(t)
	cfg.Approvals = NewApprovalManager([]string{approver})

	current := true
	cfg.IsCurrent = func() bool { return current }
	cfg.SendApproval = func(context.Context, ApprovalRequest) (string, error) {
		t.Fatal("stale approval was sent")
		return "", nil
	}
	d := dispatcher(t, cfg, compositeTool{testTool: testTool{name: "test"}, classify: func(json.RawMessage) (ActionInfo, error) {
		current = false
		return ActionInfo{ActionKey: "test"}, nil
	}})
	_, err := d.Dispatch(t.Context(), dispatchRequest("test", "{}"))
	envelope(t, err, ApprovalDenied)
	if cfg.Approvals.PendingCount() != 0 {
		t.Fatal("registered a stale approval")
	}
}

func TestPolicyProtectsJournalAndInstanceLockCaseInsensitively(t *testing.T) {
	cfg := testConfig(t)
	cfg.ProtectedPaths = []string{filepath.Join(cfg.WorkDir, "ageage.db-journal"), filepath.Join(cfg.WorkDir, "instance.lock")}
	d := dispatcher(t, cfg, testTool{name: "file_read", meta: ToolMeta{ReadOnly: true}})
	for _, path := range []string{"AgeAge.DB-JOURNAL", "Instance.Lock"} {
		_, err := d.Dispatch(t.Context(), dispatchRequest("file_read", fmt.Sprintf(`{"path":%q}`, path)))
		envelope(t, err, PermissionDenied)
	}
}
