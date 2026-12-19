package app

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"ageage/internal/llm"
	"ageage/internal/matrix"
	"ageage/internal/runtime"
)

func TestMatrixStatusMetrics(t *testing.T) {
	a, s, _ := builtinFixture(t)
	a.active.Store(s)
	s.usage = &llm.UsageTracker{}
	s.usage.Add(llm.Usage{
		PromptTokens: 100, CachedPromptTokens: 75, CacheReadReported: true, CacheObservedPromptTokens: 100,
	})
	must(t, os.WriteFile(a.paths.MemoryFile(), []byte("notes"), 0600))
	at := time.Now().UTC()
	a.lastError.Store(&recentError{at, "private component", "token=secret /outside/data"})
	got := (matrixCallbacks{a}).StatusMetrics(t.Context())
	if !got.Available || !got.StorageAvailable || got.LastPromptTokens != 100 || got.CacheHitRatio != 0.75 ||
		got.DiskBytes <= 5 || got.StagedBytes != 0 || !got.RecentErrorAt.Equal(at) {
		t.Fatalf("unexpected Matrix status metrics: %+v", got)
	}
	if text := fmt.Sprint(got); strings.Contains(text, "secret") || strings.Contains(text, "/outside/data") {
		t.Fatalf("private error details exposed: %s", text)
	}
}

func TestMatrixProgressCallbacksScrubDetails(t *testing.T) {
	var got matrix.ProgressEvent
	secrets := &secretSet{}
	secrets.add("a-private-value")
	progress := progressCallbacks(func(ev matrix.ProgressEvent) { got = ev }, secrets.scrub)
	progress.OnToolStart(runtime.ProgressEvent{ID: "call", Label: "web_search", Detail: "find a-private-value"})
	if got.Kind != matrix.ProgressToolStart || got.ID != "call" || strings.Contains(got.Detail, "a-private-value") {
		t.Fatalf("unexpected progress event: %+v", got)
	}
	progress.OnToolEnd(runtime.ProgressEvent{ID: "call", Status: "error", Detail: "request for a-private-value failed"})
	if got.Kind != matrix.ProgressToolEnd || got.ID != "call" || strings.Contains(got.Detail, "a-private-value") {
		t.Fatalf("unexpected progress event: %+v", got)
	}
}
