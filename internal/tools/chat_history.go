package tools

import (
	"context"
	"fmt"
	"html"
	"math"
	"strings"
	"time"

	"ageage/internal/policy"
	"ageage/internal/store"
)

type chatHistoryArgs struct {
	Scope, Sender, Query string
	Limit                int
	EventID              string `json:"event_id"`
	ThreadID             string `json:"thread_id"`
	BeforeSeq            int64  `json:"before_seq"`
	AfterSeq             int64  `json:"after_seq"`
}

func NewChatHistory(storage *store.Store) policy.Tool {
	return tool[chatHistoryArgs]{readMeta("chat_history"), "Search local messages newest first. Defaults to the current thread or main timeline. Use before_seq with the last seq for older messages.",
		object(schema{
			"scope":      described("Use room to include all threads, or thread for the current thread.", choice("room", "thread")),
			"thread_id":  described("Restrict room scope to this thread root ID.", nonempty()),
			"event_id":   described("Retrieve a specific Matrix message.", nonempty()),
			"sender":     described("Exact sender ID.", nonempty()),
			"query":      described("Case-insensitive literal substring.", str()),
			"before_seq": described("Only messages before this sequence number.", integer(1, math.MaxInt64)),
			"after_seq":  described("Only messages after this sequence number.", integer(0, math.MaxInt64)),
			"limit":      described("Maximum results, default 10.", integer(1, 100)),
		}),
		func(ctx context.Context, args chatHistoryArgs) (policy.ToolResult, error) {
			session, err := sessionFor(ctx, storage)
			if err != nil {
				return policy.ToolResult{}, err
			}
			thread := session.ThreadID
			if args.Scope == "room" {
				thread = args.ThreadID
			} else if args.ThreadID != "" {
				return policy.ToolResult{}, fail(policy.InvalidArgs, "thread_id requires room scope.")
			} else if args.Scope == "thread" && thread == "" {
				return policy.ToolResult{}, fail(policy.InvalidArgs, "The current session is not in a thread.")
			}
			limit := args.Limit
			if limit == 0 {
				limit = 10
			}
			events, err := storage.SearchRoomLog(ctx, store.RoomLogQuery{
				RoomID: session.RoomID, ThreadID: thread, AllThreads: args.Scope == "room" && thread == "",
				EventID: args.EventID, Sender: args.Sender, Query: args.Query, Limit: limit,
				AfterSeq: max(session.ClearedAfterIngestSeq, args.AfterSeq), BeforeSeq: args.BeforeSeq,
			})
			if err != nil {
				return policy.ToolResult{}, err
			}
			latest, err := sessionFor(ctx, storage)
			if err != nil {
				return policy.ToolResult{}, err
			}
			var lines []string
			var size int
			for _, event := range events {
				if event.IngestSeq <= latest.ClearedAfterIngestSeq {
					continue
				}
				label := event.ThreadID
				if label == "" {
					label = "main"
				}
				line := fmt.Sprintf(`<message seq="%d" event="%s" thread="%s" time="%s" sender="%s" name="%s" role="%s">%s</message>`,
					event.IngestSeq, historyField(event.EventID), historyField(label), time.UnixMilli(event.OriginTS).UTC().Format(time.RFC3339),
					historyField(event.SenderID), historyField(event.SenderName), historyField(event.TrustRole), html.EscapeString(event.Body))
				// Stop between messages so pagination never splits a code block.
				if len(lines) > 0 && size+len(line) > 16<<10 {
					break
				}
				lines = append(lines, line)
				size += len(line) + 1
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
