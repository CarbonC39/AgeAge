// Package ctl provides the instance's Unix socket control transport.
package ctl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var ErrInstanceLocked = errors.New("instance is already locked")

type APIError struct {
	Status    int            `json:"-"`
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}

func (e *APIError) Error() string { return e.Code + ": " + e.Message }

type errorEnvelope struct {
	Error *APIError `json:"error"`
}

type ReloadRequest struct {
	DryRun bool `json:"dry_run"`
	Force  bool `json:"force,omitempty"`
}

type GCRequest struct {
	DryRun              bool   `json:"dry_run"`
	ForceExpiredUploads bool   `json:"force_expired_uploads"`
	MaxAge              string `json:"max_age,omitempty"`
}

type RunAttachment struct {
	Path string `json:"path"`
	MIME string `json:"mime"`
}

type RunRequest struct {
	Prompt         string          `json:"prompt"`
	Workflow       string          `json:"workflow,omitempty"`
	WorkflowSource *string         `json:"workflow_source,omitempty"`
	Args           string          `json:"args,omitempty"`
	RoomID         string          `json:"room_id,omitempty"`
	ThreadID       string          `json:"thread_id,omitempty"`
	SessionID      string          `json:"session_id,omitempty"`
	DisplayName    string          `json:"display_name,omitempty"`
	TimeoutSeconds *int            `json:"timeout_seconds,omitempty"`
	MaxIterations  *int            `json:"max_iterations,omitempty"`
	AllowAsk       bool            `json:"allow_ask,omitempty"`
	Attachments    []RunAttachment `json:"attachments,omitempty"`
}

type CronListOptions struct {
	IncludePaused bool
	LimitRuns     int
}

type CronUpsertRequest struct {
	ID         string         `json:"id,omitempty"`
	Name       string         `json:"name"`
	Schedule   string         `json:"schedule,omitempty"`
	At         string         `json:"at,omitempty"`
	After      string         `json:"after,omitempty"`
	Timezone   string         `json:"timezone,omitempty"`
	TargetType string         `json:"target_type"`
	Target     string         `json:"target"`
	Args       map[string]any `json:"args,omitempty"`
	RoomID     string         `json:"room_id"`
	ThreadID   string         `json:"thread_id,omitempty"`
	OwnerID    string         `json:"owner_id,omitempty"`
	Enabled    *bool          `json:"enabled,omitempty"`
}

type CronRunRequest struct {
	Wait bool `json:"wait"`
}

type CredentialMetadata struct {
	Name         string    `json:"name"`
	Description  string    `json:"description"`
	AllowedTools []string  `json:"allowed_tools"`
	AllowedHosts []string  `json:"allowed_hosts"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type CredentialRequest struct {
	Name         string   `json:"name"`
	Value        string   `json:"value"`
	Description  string   `json:"description,omitempty"`
	AllowedTools []string `json:"allowed_tools,omitempty"`
	AllowedHosts []string `json:"allowed_hosts,omitempty"`
}

type Handler interface {
	Status(context.Context) (any, error)
	Reload(context.Context, ReloadRequest) (any, error)
	GC(context.Context, GCRequest) (any, error)
	Run(context.Context, RunRequest) (any, error)
	ListCron(context.Context, CronListOptions) (any, error)
	UpsertCron(context.Context, CronUpsertRequest) (result any, created bool, err error)
	SetCronPaused(ctx context.Context, id string, paused bool) (any, error)
	DeleteCron(ctx context.Context, id string) error
	RunCron(ctx context.Context, id string, req CronRunRequest) (any, error)
	ListCredentials(context.Context) ([]CredentialMetadata, error)
	SetCredential(context.Context, CredentialRequest) (result CredentialMetadata, created bool, err error)
	DeleteCredential(ctx context.Context, name string) error
}

type Server struct {
	http       *http.Server
	lock       *InstanceLock
	path       string
	socketInfo os.FileInfo
	done       chan struct{}
	serveErr   error
	draining   atomic.Bool
	cleanOnce  sync.Once
	cleanErr   error
}

func Listen(socketPath string, handler Handler) (*Server, error) {
	socketPath, err := filepath.Abs(socketPath)
	if err != nil {
		return nil, err
	}
	lock, err := AcquireInstanceLock(filepath.Join(filepath.Dir(socketPath), "instance.lock"))
	if err != nil {
		return nil, err
	}
	server, err := ListenWithLock(socketPath, lock, handler)
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	return server, nil
}

// ListenWithLock lets the daemon initialize its store and vault under the lock
// before accepting requests. The server takes ownership of the lock on success.
func ListenWithLock(socketPath string, lock *InstanceLock, handler Handler) (*Server, error) {
	return listenWithLock(socketPath, lock, handler, true)
}

// ListenWithBorrowedLock leaves lock release to the caller after shutdown.
func ListenWithBorrowedLock(socketPath string, lock *InstanceLock, handler Handler) (*Server, error) {
	return listenWithLock(socketPath, lock, handler, false)
}

func listenWithLock(socketPath string, lock *InstanceLock, handler Handler, ownsLock bool) (*Server, error) {
	if handler == nil {
		return nil, errors.New("control handler is required")
	}
	socketPath, err := filepath.Abs(socketPath)
	if err != nil {
		return nil, err
	}
	if lock == nil || !lock.heldFor(filepath.Join(filepath.Dir(socketPath), "instance.lock")) {
		return nil, errors.New("control socket requires its held instance lock")
	}
	listener, info, err := listenSocket(socketPath)
	if err != nil {
		return nil, err
	}
	s := &Server{path: socketPath, socketInfo: info, done: make(chan struct{})}
	if ownsLock {
		s.lock = lock
	}
	api := &controlAPI{handler: handler, draining: &s.draining, requests: make(map[string]*cachedRequest)}
	s.http = &http.Server{Handler: api, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 32 << 10}
	go func() {
		defer close(s.done)
		err := s.http.Serve(peerListener{listener})
		if !errors.Is(err, http.ErrServerClosed) {
			s.serveErr = err
		}
	}()
	return s, nil
}

func listenSocket(path string) (*net.UnixListener, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, nil, fmt.Errorf("control socket path %q is occupied by a non-socket file", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		return nil, nil, errors.Join(err, listener.Close())
	}
	info, err = os.Lstat(path)
	if err != nil {
		return nil, nil, errors.Join(err, listener.Close())
	}
	listener.SetUnlinkOnClose(false)
	return listener, info, nil
}

type peerListener struct{ *net.UnixListener }

func (l peerListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		if sameUser(conn) {
			return conn, nil
		}
		_ = conn.Close()
	}
}

// Shutdown stops accepting requests and releases the instance lock after
// active handlers finish. A timed-out shutdown can be retried.
func (s *Server) Shutdown(ctx context.Context) error {
	s.draining.Store(true)
	if err := s.http.Shutdown(ctx); err != nil {
		return err
	}
	<-s.done
	s.cleanOnce.Do(func() {
		info, err := os.Lstat(s.path)
		switch {
		case err == nil && os.SameFile(s.socketInfo, info):
			err = os.Remove(s.path)
		case errors.Is(err, os.ErrNotExist):
			err = nil
		}
		s.cleanErr = err
		if s.lock != nil {
			s.cleanErr = errors.Join(err, s.lock.Close())
		}
	})
	return errors.Join(s.serveErr, s.cleanErr)
}

func (s *Server) SetDraining() { s.draining.Store(true) }

type controlAPI struct {
	handler  Handler
	draining *atomic.Bool
	mu       sync.Mutex
	requests map[string]*cachedRequest
}

type cachedRequest struct {
	hash     [sha256.Size]byte
	expires  time.Time
	response []byte
	status   int
}

type route struct {
	timeout     time.Duration
	idempotent  bool
	acceptsBody bool
	invoke      func(context.Context, []byte) (any, int, error)
}

const fastTimeout = 15 * time.Second
const runTimeout = 10 * time.Minute

func (a *controlAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if a.draining.Load() {
		writeAPIError(w, &APIError{Status: 503, Code: "shutting_down", Message: "Daemon is shutting down.", Retryable: true})
		return
	}
	endpoint, err := a.route(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var body []byte
	if endpoint.acceptsBody {
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			writeAPIError(w, invalid("Could not read request body or body exceeds 1 MiB."))
			return
		}
	} else if r.ContentLength != 0 {
		writeAPIError(w, invalid("This endpoint does not accept a request body."))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	var entry *cachedRequest
	var scope string
	if endpoint.idempotent && key != "" {
		if len(key) > 256 {
			writeAPIError(w, invalid("Idempotency key exceeds 256 bytes."))
			return
		}
		scope = r.Method + " " + r.URL.Path + " " + key
		var status int
		var payload []byte
		entry, status, payload, err = a.beginRequest(scope, sha256.Sum256(body))
		if err != nil {
			writeAPIError(w, err)
			return
		}
		if entry == nil {
			writeJSONBytes(w, status, payload)
			return
		}
		defer func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.requests[scope] == entry && entry.response == nil {
				delete(a.requests, scope)
			}
		}()
	}
	ctx, cancel := context.WithTimeout(r.Context(), endpoint.timeout)
	defer cancel()
	result, status, err := endpoint.invoke(ctx, body)
	if err == nil {
		err = ctx.Err()
	}
	payload, status := encodeResponse(result, status, err)
	var apiErr *APIError
	retryable := errors.As(err, &apiErr) && apiErr != nil && apiErr.Retryable
	if entry != nil {
		a.mu.Lock()
		if retryable || status == 429 || status == 409 || status == 499 || status >= 500 {
			delete(a.requests, scope)
		} else {
			entry.response, entry.status, entry.expires = payload, status, time.Now().Add(10*time.Minute)
		}
		a.mu.Unlock()
	}
	writeJSONBytes(w, status, payload)
}

func (a *controlAPI) beginRequest(scope string, hash [sha256.Size]byte) (*cachedRequest, int, []byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for key, entry := range a.requests {
		if !entry.expires.IsZero() && !now.Before(entry.expires) {
			delete(a.requests, key)
		}
	}
	if entry, exists := a.requests[scope]; exists {
		switch {
		case entry.hash != hash:
			return nil, 0, nil, &APIError{Status: 409, Code: "conflict", Message: "Idempotency key was used with a different request."}
		case entry.response == nil:
			return nil, 0, nil, &APIError{Status: 409, Code: "conflict", Message: "Request is already in progress.", Retryable: true}
		default:
			return nil, entry.status, entry.response, nil
		}
	}
	if len(a.requests) >= 1024 {
		return nil, 0, nil, &APIError{Status: 429, Code: "busy", Message: "Idempotency cache is full.", Retryable: true}
	}
	entry := &cachedRequest{hash: hash}
	a.requests[scope] = entry
	return entry, 0, nil, nil
}

func jsonRoute[T any](timeout time.Duration, optional, idempotent bool, run func(context.Context, T) (any, int, error)) route {
	return route{timeout: timeout, idempotent: idempotent, acceptsBody: true,
		invoke: func(ctx context.Context, body []byte) (any, int, error) {
			req := new(T)
			if len(bytes.TrimSpace(body)) == 0 && optional {
				return run(ctx, *req)
			}
			decoder := json.NewDecoder(bytes.NewReader(body))
			decoder.DisallowUnknownFields()
			decoder.UseNumber()
			if err := decoder.Decode(&req); err != nil || req == nil || decoder.Decode(new(any)) != io.EOF {
				return nil, 0, invalid("Expected one JSON object with recognized fields.")
			}
			return run(ctx, *req)
		}}
}

func (a *controlAPI) route(r *http.Request) (route, error) {
	h := a.handler
	method := r.Method
	switch r.URL.EscapedPath() {
	case "/v1/status":
		if method == http.MethodGet {
			return readRoute(h.Status), nil
		}
	case "/v1/reload":
		if method == http.MethodPost {
			return jsonRoute(30*time.Second, true, false, ok(h.Reload)), nil
		}
	case "/v1/gc":
		if method == http.MethodPost {
			return jsonRoute(time.Minute, true, false, ok(h.GC)), nil
		}
	case "/v1/run":
		if method == http.MethodPost {
			return jsonRoute(runTimeout, false, true, ok(func(ctx context.Context, req RunRequest) (any, error) {
				if (strings.TrimSpace(req.Prompt) == "") == (strings.TrimSpace(req.Workflow) == "") {
					return nil, invalid("Specify one prompt or workflow.")
				}
				if req.MaxIterations != nil && *req.MaxIterations <= 0 {
					return nil, invalid("Maximum iterations must be positive.")
				}
				if req.TimeoutSeconds != nil {
					if seconds := *req.TimeoutSeconds; seconds <= 0 || seconds > int(runTimeout/time.Second) {
						return nil, invalid("Timeout must be between 1 and 600 seconds.")
					}
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Duration(*req.TimeoutSeconds)*time.Second)
					defer cancel()
				}
				result, err := h.Run(ctx, req)
				if err == nil {
					err = ctx.Err()
				}
				return result, err
			})), nil
		}
	case "/v1/cron":
		switch method {
		case http.MethodGet:
			return readRoute(func(ctx context.Context) (any, error) {
				opts, err := parseCronOptions(r.URL.RawQuery)
				if err != nil {
					return nil, err
				}
				return h.ListCron(ctx, opts)
			}), nil
		case http.MethodPost:
			return jsonRoute(fastTimeout, false, true, func(ctx context.Context, req CronUpsertRequest) (any, int, error) {
				timing := 0
				for _, value := range []string{req.Schedule, req.At, req.After} {
					if value != "" {
						timing++
					}
				}
				if timing != 1 || (req.TargetType != "task" && req.TargetType != "workflow") || strings.TrimSpace(req.Target) == "" {
					return nil, 0, invalid("Specify one schedule, at, or after value and a task or workflow target.")
				}
				result, created, err := h.UpsertCron(ctx, req)
				return result, creationStatus(created), err
			}), nil
		}
	case "/v1/cred":
		switch method {
		case http.MethodGet:
			return readRoute(func(ctx context.Context) (any, error) {
				creds, err := h.ListCredentials(ctx)
				if creds == nil {
					creds = []CredentialMetadata{}
				}
				return map[string]any{"credentials": creds}, err
			}), nil
		case http.MethodPost:
			return jsonRoute(fastTimeout, false, false, func(ctx context.Context, req CredentialRequest) (any, int, error) {
				if !validCredentialName(req.Name) || req.Value == "" {
					return nil, 0, invalid("A valid credential name and nonempty value are required.")
				}
				result, created, err := h.SetCredential(ctx, req)
				return result, creationStatus(created), err
			}), nil
		}
	default:
		return a.itemRoute(r)
	}
	return route{}, methodError()
}

func (a *controlAPI) itemRoute(r *http.Request) (route, error) {
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	if len(parts) < 3 || len(parts) > 4 || parts[0] != "v1" || (parts[1] != "cred" && parts[1] != "cron") {
		return route{}, notFound()
	}
	id, err := url.PathUnescape(parts[2])
	if err != nil || id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\\x00") {
		return route{}, notFound()
	}
	h := a.handler
	if len(parts) == 3 {
		if r.Method != http.MethodDelete {
			return route{}, methodError()
		}
		return readRoute(func(ctx context.Context) (any, error) {
			if parts[1] == "cred" {
				if !validCredentialName(id) {
					return nil, invalid("Invalid credential name.")
				}
				return map[string]any{"name": id, "deleted": true}, h.DeleteCredential(ctx, id)
			}
			return map[string]any{"id": id, "deleted": true}, h.DeleteCron(ctx, id)
		}), nil
	}
	action := parts[3]
	if parts[1] != "cron" || (action != "pause" && action != "resume" && action != "run") {
		return route{}, notFound()
	}
	if r.Method != http.MethodPost {
		return route{}, methodError()
	}
	if action == "run" {
		return jsonRoute(runTimeout, true, true, func(ctx context.Context, req CronRunRequest) (any, int, error) {
			status := http.StatusOK
			if !req.Wait {
				status = http.StatusAccepted
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, fastTimeout)
				defer cancel()
			}
			result, err := h.RunCron(ctx, id, req)
			if err == nil {
				err = ctx.Err()
			}
			return result, status, err
		}), nil
	}
	return jsonRoute(fastTimeout, true, false, ok(func(ctx context.Context, _ struct{}) (any, error) {
		return h.SetCronPaused(ctx, id, action == "pause")
	})), nil
}

func validCredentialName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i, c := range name {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			continue
		}
		if i == 0 || !strings.ContainsRune("_.-", c) {
			return false
		}
	}
	return true
}

func parseCronOptions(query string) (CronListOptions, error) {
	values, err := url.ParseQuery(query)
	if err != nil {
		return CronListOptions{}, invalid("Invalid cron query parameters.")
	}
	opts := CronListOptions{IncludePaused: true, LimitRuns: 1}
	for key, value := range values {
		if len(value) != 1 {
			return opts, invalid("Repeated cron query parameter.")
		}
		switch key {
		case "include_paused":
			if value[0] != "true" && value[0] != "false" {
				return opts, invalid("include_paused must be true or false.")
			}
			opts.IncludePaused = value[0] == "true"
		case "limit_runs":
			opts.LimitRuns, err = strconv.Atoi(value[0])
			if err != nil || opts.LimitRuns < 0 || opts.LimitRuns > 20 {
				return opts, invalid("limit_runs must be between 0 and 20.")
			}
		default:
			return opts, invalid("Unknown cron query parameter.")
		}
	}
	return opts, nil
}

func ok[T any](run func(context.Context, T) (any, error)) func(context.Context, T) (any, int, error) {
	return func(ctx context.Context, req T) (any, int, error) {
		result, err := run(ctx, req)
		return result, http.StatusOK, err
	}
}

func readRoute(run func(context.Context) (any, error)) route {
	return route{timeout: fastTimeout, invoke: func(ctx context.Context, _ []byte) (any, int, error) {
		result, err := run(ctx)
		return result, http.StatusOK, err
	}}
}

func creationStatus(created bool) int {
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}

func invalid(message string) *APIError {
	return &APIError{Status: 400, Code: "invalid_argument", Message: message}
}

func notFound() *APIError {
	return &APIError{Status: 404, Code: "not_found", Message: "Endpoint not found."}
}

func methodError() *APIError {
	return &APIError{Status: 405, Code: "invalid_argument", Message: "Method is not supported for this endpoint."}
}

func writeAPIError(w http.ResponseWriter, err error) {
	body, status := encodeResponse(nil, 0, err)
	writeJSONBytes(w, status, body)
}

func encodeResponse(result any, status int, err error) ([]byte, int) {
	if err == nil {
		body, err := json.Marshal(result)
		if err == nil {
			return body, status
		}
	}
	var apiErr *APIError
	switch {
	case errors.As(err, &apiErr) && apiErr != nil && apiErr.Status >= 400 && apiErr.Status <= 599:
	case errors.Is(err, context.Canceled):
		apiErr = &APIError{Status: 499, Code: "cancelled", Message: "Request was cancelled.", Retryable: true}
	case errors.Is(err, context.DeadlineExceeded):
		apiErr = &APIError{Status: 504, Code: "timeout", Message: "Request exceeded its timeout.", Retryable: true}
	default:
		apiErr = &APIError{Status: 500, Code: "internal", Message: "Internal control operation failed."}
	}
	body, marshalErr := json.Marshal(errorEnvelope{Error: apiErr})
	if marshalErr != nil {
		return []byte(`{"error":{"code":"internal","message":"Internal control operation failed.","retryable":false}}`), 500
	}
	return body, apiErr.Status
}

func writeJSONBytes(w http.ResponseWriter, status int, body []byte) {
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
