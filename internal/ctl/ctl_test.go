package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type testHandler struct {
	runCalls atomic.Int32
	run      func(context.Context, RunRequest) (any, error)
}

func (*testHandler) Status(context.Context) (any, error) {
	return map[string]any{"instance": "testing"}, nil
}

func (*testHandler) Reload(_ context.Context, req ReloadRequest) (any, error) {
	return map[string]bool{"dry_run": req.DryRun}, nil
}

func (*testHandler) GC(_ context.Context, req GCRequest) (any, error) {
	return map[string]bool{"force_expired_uploads": req.ForceExpiredUploads}, nil
}

func (h *testHandler) Run(ctx context.Context, req RunRequest) (any, error) {
	h.runCalls.Add(1)
	if h.run != nil {
		return h.run(ctx, req)
	}
	return map[string]string{"reply": req.Prompt}, nil
}

func (*testHandler) ListCron(_ context.Context, opts CronListOptions) (any, error) {
	return opts, nil
}

func (*testHandler) UpsertCron(_ context.Context, req CronUpsertRequest) (any, bool, error) {
	return map[string]string{"name": req.Name}, req.ID == "", nil
}

func (*testHandler) SetCronPaused(_ context.Context, id string, paused bool) (any, error) {
	return map[string]any{"id": id, "paused": paused}, nil
}

func (*testHandler) DeleteCron(_ context.Context, id string) error {
	if id == "missing" {
		return &APIError{Status: 404, Code: "not_found", Message: "Job was not found.", Details: map[string]any{"job_id": id}}
	}
	return nil
}

func (*testHandler) RunCron(_ context.Context, id string, req CronRunRequest) (any, error) {
	return map[string]any{"id": id, "wait": req.Wait}, nil
}

func (*testHandler) ListCredentials(context.Context) ([]CredentialMetadata, error) {
	return []CredentialMetadata{{Name: "token"}}, nil
}

func (*testHandler) SetCredential(_ context.Context, req CredentialRequest) (CredentialMetadata, bool, error) {
	return CredentialMetadata{Name: req.Name, AllowedTools: req.AllowedTools}, true, nil
}

func (*testHandler) DeleteCredential(context.Context, string) error { return nil }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func shortSocketPath(t *testing.T) string {
	t.Helper()
	// Unix socket paths have a small platform-specific byte limit.
	dir, err := os.MkdirTemp("/tmp", "ageage-ctl-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "daemon.sock")
}

func startTestServer(t *testing.T, h Handler) (*Server, *Client, string) {
	t.Helper()
	path := shortSocketPath(t)
	s, err := Listen(path, h)
	must(t, err)
	c := NewClient(path)
	t.Cleanup(func() {
		c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		must(t, s.Shutdown(ctx))
	})
	return s, c, path
}

func apiError(t *testing.T, err error, status int, code string) *APIError {
	t.Helper()
	var got *APIError
	if !errors.As(err, &got) || got.Status != status || got.Code != code || got.Message == "" {
		t.Fatalf("error = %v, want HTTP %d %s", err, status, code)
	}
	return got
}

func TestSocketPermissionsAndInstanceLock(t *testing.T) {
	s, c, path := startTestServer(t, &testHandler{})
	info, err := os.Lstat(path)
	must(t, err)
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		t.Fatalf("socket mode = %v", info.Mode())
	}
	lockPath := filepath.Join(filepath.Dir(path), "instance.lock")
	if _, err := AcquireInstanceLock(lockPath); !errors.Is(err, ErrInstanceLocked) {
		t.Fatalf("offline lock contention error = %v", err)
	}
	if _, err := Listen(path, &testHandler{}); !errors.Is(err, ErrInstanceLocked) {
		t.Fatalf("second daemon error = %v", err)
	}
	after, err := os.Stat(path)
	must(t, err)
	if !os.SameFile(info, after) {
		t.Fatal("contending startup removed the live socket")
	}
	var status map[string]string
	must(t, c.Status(t.Context(), &status))
	if status["instance"] != "testing" {
		t.Fatalf("status = %v", status)
	}
	must(t, s.Shutdown(t.Context()))
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket survived shutdown: %v", err)
	}
	lock, err := AcquireInstanceLock(lockPath)
	must(t, err)
	must(t, lock.Close())
}

func TestStaleSocketAndNonSocket(t *testing.T) {
	path := shortSocketPath(t)
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	must(t, err)
	stale.SetUnlinkOnClose(false)
	must(t, stale.Close())
	lock, err := AcquireInstanceLock(filepath.Join(filepath.Dir(path), "instance.lock"))
	must(t, err)
	if _, err := Listen(path, &testHandler{}); !errors.Is(err, ErrInstanceLocked) {
		t.Fatalf("stale socket with active lock: %v", err)
	}
	_, err = os.Stat(path)
	must(t, err)
	must(t, lock.Close())
	s, err := Listen(path, &testHandler{})
	must(t, err)
	must(t, s.Shutdown(t.Context()))
	must(t, os.WriteFile(path, []byte("preserve me"), 0600))
	if _, err := Listen(path, &testHandler{}); err == nil {
		t.Fatal("replaced a regular file")
	}
	data, err := os.ReadFile(path)
	must(t, err)
	if string(data) != "preserve me" {
		t.Fatalf("non-socket content = %q", data)
	}
}

func TestControlRoundTrip(t *testing.T) {
	h := &testHandler{}
	_, c, _ := startTestServer(t, h)
	ctx := t.Context()
	var reload, gc map[string]bool
	must(t, c.Reload(ctx, ReloadRequest{DryRun: true}, &reload))
	must(t, c.GC(ctx, GCRequest{ForceExpiredUploads: true}, &gc))
	if !reload["dry_run"] || !gc["force_expired_uploads"] {
		t.Fatalf("reload = %v, GC = %v", reload, gc)
	}
	for range 2 {
		var run map[string]string
		must(t, c.Run(ctx, RunRequest{Prompt: "hello"}, "same-key", &run))
		if run["reply"] != "hello" {
			t.Fatalf("run = %v", run)
		}
	}
	if h.runCalls.Load() != 1 {
		t.Fatal("idempotent replay executed twice")
	}
	apiError(t, c.Run(ctx, RunRequest{Prompt: "changed body"}, "same-key", nil), 409, "conflict")
	apiError(t, c.Run(ctx, RunRequest{}, "", nil), 400, "invalid_argument")

	opts := CronListOptions{LimitRuns: 3}
	var listed CronListOptions
	must(t, c.ListCron(ctx, opts, &listed))
	if listed != opts {
		t.Fatalf("cron options = %+v, want %+v", listed, opts)
	}
	var job map[string]string
	must(t, c.UpsertCron(ctx, CronUpsertRequest{Name: "digest", After: "1m", TargetType: "task", Target: "send digest"}, "", &job))
	if job["name"] != "digest" {
		t.Fatalf("cron job = %v", job)
	}
	for _, paused := range []bool{true, false} {
		var result map[string]any
		id := "job with spaces"
		if paused {
			must(t, c.PauseCron(ctx, id, &result))
		} else {
			must(t, c.ResumeCron(ctx, id, &result))
		}
		if result["id"] != id || result["paused"] != paused {
			t.Fatalf("pause/resume = %v", result)
		}
	}
	var cronRun map[string]any
	must(t, c.RunCron(ctx, "job-1", CronRunRequest{Wait: true}, "", &cronRun))
	if cronRun["wait"] != true {
		t.Fatalf("cron run = %v", cronRun)
	}
	must(t, c.DeleteCron(ctx, "job-1"))
	err := apiError(t, c.DeleteCron(ctx, "missing"), 404, "not_found")
	if err.Details["job_id"] != "missing" {
		t.Fatalf("error details = %v", err.Details)
	}
	creds, listErr := c.ListCredentials(ctx)
	must(t, listErr)
	if len(creds) != 1 || creds[0].Name != "token" {
		t.Fatalf("credentials = %v", creds)
	}
	meta, setErr := c.SetCredential(ctx, CredentialRequest{Name: "token", Value: "sensitive", AllowedTools: []string{"web"}})
	must(t, setErr)
	if meta.Name != "token" || len(meta.AllowedTools) != 1 {
		t.Fatalf("credential metadata = %v", meta)
	}
	must(t, c.DeleteCredential(ctx, "token"))
}

func TestHTTPErrorEnvelopeAndStrictJSON(t *testing.T) {
	_, c, _ := startTestServer(t, &testHandler{})
	for _, tc := range []struct {
		method, path, body string
		status             int
		code               string
	}{
		{"POST", "/v1/cred", `{"name":"token","value":"sensitive","unknown":true}`, 400, "invalid_argument"},
		{"POST", "/v1/reload", `{} {}`, 400, "invalid_argument"},
		{"POST", "/v1/gc", `null`, 400, "invalid_argument"},
		{"POST", "/v1/cron/job/pause", `{}`, 200, ""},
		{"POST", "/v1/cron/job/run", `{}`, 202, ""},
		{"GET", "/v1/cron?limit_runs=21", "", 400, "invalid_argument"},
		{"POST", "/v1/status", "", 405, "invalid_argument"},
		{"DELETE", "/v1/cron/job/unknown", "", 404, "not_found"},
	} {
		var body *strings.Reader
		if tc.body != "" {
			body = strings.NewReader(tc.body)
		} else {
			body = strings.NewReader("")
		}
		req, err := http.NewRequestWithContext(t.Context(), tc.method, "http://unix"+tc.path, body)
		must(t, err)
		res, err := c.http.Do(req)
		must(t, err)
		if res.StatusCode != tc.status || res.Header.Get("Content-Type") != "application/json; charset=utf-8" {
			res.Body.Close()
			t.Fatalf("%s %s returned HTTP %d", tc.method, tc.path, res.StatusCode)
		}
		if tc.code != "" {
			var env errorEnvelope
			must(t, json.NewDecoder(res.Body).Decode(&env))
			if env.Error == nil || env.Error.Code != tc.code || strings.Contains(env.Error.Message, "sensitive") {
				t.Errorf("%s error = %+v", tc.path, env.Error)
			}
		}
		must(t, res.Body.Close())
	}
}

func TestShutdownWaitsForActiveRequest(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	h := &testHandler{run: func(ctx context.Context, _ RunRequest) (any, error) {
		close(started)
		select {
		case <-release:
			return true, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	s, c, path := startTestServer(t, h)
	requestCtx, cancelRequest := context.WithCancel(t.Context())
	defer cancelRequest()
	requestDone := make(chan error, 1)
	go func() {
		requestDone <- c.Run(requestCtx, RunRequest{Prompt: "wait"}, "", nil)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown deadline = %v", err)
	}
	if _, err := AcquireInstanceLock(filepath.Join(filepath.Dir(path), "instance.lock")); !errors.Is(err, ErrInstanceLocked) {
		t.Fatalf("shutdown released lock while handler was still running: %v", err)
	}
	close(release)
	must(t, <-requestDone)
	must(t, s.Shutdown(t.Context()))
}

func TestClientCancellationReachesHandler(t *testing.T) {
	started, done := make(chan struct{}), make(chan error, 1)
	h := &testHandler{run: func(ctx context.Context, _ RunRequest) (any, error) {
		close(started)
		<-ctx.Done()
		done <- ctx.Err()
		return nil, ctx.Err()
	}}
	_, c, _ := startTestServer(t, h)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clientErr := make(chan error, 1)
	go func() { clientErr <- c.Run(ctx, RunRequest{Prompt: "wait"}, "", nil) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not start")
	}
	cancel()
	if err := <-clientErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("client cancellation = %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("handler cancellation = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not receive cancellation")
	}
}

func TestListenWithHeldLock(t *testing.T) {
	path := shortSocketPath(t)
	wrong := shortSocketPath(t)
	lockPath := filepath.Join(filepath.Dir(path), "instance.lock")
	lock, err := AcquireInstanceLock(lockPath)
	must(t, err)
	if _, err := ListenWithLock(wrong, lock, &testHandler{}); err == nil {
		t.Fatal("accepted another instance's lock")
	}
	if _, err := AcquireInstanceLock(lockPath); !errors.Is(err, ErrInstanceLocked) {
		t.Fatalf("failed listener setup released the caller's lock: %v", err)
	}
	s, err := ListenWithLock(path, lock, &testHandler{})
	if err != nil {
		_ = lock.Close()
		t.Fatal(err)
	}
	must(t, s.Shutdown(t.Context()))
	newLock, err := AcquireInstanceLock(lockPath)
	must(t, err)
	must(t, newLock.Close())
}

type retryReloadHandler struct {
	testHandler
	status, calls int
}

func (h *retryReloadHandler) Reload(context.Context, ReloadRequest) (any, error) {
	h.calls++
	return nil, &APIError{Status: h.status, Code: "temporary", Message: "Try again", Retryable: h.status == 400}
}

func TestRetryableIdempotentResponsesAreNotCached(t *testing.T) {
	for _, status := range []int{400, 409, 429, 499, 503} {
		handler := &retryReloadHandler{status: status}
		api := &controlAPI{handler: handler, draining: &atomic.Bool{}, requests: make(map[string]*cachedRequest)}
		for range 2 {
			req := httptest.NewRequest("POST", "/v1/reload", strings.NewReader(`{}`))
			req.Header.Set("Idempotency-Key", "retry")
			res := httptest.NewRecorder()
			api.ServeHTTP(res, req)
			if res.Code != status {
				t.Fatalf("wanted %d: %d %s", status, res.Code, res.Body.String())
			}
		}
		if handler.calls != 2 {
			t.Fatalf("status %d cached, calls=%d", status, handler.calls)
		}
	}
}
