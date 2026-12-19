package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"ageage/internal/policy"
	"github.com/go-rod/rod/lib/launcher"
)

func TestURLValidationPrecedesLaunch(t *testing.T) {
	calls := 0
	browser := New(Config{BinaryPath: "/missing/chrome", ValidateURL: func(_ context.Context, target *url.URL) error {
		calls++
		if target.Hostname() != "127.0.0.1" {
			t.Errorf("unexpected URL: %s", target)
		}
		return errors.New("private host blocked")
	}})
	_, err := browser.Tools()[0].Execute(t.Context(), json.RawMessage(`{"url":"http://127.0.0.1"}`))
	var envelope policy.ErrorEnvelope
	if !errors.As(err, &envelope) || envelope.Category != policy.NetworkBlocked || calls != 1 || browser.current != nil {
		t.Fatalf("calls=%d, browser=%v, err=%v", calls, browser.current, err)
	}
	browser = New(Config{})
	for _, raw := range []string{"http://127.0.0.1", "http://[::1]", "http://169.254.169.254", "http://[64:ff9b::a9fe:a9fe]"} {
		target, err := parseURL(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := browser.validate(t.Context(), target); err == nil {
			t.Errorf("allowed %s", target)
		}
	}
}

func TestToolMetadataAndSchemas(t *testing.T) {
	tools := New(Config{}).Tools()
	names := []string{"browser_navigate", "browser_action", "browser_content", "browser_screenshot"}
	if len(tools) != len(names) {
		t.Fatalf("unexpected tools: %v", tools)
	}
	for i, tool := range tools {
		if tool.Name() != names[i] {
			t.Fatalf("unexpected name: %s", tool.Name())
		}
		var schema map[string]any
		if err := json.Unmarshal(tool.Parameters().(json.RawMessage), &schema); err != nil || schema["type"] != "object" {
			t.Fatalf("invalid schema: %v, %v", schema, err)
		}
	}
	if tools[1].Meta().Risk != policy.High || !tools[2].Meta().ReadOnly || !tools[3].Meta().ReadOnly {
		t.Fatal("unexpected browser tool metadata")
	}
}

func TestCloseRemovesIsolatedProfile(t *testing.T) {
	profile, err := tempProfile()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(profile) })
	other, err := tempProfile()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(other) })
	if profile == other {
		t.Fatal("browser profiles are shared")
	}
	if err := os.WriteFile(filepath.Join(profile, "Preferences"), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	_, cancel := context.WithCancel(t.Context())
	b := New(Config{})
	b.current = &instance{profile: profile, cancel: cancel}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(profile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("profile still exists: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("other profile was removed: %v", err)
	}
}

func TestLiveChromeProfile(t *testing.T) {
	binary, ok := launcher.LookPath()
	if !ok {
		t.Skip("Chrome or Chromium is unavailable")
	}
	b := New(Config{BinaryPath: binary, Headless: true})
	ctx, cancel := context.WithTimeout(t.Context(), b.config.Timeout)
	defer cancel()
	live, err := b.start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b.current = live
	t.Cleanup(func() { _ = b.Close() })
	if _, err := os.Stat(live.profile); err != nil {
		t.Fatal(err)
	}
	result, err := b.Tools()[3].Execute(ctx, json.RawMessage(`{}`))
	if err != nil || len(result.Parts) != 1 || !bytes.HasPrefix(result.Parts[0].Data, []byte("\x89PNG\r\n\x1a\n")) {
		t.Fatalf("invalid PNG screenshot: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(live.profile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("profile still exists: %v", err)
	}
}

func TestUseDiscardsExitedBrowser(t *testing.T) {
	b := New(Config{BinaryPath: filepath.Join(t.TempDir(), "missing")})
	defer b.Close()
	_, cancel := context.WithCancel(t.Context())
	profile := t.TempDir()
	exited := make(chan struct{})
	close(exited)
	b.current = &instance{profile: profile, cancel: cancel, exited: exited}
	if _, err := b.use(t.Context(), true, nil); err == nil || b.current != nil {
		t.Fatalf("expected a fresh launch attempt, got %v", err)
	}
	if _, err := os.Stat(profile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("crashed browser profile retained: %v", err)
	}
}
