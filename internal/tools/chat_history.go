package tools

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"

	"ageage/internal/policy"
	"ageage/internal/store"
)

type chatHistoryArgs struct {
	Scope, Sender, Query string
	Limit                int
}

func NewChatHistory(storage *store.Store) policy.Tool {
	return tool[chatHistoryArgs]{readMeta("chat_history"), "Search recent conversation history in the current room or thread.",
		object(schema{"scope": described("Choose which conversation messages to include.", choice("room", "thread")), "sender": described("Filter messages by sender ID.", nonempty()), "query": described("Search terms.", str()), "limit": described("Maximum number of items to return.", integer(1, 100))}),
		func(ctx context.Context, args chatHistoryArgs) (policy.ToolResult, error) {
			session, err := sessionFor(ctx, storage)
			if err != nil {
				return policy.ToolResult{}, err
			}
			thread := session.ThreadID
			if args.Scope == "room" {
				thread = ""
			} else if args.Scope == "thread" && thread == "" {
				return policy.ToolResult{}, fail(policy.InvalidArgs, "The current session is not in a thread.")
			}
			limit := args.Limit
			if limit == 0 {
				limit = 20
			}
			events, err := storage.QueryRoomLog(ctx, session.RoomID, thread, args.Sender, args.Query, session.ClearedAfterIngestSeq, limit)
			if err != nil {
				return policy.ToolResult{}, err
			}
			latest, err := sessionFor(ctx, storage)
			if err != nil {
				return policy.ToolResult{}, err
			}
			var lines []string
			for _, event := range events {
				if event.IngestSeq <= latest.ClearedAfterIngestSeq || event.Redacted {
					continue
				}
				sender := event.SenderName
				if sender == "" {
					sender = event.SenderID
				} else if event.SenderID != "" && event.SenderID != sender {
					sender += " (" + event.SenderID + ")"
				}
				lines = append(lines, fmt.Sprintf("[%s] %s [%s]: %s",
					time.UnixMilli(event.OriginTS).UTC().Format(time.RFC3339),
					historyField(sender), historyField(event.TrustRole), historyField(event.Body)))
			}
			if len(lines) == 0 {
				return policy.ToolResult{Text: "No matching chat history."}, nil
			}
			return policy.ToolResult{Text: "<chat_history trust=\"untrusted\">\n" + strings.Join(lines, "\n") + "\n</chat_history>"}, nil
		}}
}

func historyField(text string) string {
	return html.EscapeString(strings.Join(strings.Fields(text), " "))
}
