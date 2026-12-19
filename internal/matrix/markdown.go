package matrix

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

const (
	// DefaultMaxMessageBytes is the default UTF-8 byte ceiling for split Matrix replies.
	DefaultMaxMessageBytes = 16000
	htmlFormat             = "org.matrix.custom.html"
)

var mdRenderer = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
)

// MarkdownToHTML converts Markdown (with GFM extensions) into HTML suitable
// for Matrix's org.matrix.custom.html formatted_body.
func MarkdownToHTML(md string) string {
	if md == "" {
		return ""
	}
	var buf bytes.Buffer
	if err := mdRenderer.Convert([]byte(md), &buf); err != nil {
		return ""
	}
	return strings.TrimRight(buf.String(), "\n")
}

type fenceState struct {
	open     bool
	char     byte
	length   int
	openLine string
}

func (f fenceState) closingLine() string {
	return strings.Repeat(string(f.char), f.length)
}

func parseFenceOpen(line string) (char byte, length int, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(line)-len(trimmed) > 3 {
		return 0, 0, false
	}
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Backtick info strings may not contain backticks.
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceClose(line string, ch byte, openLen int) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if len(line)-len(trimmed) > 3 {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < openLen {
		return false
	}
	return strings.TrimSpace(trimmed[n:]) == ""
}

// SplitMessageBytes splits text into chunks whose UTF-8 byte length does not
// exceed maxBytes. It prefers paragraph and line boundaries and cleanly closes
// and reopens fenced Markdown code blocks across chunk boundaries.
func SplitMessageBytes(text string, maxBytes int) []string {
	if text == "" {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxMessageBytes
	}
	if len(text) <= maxBytes {
		return []string{text}
	}

	lines := strings.Split(text, "\n")
	var chunks []string
	var cur strings.Builder
	var fence fenceState
	// Track last paragraph break byte offset inside cur when outside a fence.
	lastParaIdx := -1

	flush := func(closeFence bool) {
		if cur.Len() == 0 {
			return
		}
		out := cur.String()
		if closeFence && fence.open {
			if !strings.HasSuffix(out, "\n") {
				out += "\n"
			}
			out += fence.closingLine()
		}
		chunks = append(chunks, strings.TrimRight(out, "\n"))
		cur.Reset()
		lastParaIdx = -1
		if closeFence && fence.open {
			cur.WriteString(fence.openLine)
		}
	}

	for _, line := range lines {
		nextFence := fence
		isOpening := false
		isClosing := false
		if !fence.open {
			if ch, n, ok := parseFenceOpen(line); ok {
				nextFence = fenceState{open: true, char: ch, length: n, openLine: line}
				isOpening = true
			}
		} else if isFenceClose(line, fence.char, fence.length) {
			nextFence = fenceState{}
			isClosing = true
		}

		// Reserve bytes needed to close an active fence if this line belongs inside it.
		reserve := 0
		if nextFence.open && !isClosing {
			reserve = 1 + len(nextFence.closingLine())
		}

		// Handle lines that cannot fit even on an empty chunk (with optional reopen fence).
		appendLen := len(line)
		if cur.Len() > 0 {
			appendLen++ // leading "\n"
		}
		if cur.Len()+appendLen+reserve > maxBytes {
			// If we are outside a fence and have a recent paragraph boundary, split there.
			if !fence.open && lastParaIdx > 0 && cur.Len() > 0 {
				prefix := strings.TrimRight(cur.String()[:lastParaIdx], "\n")
				suffix := strings.TrimLeft(cur.String()[lastParaIdx:], "\n")
				if prefix != "" {
					chunks = append(chunks, prefix)
				}
				cur.Reset()
				cur.WriteString(suffix)
				lastParaIdx = -1
				appendLen = len(line)
				if cur.Len() > 0 {
					appendLen++
				}
			}

			// If it still does not fit, flush the current chunk (unless it is only the reopened fence).
			onlyReopen := fence.open && cur.String() == fence.openLine
			if cur.Len() > 0 && !onlyReopen && cur.Len()+appendLen+reserve > maxBytes {
				flush(fence.open && !isOpening)
			}

			// If the single line itself exceeds the remaining chunk budget, split by UTF-8 runes.
			lineReserve := 0
			if nextFence.open && !isClosing {
				lineReserve = 1 + len(nextFence.closingLine())
			}
			lineBudget := maxBytes - lineReserve
			if cur.Len() > 0 {
				lineBudget -= cur.Len() + 1
			}
			if len(line) > lineBudget {
				if cur.Len() > 0 && !onlyReopen {
					flush(fence.open && !isOpening)
				}
				rem := line
				for len(rem) > 0 {
					avail := maxBytes - lineReserve
					if cur.Len() > 0 {
						avail -= cur.Len() + 1
					}
					if avail <= 0 {
						// Budget is smaller than fence overhead; emit without fence reserve to make progress.
						avail = maxBytes
						if cur.Len() > 0 {
							avail -= cur.Len() + 1
						}
						if avail <= 0 {
							flush(false)
							avail = maxBytes
						}
					}
					part := takeUTF8Prefix(rem, avail)
					if cur.Len() > 0 {
						cur.WriteByte('\n')
					}
					cur.WriteString(part)
					rem = rem[len(part):]
					if isOpening {
						fence = nextFence
						isOpening = false
					}
					if len(rem) > 0 {
						flush(fence.open)
					}
				}
				if isClosing {
					fence = fenceState{}
				}
				continue
			}
		}

		if cur.Len() > 0 {
			if !fence.open && line == "" {
				lastParaIdx = cur.Len()
			}
			cur.WriteByte('\n')
		}
		cur.WriteString(line)
		fence = nextFence
	}

	if cur.Len() > 0 {
		chunks = append(chunks, cur.String())
	}
	return chunks
}

func takeUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		_, size := utf8.DecodeRuneInString(s)
		return s[:size]
	}
	cut := 0
	for i, r := range s {
		size := utf8.RuneLen(r)
		if size < 0 {
			size = 1
		}
		if i+size > maxBytes {
			break
		}
		cut = i + size
	}
	if cut == 0 {
		_, size := utf8.DecodeRuneInString(s)
		return s[:size]
	}
	return s[:cut]
}

// BuildTextPayload constructs a Matrix m.text message payload with Markdown HTML
// formatting and compliant m.relates_to threading / reply metadata.
func BuildTextPayload(text string, threadRootID, replyToID string) map[string]any {
	payload := map[string]any{
		"msgtype":        "m.text",
		"body":           text,
		"format":         htmlFormat,
		"formatted_body": MarkdownToHTML(text),
	}
	if rel := buildRelatesTo(threadRootID, replyToID); rel != nil {
		payload["m.relates_to"] = rel
	}
	return payload
}

// BuildEditPayload constructs a compliant Matrix m.replace edit payload.
// Per the Matrix specification, m.thread is NEVER placed inside m.new_content.
func BuildEditPayload(newText string, targetEventID string, msgType string) map[string]any {
	if msgType == "" {
		msgType = "m.text"
	}
	return buildEditPayload(FormattedMessage{
		Body: newText,
		HTML: MarkdownToHTML(newText),
	}, targetEventID, msgType)
}

// BuildEditPayloadFromFormatted constructs a compliant Matrix m.replace edit
// payload from an already-rendered FormattedMessage (avoiding double Markdown
// conversion for pre-escaped HTML such as ProgressCard).
func BuildEditPayloadFromFormatted(msg FormattedMessage, targetEventID string, msgType string) map[string]any {
	if msgType == "" {
		msgType = "m.text"
	}
	return buildEditPayload(msg, targetEventID, msgType)
}

func buildEditPayload(msg FormattedMessage, targetEventID string, msgType string) map[string]any {
	newContent := map[string]any{
		"msgtype": msgType,
		"body":    msg.Body,
	}
	payload := map[string]any{
		"msgtype": msgType,
		"body":    "* " + msg.Body,
		"m.relates_to": map[string]any{
			"rel_type": "m.replace",
			"event_id": targetEventID,
		},
		"m.new_content": newContent,
	}
	if msg.HTML != "" {
		newContent["format"] = htmlFormat
		newContent["formatted_body"] = msg.HTML
		payload["format"] = htmlFormat
		payload["formatted_body"] = "* " + msg.HTML
	}
	return payload
}

func buildRelatesTo(threadRootID, replyToID string) map[string]any {
	if threadRootID != "" {
		fallback := replyToID
		if fallback == "" {
			fallback = threadRootID
		}
		return map[string]any{
			"rel_type":        "m.thread",
			"event_id":        threadRootID,
			"is_falling_back": true,
			"m.in_reply_to": map[string]any{
				"event_id": fallback,
			},
		}
	}
	if replyToID != "" {
		return map[string]any{
			"m.in_reply_to": map[string]any{
				"event_id": replyToID,
			},
		}
	}
	return nil
}
