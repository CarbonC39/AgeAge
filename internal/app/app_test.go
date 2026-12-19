//go:build unix

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ageage/internal/config"
	"ageage/internal/creds"
	"ageage/internal/ctl"
	"ageage/internal/llm"
	"ageage/internal/matrix"
	"ageage/internal/mcp"
	"ageage/internal/policy"
	"ageage/internal/store"
	"ageage/internal/tools"
	"ageage/internal/workflow"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func testPaths(t *testing.T) config.InstancePaths {
	t.Helper()
	base, err := os.MkdirTemp("", "ageage-app-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	paths, err := config.ResolvePaths("integration", filepath.Join(base, "config"), filepath.Join(base, "data"), filepath.Join(base, "run"))
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.EnsureDirectories(); err != nil {
		t.Fatal(err)
	}
	return paths
}

func writeFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func fakeSearchExecutables(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"rg", "fd"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func apiStatus(t *testing.T, err error, status int) {
	t.Helper()
	var failure *ctl.APIError
	if !errors.As(err, &failure) || failure.Status != status {
		t.Fatalf("expected HTTP %d, got %v", status, err)
	}
}

func TestDaemonControlLifecycle(t *testing.T) {
	fakeSearchExecutables(t)
	paths := testPaths(t)
	work := filepath.Join(paths.DataDir, "work")
	must(t, os.Mkdir(work, 0700))
	outputFile := filepath.Join(work, "result.txt")
	var calls atomic.Int32
	waiting := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer model-secret" {
			t.Errorf("unexpected LLM request path or authorization")
			http.Error(w, "bad request", 400)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("hold until shutdown")) {
			close(waiting)
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch calls.Add(1) {
		case 1, 2:
			name, args := "file_write", map[string]string{"path": outputFile, "content": "Integration payload"}
			if calls.Load() == 2 {
				name, args = "file_read", map[string]string{"path": outputFile}
			}
			raw, _ := json.Marshal(args)
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call-%d","type":"function","function":{"name":%q,"arguments":%q}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":25,"completion_tokens":10,"total_tokens":35}}`, calls.Load(), name, raw)
		default:
			if !bytes.Contains(body, []byte("Integration payload")) {
				t.Error("the model did not receive the file_read result")
			}
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"File verified."},"finish_reason":"stop"}],"usage":{"prompt_tokens":24,"completion_tokens":5,"total_tokens":29}}`)
		}
	}))
	defer server.Close()
	t.Setenv("AGEAGE_TEST_MODEL_KEY", "model-secret")
	valid := fmt.Sprintf(`
[llm]
base_url = %q
model = "fake-model"
api_key = "env:AGEAGE_TEST_MODEL_KEY"
[tools]
always = ["fs", "send_file"]
[tools.bash]
approval = "always"

[sandbox]
backend = "none"
network = "allow"
rw = [%q]
[[permissions]]
match = {tool = "file_write"}
action = "allow"
[[permissions]]
match = {tool = "send_file"}
action = "allow"
`, server.URL+"/v1", work)
	writeFile(t, paths.ConfigFile(), valid)
	workflows := filepath.Join(paths.ExtDir(), "workflows")
	must(t, os.MkdirAll(workflows, 0700))
	workflowPath := filepath.Join(workflows, "report.star")
	writeFile(t, workflowPath, fmt.Sprintf(`def run(input):
    notify("Workflow notification")
    tool("send_file", path=%q, caption="Output")
    return "Original workflow"
`, outputFile))
	_, err := creds.EnsureKey(paths.MasterKeyFile(), paths.CredentialsFile())
	must(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- RunDaemon(ctx, Options{Paths: paths, MaxConcurrentRuns: 1}) }()
	client := ctl.NewClient(paths.SocketPath())
	defer client.Close()
	controlCtx, finish := context.WithTimeout(t.Context(), 10*time.Second)
	defer finish()
	var status StatusResult
	for {
		if err := client.Status(controlCtx, &status); err == nil {
			break
		}
		select {
		case err := <-stopped:
			t.Fatalf("daemon failed during startup: %v", err)
		case <-controlCtx.Done():
			t.Fatal("daemon did not become ready")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if status.Config.Version != 1 || status.Instance != "integration" || status.Matrix.Enabled {
		t.Fatalf("unexpected initial status: %+v", status)
	}

	credential, err := client.SetCredential(controlCtx, ctl.CredentialRequest{Name: "example", Value: "vault-secret",
		Description: "Uses vault-secret", AllowedTools: []string{"web_search"}, AllowedHosts: []string{"example.com"}})
	must(t, err)
	names, err := client.ListCredentials(controlCtx)
	must(t, err)
	if credential.Description != "Uses [REDACTED]" || len(names) != 1 || names[0].Name != "example" || len(names[0].AllowedHosts) != 1 {
		t.Fatalf("unexpected credential metadata: %+v", names)
	}
	must(t, client.DeleteCredential(controlCtx, "example"))
	apiStatus(t, client.DeleteCredential(controlCtx, "example"), 404)

	var job jobView
	must(t, client.UpsertCron(controlCtx, ctl.CronUpsertRequest{Name: "later", After: "1h", TargetType: "task", Target: "Run later"}, "", &job))
	var jobs struct {
		Jobs []jobView `json:"jobs"`
	}
	must(t, client.ListCron(controlCtx, ctl.CronListOptions{IncludePaused: true, LimitRuns: 1}, &jobs))
	if len(jobs.Jobs) != 1 || jobs.Jobs[0].ID != job.ID || job.NextRunAt == nil {
		t.Fatalf("unexpected cron jobs: %+v", jobs.Jobs)
	}
	must(t, client.PauseCron(controlCtx, job.ID, &job))
	if !job.Paused {
		t.Fatal("expected paused job")
	}
	must(t, client.ResumeCron(controlCtx, job.ID, &job))
	if job.Paused {
		t.Fatal("expected resumed job")
	}
	must(t, client.DeleteCron(controlCtx, job.ID))
	var gc GCResult
	must(t, client.GC(controlCtx, ctl.GCRequest{DryRun: true}, &gc))
	if !gc.OK || !gc.DryRun {
		t.Fatalf("unexpected GC result: %+v", gc)
	}

	var run RunResult
	request := ctl.RunRequest{Prompt: "Write a file and read it back."}
	must(t, client.Run(controlCtx, request, "first", &run))
	data, err := os.ReadFile(outputFile)
	must(t, err)
	if run.Reply != "File verified." || run.TurnID == "" || run.Usage.Iterations != 3 || string(data) != "Integration payload" {
		t.Fatalf("unexpected run result: %+v, file %q", run, data)
	}
	var replay RunResult
	must(t, client.Run(controlCtx, request, "first", &replay))
	if replay.RunID != run.RunID || calls.Load() != 3 {
		t.Fatal("idempotent replay ran the model again")
	}

	var workflowRun RunResult
	must(t, client.Run(controlCtx, ctl.RunRequest{Workflow: "report.star"}, "", &workflowRun))
	if workflowRun.Reply != "Original workflow" || len(workflowRun.Notifications) != 1 || len(workflowRun.Files) != 1 ||
		workflowRun.Files[0].Path != outputFile || workflowRun.Files[0].Caption != "Output" {
		t.Fatalf("unexpected workflow output: %+v", workflowRun)
	}
	var manual jobRunView
	must(t, client.UpsertCron(controlCtx, ctl.CronUpsertRequest{Name: "report", After: "1h", TargetType: "workflow", Target: "report.star"}, "", &job))
	must(t, client.RunCron(controlCtx, job.ID, ctl.CronRunRequest{Wait: true}, "manual-test", &manual))
	if manual.Status != "succeeded" || manual.Trigger != "manual" || manual.Summary != "Original workflow" {
		t.Fatalf("unexpected manual cron output: %+v", manual)
	}
	must(t, client.DeleteCron(controlCtx, job.ID))
	writeFile(t, workflowPath, "def run(input):\n    return 'Updated workflow'\n")
	must(t, client.Run(controlCtx, ctl.RunRequest{Workflow: "report.star"}, "", &workflowRun))
	if workflowRun.Reply != "Original workflow" {
		t.Fatal("workflow edits applied before reload")
	}

	writeFile(t, paths.ConfigFile(), valid+"\n[unknown]\nvalue = true\n")
	var reload ReloadResult
	apiStatus(t, client.Reload(controlCtx, ctl.ReloadRequest{}, &reload), 412)
	must(t, client.Status(controlCtx, &status))
	if status.Config.Version != 1 || status.LLM.Model != "fake-model" {
		t.Fatalf("failed reload changed the snapshot: %+v", status.Config)
	}

	writeFile(t, paths.ConfigFile(), strings.Replace(valid, "fake-model", "updated-model", 1)+`
[matrix]
homeserver = "https://example.invalid"
user_id = "@updated:example.invalid"
access_token = "matrix-secret"
`)
	must(t, client.Reload(controlCtx, ctl.ReloadRequest{DryRun: true}, &reload))
	if reload.Applied || reload.ConfigVersion != 1 || !reload.RestartRequired {
		t.Fatalf("unexpected dry-run reload: %+v", reload)
	}
	must(t, client.Reload(controlCtx, ctl.ReloadRequest{}, &reload))
	must(t, client.Status(controlCtx, &status))
	if !reload.Applied || reload.ConfigVersion != 2 || !reload.RestartRequired ||
		!strings.Contains(strings.Join(reload.RestartFields, ","), "matrix.user_id") ||
		status.Matrix.Enabled || status.LLM.Model != "updated-model" {
		t.Fatalf("unexpected applied reload: %+v, status %+v", reload, status)
	}

	must(t, client.Run(controlCtx, ctl.RunRequest{Workflow: "report.star"}, "", &workflowRun))
	if workflowRun.Reply != "Updated workflow" {
		t.Fatal("workflow edits did not apply after reload")
	}

	runErr := make(chan error, 1)
	go func() {
		runErr <- client.Run(controlCtx, ctl.RunRequest{SessionID: run.SessionID, Prompt: "hold until shutdown"}, "", new(RunResult))
	}()
	select {
	case <-waiting:
	case <-controlCtx.Done():
		t.Fatal("model did not receive the active run")
	}
	apiStatus(t, client.Run(controlCtx, ctl.RunRequest{Prompt: "rate limited"}, "", new(RunResult)), 429)
	cancel()
	select {
	case err := <-runErr:
		apiStatus(t, err, 499)
	case <-controlCtx.Done():
		t.Fatal("active run did not terminate")
	}
	select {
	case err := <-stopped:
		must(t, err)
	case <-controlCtx.Done():
		t.Fatal("daemon did not shut down")
	}
	lock, err := ctl.AcquireInstanceLock(paths.LockPath())
	must(t, err)
	defer lock.Close()
	db, err := store.Open(paths.DBFile(), paths.StagedDir())
	must(t, err)
	defer db.Close()
	messages, err := db.ListMessages(controlCtx, run.SessionID)
	must(t, err)
	if len(messages) == 0 || !strings.Contains(messages[len(messages)-1].PayloadJSON, "Run canceled.") {
		t.Fatal("cancellation terminal state was not persisted")
	}
}

type sentMessage struct {
	room    id.RoomID
	payload map[string]any
}
type fakeMatrix struct {
	matrix.Transport
	sent chan sentMessage
}

func (f fakeMatrix) SendMessageEvent(_ context.Context, room id.RoomID, _ event.Type, payload any, _ ...mautrix.ReqSendEvent) (*mautrix.RespSendEvent, error) {
	f.sent <- sentMessage{room, payload.(map[string]any)}
	return &mautrix.RespSendEvent{EventID: "$card"}, nil
}

func TestMatrixBridges(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	paths := testPaths(t)
	db, err := store.Open(paths.DBFile(), paths.StagedDir())
	must(t, err)
	defer db.Close()
	const room, thread, requester, approver = "!room:test", "$thread", "@asker:test", "@approver:test"
	var uploads atomic.Int32
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/config"):
			fmt.Fprint(w, `{"m.upload.size":16}`)
		case strings.HasSuffix(r.URL.Path, "/upload"):
			uploads.Add(1)
			body, _ := io.ReadAll(r.Body)
			if string(body) != "audio" {
				t.Error("unexpected media content")
			}
			fmt.Fprint(w, `{"content_uri":"mxc://example.test/uploaded"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer httpServer.Close()
	client, err := mautrix.NewClient(httpServer.URL, "@bot:test", "test-token")
	must(t, err)
	a := &application{db: db, ctx: ctx, approvals: policy.NewApprovalManager([]string{approver})}
	matrixCfg := config.MatrixConfig{UserID: "@bot:test", Rooms: []string{room}, ApproverUsers: []string{approver}}
	a.active.Store(&snapshot{cfg: &config.Config{Matrix: matrixCfg}, policyCfg: policy.Config{PolicyVersion: "1"}})
	cb := matrixCallbacks{a}
	transport := fakeMatrix{sent: make(chan sentMessage, 8)}
	a.matrix, err = matrix.NewEngine(ctx, matrix.EngineOptions{Config: matrixCfg, Store: db, Transport: transport,
		Approvals: cb, AskUser: cb, Media: &matrix.MediaClient{Client: client}})
	must(t, err)
	defer a.matrix.Close(ctx)
	session, err := db.GetOrCreateActiveSession(ctx, room, thread)
	must(t, err)
	scope := &executionScope{matrix: true, requester: requester}
	defer a.unpin(scope)
	ctx = withRunScope(ctx, scope)
	ctx = tools.WithScope(ctx, tools.Scope{RoomID: room, ThreadID: thread, SessionID: session.ID})
	receive := func() sentMessage {
		t.Helper()
		select {
		case msg := <-transport.sent:
			return msg
		case <-ctx.Done():
			t.Fatal("Matrix event was not delivered")
			return sentMessage{}
		}
	}
	req, err := a.approvals.Register(policy.ApprovalRequest{RoomID: room, ThreadID: thread, SessionID: session.ID,
		ApproverID: approver, RunID: "run", PolicyVersion: "1", ArgsHash: "hash", Tool: "bash"})
	must(t, err)
	card, err := a.sendApproval(ctx, req)
	must(t, err)
	must(t, a.approvals.BindEvent(req, card))
	if msg := receive(); msg.room != room || !strings.Contains(msg.payload["body"].(string), req.RequestID) {
		t.Fatalf("unexpected approval card: %+v", msg)
	}
	if handled, _ := cb.ResolveReply(room, thread, session.ID, approver, "", "y"); handled {
		t.Fatal("bare message was consumed as approval")
	}
	if handled, _ := cb.ResolveReply(room, thread, session.ID, requester, card, "y"); handled {
		t.Fatal("non-approver resolved approval")
	}
	if handled, feedback := cb.ResolveReply(room, thread, session.ID, approver, "$other", "y"); handled || feedback != "" {
		t.Fatal("ordinary reply was consumed as approval")
	}
	for _, reply := range []string{"a", "y #BAD"} {
		if handled, feedback := cb.ResolveReply(room, thread, session.ID, approver, card, reply); !handled || feedback == "" {
			t.Fatalf("rejected reply %q was not consumed with feedback", reply)
		}
	}
	if handled, _ := cb.ResolveReply(room, thread, session.ID, approver, card, "y"); !handled {
		t.Fatal("authorized reply did not resolve the approval")
	}
	must(t, a.approvals.Await(ctx, req))

	type answer struct {
		text string
		refs []string
		err  error
	}
	answerCh := make(chan answer, 1)
	go func() {
		text, refs, err := a.askUser(ctx, "Which file?", []string{"Audio"})
		answerCh <- answer{text, refs, err}
	}()
	if msg := receive(); !strings.Contains(msg.payload["body"].(string), "Which file?") {
		t.Fatal("unexpected question")
	}
	if cb.HasPending(room, thread, session.ID, approver) || !cb.HasPending(room, thread, session.ID, requester) {
		t.Fatal("question scope is incorrect")
	}
	attachment, err := db.StageStream(ctx, session.ID, "upload", "answer.txt", "text/plain", strings.NewReader("answer"), 64)
	must(t, err)
	if handled, _ := cb.DeliverAnswer(ctx, room, thread, session.ID, requester, matrix.TurnInput{Text: "Audio", ReplySender: "@outside:test", ReplyBody: "original", Attachments: []store.StagedFile{attachment}}); !handled {
		t.Fatal("answer was rejected")
	}
	select {
	case reply := <-answerCh:
		must(t, reply.err)
		if !strings.HasSuffix(reply.text, "\n\nAudio") || !strings.Contains(reply.text, "@outside:test: original") || len(reply.refs) != 1 || reply.refs[0] != attachment.Ref {
			t.Fatalf("unexpected answer: %+v", reply)
		}
	case <-ctx.Done():
		t.Fatal("ask_user did not receive its answer")
	}

	_, err = a.sendFile(ctx, tools.SendFileRequest{Filename: "audio.ogg", MIMEType: "audio/ogg", Reader: strings.NewReader("audio"), Size: 5})
	must(t, err)
	if msg := receive(); msg.payload["msgtype"] != "m.audio" || msg.payload["m.relates_to"] == nil {
		t.Fatalf("unexpected media event: %+v", msg)
	}
	_, err = a.sendFile(ctx, tools.SendFileRequest{Filename: "audio.ogg", MIMEType: "audio/ogg", Reader: strings.NewReader("too long"), Size: 17})
	if !errors.Is(err, matrix.ErrUploadTooLarge) || uploads.Load() != 1 {
		t.Fatalf("upload limit not enforced: %v", err)
	}
}

func TestLogRedaction(t *testing.T) {
	paths := testPaths(t)
	_, err := creds.EnsureKey(paths.MasterKeyFile(), paths.CredentialsFile())
	must(t, err)
	vault, err := creds.Open(paths.MasterKeyFile(), paths.CredentialsFile())
	must(t, err)
	must(t, vault.Set("vault", "vault-secret"))
	a := &application{vault: vault}
	a.registerVaultSecrets()
	t.Setenv("AGEAGE_TEST_REDACTION", "model-secret")
	_, err = a.resolveConfigSecrets(&config.Config{LLM: config.LLMConfig{Model: "fake-model", APIKey: "env:AGEAGE_TEST_REDACTION"},
		Matrix: config.MatrixConfig{AccessToken: "matrix-secret"}, WebSearch: config.WebSearchConfig{BraveAPIKey: "search-secret"}})
	must(t, err)
	var output bytes.Buffer
	logger := slog.New(redactHandler{next: slog.NewJSONHandler(&output, nil), secrets: &a.secrets})
	bound := logger.With("bound", "rotated-secret").WithGroup("request")
	a.secrets.add("rotated-secret", "of")
	bound.Warn("bearer of bad news", "password", "short-key")
	bound.Warn("failed with model-secret and vault-secret", "error", errors.New("received matrix-secret"),
		slog.Group("extra", "search", "search-secret", "Authorization", "Basic unknown-token"),
		"header", "Bearer unregistered-token")
	for _, secret := range []string{"model-secret", "vault-secret", "matrix-secret", "search-secret", "rotated-secret", "unknown-token", "unregistered-token"} {
		if strings.Contains(output.String(), secret) {
			t.Error("log contained a secret")
		}
	}
	if !strings.Contains(output.String(), "bearer of bad news") || strings.Contains(output.String(), "short-key") {
		t.Fatalf("incorrect prose or sensitive attribute handling: %s", output.String())
	}
	if !strings.Contains(output.String(), redacted) {
		t.Fatal("redaction marker missing")
	}
}

func TestRoomContextEntriesNewestLast(t *testing.T) {
	events := []store.RoomLogEvent{
		{IngestSeq: 5, Body: "newest"},
		{IngestSeq: 4, Body: "redacted", Redacted: true},
		{IngestSeq: 3, Body: "middle"},
		{IngestSeq: 2, Body: "oldest"},
	}
	for _, before := range []int64{0, 5} {
		entries := roomContextEntries(events, before)
		if len(entries) < 2 || entries[0].Body != "oldest" || entries[1].Body != "middle" {
			t.Fatalf("before %d: %+v", before, entries)
		}
		if before == 0 && (len(entries) != 3 || entries[2].Body != "newest") {
			t.Fatalf("missing newest: %+v", entries)
		}
		if before == 5 && len(entries) != 2 {
			t.Fatalf("included triggering event: %+v", entries)
		}
	}
}

func TestWireVaultCredentialsAndMemoryPreload(t *testing.T) {
	paths := testPaths(t)
	_, err := creds.EnsureKey(paths.MasterKeyFile(), paths.CredentialsFile())
	must(t, err)
	vault, err := openVault(paths)
	must(t, err)
	must(t, vault.SetWithMetadata("search", "test-key", creds.Metadata{AllowedTools: []string{"web_search"}, AllowedHosts: []string{"api.search.brave.com"}}))
	db, err := store.Open(paths.DBFile(), paths.StagedDir())
	must(t, err)
	defer db.Close()
	app := &application{paths: paths, db: db, vault: vault}
	cfg := &config.Config{LLM: config.LLMConfig{Provider: "openai", Model: "test-model"}}
	cfg.Memory.Preload = true
	cfg.WebSearch.Backend = "brave"
	s := &snapshot{cfg: cfg, ext: &config.ExtSnapshot{}, version: 1}
	defer s.close()
	must(t, app.wire(s, nil))
	packs := app.builtinPacks(s, nil)
	var hasRead bool
	for _, tool := range packs["memory"].Tools {
		if tool.Name() == "memory_read" {
			hasRead = true
		}
	}
	if !hasRead {
		t.Fatal("preload mode must still expose memory_read for live inspection")
	}
	search := packs["web"].Tools[0].(policy.ActionClassifier)
	info, err := search.ClassifyAction(json.RawMessage(`{"query":"test","credential":"{{cred:search}}"}`))
	must(t, err)
	rule := policy.CredentialRule{Tool: "web_search", ActionKey: "web_search/" + info.ActionKey, CanonicalScope: info.CanonicalScope, Field: "credential", Name: "search"}
	if !s.policyCfg.AuthorizeCredential(rule) {
		t.Fatal("credential was not authorized for its configured search endpoint")
	}
	if value, err := s.policyCfg.LookupCredential(t.Context(), rule.Name); err != nil || value != "test-key" {
		t.Fatalf("vault lookup failed: %v", err)
	}
	wrongTarget, wrongTool := rule, rule
	wrongTarget.CanonicalScope = "https://elsewhere.example"
	wrongTool.Tool = "bash"
	if s.policyCfg.AuthorizeCredential(wrongTarget) || s.policyCfg.AuthorizeCredential(wrongTool) {
		t.Fatal("credential escaped its configured scope")
	}
	if names := KnownTools(); !names["browser_action"] || !names["browser_content"] || names["browser_act"] || names["browser_snapshot"] {
		t.Fatal("browser tool names do not match the registered tools")
	}
}

func TestCheckConfigValidatesLocalPolicyAndMCP(t *testing.T) {
	fakeSearchExecutables(t)
	paths := testPaths(t)
	base := `
[tools.bash]
approval = "always"

[sandbox]
backend = "none"
network = "allow"
`
	for _, tc := range []struct{ config, want string }{
		{`
[[permissions]]
match = {path = "/work/["}
action = "deny"
`, "invalid glob"},
		{`
[mcp.servers.local]
command = " "
`, "MCP server name and command"},
	} {
		writeFile(t, paths.ConfigFile(), base+tc.config)
		if err := CheckConfig(t.Context(), paths); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("wanted %q, got %v", tc.want, err)
		}
	}
}

func TestToolSettingsInvalidatePolicy(t *testing.T) {
	for name, change := range map[string]func(*config.Config){
		"search allowed": func(c *config.Config) { c.WebSearch.AllowedDomains = []string{"example.org"} },
		"search blocked": func(c *config.Config) { c.WebSearch.BlockedDomains = []string{"example.org"} },
		"fetch":          func(c *config.Config) { c.WebFetch.AllowedDomains = []string{"example.org"} },
		"browser":        func(c *config.Config) { c.Browser.AllowedDomains = []string{"example.org"} },
		"multimodal":     func(c *config.Config) { c.Multimodal.Vision = true },
		"bash approval":  func(c *config.Config) { c.Tools.Bash.Approval = "never" },
		"bash patterns":  func(c *config.Config) { c.Tools.Bash.ExtraDangerous = []string{"kubectl delete *"} },
	} {
		t.Run(name, func(t *testing.T) {
			var old, next config.Config
			change(&next)
			if !policyChanged(&old, &next) {
				t.Fatal("policy version would be reused")
			}
		})
	}
}

func TestPublishRejectsReloadDuringDrain(t *testing.T) {
	a := &application{}
	a.draining.Store(true)
	if _, ok := a.publish(&snapshot{}); ok || a.active.Load() != nil {
		t.Fatal("published policy during shutdown")
	}
}

func TestForceCloseProcessesWhileSnapshotIsLeased(t *testing.T) {
	manager, err := mcp.NewManager([]mcp.ServerConfig{{Name: "local", Command: "unused"}})
	must(t, err)
	a := &application{log: slog.New(slog.DiscardHandler)}
	s := &snapshot{mcpMgr: manager}
	s.users.Add(1)
	defer func() { s.users.Done(); a.cleanup.Wait() }()
	a.retire(s)
	must(t, a.forceCloseProcesses())
	if _, err := manager.OpenServer(t.Context(), "local"); !errors.Is(err, context.Canceled) {
		t.Fatalf("leased snapshot accepted a new MCP process: %v", err)
	}
}

func TestWorkflowTierUsesConfiguredEndpointAndModelOptions(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request llm.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if r.Header.Get("Authorization") != "Bearer tier-secret" || request.Model != "tier-model" ||
			request.Temperature == nil || *request.Temperature != 0.25 || request.MaxTokens != 64 {
			t.Errorf("unexpected tier request: %+v", request)
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"tier reply"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	base := llm.Config{Provider: llm.ProviderOpenAI, Model: "base-model"}
	baseClient, err := llm.NewClient(base)
	if err != nil {
		t.Fatal(err)
	}
	temperature := 0.25
	s := &snapshot{llmClient: baseClient, usage: &llm.UsageTracker{}, cfg: &config.Config{
		LLM: config.LLMConfig{Model: "base-model", Tiers: map[string]config.ModelConfig{
			"fast": {Provider: "gemini", BaseURL: server.URL, APIKey: "tier-secret", Temperature: &temperature, MaxTokens: 64, Model: "tier-model"},
		}},
	}}
	engine := (&application{}).workflowHost(s, base, map[string]string{"llm.tiers.fast.api_key": "tier-secret"})
	source := []byte("def run(input):\n    return llm(input, tier=\"fast\")\n")
	got, err := engine.RunSource(t.Context(), "tier.star", source, "test", workflow.Limits{MaxTokens: 128})
	if err != nil || got != "tier reply" || calls.Load() != 1 {
		t.Fatalf("reply=%q error=%v calls=%d", got, err, calls.Load())
	}
	_, err = engine.RunSource(t.Context(), "tier.star", source, "test", workflow.Limits{MaxTokens: 1})
	if err == nil || calls.Load() != 1 {
		t.Fatalf("token budget error=%v calls=%d", err, calls.Load())
	}
}
