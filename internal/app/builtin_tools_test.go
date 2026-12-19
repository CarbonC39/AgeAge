package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"ageage/internal/config"
	"ageage/internal/cron"
	"ageage/internal/policy"
	"ageage/internal/store"
)

func TestBuiltinPackMembers(t *testing.T) {
	app, s, _ := builtinFixture(t)
	packs := app.builtinPacks(s, nil)
	for name, spec := range builtinPackSpecs {
		t.Run(name, func(t *testing.T) {
			var want, got []string
			for _, member := range spec.members {
				want = append(want, member.names...)
			}
			for _, tool := range packs[name].Tools {
				got = append(got, tool.Name())
			}
			slices.Sort(want)
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("mounted tools %v, want %v", got, want)
			}
		})
	}
}

func TestBuiltinWorkflowRetryClassification(t *testing.T) {
	_, s, scope := builtinFixture(t)
	for _, tc := range []struct {
		name, args string
		want       bool
	}{
		{"file_read", `{"path":"sample.txt"}`, true},
		{"grep", `{"pattern":"test"}`, true},
		{"glob", `{"pattern":"*.txt"}`, true},
		{"memory_read", `{}`, true},
		{"chat_history", `{}`, true},
		{"web_fetch", `{"url":"https://example.org"}`, true},
		{"web_search", `{"query":"test"}`, true},
		{"web_search", `{"query":123}`, false},
		{"cron_list", `{}`, true},
		{"workflow_list", `{}`, true},
		{"workflow_check", `{"name":"example"}`, true},
		{"file_write", `{"path":"sample.txt","content":"test"}`, false},
		{"cron_upsert", `{}`, false},
		{"bash", `{"command":"true"}`, false},
		{"browser_navigate", `{"url":"https://example.org"}`, false},
		{"browser_content", `{}`, true},
		{"browser_screenshot", `{}`, true},
		{"open_pack", `{"name":"web"}`, true},
		{"update_todos", `{"items":[]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.runtime.WorkflowToolIsIdempotent(t.Context(), scope, tc.name, json.RawMessage(tc.args)); got != tc.want {
				t.Fatalf("retry eligible = %v, want %v", got, tc.want)
			}
		})
	}
	scope.AllowedTools = []string{}
	if s.runtime.WorkflowToolIsIdempotent(t.Context(), scope, "file_read", json.RawMessage(`{"path":"sample.txt"}`)) {
		t.Fatal("retry classification ignored the explicit empty tool scope")
	}
}

func builtinFixture(t *testing.T) (*application, *snapshot, policy.DispatchRequest) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "ageage.db"), filepath.Join(dir, "staged"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	session, err := db.GetOrCreateActiveSession(t.Context(), "cli", "")
	if err != nil {
		t.Fatal(err)
	}
	app := &application{paths: config.InstancePaths{DataDir: dir, ConfigDir: filepath.Join(dir, "config"), RuntimeDir: filepath.Join(dir, "run")}, db: db}
	app.scheduler = cron.NewScheduler(db, nil, nil)
	mount := filepath.Join(dir, "mount")
	if err := os.Mkdir(mount, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mount, "sample.txt"), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{LLM: config.LLMConfig{Provider: "openai", Model: "test-model"}}
	cfg.Sandbox.RO = []string{mount}
	for name := range builtinPackSpecs {
		cfg.Tools.Always = append(cfg.Tools.Always, name)
	}
	s := &snapshot{cfg: cfg, ext: &config.ExtSnapshot{}, version: 1}
	t.Cleanup(func() { _ = s.close() })
	if err := app.wire(s, nil); err != nil {
		t.Fatal(err)
	}
	return app, s, policy.DispatchRequest{SessionID: session.ID}
}

func TestNetworkPolicyDistinguishesMatrixFileDelivery(t *testing.T) {
	app, s, req := builtinFixture(t)
	s.cfg.Tools.DenyNetwork = true
	bound := &snapshot{cfg: s.cfg, version: 2}
	defer bound.close()
	must(t, app.wireBoundaries(bound, nil))
	cfg := bound.policyCfg
	cfg.Rules = []policy.Rule{{Tool: "send_file", Action: policy.Allow}}
	d, err := policy.NewToolDispatcher(cfg, app.builtinPacks(s, nil)["send_file"].Tools[0])
	must(t, err)
	req.Tool = "send_file"
	req.Args = `{"path":"sample.txt"}`
	_, err = d.Dispatch(withRunScope(t.Context(), &executionScope{matrix: true}), req)
	var envelope *policy.ErrorEnvelope
	if !errors.As(err, &envelope) || envelope.Category != policy.NetworkBlocked {
		t.Fatalf("Matrix send: %v", err)
	}
	local := &executionScope{}
	_, err = d.Dispatch(withRunScope(t.Context(), local), req)
	must(t, err)
	if len(local.files) != 1 {
		t.Fatal("local output missing")
	}
}
