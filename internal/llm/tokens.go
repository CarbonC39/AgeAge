package llm

import (
	"encoding/json"
	"unicode/utf8"
)

// EstimateTokens approximates prompt tokens, including message and tool framing.
func EstimateTokens(msgs []Message, tools []ToolDef) int {
	tokens := 0
	for _, msg := range msgs {
		tokens += 4 + countText(msg.Role) + countText(msg.ToolCallID)
		if len(msg.Parts) == 0 {
			tokens += countText(msg.Content)
		}
		for _, part := range msg.Parts {
			tokens += countText(part.Text)
			if part.ImageURL != nil {
				if part.ImageURL.Detail == "low" {
					tokens += 85
				} else {
					tokens += 255
				}
			}
		}
		for _, call := range msg.ToolCalls {
			tokens += 4 + countText(call.ID) + countText(call.Function.Name) + countText(call.Function.Arguments)
			if call.ExtraContent != nil && call.ExtraContent.Google != nil {
				tokens += countText(call.ExtraContent.Google.ThoughtSignature)
			}
		}
	}
	for _, tool := range tools {
		schema, _ := json.Marshal(tool.Function.Parameters)
		tokens += 4 + countText(tool.Function.Name) + countText(tool.Function.Description) + countText(string(schema))
	}
	return tokens
}

func countText(s string) int {
	units := 0
	for len(s) > 0 {
		_, size := utf8.DecodeRuneInString(s)
		if size == 1 {
			units += 3
		} else {
			units += 8 * size
		}
		s = s[size:]
	}
	return (units + 11) / 12
}
