package agent

import (
	"fmt"
	"sync/atomic"

	"ageage/event"
)

var toolEventSequence atomic.Uint64

// Each dispatch gets an identity independent of tool names and model-supplied
// IDs, including parallel calls and calls forwarded by pipeline children.
func (a *Agent) toolEventHooks() ToolDispatchHooks {
	id := fmt.Sprintf("tool-%d", toolEventSequence.Add(1))
	return ToolDispatchHooks{
		Start: func(name, args string) {
			kind := event.ToolStarted
			if name == "delegate" || name == "escalate" {
				kind = event.SubagentStarted
			}
			a.emitEvent(event.Event{Kind: kind, CallID: id, Name: name, Arguments: args})
			if a.Callbacks.ToolStart != nil {
				a.Callbacks.ToolStart(name, args)
			}
		},
		End: func(name string) {
			kind := event.ToolCompleted
			if name == "delegate" || name == "escalate" {
				kind = event.SubagentCompleted
			}
			a.emitEvent(event.Event{Kind: kind, CallID: id, Name: name})
			if a.Callbacks.ToolEnd != nil {
				a.Callbacks.ToolEnd(name)
			}
		},
	}
}
