package llm

import (
	"slices"
	"strconv"
)

func cloneMessage(m Message) Message {
	m.Parts = slices.Clone(m.Parts)
	for i := range m.Parts {
		if image := m.Parts[i].ImageURL; image != nil {
			copied := *image
			m.Parts[i].ImageURL = &copied
		}
	}
	m.ToolCalls = slices.Clone(m.ToolCalls)
	for i := range m.ToolCalls {
		if extra := m.ToolCalls[i].ExtraContent; extra != nil {
			copied := *extra
			if extra.Google != nil {
				google := *extra.Google
				copied.Google = &google
			}
			m.ToolCalls[i].ExtraContent = &copied
		}
	}
	return m
}

func appendContent(previous *Message, next Message) {
	if len(previous.Parts) == 0 && len(next.Parts) == 0 {
		if previous.Content != "" && next.Content != "" {
			previous.Content += "\n\n"
		}
		previous.Content += next.Content
		return
	}
	if len(previous.Parts) == 0 && previous.Content != "" {
		previous.Parts = append(previous.Parts, ContentPart{Type: "text", Text: previous.Content})
	}
	if len(next.Parts) > 0 {
		previous.Parts = append(previous.Parts, next.Parts...)
	} else if next.Content != "" {
		previous.Parts = append(previous.Parts, ContentPart{Type: "text", Text: next.Content})
	}
	previous.Content = ""
}

// SanitizeForGemini merges adjacent turns and repairs tool exchanges on a deep copy.
func SanitizeForGemini(msgs []Message) []Message {
	result := make([]Message, 0, len(msgs))
	var system *Message
	for _, msg := range msgs {
		msg = cloneMessage(msg)
		if msg.Role == "system" {
			if system == nil {
				system = &msg
			} else {
				appendContent(system, msg)
			}
			continue
		}
		if len(result) > 0 && (msg.Role == "user" || msg.Role == "assistant") && result[len(result)-1].Role == msg.Role {
			previous := &result[len(result)-1]
			appendContent(previous, msg)
			previous.ToolCalls = append(previous.ToolCalls, msg.ToolCalls...)
			previous.ResourceInput = previous.ResourceInput && msg.ResourceInput
			continue
		}
		result = append(result, msg)
	}
	result = normalizeToolIDs(result)
	if system != nil {
		result = slices.Insert(result, 0, *system)
	}
	return result
}

func normalizeToolIDs(msgs []Message) []Message {
	result := make([]Message, 0, len(msgs))
	taken := make(map[string]bool)
	for _, msg := range msgs {
		taken[msg.ToolCallID] = true
		for _, call := range msg.ToolCalls {
			taken[call.ID] = true
		}
	}
	used := make(map[string]bool)
	nextID := 0
	for i := 0; i < len(msgs); i++ {
		if msgs[i].Role == "tool" {
			continue
		}
		result = append(result, msgs[i])
		if msgs[i].Role != "assistant" || len(msgs[i].ToolCalls) == 0 {
			continue
		}
		end := i + 1
		for end < len(msgs) && msgs[end].Role == "tool" {
			end++
		}
		calls, replies := msgs[i].ToolCalls, msgs[i+1:end]
		matches := matchReplies(calls, replies)
		for j := range calls {
			id := calls[j].ID
			reply := matches[j]
			if id == "" && reply >= 0 {
				id = replies[reply].ToolCallID
			}
			for id == "" || used[id] {
				nextID++
				id = "call_" + strconv.Itoa(nextID)
				if taken[id] {
					id = ""
				}
			}
			used[id] = true
			calls[j].ID = id
			if calls[j].Function.Arguments == "" {
				calls[j].Function.Arguments = "{}"
			}
			message := Message{Role: "tool", Content: "Tool result unavailable."}
			if reply >= 0 {
				message = replies[reply]
			}
			message.ToolCallID = id
			result = append(result, message)
		}
		i = end - 1
	}
	return result
}

// Match explicit IDs across out-of-order results before pairing unmatched entries.
func matchReplies(calls []ToolCall, replies []Message) []int {
	matches := make([]int, len(calls))
	available := make(map[string][]int)
	for i, reply := range replies {
		if reply.ToolCallID != "" {
			available[reply.ToolCallID] = append(available[reply.ToolCallID], i)
		}
	}
	used := make([]bool, len(replies))
	for i, call := range calls {
		matches[i] = -1
		if candidates := available[call.ID]; len(candidates) > 0 {
			matches[i] = candidates[0]
			used[candidates[0]] = true
			available[call.ID] = candidates[1:]
		}
	}
	// Prefer anonymous replies for known calls. Replies with explicit IDs
	// that match no known call may only fill an anonymous call.
	anonymous := make([]int, 0, len(replies))
	for i, reply := range replies {
		if reply.ToolCallID == "" {
			anonymous = append(anonymous, i)
		}
	}
	for i, call := range calls {
		if matches[i] == -1 && call.ID != "" && len(anonymous) > 0 {
			reply := anonymous[0]
			matches[i], used[reply] = reply, true
			anonymous = anonymous[1:]
		}
	}
	next := 0
	for i, call := range calls {
		if call.ID != "" || matches[i] >= 0 {
			continue
		}
		for next < len(used) && used[next] {
			next++
		}
		if next < len(used) {
			matches[i] = next
			next++
		}
	}
	return matches
}
