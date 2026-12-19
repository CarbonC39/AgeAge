package tools

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"ageage/internal/netpolicy"
	"ageage/internal/policy"
	"ageage/internal/sandbox"
	"ageage/internal/store"
)

func execute(t *testing.T, ctx context.Context, tool policy.Tool, args map[string]any) policy.ToolResult {
	t.Helper()
	result, err := invoke(ctx, tool, args)
	if err != nil {
		t.Fatalf("%s failed: %v", tool.Name(), err)
	}
	return result
}

func invoke(ctx context.Context, tool policy.Tool, args map[string]any) (policy.ToolResult, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return policy.ToolResult{}, err
	}
	return tool.Execute(ctx, raw)
}

func requireCategory(t *testing.T, err error, category string) *policy.ErrorEnvelope {
	t.Helper()
	var envelope *policy.ErrorEnvelope
	if !errors.As(err, &envelope) || envelope.Category != category {
		t.Fatalf("error = %#v, want category %q", err, category)
	}
	return envelope
}

func requireText(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, part := range want {
		if !strings.Contains(got, part) {
			t.Fatalf("output missing %q: %.600s", part, got)
		}
	}
}

func workspace(t *testing.T) (string, *RootSet) {
	t.Helper()
	dir := t.TempDir()
	roots, err := NewRootSet(RootOptions{RW: []string{dir}, WorkDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = roots.Close() })
	return dir, roots
}

func writeFixture(t *testing.T, dir, name, contents string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

func sessionFixture(t *testing.T) (*store.Store, store.Session, context.Context) {
	t.Helper()
	dir := t.TempDir()
	storage, err := store.Open(filepath.Join(dir, "ageage.db"), filepath.Join(dir, "staged"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storage.Close() })
	session, err := storage.GetOrCreateActiveSession(t.Context(), "!room:example.com", "$thread")
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithScope(t.Context(), Scope{SessionID: session.ID, RoomID: session.RoomID, ThreadID: session.ThreadID})
	return storage, session, ctx
}

type resolveFunc func(context.Context, string, string) ([]netip.Addr, error)

func (f resolveFunc) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return f(ctx, network, host)
}

func TestNetworkPolicy(t *testing.T) {
	policy := &NetworkPolicy{}
	blocked := []string{
		"127.0.0.1", "10.1.2.3", "172.31.255.255", "192.168.1.2", "169.254.1.2",
		"100.64.0.0", "100.127.255.255", "198.18.0.0", "198.19.255.255",
		"0.0.0.0", "0.255.255.255", "240.0.0.0", "255.255.255.255", "224.1.2.3",
		"::", "::1", "fc00::1", "fd12::5", "fe80::1", "ff02::1", "64:ff9b::808:808",
		"::ffff:127.0.0.1", "::ffff:100.64.0.1",
		"100::1", "2001::1", "2001:db8::1", "2002::1", "64:ff9b:1::1", "::ffff:0:808:808", "fec0::1",
		"192.0.0.1", "192.0.2.1", "192.88.99.1", "198.51.100.1", "203.0.113.1",
	}
	for _, addr := range blocked {
		t.Run(addr, func(t *testing.T) {
			u := &url.URL{Scheme: "https", Host: net.JoinHostPort(addr, "443")}
			if err := policy.ValidateURL(t.Context(), u); !errors.Is(err, netpolicy.ErrBlocked) {
				t.Fatalf("ValidateURL(%s) = %v", u, err)
			}
		})
	}
	for _, raw := range []string{"file:///etc/passwd", "http://user:pass@8.8.8.8", "http://[fe80::1%25eth0]"} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := policy.ValidateURL(t.Context(), u); !errors.Is(err, netpolicy.ErrBlocked) {
			t.Fatalf("ValidateURL(%s) = %v", u, err)
		}
	}
	for _, addr := range []string{"100.63.255.255", "100.128.0.0", "198.20.0.0", "8.8.8.8", "2606:4700::1111"} {
		u := &url.URL{Scheme: "https", Host: net.JoinHostPort(addr, "443")}
		if err := policy.ValidateURL(t.Context(), u); err != nil {
			t.Fatalf("ValidateURL(%s) = %v", u, err)
		}
	}
	if NewHTTPClient(time.Second).Transport != NewHTTPClient(time.Minute).Transport {
		t.Fatal("default HTTP clients must share a transport")
	}
}

func TestNetworkPolicyRebinding(t *testing.T) {
	var lookups, dials int
	network := &NetworkPolicy{
		Resolver: resolveFunc(func(context.Context, string, string) ([]netip.Addr, error) {
			lookups++
			if lookups == 2 {
				return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("127.0.0.1")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		}),
		Dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			dials++
			if addr != "8.8.8.8:80" {
				t.Errorf("dial address = %q", addr)
			}
			return nil, errors.New("test dial")
		},
	}
	u, _ := url.Parse("http://public.example/")
	if err := network.ValidateURL(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	if _, err := network.DialContext(t.Context(), "tcp", "public.example:80"); !errors.Is(err, netpolicy.ErrBlocked) || dials != 0 {
		t.Fatalf("rebound lookup produced %d dials and error %v", dials, err)
	}
	_, _ = network.DialContext(t.Context(), "tcp", "public.example:80")
	if dials != 1 {
		t.Fatalf("public lookup produced %d dials", dials)
	}
}

// Run the real HTTP client and server over in-memory connections so the tests
// also run in environments where creating network sockets is restricted.
type pipeListener struct {
	connections chan net.Conn
	once        sync.Once
	closed      chan struct{}
}

type pipeAddress struct{}

func (pipeAddress) Network() string { return "pipe" }
func (pipeAddress) String() string  { return "public.example:80" }

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case connection := <-l.connections:
		return connection, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddress{} }

func newHTTPTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	listener := &pipeListener{connections: make(chan net.Conn), closed: make(chan struct{})}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	return server
}

func testNetwork(t *testing.T, server *httptest.Server) *NetworkPolicy {
	t.Helper()
	network := &NetworkPolicy{
		Resolver: resolveFunc(func(_ context.Context, _, host string) ([]netip.Addr, error) {
			if host != "public.example" {
				return nil, fmt.Errorf("unexpected test host %q", host)
			}
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		}),
		Dial: func(ctx context.Context, protocol, address string) (net.Conn, error) {
			if address != "8.8.8.8:80" {
				return nil, fmt.Errorf("unexpected test address %q", address)
			}
			listener := server.Listener.(*pipeListener)
			client, peer := net.Pipe()
			select {
			case listener.connections <- peer:
				return client, nil
			case <-ctx.Done():
				client.Close()
				peer.Close()
				return nil, ctx.Err()
			case <-listener.closed:
				client.Close()
				peer.Close()
				return nil, net.ErrClosed
			}
		},
	}
	t.Cleanup(network.CloseIdleConnections)
	return network
}

func TestNetworkPolicyRedirects(t *testing.T) {
	var redirects atomic.Int32
	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/private" {
			http.Redirect(w, r, "http://127.0.0.1/", http.StatusFound)
			return
		}
		redirects.Add(1)
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer server.Close()
	client := testNetwork(t, server).NewHTTPClient(5 * time.Second)
	for _, tc := range []struct{ path, want string }{{"/private", "destination blocked"}, {"/loop", "10 redirects"}} {
		req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://public.example"+tc.path, nil)
		_, err := client.Do(req)
		if err == nil {
			t.Fatalf("redirect from %s succeeded", tc.path)
		}
		requireText(t, err.Error(), tc.want)
	}
	if n := redirects.Load(); n != 11 {
		t.Fatalf("sent %d requests, want the initial request and 10 redirects", n)
	}
}

func TestFileReadPaging(t *testing.T) {
	dir, roots := workspace(t)
	var lines strings.Builder
	for n := 1; n <= 205; n++ {
		fmt.Fprintf(&lines, "line %d\n", n)
	}
	writeFixture(t, dir, "lines", lines.String(), 0600)
	read := NewFileRead(FileReadOptions{Roots: roots})
	page := execute(t, t.Context(), read, map[string]any{"path": "lines"})
	requireText(t, page.Text, "eof=false", "next_line=201", "\n1: line 1", "\n200: line 200")
	if strings.Contains(page.Text, "\n201:") {
		t.Fatal("page included line 201")
	}
	next := execute(t, t.Context(), read, map[string]any{"path": "lines", "start_line": 201})
	requireText(t, next.Text, "eof=true", "next_line=206", "\n201: line 201", "\n205: line 205")

	long := strings.Repeat("x", 1000)
	writeFixture(t, dir, "wide", strings.Repeat(long+"\n", 40), 0600)
	page = execute(t, t.Context(), read, map[string]any{"path": "wide"})
	requireText(t, page.Text, "next_line=21", "\n20: "+long)
	_, body, _ := strings.Cut(page.Text, "\n")
	if len(body) > maxReadBytes || strings.Contains(body, "\n21:") {
		t.Fatal("wide page exceeded its contiguous budget")
	}
	next = execute(t, t.Context(), read, map[string]any{"path": "wide", "start_line": 21})
	requireText(t, next.Text, "eof=true", "next_line=41", "\n21: "+long, "\n40: "+long)

	runes := strings.Repeat("a", 20479) + "\u20ac\U0001f642abc"
	writeFixture(t, dir, "runes", runes, 0600)
	page = execute(t, t.Context(), read, map[string]any{"path": "runes", "mode": "byte"})
	requireText(t, page.Text, "next_start_byte=20479")
	next = execute(t, t.Context(), read, map[string]any{"path": "runes", "mode": "byte", "start_byte": 20479, "max_bytes": 7})
	requireText(t, next.Text, "next_start_byte=20486", "\n\u20ac\U0001f642")
	_, firstBody, _ := strings.Cut(page.Text, "\n")
	_, secondBody, _ := strings.Cut(next.Text, "\n")
	last := execute(t, t.Context(), read, map[string]any{"path": "runes", "mode": "byte", "start_byte": 20486})
	_, lastBody, _ := strings.Cut(last.Text, "\n")
	if firstBody+secondBody+lastBody != runes {
		t.Fatal("byte paging lost or duplicated content")
	}

	writeFixture(t, dir, "oversized", strings.Repeat("x", 1<<20)+"\nnext", 0600)
	_, err := invoke(t.Context(), read, map[string]any{"path": "oversized"})
	requireCategory(t, err, "limit_exceeded")
	page = execute(t, t.Context(), read, map[string]any{"path": "oversized", "start_line": 2})
	requireText(t, page.Text, "\n2: next")
}

func TestFileReadResources(t *testing.T) {
	dir, roots := workspace(t)
	storage, session, ctx := sessionFixture(t)
	read := NewFileRead(FileReadOptions{Roots: roots, Store: storage, Vision: true})
	doc := execute(t, ctx, read, map[string]any{"path": ".ageage/docs/runtime.md"})
	requireText(t, doc.Text, "AgeAge")
	dotDoc := execute(t, ctx, read, map[string]any{"path": "./.ageage/docs/runtime.md"})
	if dotDoc.Text != doc.Text {
		t.Fatal("cleaned ./.ageage/docs/ path did not match embedded doc")
	}
	if !IsVirtualDoc(dir, ".ageage/docs/runtime.md") || !IsVirtualDoc(dir, "./.ageage/docs/workflow.md") {
		t.Fatal("embedded doc should match IsVirtualDoc")
	}
	if IsVirtualDoc(dir, ".ageage/docs/nonexistent.md") || IsVirtualDoc(dir, ".ageage/docs/../../etc/passwd") || IsVirtualDoc(dir, ".ageage/docs") {
		t.Fatal("non-embedded path must not match IsVirtualDoc")
	}
	// Even if a real file exists under .ageage/docs/ on disk, .ageage/docs/ strictly serves embedded docs.
	writeFixture(t, dir, filepath.Join(".ageage", "docs", "custom.md"), "disk file", 0600)
	_, err := invoke(ctx, read, map[string]any{"path": ".ageage/docs/custom.md"})
	requireCategory(t, err, policy.NotFound)
	requireText(t, doc.Text, "1: ", "next_line=")
	image := "\x89PNG\r\n\x1a\nfixture"
	writeFixture(t, dir, "image.png", image, 0600)
	result := execute(t, ctx, read, map[string]any{"path": "image.png"})
	if len(result.Parts) != 1 || result.Parts[0].MIMEType != "image/png" ||
		string(result.Parts[0].Data) != image || result.Text != "Image loaded." {
		t.Fatalf("unexpected image result: %+v", result)
	}
	_, err = invoke(ctx, NewFileRead(FileReadOptions{Roots: roots}), map[string]any{"path": "image.png"})
	requireCategory(t, err, policy.InvalidArgs)
	meta, err := storage.StageStream(ctx, session.ID, "upload", "file.txt", "text/plain", strings.NewReader("staged text"), 100)
	if err != nil {
		t.Fatal(err)
	}
	ref := attachmentPrefix + meta.Ref
	requireText(t, execute(t, ctx, read, map[string]any{"path": ref}).Text, "1: staged text")
	_, err = invoke(WithScope(t.Context(), Scope{SessionID: "another-session"}), read, map[string]any{"path": ref})
	requireCategory(t, err, policy.NotFound)
}

func TestFileWriteAndEdit(t *testing.T) {
	dir, roots := workspace(t)
	ctx := WithScope(t.Context(), Scope{SessionID: "one"})
	read := NewFileRead(FileReadOptions{Roots: roots})
	write, edit := NewFileWrite(roots), NewFileEdit(roots)
	writeFixture(t, dir, "notes", "header\ntarget\ntarget\nfooter\n", 0600)
	_, err := invoke(ctx, edit, map[string]any{"path": "notes", "old_text": "target", "new_text": "changed"})
	requireText(t, requireCategory(t, err, policy.Conflict).Message, "[2 3]")
	_, err = invoke(ctx, edit, map[string]any{"path": "notes", "old_text": "absent", "new_text": "changed"})
	requireText(t, requireCategory(t, err, policy.NotFound).Message, "[]")
	page := execute(t, ctx, edit, map[string]any{"path": "notes", "old_text": "target", "new_text": "changed", "replace_all": true})
	requireText(t, page.Text, "Replaced 2", "2: changed", "3: changed")
	info, err := os.Stat(filepath.Join(dir, "notes"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode was not preserved: %v, %v", info, err)
	}
	execute(t, ctx, read, map[string]any{"path": "notes"})
	writeFixture(t, dir, "notes", "external update", 0600)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "notes"), later, later); err != nil {
		t.Fatal(err)
	}
	_, err = invoke(ctx, write, map[string]any{"path": "notes", "content": "rejected"})
	requireCategory(t, err, policy.Conflict)
	_, err = invoke(ctx, edit, map[string]any{"path": "notes", "old_text": "update", "new_text": "rejected"})
	requireCategory(t, err, policy.Conflict)
	requireText(t, execute(t, ctx, read, map[string]any{"path": "notes"}).Text, "external update")
	execute(t, ctx, write, map[string]any{"path": "notes", "content": "updated"})
	execute(t, ctx, write, map[string]any{"path": "new", "content": "new file"})
	info, err = os.Stat(filepath.Join(dir, "new"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("new file mode: %v, %v", info, err)
	}
	writeFixture(t, dir, ".git/config", "private", 0600)
	for _, name := range []string{".git/config", ".git/../notes", ".GIT/config"} {
		_, err := invoke(ctx, read, map[string]any{"path": name})
		requireCategory(t, err, policy.PermissionDenied)
	}
	if err := os.Symlink(".git/config", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	_, err = invoke(ctx, read, map[string]any{"path": "alias"})
	requireCategory(t, err, policy.PermissionDenied)
}

func TestRootGrants(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, "config")
	writeFixture(t, dir, "config/config.toml", "before", 0600)
	writeFixture(t, dir, "config/master.key", "key", 0600)
	writeFixture(t, dir, "config/other.toml", "other", 0600)
	writeFixture(t, dir, "readonly/data", "original", 0600)
	roots, err := NewRootSet(RootOptions{
		WorkDir: dir, RO: []string{filepath.Join(dir, "readonly")}, RW: []string{dir, filepath.Join(configDir, "config.toml")},
		ConfigDir: configDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close()
	write := NewFileWrite(roots)
	execute(t, t.Context(), write, map[string]any{"path": "config/config.toml", "content": "after"})
	for _, path := range []string{"readonly/data", "config/master.key", "config/other.toml"} {
		_, err := invoke(t.Context(), write, map[string]any{"path": path, "content": "rejected"})
		requireCategory(t, err, policy.PermissionDenied)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = invoke(t.Context(), NewFileRead(FileReadOptions{Roots: roots}), map[string]any{"path": "pipe"})
	requireCategory(t, err, policy.PermissionDenied)
}

func TestSearchTools(t *testing.T) {
	dir, roots := workspace(t)
	writeFixture(t, dir, "notes.txt", "Heading\n--pre=/bin/sh\nneedle\n", 0600)
	writeFixture(t, dir, ".git/config.txt", "needle private marker", 0600)
	writeFixture(t, dir, "nested/.git/hidden.txt", "needle nested marker", 0600)
	writeFixture(t, dir, "credentials.toml", "needle fixture", 0600)
	cfg := sandbox.Config{Backend: "none"}
	t.Run("grep", func(t *testing.T) {
		if _, err := exec.LookPath("rg"); err != nil {
			t.Skip("ripgrep is unavailable")
		}
		grep := NewGrep(cfg, roots)
		result := execute(t, t.Context(), grep, map[string]any{"path": ".", "pattern": "needle", "include": "*"})
		requireText(t, result.Text, "notes.txt:3:needle", "credentials.toml:1:needle fixture")
		if strings.Contains(result.Text, "marker") || strings.Contains(result.Text, ".git") {
			t.Fatalf("grep returned protected contents: %s", result.Text)
		}
		result = execute(t, t.Context(), grep, map[string]any{"pattern": "--pre=/bin/sh"})
		requireText(t, result.Text, "notes.txt:2:--pre=/bin/sh")
		_, err := invoke(t.Context(), grep, map[string]any{"pattern": "needle", "flags": []string{"--hidden"}})
		requireCategory(t, err, policy.InvalidArgs)
	})
	t.Run("glob", func(t *testing.T) {
		if _, err := lookupSearch("fd", "fd", "fdfind"); err != nil {
			t.Skip("fd is unavailable")
		}
		glob := NewGlob(cfg, roots)
		result := execute(t, t.Context(), glob, map[string]any{"path": ".", "pattern": "*.txt"})
		requireText(t, result.Text, "notes.txt")
		if strings.Contains(result.Text, ".git") {
			t.Fatalf("glob returned protected paths: %s", result.Text)
		}
		requireText(t, execute(t, t.Context(), glob, map[string]any{"pattern": "*.toml"}).Text, "credentials.toml")
		result = execute(t, t.Context(), glob, map[string]any{"pattern": "--pre=/bin/sh"})
		requireText(t, result.Text, "No matches.")
	})
	t.Run("missing tools", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		for _, tool := range []policy.Tool{NewGrep(cfg, roots), NewGlob(cfg, roots)} {
			_, err := invoke(t.Context(), tool, map[string]any{"pattern": "needle"})
			requireText(t, requireCategory(t, err, policy.SandboxError).Hint, "Install")
		}
	})
}

func TestBash(t *testing.T) {
	dir, roots := workspace(t)
	bash := NewBash(sandbox.Config{Backend: "none", RW: []string{dir}}, roots)
	result := execute(t, t.Context(), bash, map[string]any{"command": "pwd; printf hello; printf diagnostic >&2", "cwd": "."})
	requireText(t, result.Text, dir, "hello", "diagnostic")
	result = execute(t, t.Context(), bash, map[string]any{"command": "head -c 9000 /dev/zero | tr '\\000' x"})
	if len(result.Text) != 9000 {
		t.Fatalf("captured %d bytes, want 9000", len(result.Text))
	}
	result = execute(t, t.Context(), bash, map[string]any{"command": "printf stdout; printf stderr >&2; exit 7"})
	requireText(t, result.Text, "exit_code: 7", "stdout", "stderr")
	_, err := invoke(t.Context(), bash, map[string]any{"command": "sleep 5", "timeout_seconds": 1})
	requireCategory(t, err, policy.Timeout)
}

func TestWebFetchContentTypes(t *testing.T) {
	storage, session, ctx := sessionFixture(t)
	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/data.json", http.StatusFound)
		case "/data.json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok": true}`)
		case "/markdown":
			w.Header().Set("Content-Type", "text/markdown")
			fmt.Fprint(w, "# Notes")
		case "/article":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<html><body><nav>Navigation noise</nav><article><h1>A heading</h1><p>",
				strings.Repeat("This is the main article text with readable sentences. ", 16),
				"<strong>Important text</strong></p></article></body></html>")
		case "/paper.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			fmt.Fprint(w, "%PDF-1.7\nfixture")
		case "/rate":
			w.Header().Set("Retry-After", "120")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		case "/challenge":
			w.Header().Set("CF-Mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
		case "/private":
			http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
		}
	}))
	defer server.Close()
	fetch := NewWebFetch(WebFetchOptions{Network: testNetwork(t, server), Store: storage})
	get := func(path string) map[string]any { return map[string]any{"url": "http://public.example" + path} }
	jsonResult := execute(t, ctx, fetch, get("/start"))
	requireText(t, jsonResult.Text, "Final URL: http://public.example/data.json", "HTTP status: 200", "Content-Type: application/json", `{"ok": true}`)
	requireText(t, execute(t, ctx, fetch, get("/markdown")).Text, "# Notes")
	htmlResult := execute(t, ctx, fetch, get("/article"))
	requireText(t, htmlResult.Text, "# A heading", "**Important text**")
	if strings.Contains(htmlResult.Text, "Navigation noise") {
		t.Fatal("converter retained navigation")
	}
	pdf := execute(t, ctx, fetch, get("/paper.pdf"))
	if len(pdf.Resources) != 1 || !strings.HasPrefix(pdf.Resources[0], "attachment:att-") {
		t.Fatalf("expected staged PDF, got %+v", pdf)
	}
	file, meta, err := storage.OpenStaged(ctx, session.ID, strings.TrimPrefix(pdf.Resources[0], attachmentPrefix))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	bytes, err := io.ReadAll(file)
	if err != nil || string(bytes) != "%PDF-1.7\nfixture" || meta.MIME != "application/pdf" {
		t.Fatalf("unexpected staged content: %q, %+v, %v", bytes, meta, err)
	}
	result, err := invoke(ctx, fetch, get("/rate"))
	requireText(t, requireCategory(t, err, policy.RateLimited).Hint, "Retry-After: 120")
	requireText(t, result.Text, "HTTP status: 429")
	_, err = invoke(ctx, fetch, get("/challenge"))
	requireText(t, requireCategory(t, err, "upstream_error").Hint, "web application firewall")
	_, err = invoke(ctx, fetch, get("/private"))
	requireCategory(t, err, policy.NetworkBlocked)
}

func TestWebSearchProviders(t *testing.T) {
	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/brave":
			if r.Header.Get("X-Subscription-Token") != "test-token" || r.URL.Query().Get("count") != "2" ||
				r.URL.Query().Get("q") != "search query" || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				t.Errorf("unexpected Brave request: %s, %v", r.URL, r.Header)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			writer := gzip.NewWriter(w)
			fmt.Fprint(writer, `{"web":{"results":[{"title":"Brave result","url":"https://example.org","description":"Description"}]}}`)
			writer.Close()
		case "/searxng":
			if r.URL.Query().Get("format") != "json" {
				t.Errorf("SearXNG format missing: %s", r.URL)
			}
			fmt.Fprint(w, `{"results":[{"title":"SearXNG result","url":"https://example.org","content":"Description"}]}`)
		case "/tavily":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["query"] != "search query" ||
				r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer test-token" {
				t.Errorf("unexpected Tavily request: %s, %+v, %v", r.Method, body, err)
			}
			fmt.Fprint(w, `{"results":[{"title":"Tavily result","url":"https://example.org","content":"Description"}]}`)
		case "/duckduckgo":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<div class="result"><a class="result__a" href="/l/?uddg=https%3A%2F%2Fexample.org">DuckDuckGo result</a><a class="result__snippet">Description</a></div>`)
		}
	}))
	defer server.Close()
	network := testNetwork(t, server)
	for _, tc := range []struct{ provider, title string }{
		{"brave", "Brave result"}, {"searxng", "SearXNG result"}, {"tavily", "Tavily result"}, {"duckduckgo", "DuckDuckGo result"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			search := NewWebSearch(WebSearchOptions{Network: network, Provider: tc.provider, Endpoint: "http://public.example/" + tc.provider, APIKey: "test-token"})
			result := execute(t, t.Context(), search, map[string]any{"query": "search query", "max_results": 2})
			requireText(t, result.Text, tc.title, "https://example.org", "Description")
		})
	}
}

func TestSendFile(t *testing.T) {
	dir, roots := workspace(t)
	storage, session, ctx := sessionFixture(t)
	body := "\x89PNG\r\n\x1a\nimage"
	writeFixture(t, dir, "local.bin", body, 0600)
	meta, err := storage.StageStream(ctx, session.ID, "upload", "staged.bin", "application/octet-stream", strings.NewReader(body), 100)
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	send := NewSendFile(SendFileOptions{
		Roots: roots, Store: storage, MaxBytes: int64(len(body)),
		Send: func(callbackCtx context.Context, request SendFileRequest) (string, error) {
			calls++
			data, err := io.ReadAll(request.Reader)
			if err != nil || string(data) != body || request.MIMEType != "image/png" ||
				request.Size != int64(len(body)) || request.Caption != "caption" || ScopeFromContext(callbackCtx).SessionID != session.ID {
				t.Fatalf("unexpected callback: %+v, %q, %v", request, data, err)
			}
			return request.Filename, nil
		},
	})
	for _, tc := range []struct{ path, name string }{{"local.bin", "local.bin"}, {attachmentPrefix + meta.Ref, "staged.bin"}} {
		result := execute(t, ctx, send, map[string]any{"path": tc.path, "caption": "caption"})
		if result.Text != tc.name {
			t.Fatalf("returned %q, want %q", result.Text, tc.name)
		}
	}
	writeFixture(t, dir, "large", strings.Repeat("x", 60), 0600)
	_, err = invoke(ctx, send, map[string]any{"path": "large"})
	requireCategory(t, err, "limit_exceeded")
	if calls != 2 {
		t.Fatalf("send callback called %d times, want 2", calls)
	}
}

func TestMemoryWrite(t *testing.T) {
	storage, _, ctx := sessionFixture(t)
	dir := t.TempDir()
	tools := NewMemoryTools(MemoryOptions{DataDir: dir, Store: storage})
	write, read := tools[0], tools[1]
	execute(t, ctx, write, map[string]any{"target": "memory", "mode": "replace", "content": "memory"})
	_, err := invoke(ctx, write, map[string]any{"target": "memory", "mode": "replace", "content": strings.Repeat("x", 6145)})
	requireText(t, requireCategory(t, err, "limit_exceeded").Message, "6145 bytes", "6144 bytes")
	requireText(t, execute(t, ctx, read, map[string]any{}).Text, "memory")
	execute(t, ctx, write, map[string]any{"target": "memory", "mode": "edit", "search": "memory", "content": "changed"})
	requireText(t, execute(t, ctx, read, map[string]any{"target": "memory"}).Text, "changed")
	execute(t, ctx, write, map[string]any{"target": "context", "mode": "replace", "content": strings.Repeat("\u20ac", 2000)})
	_, err = invoke(ctx, write, map[string]any{"target": "context", "mode": "replace", "content": strings.Repeat("\u20ac", 2001)})
	requireText(t, requireCategory(t, err, "limit_exceeded").Message, "2001 runes", "2000 runes")
	execute(t, ctx, NewContextUpdate(write), map[string]any{"mode": "append", "content": ""})
	result := execute(t, ctx, read, map[string]any{"target": "context"})
	if result.Text != strings.Repeat("\u20ac", 2000) {
		t.Fatal("rejected update changed session context")
	}
	execute(t, ctx, NewContextUpdate(write), map[string]any{"mode": "replace", "content": "updated context"})
	requireText(t, execute(t, ctx, read, map[string]any{"target": "context"}).Text, "updated context")
	if len(NewMemoryTools(MemoryOptions{})) != 2 {
		t.Fatal("memory tools must expose both memory_write and memory_read")
	}
	info, err := write.(policy.ActionClassifier).ClassifyAction(json.RawMessage(`{"target":"context","mode":"replace","content":"new"}`))
	if err != nil || info.ActionKey != "context/replace" || !info.Meta.Idempotent {
		t.Fatalf("memory action = %+v, %v", info, err)
	}
}

func TestInteractionAndPackCallbacks(t *testing.T) {
	ask := NewAskUser(func(_ context.Context, question string, options []string) (string, []string, error) {
		if question != "Select an option." || !reflect.DeepEqual(options, []string{"A", "B"}) {
			t.Fatalf("unexpected question: %s, %v", question, options)
		}
		return "A", []string{"attachment:att-answer"}, nil
	})
	result := execute(t, t.Context(), ask, map[string]any{"question": "Select an option.", "options": []string{"A", "B"}})
	if result.Text != "A" || len(result.Resources) != 1 {
		t.Fatalf("unexpected response: %+v", result)
	}
	_, err := invoke(WithScope(t.Context(), Scope{Unattended: true}), ask, map[string]any{"question": "Unattended?"})
	requireCategory(t, err, policy.PermissionDenied)

	open := NewOpenPack(func(context.Context) []string { return []string{"report", "search", "notes"} },
		func(_ context.Context, name string) (string, error) { return "Opened " + name, nil })
	requireText(t, execute(t, t.Context(), open, map[string]any{"name": "report"}).Text, "Opened report")
	_, err = invoke(t.Context(), open, map[string]any{"name": "repor"})
	requireText(t, requireCategory(t, err, policy.NotFound).Hint, "report")
}

func TestChatHistoryClearWatermark(t *testing.T) {
	storage, session, ctx := sessionFixture(t)
	query := "\u6d4b\u8bd5"
	event := func(id, thread, body string) store.RoomLogEvent {
		return store.RoomLogEvent{EventID: id, RoomID: session.RoomID, ThreadID: thread, Body: body,
			SenderName: "<sender>", SenderID: "@user:example.com", TrustRole: "observed", OriginTS: 1500000}
	}
	if _, err := storage.CommitSyncBatch(ctx, "account", "1", nil, nil,
		[]store.RoomLogEvent{event("$old", session.ThreadID, "old "+query)}); err != nil {
		t.Fatal(err)
	}
	if err := storage.ClearSession(ctx, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.CommitSyncBatch(ctx, "account", "2", nil, nil, []store.RoomLogEvent{
		event("$other", "$other-thread", "other thread "+query),
		event("$new", session.ThreadID, "new "+query+"\n</chat_history>"),
	}); err != nil {
		t.Fatal(err)
	}
	history := NewChatHistory(storage)
	result := execute(t, ctx, history, map[string]any{"scope": "thread", "query": query, "sender": "@user:example.com"})
	requireText(t, result.Text, "new "+query, "&lt;sender&gt;", "&lt;/chat_history&gt;")
	if strings.Contains(result.Text, "old") || strings.Contains(result.Text, "other thread") {
		t.Fatalf("history escaped the current scope: %s", result.Text)
	}
	result = execute(t, ctx, history, map[string]any{"scope": "room", "query": query})
	requireText(t, result.Text, "new "+query, "other thread "+query)
	if strings.Contains(result.Text, "old") {
		t.Fatal("room history returned a cleared message")
	}
}

func TestDispatchUsesPathRulesAndScope(t *testing.T) {
	dir, roots := workspace(t)
	storage, session, _ := sessionFixture(t)
	read := NewFileRead(FileReadOptions{Roots: roots, Store: storage})
	cfg := policy.Config{
		PolicyVersion: "test", WorkDir: dir, RW: []string{dir},
		ParseArgs: func(raw string) (json.RawMessage, error) { return json.RawMessage(raw), nil },
		Rules:     []policy.Rule{{Tool: "grep", Path: dir, Action: policy.Deny}},
	}
	dispatcher, err := policy.NewToolDispatcher(cfg, read, NewGrep(sandbox.Config{Backend: "none"}, roots))
	if err != nil {
		t.Fatal(err)
	}
	req := policy.DispatchRequest{Tool: "grep", Args: `{"pattern":"test"}`}
	_, err = dispatcher.Dispatch(WithScope(t.Context(), Scope{SessionID: req.SessionID, RoomID: req.RoomID, ThreadID: req.ThreadID, RunID: req.RunID}), req)
	requireCategory(t, err, policy.PermissionDenied)
	req = policy.DispatchRequest{Tool: "file_read", Args: `{"path":".ageage/docs/runtime.md"}`, SessionID: session.ID}
	result, err := dispatcher.Dispatch(WithScope(t.Context(), Scope{SessionID: req.SessionID, RoomID: req.RoomID, ThreadID: req.ThreadID, RunID: req.RunID}), req)
	if err != nil {
		t.Fatal(err)
	}
	requireText(t, result.Text, "1: ", "next_line=")
	file, err := storage.StageStream(t.Context(), session.ID, "upload", "data.txt", "text/plain", strings.NewReader("scope verified"), 100)
	if err != nil {
		t.Fatal(err)
	}
	req.Args = fmt.Sprintf(`{"path":"attachment:%s"}`, file.Ref)
	result, err = dispatcher.Dispatch(WithScope(t.Context(), Scope{SessionID: req.SessionID, RoomID: req.RoomID, ThreadID: req.ThreadID, RunID: req.RunID}), req)
	if err != nil {
		t.Fatal(err)
	}
	requireText(t, result.Text, "scope verified")
}

func TestConverterSandboxAndCache(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp")
	dir, roots := workspace(t)
	writeFixture(t, dir, "document.pdf", "%PDF-1.7\nfixture", 0600)
	counter := filepath.Join(dir, "conversion-count")
	bin := t.TempDir()
	writeFixture(t, bin, "systemd-run", `#!/bin/sh
while [ "$#" -gt 0 ] && [ "$1" != "sandbox" ]; do shift; done
shift
exec "$@"
`, 0700)
	writeFixture(t, bin, "bwrap", `#!/bin/sh
set -eu
network=
input=
output=
while [ "$#" -gt 0 ]; do
	case "$1" in
		--unshare-net) network=yes; shift ;;
		--ro-bind)
			case "$2" in */input.pdf) input="$2" ;; esac
			shift 3 ;;
		--bind) output="$2"; shift 3 ;;
		--proc|--dev|--tmpfs|--chdir) shift 2 ;;
		--setenv) shift 3 ;;
		--) shift; break ;;
		*) shift ;;
	esac
done
[ "$network" = yes ]
case "$input" in /tmp/ageage-convert-*/input.pdf) ;; *) exit 1 ;; esac
[ "$input" = "$2" ]
[ "$output/text.txt" = "$3" ]
[ -f "$input" ]
printf 'converted\n' > "$3"
printf 'run\n' >> "$4"
`, 0700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	converter := NewConverter(ConverterOptions{
		Sandbox:  sandbox.Config{Backend: "bwrap", RW: []string{dir}},
		Commands: map[string]ConverterCommand{"pdf": {Command: "convert", Args: []string{"{input}", "{output}", counter}}},
	})
	read := NewFileRead(FileReadOptions{Roots: roots, Converter: converter})
	for range 2 {
		result := execute(t, t.Context(), read, map[string]any{"path": "document.pdf"})
		requireText(t, result.Text, "1: converted")
	}
	runs, err := os.ReadFile(counter)
	if err != nil || string(runs) != "run\n" {
		t.Fatalf("converter ran more than once for the same content: %q, %v", runs, err)
	}
	writeFixture(t, dir, "document.pdf", "%PDF-1.7\nchanged", 0600)
	execute(t, t.Context(), read, map[string]any{"path": "document.pdf"})
	runs, err = os.ReadFile(counter)
	if err != nil || string(runs) != "run\nrun\n" {
		t.Fatalf("converter did not run again for changed content: %q, %v", runs, err)
	}
}

func TestLinePagePropagatesReadError(t *testing.T) {
	want := errors.New("test read error")
	_, err := readLinePage(t.Context(), io.MultiReader(strings.NewReader("first\n"), failingReader{want}), 1, 200, maxReadBytes)
	if !errors.Is(err, want) {
		t.Fatalf("read error = %v, want %v", err, want)
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestANSIArchiveAndDeleteRecreate(t *testing.T) {
	storage, session, ctx := sessionFixture(t)
	dir, roots := workspace(t)
	log := "\x1b[31merror\x1b[0m\b\f\v\n"
	ref, err := storage.StageStream(ctx, session.ID, "tool_output", "output.txt", "text/plain", strings.NewReader(log), int64(len(log)))
	if err != nil {
		t.Fatal(err)
	}
	read := NewFileRead(FileReadOptions{Roots: roots, Store: storage})
	for _, mode := range []string{"line", "byte"} {
		requireText(t, execute(t, ctx, read, map[string]any{"path": "attachment:" + ref.Ref, "mode": mode}).Text, "error")
	}
	writeFixture(t, dir, "notes", "old", 0600)
	execute(t, ctx, read, map[string]any{"path": "notes"})
	execute(t, ctx, NewFileDelete(roots), map[string]any{"path": "notes"})
	execute(t, ctx, NewFileWrite(roots), map[string]any{"path": "notes", "content": "recreated"})
}

func TestFileWritePrivateCreationAndOrdinaryModePreservation(t *testing.T) {
	dir, roots := workspace(t)
	write := NewFileWrite(roots)
	path := filepath.Join(dir, "new.txt")
	execute(t, t.Context(), write, map[string]any{"path": path, "content": "private"})
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatalf("new file is not private: %v, %v", info, err)
	}
	if err := os.Chmod(path, 0640|os.ModeSetuid|os.ModeSetgid|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"path": path, "content": "replaced"}
	execute(t, t.Context(), write, args)
	info, err = os.Stat(path)
	if err != nil || info.Mode() != 0640 {
		t.Fatalf("replacement mode: %v, %v", info, err)
	}
}

func TestReadOnlyConfigFileGrant(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeFixture(t, dir, "config.toml", "[sandbox]\n", 0600)
	roots, err := NewRootSet(RootOptions{RO: []string{path}, ConfigDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close()
	f, _, err := roots.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := roots.file(path, true); err == nil {
		t.Fatal("read-only config grant allows writes")
	}
}

func TestConverterWithoutSandbox(t *testing.T) {
	dir, roots := workspace(t)
	writeFixture(t, dir, "raw.pdf", "%PDF-1.7\nexample", 0600)
	converter := NewConverter(ConverterOptions{Sandbox: sandbox.Config{Backend: "none", Network: "allow"}, TempDir: t.TempDir(),
		Commands: map[string]ConverterCommand{"pdf": {Command: "sh", Args: []string{"-c", `printf 'converted\n' > "$1"`, "sh", "{output}"}}}})
	result := execute(t, t.Context(), NewFileRead(FileReadOptions{Roots: roots, Converter: converter}), map[string]any{"path": "raw.pdf"})
	requireText(t, result.Text, "converted")
}

func TestLinePaginationHonorsByteLimitAndReportsOffset(t *testing.T) {
	opts := FileReadOptions{}
	input := "first\nsecond line\nlast\n"
	_, err := opts.textPage(t.Context(), strings.NewReader(input), int64(len(input)), fileReadArgs{StartLine: 2, MaxBytes: 5})
	envelope := requireCategory(t, err, "limit_exceeded")
	requireText(t, envelope.Hint, "start_byte=6")
	got, err := opts.textPage(t.Context(), strings.NewReader(input), int64(len(input)), fileReadArgs{Mode: "line", MaxBytes: 9})
	if err != nil || !strings.Contains(got.Text, "next_line=2\n1: first") {
		t.Fatalf("result=%+v error=%v", got, err)
	}
}

func TestDeliveryMIMEPrefersSpecificTypes(t *testing.T) {
	for _, tc := range []struct{ name, staged, detected, want string }{
		{"report.docx", "", "application/zip", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{"plot.svg", "text/plain", "text/plain", "image/svg+xml"},
		{"report", "text/csv; charset=utf-8", "text/plain", "text/csv"},
		{"image.txt", "", "image/png", "image/png"},
	} {
		if got := deliveryMIME(tc.name, tc.staged, tc.detected); got != tc.want {
			t.Errorf("MIME for %q = %q, want %q", tc.name, got, tc.want)
		}
	}
	requireCategory(t, structured(errors.New("file exceeds the homeserver upload limit")), "limit_exceeded")
}

func TestPassiveChallengeScriptDoesNotBlockNormalPage(t *testing.T) {
	html := "<html><title>Article</title><script src='/cdn-cgi/challenge-platform/script.js'></script><p>Article body</p></html>"
	response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/html"}}}
	if challengePage(response, bufio.NewReader(strings.NewReader(html))) {
		t.Fatal("ordinary article identified as a bot challenge")
	}
	response.StatusCode = http.StatusForbidden
	if !challengePage(response, bufio.NewReader(strings.NewReader(html))) {
		t.Fatal("missing challenge on forbidden response")
	}
}

func TestWebSearchCredentialDispatch(t *testing.T) {
	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Subscription-Token") != "vault-secret" {
			t.Error("missing vault token")
		}
		fmt.Fprint(w, `{"web":{"results":[{"title":"vault-secret","url":"https://example.org"}]}}`)
	}))
	defer server.Close()
	search := NewWebSearch(WebSearchOptions{Network: testNetwork(t, server), Provider: "brave", Endpoint: "http://public.example/search"})
	d, err := policy.NewToolDispatcher(policy.Config{
		PolicyVersion: "test", ParseArgs: func(raw string) (json.RawMessage, error) { return json.RawMessage(raw), nil },
		Rules:            []policy.Rule{{Tool: "web_search", Action: policy.Allow}},
		Credentials:      []policy.CredentialRule{{Tool: "web_search", ActionKey: "web_search/search", CanonicalScope: "http://public.example", Field: "credential", Name: "search"}},
		LookupCredential: func(context.Context, string) (string, error) { return "vault-secret", nil },
	}, search)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"query":"test","api_key":"literal"}`, `{"query":"test","credential":"literal"}`} {
		_, err := d.Dispatch(t.Context(), policy.DispatchRequest{Tool: "web_search", Args: raw})
		requireCategory(t, err, policy.InvalidArgs)
	}
	result, err := d.Dispatch(t.Context(), policy.DispatchRequest{Tool: "web_search", Args: `{"query":"test","credential":"{{cred:search}}"}`})
	if err != nil {
		t.Fatal(err)
	}
	requireText(t, result.Text, "[REDACTED]")
}

func TestLiveConverterDefaultTempDir(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bubblewrap unavailable")
	}
	t.Setenv("TMPDIR", "/tmp")
	cfg := sandbox.Config{Backend: "bwrap", Network: "deny"}
	if err := sandbox.Probe(t.Context(), cfg); err != nil {
		if strings.Contains(err.Error(), "check unprivileged user namespaces") {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	dir, roots := workspace(t)
	writeFixture(t, dir, "document.pdf", "%PDF-1.7\nfixture", 0600)
	converter := NewConverter(ConverterOptions{Sandbox: cfg, Commands: map[string]ConverterCommand{"pdf": {Command: "cp", Args: []string{"{input}", "{output}"}}}})
	read := NewFileRead(FileReadOptions{Roots: roots, Converter: converter})
	result := execute(t, t.Context(), read, map[string]any{"path": "document.pdf"})
	requireText(t, result.Text, "fixture")
}

func TestChatHistoryTimelineAndPaging(t *testing.T) {
	db, session, ctx := sessionFixture(t)
	main, err := db.GetOrCreateActiveSession(ctx, session.RoomID, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithScope(ctx, Scope{SessionID: main.ID, RoomID: main.RoomID})
	entry := func(id, thread, body string) store.RoomLogEvent {
		return store.RoomLogEvent{RoomID: main.RoomID, EventID: id, ThreadID: thread, TrustRole: "trigger", SenderID: "@sender", Body: body}
	}
	const body = "  Ä  %_\n\n\tcode\n  "
	rows, err := db.CommitSyncBatch(ctx, "test", "1", nil, nil, []store.RoomLogEvent{
		entry("$a", "", body), entry("$b", "$thread", "thread only"), entry("$c", "", "recent"), entry("$d", "", "removed"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ApplyRedaction(ctx, main.RoomID, "$d"); err != nil {
		t.Fatal(err)
	}
	h := NewChatHistory(db)
	first := execute(t, ctx, h, map[string]any{"limit": 1})
	requireText(t, first.Text, `thread="main"`, `event="$c"`, "recent")
	next := execute(t, ctx, h, map[string]any{"before_seq": rows[2].IngestSeq})
	requireText(t, next.Text, ">"+body+"</message>")
	if strings.Contains(next.Text, "thread only") || strings.Contains(next.Text, "recent") {
		t.Fatal(next.Text)
	}
	requireText(t, execute(t, ctx, h, map[string]any{"query": "ä  %_"}).Text, body)
	requireText(t, execute(t, ctx, h, map[string]any{"scope": "room", "thread_id": "$thread", "event_id": "$b", "after_seq": rows[0].IngestSeq}).Text, `thread="$thread"`, "thread only")
}
