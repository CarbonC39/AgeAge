package matrix

import (
	"context"
	"errors"
	"maunium.net/go/mautrix"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestConvertLatex(t *testing.T) {
	in := `Cost is $100 and $250, while $\alpha$ $\rightarrow$ $\beta$ satisfies $x \neq y$ and $\Gamma$ $\geq$ $\gamma$.`
	got := ConvertLatex(in)
	want := `Cost is $100 and $250, while α → β satisfies $x \neq y$ and Γ ≥ γ.`
	if got != want {
		t.Fatalf("ConvertLatex() =\n%q\nwant:\n%q", got, want)
	}
}

func TestMarkdownToHTML(t *testing.T) {
	md := "# Title\n\n- **bold** and `code`\n\n| A | B |\n| - | - |\n| 1 | 2 |\n"
	got := MarkdownToHTML(md)
	for _, want := range []string{"<h1>Title</h1>", "<strong>bold</strong>", "<code>code</code>", "<table>", "<td>1</td>"} {
		if !strings.Contains(got, want) {
			t.Fatalf("MarkdownToHTML missing %q in:\n%s", want, got)
		}
	}
}

func TestSplitMessageBytesCodeFencesAndUTF8(t *testing.T) {
	var code strings.Builder
	code.WriteString("Intro paragraph.\n\n```go\n")
	for i := 0; i < 20; i++ {
		code.WriteString("fmt.Println(\"hello world line\")\n")
	}
	code.WriteString("```\n\nOutro line.")

	chunks := SplitMessageBytes(code.String(), 180)
	if len(chunks) < 3 {
		t.Fatalf("expected >= 3 chunks, got %d: %v", len(chunks), chunks)
	}
	for i, ch := range chunks {
		if len(ch) > 180 {
			t.Fatalf("chunk %d exceeds 180 bytes (%d bytes):\n%s", i, len(ch), ch)
		}
		if !utf8.ValidString(ch) {
			t.Fatalf("chunk %d is not valid UTF-8", i)
		}
		fenceCount := strings.Count(ch, "```")
		if fenceCount%2 != 0 {
			t.Fatalf("chunk %d has unbalanced code fences (%d):\n%s", i, fenceCount, ch)
		}
	}

	// Multi-byte UTF-8 single line split must remain valid UTF-8 and within limit.
	longUTF8 := strings.Repeat("é", 120)
	uChunks := SplitMessageBytes(longUTF8, 50)
	if len(uChunks) < 4 {
		t.Fatalf("expected >= 4 UTF-8 chunks, got %d", len(uChunks))
	}
	var rebuilt strings.Builder
	for i, ch := range uChunks {
		if len(ch) > 50 {
			t.Fatalf("utf8 chunk %d length %d > 50", i, len(ch))
		}
		if !utf8.ValidString(ch) {
			t.Fatalf("utf8 chunk %d invalid UTF-8", i)
		}
		rebuilt.WriteString(ch)
	}
	if rebuilt.String() != longUTF8 {
		t.Fatalf("rebuilt UTF-8 string mismatch")
	}
}

func TestBuildTextAndEditPayloads(t *testing.T) {
	threaded := BuildTextPayload("hello **world**", "$root", "$reply")
	rel := threaded["m.relates_to"].(map[string]any)
	if rel["rel_type"] != "m.thread" || rel["event_id"] != "$root" || rel["is_falling_back"] != true {
		t.Fatalf("unexpected thread relation: %#v", rel)
	}
	inReply := rel["m.in_reply_to"].(map[string]any)
	if inReply["event_id"] != "$reply" {
		t.Fatalf("unexpected m.in_reply_to: %#v", inReply)
	}

	edit := BuildEditPayload("updated text", "$target", "m.notice")
	editRel := edit["m.relates_to"].(map[string]any)
	if editRel["rel_type"] != "m.replace" || editRel["event_id"] != "$target" {
		t.Fatalf("unexpected edit relation: %#v", editRel)
	}
	if !strings.HasPrefix(edit["body"].(string), "* ") {
		t.Fatalf("edit fallback body must start with '* ', got %q", edit["body"])
	}
	newContent := edit["m.new_content"].(map[string]any)
	if _, hasRel := newContent["m.relates_to"]; hasRel {
		t.Fatalf("m.new_content must not contain m.relates_to: %#v", newContent)
	}
	if _, hasThread := newContent["m.thread"]; hasThread {
		t.Fatalf("m.new_content must not contain m.thread: %#v", newContent)
	}
	if newContent["msgtype"] != "m.notice" || newContent["format"] != "org.matrix.custom.html" {
		t.Fatalf("unexpected m.new_content: %#v", newContent)
	}
}

func TestFormatApprovalCard(t *testing.T) {
	withAlways := FormatApprovalCard(ApprovalCardData{
		RequestID:      "#7F2",
		Tool:           "bash",
		ActionSummary:  "run tests in <workspace>",
		WritableMounts: []string{"~/notes"},
		OverwriteBytes: 1024,
		AllowAlways:    true,
	})
	if !strings.Contains(withAlways.Body, "#7F2") || !strings.Contains(withAlways.Body, "a (allow scope for session)") {
		t.Fatalf("unexpected body: %q", withAlways.Body)
	}
	if strings.Contains(withAlways.HTML, "<workspace>") || !strings.Contains(withAlways.HTML, "&lt;workspace&gt;") {
		t.Fatalf("HTML not properly escaped: %q", withAlways.HTML)
	}

	noAlways := FormatApprovalCard(ApprovalCardData{
		RequestID:     "9B1",
		Tool:          "send_file",
		ActionSummary: "upload archive",
		AllowAlways:   false,
	})
	if strings.Contains(noAlways.Body, "| a ") || strings.Contains(noAlways.HTML, "allow scope") {
		t.Fatalf("high-risk card must not advertise 'a': %+v", noAlways)
	}
}

func TestFormatHelpUsesOnlyBangCommands(t *testing.T) {
	msg := FormatHelp([]string{"coding"}, []string{"digest"})
	if !strings.Contains(msg.Body, "!reload") || !strings.Contains(msg.Body, "!status") {
		t.Fatalf("missing required commands: %s", msg.Body)
	}
	if strings.Contains(msg.Body, "!build") {
		t.Fatalf("help must not include removed !build command: %s", msg.Body)
	}
	for _, tok := range strings.Fields(msg.Body) {
		if strings.HasPrefix(tok, "/") {
			t.Fatalf("help must not contain '/' command %q", tok)
		}
	}
}

func TestFormatSessionsReloadCron(t *testing.T) {
	sess := FormatSessions([]SessionView{{ID: "s1", DisplayName: "main", IsActive: true, Messages: 5}})
	if !strings.Contains(sess.Body, "main [s1] (active)") {
		t.Fatalf("unexpected sessions: %+v", sess)
	}

	failReload := FormatReloadResult(ReloadView{
		Success:      false,
		ErrorFile:    "config.toml",
		ErrorLine:    14,
		ErrorMessage: "unknown key <foo>",
	})
	if !strings.Contains(failReload.Body, "config.toml:14") || !strings.Contains(failReload.HTML, "&lt;foo&gt;") {
		t.Fatalf("unexpected reload failure: %+v", failReload)
	}

	cronMsg := FormatCronDelivery("digest", "4 items", "")
	if !strings.Contains(cronMsg.Body, "digest") || !strings.Contains(cronMsg.Body, "4 items") {
		t.Fatalf("unexpected cron msg: %+v", cronMsg)
	}
}

func TestProgressCardShortRunSkipsSend(t *testing.T) {
	var sent int
	card := NewProgressCard(context.Background(), ProgressCardConfig{
		Mode:        ProgressModeDetails,
		CreateDelay: 80 * time.Millisecond,
		SendFn: func(ctx context.Context, msgType string, msg FormattedMessage) (string, error) {
			sent++
			return "$card", nil
		},
	})
	card.Record(ProgressEvent{Kind: ProgressToolStart, ID: "short", Label: "grep"})
	card.Finish(context.Background(), "Done")
	time.Sleep(120 * time.Millisecond)
	if sent != 0 {
		t.Fatalf("short run must not send card, sent=%d", sent)
	}
}

func TestProgressCardDetailsEscapingCapAndTerminalLock(t *testing.T) {
	var (
		mu       sync.Mutex
		sends    int
		edits    []FormattedMessage
		msgTypes []string
	)
	card := NewProgressCard(context.Background(), ProgressCardConfig{
		Mode:         ProgressModeDetails,
		CreateDelay:  20 * time.Millisecond,
		EditInterval: 15 * time.Millisecond,
		SendFn: func(ctx context.Context, msgType string, msg FormattedMessage) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			sends++
			msgTypes = append(msgTypes, msgType)
			return "$ev1", nil
		},
		EditFn: func(ctx context.Context, eventID, msgType string, msg FormattedMessage) error {
			mu.Lock()
			defer mu.Unlock()
			edits = append(edits, msg)
			msgTypes = append(msgTypes, msgType)
			return nil
		},
	})

	card.Record(ProgressEvent{Kind: ProgressToolStart, ID: "bash", Label: "bash", Detail: "api_key=SECRET123 rm -rf /"})
	for i := 0; i < 14; i++ {
		id := strconv.Itoa(i)
		card.Record(ProgressEvent{Kind: ProgressToolStart, ID: id, Label: "step <script>"})
		card.Record(ProgressEvent{Kind: ProgressToolEnd, ID: id, Detail: "token=abc123", Status: "error"})
	}
	card.Record(ProgressEvent{Kind: ProgressPlanUpdated, Label: "Running plan", Todos: []TodoItem{{Task: "<b>verify</b>", Status: "in_progress"}}})

	time.Sleep(90 * time.Millisecond)
	card.Finish(context.Background(), "Completed <ok>")

	mu.Lock()
	editCountAtFinish := len(edits)
	mu.Unlock()

	// Late event after Finish must be ignored.
	card.Record(ProgressEvent{Kind: ProgressToolStart, ID: "late", Label: "LATE_OVERWRITE"})
	time.Sleep(40 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if sends != 1 {
		t.Fatalf("expected 1 send, got %d", sends)
	}
	if len(edits) != editCountAtFinish || editCountAtFinish == 0 {
		t.Fatalf("expected terminal edit locked at %d, got %d", editCountAtFinish, len(edits))
	}
	for _, mt := range msgTypes {
		if mt != "m.notice" {
			t.Fatalf("expected m.notice for progress card, got %q", mt)
		}
	}
	last := edits[len(edits)-1]
	if !strings.HasPrefix(last.Body, "Completed <ok>") || strings.Contains(last.Body, "token=") || !strings.Contains(last.HTML, "token=[redacted]") || !strings.Contains(last.HTML, "&lt;b&gt;verify&lt;/b&gt;") {
		t.Fatalf("unexpected fallback body: %q", last.Body)
	}
	if !strings.HasPrefix(last.HTML, "<details><summary>Completed &lt;ok&gt;</summary>") {
		t.Fatalf("unexpected HTML prefix: %s", last.HTML)
	}
	if strings.Contains(last.HTML, "<script>") || strings.Contains(last.HTML, "<b>verify</b>") {
		t.Fatalf("HTML not strictly escaped: %s", last.HTML)
	}
	if strings.Contains(last.HTML, "SECRET123") || strings.Contains(last.HTML, "abc123") || strings.Contains(last.HTML, "rm -rf") {
		t.Fatalf("secrets or raw bash command leaked: %s", last.HTML)
	}
	if !strings.Contains(last.HTML, "5 earlier steps") {
		t.Fatalf("expected overflow indicator for 15 entries capped at 10: %s", last.HTML)
	}
}

func TestProgressCardErrorResilienceAndModes(t *testing.T) {
	// Errors in SendFn/EditFn must never panic or block Finish.
	failing := NewProgressCard(context.Background(), ProgressCardConfig{
		Mode:         ProgressModeMinimal,
		CreateDelay:  10 * time.Millisecond,
		EditInterval: 10 * time.Millisecond,
		SendFn: func(ctx context.Context, msgType string, msg FormattedMessage) (string, error) {
			return "", errors.New("network down")
		},
		EditFn: func(ctx context.Context, eventID, msgType string, msg FormattedMessage) error {
			return errors.New("rate limited")
		},
	})
	failing.Record(ProgressEvent{Kind: ProgressToolStart, ID: "fail", Label: "grep"})
	time.Sleep(30 * time.Millisecond)
	failing.Finish(context.Background(), "Done")

	// Minimal mode must render 1-line summary without <details>.
	var gotMin FormattedMessage
	minCard := NewProgressCard(context.Background(), ProgressCardConfig{
		Mode:        ProgressModeMinimal,
		CreateDelay: 10 * time.Millisecond,
		SendFn: func(ctx context.Context, msgType string, msg FormattedMessage) (string, error) {
			gotMin = msg
			return "$m1", nil
		},
	})
	minCard.Record(ProgressEvent{Kind: ProgressPlanUpdated, Todos: []TodoItem{{Task: "Checking <files>", Status: "in_progress"}}})
	time.Sleep(30 * time.Millisecond)
	minCard.Finish(context.Background(), "Done")
	if strings.Contains(gotMin.HTML, "<details>") || gotMin.Body != "Checking <files>" {
		t.Fatalf("unexpected minimal card output: %+v", gotMin)
	}

	// Off mode must be a complete no-op.
	var offCalls int
	offCard := NewProgressCard(context.Background(), ProgressCardConfig{
		Mode:        ProgressModeOff,
		CreateDelay: 1 * time.Millisecond,
		SendFn: func(ctx context.Context, msgType string, msg FormattedMessage) (string, error) {
			offCalls++
			return "$off", nil
		},
	})
	offCard.Record(ProgressEvent{Kind: ProgressToolStart, ID: "off", Label: "grep"})
	time.Sleep(20 * time.Millisecond)
	offCard.Finish(context.Background(), "Done")
	if offCalls != 0 {
		t.Fatalf("off mode must not call SendFn, got %d", offCalls)
	}
}

func TestProgressFlushRateLimit(t *testing.T) {
	card := NewProgressCard(t.Context(), ProgressCardConfig{
		Mode: ProgressModeDetails,
		SendFn: func(context.Context, string, FormattedMessage) (string, error) {
			return "", mautrix.RespError{ErrCode: "M_LIMIT_EXCEEDED", ExtraData: map[string]any{"retry_after_ms": float64(30000)}}
		},
	})
	card.eligible = true
	card.flush(t.Context(), false)
	card.mu.Lock()
	remaining := time.Until(card.nextAllowed)
	queued := card.createTimer != nil
	card.mu.Unlock()
	card.Finish(t.Context(), "Done")
	if remaining < 29*time.Second || !queued {
		t.Fatalf("remaining=%v queued=%v", remaining, queued)
	}
}

func TestConvertLatexPreservesCode(t *testing.T) {
	math := `$\alpha$`
	span := "`" + math + "`"
	fence := "```text\n" + math + "\n```"
	if got := ConvertLatex(math + " " + span + "\n" + fence + "\n" + math); got != "α "+span+"\n"+fence+"\nα" {
		t.Fatalf("converted to %q", got)
	}
}

func TestProgressCardPureChat(t *testing.T) {
	sent := make(chan FormattedMessage, 1)
	card := NewProgressCard(t.Context(), ProgressCardConfig{
		CreateDelay: time.Millisecond,
		SendFn: func(_ context.Context, _ string, msg FormattedMessage) (string, error) {
			sent <- msg
			return "$card", nil
		},
	})
	card.Record(ProgressEvent{Kind: ProgressPhase, Label: "Thinking"})
	card.Record(ProgressEvent{Kind: ProgressWaiting, Label: "Waiting"})
	card.Record(ProgressEvent{Kind: ProgressPlanUpdated, Restored: true, Todos: []TodoItem{{Task: "Old work", Status: "pending"}}})
	time.Sleep(10 * time.Millisecond)
	card.Finish(t.Context(), "")
	select {
	case msg := <-sent:
		t.Fatalf("unexpected progress card for chat: %+v", msg)
	default:
	}
}

func TestProgressCardToolUpdatesAndSummary(t *testing.T) {
	card := NewProgressCard(t.Context(), ProgressCardConfig{
		CreateDelay: time.Hour,
		SendFn:      func(context.Context, string, FormattedMessage) (string, error) { return "$card", nil },
	})
	view := func(summary string, fragments ...string) {
		t.Helper()
		card.mu.Lock()
		msg := card.renderLocked()
		card.mu.Unlock()
		if msg.Body != summary {
			t.Fatalf("body=%q, want %q", msg.Body, summary)
		}
		for _, fragment := range fragments {
			if !strings.Contains(msg.HTML, fragment) {
				t.Fatalf("missing %q in %s", fragment, msg.HTML)
			}
		}
	}
	card.Record(ProgressEvent{Kind: ProgressToolStart, ID: "a", Label: "bash", Detail: "git"})
	view("Running bash", "▶ <code>bash</code> · git")
	card.Record(ProgressEvent{Kind: ProgressToolStart, ID: "b", Label: "grep", Detail: "TODO"})
	view("Running 2 tools")
	card.Record(ProgressEvent{Kind: ProgressPlanUpdated, Label: "Todos updated", Todos: []TodoItem{{Task: "Review changes", Status: "in_progress"}}})
	view("Review changes")
	card.Record(ProgressEvent{Kind: ProgressToolEnd, ID: "a", Label: "bash", Status: "done"})
	view("Review changes", "✓ <code>bash</code> · git")
	card.Record(ProgressEvent{Kind: ProgressPlanUpdated, Todos: []TodoItem{{Task: "Review changes", Status: "done"}}})
	view("Running grep")
	card.Record(ProgressEvent{Kind: ProgressToolEnd, ID: "b", Status: "error", Detail: "password=secret <error>"})
	view("Working…", "✗ <code>grep</code> · TODO · password=[redacted] &lt;error&gt;")
	card.mu.Lock()
	msg := card.renderLocked()
	card.mu.Unlock()
	if strings.Count(msg.HTML, "<code>") != 2 {
		t.Fatalf("tool was duplicated: %s", msg.HTML)
	}
	card.mu.Lock()
	card.startedAt = time.Now().Add(-42 * time.Second)
	card.mu.Unlock()
	card.Finish(t.Context(), "")
	view("Done · 2 steps · 42s", "✓ Review changes")
}

func TestFormatStatus(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	msg := formatStatus("", "Working", SyncStatus{Connected: true, LastSyncAt: at}, StatusMetrics{
		Available: true, StorageAvailable: true, LastPromptTokens: 123, CacheHitRatio: 0.75,
		ActiveRuns: 1, DiskBytes: 8192, StagedBytes: 4096, RecentErrorAt: at,
	})
	if !strings.HasPrefix(msg.Body, "AgeAge · Working\n") || !strings.HasPrefix(msg.HTML, "<strong>AgeAge</strong>") {
		t.Fatalf("expected default AgeAge title: %+v", msg)
	}
	for _, part := range []string{"cache_hit_ratio 0.75", "last_prompt_tokens 123", "Sync · Connected",
		"Disk 8.0 KiB · staged 4.0 KiB", "Recent error · daemon operation failed at 2026-01-02T03:04:05Z"} {
		if !strings.Contains(msg.Body, part) || !strings.Contains(msg.HTML, part) {
			t.Fatalf("missing %q: %+v", part, msg)
		}
	}

	custom := formatStatus("Atlas & <Co>", "Ready", SyncStatus{}, StatusMetrics{})
	if !strings.HasPrefix(custom.Body, "Atlas & <Co> · Ready\n") {
		t.Fatalf("unexpected custom status body: %+v", custom)
	}
	if !strings.HasPrefix(custom.HTML, "<strong>Atlas &amp; &lt;Co&gt;</strong>") {
		t.Fatalf("expected HTML-escaped custom status title: %+v", custom)
	}
}
