package agent

import (
	"context"

	"ageage/llm"
)

func (a *Agent) recordExecutionUsage(ctx context.Context, usage *llm.Usage) {
	if usage == nil {
		return
	}
	a.runUsage.Add(*usage)
	scope := "execution"
	if a.Mode.IsSubAgent {
		scope = "subagent"
	}
	if inherited := llm.UsageScopeFromContext(ctx); inherited != "" {
		scope = inherited
	}
	llm.RecordUsage(llm.WithUsageScope(ctx, scope), usage)
}

func (a *Agent) summaryCommandContext() context.Context {
	ctx, meter := llm.WithUsageMeter(context.Background())
	a.usageMeter = meter
	a.runUsage = llm.Usage{}
	return ctx
}
