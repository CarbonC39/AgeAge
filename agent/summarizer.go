package agent

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"ageage/config"
	"ageage/llm"
)

const previousSummaryPrefix = "[Previous conversation summary]"

// Summarizer compresses conversation history to save tokens.
type Summarizer struct {
	cfg           *config.Config
	client        ChatClient
	debug         bool
	clientFactory func(string, string, string, bool, int) ChatClient
}

func NewSummarizer(cfg *config.Config, client ChatClient, debug bool) *Summarizer {
	return &Summarizer{cfg: cfg, client: client, debug: debug, clientFactory: func(key, url, model string, debug bool, maxTokens int) ChatClient {
		return llm.NewClient(key, url, model, debug, maxTokens)
	}}
}

func isContextSummary(m llm.Message) bool {
	return m.ContextSummary || (m.Role == "system" && strings.HasPrefix(m.Content, previousSummaryPrefix))
}

// estimateContextTokens is deliberately conservative and ignores image data URIs.
func estimateContextTokens(messages []llm.Message) int {
	total := 0
	for _, m := range messages {
		bytes := 0
		images := 0
		if len(m.Parts) > 0 {
			for _, p := range m.Parts {
				if p.Type == "image_url" {
					images++
					continue
				}
				if p.Type == "text" {
					bytes += len(p.Text)
				}
			}
		} else {
			bytes = len(m.Content)
		}
		for _, tc := range m.ToolCalls {
			bytes += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
		if m.Role == "tool" {
			bytes += len(m.ToolCallID)
		}
		total += (bytes+2)/3 + 8 + images*2048
	}
	return total
}

func (s *Summarizer) ShouldSummarize(messages []llm.Message) bool {
	if !s.cfg.Summarize.Enabled {
		return false
	}
	rounds := 0
	for _, m := range messages {
		if m.Role == "assistant" {
			rounds++
		}
	}
	return rounds > s.cfg.Summarize.Threshold || estimateContextTokens(messages) >= s.cfg.Summarize.ContextTokenBudget()
}

func (s *Summarizer) SetClient(client ChatClient) { s.client = client }

// Summarize retains a suffix beginning at a complete exchange boundary. The most
// recent external user request is copied forward as an explicit task anchor.
func (s *Summarizer) Summarize(ctx context.Context, messages []llm.Message) ([]llm.Message, error) {
	keep := s.cfg.Summarize.KeepRecent
	if keep < 2 {
		keep = 2
	}
	start := 0
	var system *llm.Message
	if len(messages) > 0 && messages[0].Role == "system" && !isContextSummary(messages[0]) {
		system = &messages[0]
		start = 1
	}
	cut := len(messages) - keep
	if cut < start {
		cut = start
	}
	// A tool response is valid only with its assistant call. Move backward over
	// any response/resource group until the first complete exchange boundary.
	for cut > start && (messages[cut].Role == "tool" || messages[cut].ResourceInput || messages[cut].InputReply) {
		cut--
	}
	if cut <= start {
		return messages, nil
	}
	anchor := -1
	for i := len(messages) - 1; i >= start; i-- {
		if messages[i].Role == "user" && !messages[i].InputReply && !messages[i].ResourceInput {
			anchor = i
			break
		}
	}
	old := make([]llm.Message, 0, cut-start)
	for i := start; i < cut; i++ {
		old = append(old, messages[i])
	}
	if len(old) == 0 {
		return messages, nil
	}
	meaningful := false
	for _, m := range old {
		if m.Role == "assistant" || m.Role == "tool" || isContextSummary(m) {
			meaningful = true
			break
		}
	}
	if !meaningful {
		return messages, nil
	}
	// If the task anchor would be summarized, retain a copy after the summary.
	var anchorMsg *llm.Message
	if anchor >= start && anchor < cut {
		anchorMsg = &messages[anchor]
	}
	var transcript strings.Builder
	for _, m := range old {
		switch m.Role {
		case "system":
			if isContextSummary(m) {
				transcript.WriteString("Earlier summary: " + m.TextContent() + "\n")
			}
		case "user":
			if m.Parts != nil {
				for _, p := range m.Parts {
					if p.Type == "text" {
						transcript.WriteString("User: " + p.Text + "\n")
					} else if p.Type == "image_url" {
						transcript.WriteString("User supplied an image attachment.\n")
					}
				}
			} else {
				transcript.WriteString("User: " + m.Content + "\n")
			}
		case "assistant":
			if m.Content != "" {
				transcript.WriteString("Assistant: " + m.Content + "\n")
			}
			for _, tc := range m.ToolCalls {
				args := tc.Function.Arguments
				args = summaryExcerpt(args, 2000)
				fmt.Fprintf(&transcript, "Assistant called tool %s with arguments: %s\n", tc.Function.Name, args)
			}
		case "tool":
			content := m.Content
			content = summaryExcerpt(content, 2000)
			transcript.WriteString("Tool result: " + content + "\n")
		}
	}
	model := s.cfg.Summarize.Model
	if model == "" {
		model = s.cfg.LLM.Model
	}
	client := s.clientFactory(s.client.APIKey(), s.client.BaseURL(), model, s.debug, 1024)
	input := []llm.Message{{Role: "system", Content: "You summarize conversation history for an assistant. Preserve task goals, decisions, constraints, progress, unresolved questions, and exact identifiers or attachment references needed later. Be concise. Output only the summary."}, {Role: "user", Content: "Summarize this conversation:\n\n" + transcript.String()}}
	if s.debug {
		fmt.Printf("  ⟳  %-10s compressing %d messages…\n", "Summarize", len(old))
	}
	resp, err := client.ChatCompletion(ctx, input, nil, s.cfg.LLM.Temperature)
	if err != nil {
		return messages, fmt.Errorf("summarization failed: %w", err)
	}
	if resp == nil {
		return messages, fmt.Errorf("summarization returned empty response")
	}
	if resp != nil {
		llm.RecordUsage(llm.WithUsageScope(ctx, "summary"), resp.Usage)
	}
	if resp == nil || len(resp.Choices) == 0 || strings.TrimSpace(resp.Choices[0].Message.Content) == "" {
		return messages, fmt.Errorf("summarization returned empty response")
	}
	summary := strings.TrimSpace(resp.Choices[0].Message.Content)
	if !utf8.ValidString(summary) {
		return messages, fmt.Errorf("summarization returned invalid output")
	}
	out := make([]llm.Message, 0, len(messages)-len(old)+2)
	if system != nil {
		out = append(out, *system)
	}
	out = append(out, llm.Message{Role: "system", Content: previousSummaryPrefix + "\n" + summary, ContextSummary: true})
	if refs := attachmentReferences(old); len(refs) > 0 {
		out = append(out, llm.Message{Role: "user", Content: "[Available attachments from earlier messages]\n" + strings.Join(refs, "\n"), ResourceInput: true})
	}
	if anchorMsg != nil {
		out = append(out, *anchorMsg)
	}
	for i := cut; i < len(messages); i++ {
		if anchorMsg != nil && i == anchor {
			continue
		}
		if isContextSummary(messages[i]) {
			continue
		}
		out = append(out, messages[i])
	}
	return out, nil
}

func summaryExcerpt(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	text = text[:limit]
	for len(text) > 0 && !utf8.ValidString(text) {
		text = text[:len(text)-1]
	}
	return text + "…"
}
