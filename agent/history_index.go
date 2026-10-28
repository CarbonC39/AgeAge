package agent

import "fmt"

// Restore index records from the actual snapshot, never from an earlier slice.
// Resource/ask_user messages stay outside the tool batch being replaced.
func (a *Agent) rebuildPendingTurns() {
	a.pendingTurns = nil
	if !a.cfg.History.CompressToolTurns {
		return
	}
	messages := a.conv.All()
	for i, message := range messages {
		if message.Role != "assistant" || len(message.ToolCalls) == 0 {
			continue
		}
		n := len(message.ToolCalls)
		if i+n >= len(messages) {
			continue
		}
		results := make([]string, 0, n)
		valid := true
		for j, call := range message.ToolCalls {
			response := messages[i+j+1]
			id := call.ID
			if id == "" {
				id = fmt.Sprintf("%s_%d", call.Function.Name, j)
			}
			if response.Role != "tool" || response.ToolCallID != id {
				valid = false
				break
			}
			results = append(results, response.Content)
		}
		if valid {
			a.pendingTurns = append(a.pendingTurns, turnRecord{assistantMsg: message, toolResults: results, msgStart: i, msgCount: n + 1})
		}
	}
}

func (a *Agent) compactHistoryToBudget() {
	if !a.cfg.History.CompressToolTurns {
		return
	}
	keep := a.cfg.History.KeepRecentTurns
	if keep <= 0 {
		keep = 2
	}
	for len(a.pendingTurns) > keep && estimateContextTokens(a.conv.All())+a.contextToolTokens >= a.cfg.Summarize.ContextTokenBudget() {
		a.compressOldestTurn()
	}
}
