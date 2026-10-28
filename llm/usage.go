package llm

import (
	"context"
	"encoding/json"
	"sync"
)

// UnmarshalJSON accepts common OpenAI and vendor cache usage fields while
// keeping the original prompt/completion/total fields intact.
func (u *Usage) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*u = Usage{}
	readInt := func(names ...string) (int, bool) {
		for _, name := range names {
			v, ok := fields[name]
			if !ok || string(v) == "null" {
				continue
			}
			var n int
			if json.Unmarshal(v, &n) == nil && n >= 0 {
				return n, true
			}
		}
		return 0, false
	}
	u.PromptTokens, _ = readInt("prompt_tokens", "input_tokens")
	u.CompletionTokens, _ = readInt("completion_tokens", "output_tokens")
	var hasTotal bool
	u.TotalTokens, hasTotal = readInt("total_tokens")
	if !hasTotal {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}

	var details map[string]json.RawMessage
	_ = json.Unmarshal(fields["prompt_tokens_details"], &details)
	var read, write int
	var reported bool
	var readReported bool
	if n, ok := readInt("cached_prompt_tokens"); ok {
		read, reported, readReported = n, true, true
	}
	if !reported {
		if n, ok := readInt("prompt_cache_hit_tokens"); ok {
			read, reported, readReported = n, true, true
		}
	}
	if n, ok := readInt("cache_write_tokens"); ok {
		write, reported = n, true
	}
	if raw, ok := fields["cache_reported"]; ok {
		var v bool
		if json.Unmarshal(raw, &v) == nil {
			reported = reported || v
		}
	}
	if raw, ok := fields["cache_read_reported"]; ok {
		var v bool
		if json.Unmarshal(raw, &v) == nil {
			readReported = readReported || v
		}
	}
	if raw, ok := details["cached_tokens"]; ok && string(raw) != "null" {
		var n int
		if json.Unmarshal(raw, &n) == nil && n >= 0 {
			read, reported, readReported = n, true, true
		}
	}
	// A vendor may report explicit read and write counts in the same object.
	if n, ok := readInt("cache_read_input_tokens"); ok {
		if _, standard := details["cached_tokens"]; !standard {
			if _, canonical := fields["cached_prompt_tokens"]; !canonical {
				read = n
			}
		}
		reported, readReported = true, true
	}
	if n, ok := readInt("cache_creation_input_tokens"); ok {
		write = n
		reported = true
	}
	// Cache misses are not writes; alone they do not establish cache telemetry.
	u.CachedPromptTokens, u.CacheWriteTokens, u.CacheReported = read, write, reported
	u.CacheReadReported = readReported
	if n, ok := readInt("cache_observed_prompt_tokens"); ok {
		u.CacheObservedPromptTokens = n
	} else if readReported {
		u.CacheObservedPromptTokens = u.PromptTokens
	}
	if raw, ok := fields["cache_partial"]; ok {
		_ = json.Unmarshal(raw, &u.CachePartial)
	}
	if raw, ok := fields["cache_ratio_unavailable"]; ok {
		_ = json.Unmarshal(raw, &u.CacheRatioUnavailable)
	}
	if u.CacheObservedPromptTokens < u.PromptTokens {
		u.CachePartial = u.CachePartial || readReported
	}
	if u.CacheReadReported && u.CachedPromptTokens > u.CacheObservedPromptTokens {
		u.CachePartial = true
	}
	if u.CacheReadReported && u.CachedPromptTokens > 0 && u.CacheObservedPromptTokens == 0 {
		u.CacheRatioUnavailable = true
		u.CachePartial = true
	}
	return nil
}

// Add accumulates token counts and cache telemetry.
func (u *Usage) Add(other Usage) {
	u.PromptTokens += other.PromptTokens
	u.CompletionTokens += other.CompletionTokens
	u.TotalTokens += other.TotalTokens
	u.CachedPromptTokens += other.CachedPromptTokens
	u.CacheWriteTokens += other.CacheWriteTokens
	u.CacheReported = u.CacheReported || other.CacheReported
	u.CacheReadReported = u.CacheReadReported || other.CacheReadReported
	u.CacheObservedPromptTokens += other.CacheObservedPromptTokens
	u.CachePartial = u.CachePartial || other.CachePartial || (u.PromptTokens > u.CacheObservedPromptTokens)
	if u.CachedPromptTokens > u.CacheObservedPromptTokens {
		u.CachePartial = true
	}
	if other.CacheReadReported && other.CachedPromptTokens > 0 && other.CacheObservedPromptTokens == 0 {
		u.CacheRatioUnavailable = true
		u.CachePartial = true
	}
	u.CacheRatioUnavailable = u.CacheRatioUnavailable || other.CacheRatioUnavailable
}

// CacheRatio returns cached prompt tokens / prompt tokens when cache data was reported.
func (u Usage) CacheRatio() (float64, bool) {
	if u.CacheRatioUnavailable || !u.CacheReadReported || u.CacheObservedPromptTokens <= 0 {
		return 0, false
	}
	if u.CachedPromptTokens > u.CacheObservedPromptTokens {
		return 0, false
	}
	return float64(u.CachedPromptTokens) / float64(u.CacheObservedPromptTokens), true
}

type usageContextKey struct{}
type scopeContextKey struct{}

// UsageMeter aggregates request usage in a thread-safe manner.
type UsageMeter struct {
	mu      sync.Mutex
	total   Usage
	byScope map[string]Usage
	parent  *UsageMeter
}

// WithUsageMeter attaches a new usage meter to ctx.
func WithUsageMeter(ctx context.Context) (context.Context, *UsageMeter) {
	m := &UsageMeter{byScope: make(map[string]Usage)}
	return context.WithValue(ctx, usageContextKey{}, m), m
}

// WithChildUsageMeter keeps a child's own totals while forwarding each request
// once to its owning run. Siblings never share a mutable per-agent total.
func WithChildUsageMeter(ctx context.Context) (context.Context, *UsageMeter) {
	parent := UsageMeterFromContext(ctx)
	ctx, meter := WithUsageMeter(ctx)
	meter.parent = parent
	return ctx, meter
}

func UsageMeterFromContext(ctx context.Context) *UsageMeter {
	m, _ := ctx.Value(usageContextKey{}).(*UsageMeter)
	return m
}

// WithUsageScope labels usage recorded from the returned context.
func WithUsageScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, scopeContextKey{}, scope)
}

func UsageScopeFromContext(ctx context.Context) string {
	scope, _ := ctx.Value(scopeContextKey{}).(string)
	return scope
}

// RecordUsage records usage against the context's meter (if any).
func RecordUsage(ctx context.Context, usage *Usage) {
	if usage == nil {
		return
	}
	m := UsageMeterFromContext(ctx)
	if m == nil {
		return
	}
	scope, _ := ctx.Value(scopeContextKey{}).(string)
	if scope == "" {
		scope = "execution"
	}
	for meter := m; meter != nil; meter = meter.parent {
		meter.mu.Lock()
		meter.total.Add(*usage)
		by := meter.byScope[scope]
		by.Add(*usage)
		meter.byScope[scope] = by
		meter.mu.Unlock()
	}
}

func (m *UsageMeter) Snapshot() Usage {
	if m == nil {
		return Usage{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.total
}

func (m *UsageMeter) ByScope() map[string]Usage {
	result := make(map[string]Usage)
	if m == nil {
		return result
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for scope, usage := range m.byScope {
		result[scope] = usage
	}
	return result
}
