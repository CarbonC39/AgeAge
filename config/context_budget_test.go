package config

import "testing"

func TestContextTokenBudgetDefaultAndOverride(t *testing.T) {
	if got := (SummarizeConfig{}).ContextTokenBudget(); got != 24000 {
		t.Fatalf("default budget=%d", got)
	}
	if got := (SummarizeConfig{MaxContextTokens: -1}).ContextTokenBudget(); got != 24000 {
		t.Fatalf("nonpositive budget=%d", got)
	}
	if got := (SummarizeConfig{MaxContextTokens: 1200}).ContextTokenBudget(); got != 1200 {
		t.Fatalf("configured budget=%d", got)
	}
	if got := DefaultConfig().Summarize.MaxContextTokens; got != 24000 {
		t.Fatalf("default config budget=%d", got)
	}
}
