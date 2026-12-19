package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"ageage/internal/llm"
	"ageage/internal/store"
)

const (
	prunePercent       = 72
	hardPrunePercent   = 85
	reclaimPercent     = 15
	compactToPercent   = 50
	defaultRecentTurns = 3
	hotPackTurns       = 3
	summaryMaxTokens   = 1024
)

var attachmentPattern = regexp.MustCompile(`attachment:att-[a-zA-Z0-9_-]+`)

type recordMeta struct {
	RawInput      string   `json:"raw_input,omitempty"`
	UsedPacks     []string `json:"used_packs,omitempty"`
	Compacted     bool     `json:"compacted,omitempty"`
	MemoryPreload bool     `json:"memory_preload,omitempty"`
}

type historyRecord struct {
	row store.Message
	msg llm.Message
	recordMeta
}

func (r historyRecord) isSnapshot() bool {
	return r.row.Kind == "resource" && r.msg.Role == "system" && r.row.TurnID == ""
}

func readHistory(rows []store.Message) ([]historyRecord, error) {
	history := make([]historyRecord, 0, len(rows))
	for _, row := range rows {
		record := historyRecord{row: row}
		data := []byte(row.PayloadJSON)
		if err := json.Unmarshal(data, &record.msg); err != nil {
			return nil, fmt.Errorf("decode history message %d: %w", row.ID, err)
		}
		if err := json.Unmarshal(data, &record.recordMeta); err != nil {
			return nil, fmt.Errorf("decode history metadata %d: %w", row.ID, err)
		}
		if row.Role != "" {
			record.msg.Role = row.Role
		}
		record.msg.ResourceInput = row.Kind == "resource" && record.msg.Role == "user"
		history = append(history, record)
	}
	return history, nil
}

func (r historyRecord) encode() (store.Message, error) {
	row := r.row
	row.Role = r.msg.Role
	payload, err := json.Marshal(r.msg)
	if err != nil {
		return row, err
	}
	if r.Compacted || r.MemoryPreload || len(r.UsedPacks) > 0 || r.RawInput != "" {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(payload, &fields); err != nil {
			return row, err
		}
		if r.RawInput != "" {
			fields["raw_input"], err = json.Marshal(r.RawInput)
			if err != nil {
				return row, err
			}
		}
		if r.Compacted {
			fields["compacted"] = json.RawMessage("true")
		}
		if r.MemoryPreload {
			fields["memory_preload"] = json.RawMessage("true")
		}
		if len(r.UsedPacks) > 0 {
			fields["used_packs"], err = json.Marshal(r.UsedPacks)
			if err != nil {
				return row, err
			}
		}
		payload, err = json.Marshal(fields)
	}
	row.PayloadJSON = string(payload)
	return row, err
}

func projectedHistory(history []historyRecord) []llm.Message {
	messages := make([]llm.Message, 0, len(history))
	for i := 0; i < len(history); i++ {
		r := history[i]
		if r.Compacted || r.isSnapshot() || r.msg.Role == "tool" {
			continue
		}
		if r.row.Kind == "summary" {
			r.msg.Role = "user"
			r.msg.Content = "[Conversation summary]\n" + messageText(r.msg)
			r.msg.Parts = nil
		}
		calls := r.msg.ToolCalls
		if r.msg.Role == "assistant" && len(calls) > 0 {
			end := i + 1
			for end < len(history) && history[end].msg.Role == "tool" && history[end].row.TurnID == r.row.TurnID {
				end++
			}
			// Individual store appends can be interrupted by a process exit.
			// Project only groups with one ordered reply for every call.
			complete := end-i-1 == len(calls)
			if complete {
				for j, call := range calls {
					if call.ID != history[i+j+1].msg.ToolCallID {
						complete = false
						break
					}
				}
			}
			if complete {
				messages = append(messages, r.msg)
				for _, reply := range history[i+1 : end] {
					messages = append(messages, reply.msg)
				}
			}
			i = end - 1
			continue
		}
		messages = append(messages, r.msg)
	}
	return messages
}

func turnIDs(history []historyRecord) []string {
	var ids []string
	seen := make(map[string]bool)
	for _, r := range history {
		if !r.Compacted && r.row.Kind != "summary" && r.row.TurnID != "" && !seen[r.row.TurnID] {
			seen[r.row.TurnID] = true
			ids = append(ids, r.row.TurnID)
		}
	}
	return ids
}

func messageTokens(message llm.Message) int {
	return llm.EstimateTokens([]llm.Message{message}, nil)
}

func recordRefs(r historyRecord) []string {
	refs := slices.Clone(r.row.Refs)
	refs = append(refs, attachmentPattern.FindAllString(r.msg.Content, -1)...)
	for _, part := range r.msg.Parts {
		refs = append(refs, attachmentPattern.FindAllString(part.Text, -1)...)
	}
	for _, call := range r.msg.ToolCalls {
		refs = append(refs, attachmentPattern.FindAllString(call.Function.Arguments, -1)...)
	}
	for i, ref := range refs {
		refs[i] = strings.TrimPrefix(ref, attachmentPrefix)
	}
	return sortedUniqueCopy(refs)
}

func attachmentRefs(history []historyRecord) []string {
	var refs []string
	for _, r := range history {
		for _, ref := range recordRefs(r) {
			refs = append(refs, attachmentPrefix+ref)
		}
	}
	return sortedUniqueCopy(refs)
}

func prunedStub(label string, refs []string) string {
	if len(refs) == 0 {
		return "[" + label + "]"
	}
	return "[" + label + "; ref: " + attachmentPrefix + strings.Join(refs, ", "+attachmentPrefix) + "]"
}

type pruneOutcome struct {
	history   []historyRecord
	refs      []string
	reclaimed int
}

func pruneHistory(history []historyRecord, projected, window, recent int, activeSkills map[string]bool) pruneOutcome {
	unchanged := pruneOutcome{history: history, refs: attachmentRefs(history)}
	if projected < window*prunePercent/100 {
		return unchanged
	}
	ids := turnIDs(history)
	if recent <= 0 {
		recent = defaultRecentTurns
	}
	recent = min(recent, len(ids))
	// Shrink the protected window if those turns alone consume the budget.
	cost := make(map[string]int)
	for _, r := range history {
		if !r.Compacted && r.row.TurnID != "" {
			cost[r.row.TurnID] += messageTokens(r.msg)
		}
	}
	protected := ids[len(ids)-recent:]
	protectedTokens := 0
	for _, id := range protected {
		protectedTokens += cost[id]
	}
	for len(protected) > 1 && protectedTokens >= window*prunePercent/100 {
		protectedTokens -= cost[protected[0]]
		protected = protected[1:]
	}

	candidate := slices.Clone(history)
	reclaimed := 0
	for i, r := range history {
		if r.Compacted || slices.Contains(protected, r.row.TurnID) || activeSkills[r.msg.ToolCallID] {
			continue
		}
		pruned := r
		switch {
		case r.msg.Role == "tool" && len(messageText(r.msg)) >= 1024:
			pruned.msg.Content = prunedStub("Tool output pruned", recordRefs(r))
			pruned.msg.Parts = nil
		case r.row.Kind == "resource" || r.msg.ResourceInput || r.msg.Role == "tool":
			pruned.msg.Parts = nil
			for _, part := range r.msg.Parts {
				if part.ImageURL != nil || part.Type == "image_url" {
					part = llm.ContentPart{Type: "text", Text: prunedStub("Image pruned", recordRefs(r))}
				}
				pruned.msg.Parts = append(pruned.msg.Parts, part)
			}
		default:
			continue
		}
		saving := messageTokens(r.msg) - messageTokens(pruned.msg)
		if saving > 0 {
			candidate[i] = pruned
			reclaimed += saving
		}
	}

	if reclaimed == 0 || (reclaimed < max(10000, window*reclaimPercent/100) && projected < window*hardPrunePercent/100) {
		return unchanged
	}
	return pruneOutcome{history: candidate, refs: attachmentRefs(candidate), reclaimed: reclaimed}
}

type compactionSplit struct {
	overflow []historyRecord
	retained []historyRecord
	previous *historyRecord
}

func splitForCompaction(history []historyRecord, projected, window, recent int, activeTurn string, force bool) compactionSplit {
	ids := turnIDs(history)
	if i := slices.Index(ids, activeTurn); i >= 0 {
		ids = ids[:i]
	}
	if len(ids) == 0 && !force && projected < window*hardPrunePercent/100 {
		return compactionSplit{}
	}
	latestExchange := len(history)
	if len(ids) == 0 && activeTurn != "" {
		for j := len(history) - 1; j >= 0; j-- {
			r := history[j]
			if !r.Compacted && r.row.TurnID == activeTurn && r.msg.Role == "assistant" && len(r.msg.ToolCalls) > 0 {
				latestExchange = j
				break
			}
		}
	}

	var split compactionSplit
	cost := make(map[string]int)
	for _, r := range history {
		if r.row.Kind == "summary" {
			previous := r
			split.previous = &previous
		}
		if !r.Compacted && r.row.TurnID != "" {
			cost[r.row.TurnID] += messageTokens(r.msg)
		}
	}
	count := 0
	if force {
		count = min(len(ids), max(1, len(ids)-recent))
	} else {
		target := window * compactToPercent / 100
		// Prefer retaining the recent window when it fits below the trigger.
		for count < len(ids) && (count < len(ids)-recent || projected >= window*prunePercent/100) {
			projected -= cost[ids[count]]
			count++
			if projected <= target && count >= len(ids)-recent {
				break
			}
		}
	}
	if count == 0 && latestExchange == len(history) {
		return compactionSplit{}
	}
	overflow := make(map[string]bool, count)
	used := make(map[string][]string, count)
	for _, id := range ids[:count] {
		overflow[id] = true
	}
	for _, r := range history {
		if overflow[r.row.TurnID] {
			used[r.row.TurnID] = append(used[r.row.TurnID], r.UsedPacks...)
		}
	}
	for j, r := range history {
		olderExchange := j < latestExchange && latestExchange < len(history) && r.row.TurnID == activeTurn &&
			(r.msg.Role == "assistant" || r.msg.Role == "tool" || r.row.Kind == "resource")
		switch {
		case r.row.Kind == "summary", r.isSnapshot():
		case r.Compacted || (!overflow[r.row.TurnID] && !olderExchange):
			split.retained = append(split.retained, r)
		default:
			split.overflow = append(split.overflow, r)
			if r.row.Kind == "user_input" {
				r.Compacted = true
				r.UsedPacks = sortedUniqueCopy(used[r.row.TurnID])
				split.retained = append(split.retained, r)
			}
		}
	}
	return split
}

func fallbackSummary(split compactionSplit) string {
	parts := []string{"[Compaction fallback: excerpts from earlier context]"}
	if split.previous != nil {
		parts = append(parts, "Previous summary: "+truncateUTF8(messageText(split.previous.msg), 512))
	}
	for _, r := range split.overflow[max(0, len(split.overflow)-4):] {
		text := truncateUTF8(messageText(r.msg), 256)
		for _, call := range r.msg.ToolCalls[:min(4, len(r.msg.ToolCalls))] {
			text += " Tool: " + call.Function.Name
		}
		parts = append(parts, r.msg.Role+": "+text)
	}
	return strings.Join(parts, "\n")
}

func summaryInput(split compactionSplit) []llm.Message {
	parts := []string{}
	if split.previous != nil {
		parts = append(parts, "Previous summary:\n"+messageText(split.previous.msg))
	}
	for _, r := range split.overflow {
		m := r.msg
		text := messageText(m)
		for _, part := range m.Parts {
			if part.ImageURL != nil {
				text += "\n" + prunedStub("Image", recordRefs(r))
			}
		}
		for _, call := range m.ToolCalls {
			text += "\nTool call " + call.Function.Name + ": " + call.Function.Arguments
		}
		parts = append(parts, m.Role+": "+text)
	}
	return []llm.Message{
		{Role: "system", Content: BuildCompactionPrompt()},
		{Role: "user", Content: strings.Join(parts, "\n\n")},
	}
}

// compact persists a summary and complete surviving turns in a single store
// replacement. Only original user inputs remain as undo and retry anchors.
func (e *Engine) compact(ctx context.Context, sessionID string, history []historyRecord, projected int, activeTurn string, force bool, budget *runBudget) ([]historyRecord, string, bool, error) {
	split := splitForCompaction(history, projected, e.contextWindow, e.recentTurns, activeTurn, force)
	if len(split.overflow) == 0 {
		return history, "", false, nil
	}
	summary := ""
	reason := "No summary model configured (retryable=false)."
	if e.summaryClient != nil {
		input := summaryInput(split)
		if llm.EstimateTokens(input, nil)+summaryMaxTokens <= e.contextWindow {
			req := llm.ChatRequest{Model: e.summaryModel, Messages: input, MaxTokens: summaryMaxTokens}
			response, err := e.complete(ctx, e.summaryClient, req, budget, false, nil)
			switch {
			case err != nil:
				reason = failureNotice(err)
			case response.Refusal || response.FinishReason == "content_filter" || response.Message.Refusal != "":
				reason = failureNotice(ErrRefusal)
			case response.Truncated || response.FinishReason == "length":
				reason = failureNotice(ErrTruncated)
			default:
				summary = strings.TrimSpace(messageText(response.Message))
				reason = failureNotice(ErrEmptyResponse)
			}
		} else {
			reason = failureNotice(ErrContextLimit)
		}
	}
	if err := ctx.Err(); err != nil {
		return history, "", false, err
	}
	if summary == "" {
		summary = "[Summary unavailable: " + reason + "]\n" + fallbackSummary(split)
	}
	snapshot, err := e.captureSnapshot(ctx, sessionID)
	if err != nil {
		return history, "", false, err
	}
	next := []historyRecord{snapshot}
	next = append(next, historyRecord{
		row: store.Message{Kind: "summary"},
		msg: llm.Message{Role: "user", Content: summary},
	})
	next = append(next, split.retained...)
	linkRemainingRefs(history, next)

	opened, err := e.packs.sessionPacks(ctx, sessionID)
	if err != nil {
		return history, "", false, err
	}
	hot := hotPacks(history, opened)
	if err := e.replaceHistory(ctx, sessionID, next); err != nil {
		return history, "", false, err
	}
	if !slices.Equal(opened, hot) {
		if err := e.packs.retainOpened(ctx, sessionID, opened, hot); err != nil {
			return history, "", false, err
		}
	}
	next, err = e.loadHistory(ctx, sessionID)
	return next, summary, true, err
}

// Link references carried into a summary or retained turn before the store
// reclaims files that were previously linked only to discarded messages.
func linkRemainingRefs(before, after []historyRecord) {
	linked := make(map[string]bool)
	for _, r := range before {
		for _, ref := range r.row.Refs {
			linked[ref] = true
		}
	}
	for i, r := range after {
		var refs []string
		for _, ref := range recordRefs(r) {
			if linked[ref] {
				refs = append(refs, ref)
			}
		}
		after[i].row.Refs = refs
	}
}

func hotPacks(history []historyRecord, opened []string) []string {
	var turns []string
	for _, record := range history {
		if record.row.Kind == "user_input" && record.row.TurnID != "" {
			turns = append(turns, record.row.TurnID)
		}
	}
	turns = turns[max(0, len(turns)-hotPackTurns):]
	used := make(map[string]bool)
	for _, r := range history {
		if slices.Contains(turns, r.row.TurnID) {
			for _, name := range r.UsedPacks {
				used[name] = true
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(opened), func(name string) bool { return !used[name] })
}
