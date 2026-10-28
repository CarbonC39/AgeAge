package llm

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
)

func TestUsageUnmarshalCacheFields(t *testing.T) {
	tests := []struct {
		name, input string
		want        Usage
	}{
		{"standard", `{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16,"prompt_tokens_details":{"cached_tokens":5}}`, Usage{PromptTokens: 12, CompletionTokens: 4, TotalTokens: 16, CachedPromptTokens: 5, CacheReported: true, CacheReadReported: true, CacheObservedPromptTokens: 12}},
		{"vendor aliases", `{"input_tokens":9,"output_tokens":2,"cache_read_input_tokens":3,"cache_creation_input_tokens":1}`, Usage{PromptTokens: 9, CompletionTokens: 2, TotalTokens: 11, CachedPromptTokens: 3, CacheWriteTokens: 1, CacheReported: true, CacheReadReported: true, CacheObservedPromptTokens: 9}},
		{"explicit zero", `{"prompt_tokens":8,"prompt_cache_hit_tokens":0}`, Usage{PromptTokens: 8, TotalTokens: 8, CacheReported: true, CacheReadReported: true, CacheObservedPromptTokens: 8}},
		{"missing cache", `{"prompt_tokens":8,"completion_tokens":2}`, Usage{PromptTokens: 8, CompletionTokens: 2, TotalTokens: 10}},
		{"misses are not writes", `{"prompt_tokens":7,"prompt_cache_miss_tokens":7}`, Usage{PromptTokens: 7, TotalTokens: 7}},
		{"malformed cache value", `{"prompt_tokens":7,"prompt_tokens_details":{"cached_tokens":"bad"}}`, Usage{PromptTokens: 7, TotalTokens: 7}},
		{"canonical round trip", `{"prompt_tokens":10,"total_tokens":10,"cached_prompt_tokens":2,"cache_write_tokens":1,"cache_reported":true,"cache_read_reported":true,"cache_observed_prompt_tokens":8,"cache_partial":true}`, Usage{PromptTokens: 10, TotalTokens: 10, CachedPromptTokens: 2, CacheWriteTokens: 1, CacheReported: true, CacheReadReported: true, CacheObservedPromptTokens: 8, CachePartial: true}},
		{"unknown cache ratio denominator", `{"cached_prompt_tokens":2,"cache_reported":true,"cache_read_reported":true}`, Usage{CachedPromptTokens: 2, CacheReported: true, CacheReadReported: true, CacheRatioUnavailable: true, CachePartial: true}},
		{"invalid cache ratio", `{"prompt_tokens":5,"cached_prompt_tokens":8,"cache_reported":true,"cache_read_reported":true,"cache_observed_prompt_tokens":5}`, Usage{PromptTokens: 5, TotalTokens: 5, CachedPromptTokens: 8, CacheReported: true, CacheReadReported: true, CacheObservedPromptTokens: 5, CachePartial: true}},
		{"aliases do not double count", `{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":2},"prompt_cache_hit_tokens":7,"cache_read_input_tokens":9}`, Usage{PromptTokens: 10, TotalTokens: 10, CachedPromptTokens: 2, CacheReported: true, CacheReadReported: true, CacheObservedPromptTokens: 10}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got Usage
			if err := json.Unmarshal([]byte(tt.input), &got); err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestUsageDecodeDoesNotRetainEarlierCacheTelemetry(t *testing.T) {
	var usage Usage
	if err := json.Unmarshal([]byte(`{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":8}}`), &usage); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"prompt_tokens":20,"completion_tokens":1}`), &usage); err != nil {
		t.Fatal(err)
	}
	if usage.CacheReported || usage.CacheReadReported || usage.CachedPromptTokens != 0 || usage.CacheObservedPromptTokens != 0 {
		t.Fatalf("stale cache telemetry: %+v", usage)
	}
}

func TestChildUsageMeterCountsEachRequestOnce(t *testing.T) {
	rootCtx, root := WithUsageMeter(context.Background())
	childCtx, child := WithChildUsageMeter(rootCtx)
	grandchildCtx, grandchild := WithChildUsageMeter(childCtx)
	RecordUsage(rootCtx, &Usage{PromptTokens: 1, TotalTokens: 1})
	RecordUsage(childCtx, &Usage{PromptTokens: 2, TotalTokens: 2})
	RecordUsage(grandchildCtx, &Usage{PromptTokens: 3, TotalTokens: 3})
	if root.Snapshot().PromptTokens != 6 || child.Snapshot().PromptTokens != 5 || grandchild.Snapshot().PromptTokens != 3 {
		t.Fatal("usage was lost or double-counted")
	}
}

func TestCacheRatioRejectsCachedTokensAboveObservedPrompt(t *testing.T) {
	u := Usage{PromptTokens: 5, CachedPromptTokens: 6, CacheReported: true, CacheReadReported: true, CacheObservedPromptTokens: 5}
	if ratio, ok := u.CacheRatio(); ok {
		t.Fatalf("ratio=%v, want unavailable", ratio)
	}
}

func TestUsageAggregateWithUnknownCacheDenominatorInvalidatesRatio(t *testing.T) {
	var total Usage
	total.Add(Usage{PromptTokens: 10, CachedPromptTokens: 3, CacheReported: true, CacheReadReported: true, CacheObservedPromptTokens: 10})
	total.Add(Usage{CachedPromptTokens: 2, CacheReported: true, CacheReadReported: true})
	if ratio, ok := total.CacheRatio(); ok {
		t.Fatalf("ratio=%v, want unavailable", ratio)
	}
	if !total.CacheRatioUnavailable || total.CachedPromptTokens != 5 {
		t.Fatalf("unknown denominator not retained safely: %+v", total)
	}
}

func TestUsageMeterScopedConcurrent(t *testing.T) {
	ctx, meter := WithUsageMeter(context.Background())
	const workers, each = 8, 100
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			scoped := WithUsageScope(ctx, "summary")
			for i := 0; i < each; i++ {
				RecordUsage(scoped, &Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3, CacheReported: true, CacheReadReported: true, CachedPromptTokens: 1, CacheObservedPromptTokens: 2})
			}
		}()
	}
	wg.Wait()
	want := workers * each
	if got := meter.Snapshot(); got.PromptTokens != 2*want || got.TotalTokens != 3*want || got.CachedPromptTokens != want || !got.CacheReported || got.CacheObservedPromptTokens != 2*want {
		t.Fatalf("unexpected snapshot: %+v", got)
	}
	if got := meter.ByScope()["summary"]; got.PromptTokens != 2*want {
		t.Fatalf("unexpected scope: %+v", got)
	}
	if _, ok := meter.ByScope()["execution"]; ok {
		t.Fatal("unexpected execution scope")
	}
}

func TestUsageAggregationKeepsObservedDenominator(t *testing.T) {
	var total Usage
	total.Add(Usage{PromptTokens: 10, CachedPromptTokens: 5, CacheReported: true, CacheReadReported: true, CacheObservedPromptTokens: 10})
	total.Add(Usage{PromptTokens: 20})
	ratio, ok := total.CacheRatio()
	if !ok || ratio != .5 || !total.CachePartial {
		t.Fatalf("unexpected aggregate cache metrics: %+v ratio=%v ok=%v", total, ratio, ok)
	}
}

func TestStreamUsageOptionsAndUsageOnlyChunk(t *testing.T) {
	req := ChatRequest{Stream: true, StreamOptions: &StreamOptions{IncludeUsage: true}}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]json.RawMessage
	if err = json.Unmarshal(b, &decoded); err != nil {
		t.Fatal(err)
	}
	var opts StreamOptions
	if err = json.Unmarshal(decoded["stream_options"], &opts); err != nil || !opts.IncludeUsage {
		t.Fatalf("stream options missing: %s (%v)", decoded["stream_options"], err)
	}
	var chunk StreamChunk
	if err = json.Unmarshal([]byte(`{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":2}}}`), &chunk); err != nil {
		t.Fatal(err)
	}
	if len(chunk.Choices) != 0 || chunk.Usage == nil || chunk.Usage.CachedPromptTokens != 2 {
		t.Fatalf("usage-only chunk not preserved: %+v", chunk)
	}
}
