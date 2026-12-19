package llm

import (
	"encoding/json"
	"sync"
)

type Usage struct {
	PromptTokens              int  `json:"prompt_tokens"`
	CompletionTokens          int  `json:"completion_tokens"`
	TotalTokens               int  `json:"total_tokens"`
	CachedPromptTokens        int  `json:"cached_prompt_tokens,omitempty"`
	CacheWriteTokens          int  `json:"cache_write_tokens,omitempty"`
	CacheReported             bool `json:"cache_reported,omitempty"`
	CacheReadReported         bool `json:"cache_read_reported,omitempty"`
	CacheObservedPromptTokens int  `json:"cache_observed_prompt_tokens,omitempty"`

	promptReported bool
	totalReported  bool
}

func (u *Usage) UnmarshalJSON(data []byte) error {
	type normalized Usage
	var wire struct {
		normalized
		Prompt     *int `json:"prompt_tokens"`
		Completion *int `json:"completion_tokens"`
		Total      *int `json:"total_tokens"`
		Observed   *int `json:"cache_observed_prompt_tokens"`
		OpenAI     struct {
			Cached *int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		DeepSeekRead   *int `json:"prompt_cache_hit_tokens"`
		AnthropicRead  *int `json:"cache_read_input_tokens"`
		AnthropicWrite *int `json:"cache_creation_input_tokens"`
		Input          *int `json:"input_tokens"`
		Output         *int `json:"output_tokens"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*u = Usage(wire.normalized)
	for _, count := range []*int{wire.OpenAI.Cached, wire.DeepSeekRead, wire.AnthropicRead} {
		if count != nil && *count >= 0 {
			u.CachedPromptTokens = *count
			u.CacheReadReported = true
			break
		}
	}
	if wire.AnthropicWrite != nil && *wire.AnthropicWrite >= 0 {
		u.CacheWriteTokens = *wire.AnthropicWrite
		u.CacheReported = true
	}
	u.CacheReported = u.CacheReported || u.CacheReadReported
	switch {
	case wire.Prompt != nil && *wire.Prompt >= 0:
		u.promptReported = true
		u.PromptTokens = *wire.Prompt
	case wire.Input != nil && *wire.Input >= 0:
		u.promptReported = true
		u.PromptTokens = *wire.Input + u.CachedPromptTokens + u.CacheWriteTokens
	}
	switch {
	case wire.Completion != nil && *wire.Completion >= 0:
		u.CompletionTokens = *wire.Completion
	case wire.Output != nil && *wire.Output >= 0:
		u.CompletionTokens = *wire.Output
	}
	u.TotalTokens = u.PromptTokens + u.CompletionTokens
	if wire.Total != nil && *wire.Total >= 0 {
		u.totalReported = true
		u.TotalTokens = *wire.Total
	}
	if wire.Observed != nil {
		u.CacheObservedPromptTokens = *wire.Observed
	} else if u.CacheReadReported {
		u.CacheObservedPromptTokens = u.PromptTokens
	}
	return nil
}

// UsageTracker accumulates usage across calls and supports concurrent readers.
type UsageTracker struct {
	mu          sync.Mutex
	total       Usage
	lastPrompt  int
	unknownRead bool
}

func (t *UsageTracker) Add(u Usage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastPrompt = u.PromptTokens
	t.total.PromptTokens += u.PromptTokens
	t.total.CompletionTokens += u.CompletionTokens
	t.total.TotalTokens += u.TotalTokens
	t.total.CachedPromptTokens += u.CachedPromptTokens
	t.total.CacheWriteTokens += u.CacheWriteTokens
	t.total.CacheReported = t.total.CacheReported || u.CacheReported
	t.total.CacheReadReported = t.total.CacheReadReported || u.CacheReadReported
	t.total.CacheObservedPromptTokens += u.CacheObservedPromptTokens
	t.unknownRead = t.unknownRead || u.CachedPromptTokens > u.CacheObservedPromptTokens
}

func (t *UsageTracker) Snapshot() Usage {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.total
}

func (t *UsageTracker) LastPromptTokens() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastPrompt
}

func (t *UsageTracker) CacheHitRatio() (float64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.unknownRead || !t.total.CacheReadReported || t.total.CacheObservedPromptTokens <= 0 {
		return 0, false
	}
	return float64(t.total.CachedPromptTokens) / float64(t.total.CacheObservedPromptTokens), true
}
