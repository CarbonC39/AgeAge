package matrix

import (
	"fmt"
	"html"
	"strings"
	"time"
)

// FormattedMessage holds plain-text fallback and optional HTML representations
// for a Matrix message (org.matrix.custom.html).
type FormattedMessage struct {
	Body string
	HTML string
}

// ApprovalCardData describes an interactive tool approval request.
type ApprovalCardData struct {
	RequestID      string
	Tool           string
	ActionSummary  string
	WritableMounts []string
	OverwriteBytes int64
	AllowAlways    bool
}

// FormatApprovalCard renders an independent Matrix approval prompt with short
// request ID, scope details, and explicit reply instructions.
func FormatApprovalCard(req ApprovalCardData) FormattedMessage {
	id := strings.TrimPrefix(strings.TrimSpace(req.RequestID), "#")
	if id == "" {
		id = "REQ"
	}

	var plain strings.Builder
	var rich strings.Builder

	fmt.Fprintf(&plain, "Approval required [#%s]\n", id)
	fmt.Fprintf(&rich, "<strong>Approval required [#%s]</strong><br/>", html.EscapeString(id))

	if req.Tool != "" {
		fmt.Fprintf(&plain, "Tool: %s\n", req.Tool)
		fmt.Fprintf(&rich, "Tool: <code>%s</code><br/>", html.EscapeString(req.Tool))
	}
	if req.ActionSummary != "" {
		fmt.Fprintf(&plain, "Action: %s\n", req.ActionSummary)
		fmt.Fprintf(&rich, "Action: %s<br/>", html.EscapeString(req.ActionSummary))
	}
	if len(req.WritableMounts) > 0 {
		mounts := strings.Join(req.WritableMounts, ", ")
		fmt.Fprintf(&plain, "Writable scope: %s\n", mounts)
		fmt.Fprintf(&rich, "Writable scope: <code>%s</code><br/>", html.EscapeString(mounts))
	}
	if req.OverwriteBytes > 0 {
		fmt.Fprintf(&plain, "Overwrite size: %d bytes\n", req.OverwriteBytes)
		fmt.Fprintf(&rich, "Overwrite size: %d bytes<br/>", req.OverwriteBytes)
	}

	plain.WriteString("React to this card with ✅ (allow once) or ❌ (deny).\n")
	rich.WriteString("React to this card with ✅ (allow once) or ❌ (deny).<br/>")
	if req.AllowAlways {
		plain.WriteString("Reply to this card or include its #ID: y (allow once) | a (allow scope for session) | n (deny)")
		rich.WriteString("Reply to this card or include its #ID: <code>y</code> allow once · <code>a</code> allow scope for session · <code>n</code> deny")
	} else {
		plain.WriteString("Reply to this card or include its #ID: y (allow once) | n (deny)")
		rich.WriteString("Reply to this card or include its #ID: <code>y</code> allow once · <code>n</code> deny")
	}

	return FormattedMessage{
		Body: plain.String(),
		HTML: rich.String(),
	}
}

// FormatAskUser renders a scoped question card sent by the ask_user tool.
func FormatAskUser(question string, options []string) FormattedMessage {
	var plain strings.Builder
	var rich strings.Builder

	plain.WriteString(question)
	fmt.Fprintf(&rich, "<p>%s</p>", html.EscapeString(question))

	if len(options) > 0 {
		plain.WriteString("\nOptions:")
		rich.WriteString("<ol>")
		for i, opt := range options {
			fmt.Fprintf(&plain, "\n%d. %s", i+1, opt)
			fmt.Fprintf(&rich, "<li>%s</li>", html.EscapeString(opt))
		}
		rich.WriteString("</ol>")
	}

	return FormattedMessage{
		Body: plain.String(),
		HTML: rich.String(),
	}
}

// FormatHelp renders the Matrix command reference using the unified ! prefix.
func FormatHelp(skills []string, workflows []string) FormattedMessage {
	lines := []struct {
		cmd  string
		desc string
	}{
		{"!help", "Show this command list"},
		{"!stop", "Cancel the active run and revoke pending approvals"},
		{"!session abort", "Alias for !stop"},
		{"!sessions", "List sessions in this room or thread"},
		{"!session [list|new|switch|remove]", "Manage sessions"},
		{"!clear", "Clear active session history, open packs, and advance room watermark"},
		{"!summarize", "Trigger context compaction summary"},
		{"!undo", "Undo the last completed turn"},
		{"!retry [text]", "Retry the last prompt (optionally with replacement text)"},
		{"!cred list", "List configured credential names (never values)"},
		{"!<skill>", "Invoke an installed skill"},
		{"!<workflow> [args]", "Run a Starlark workflow"},
		{"!!<text>", "Send literal text starting with ! as a normal prompt"},
		{"!reload", "Reload config and extensions (admin only)"},
		{"!status", "Show daemon health, cache ratio, sync state, and disk usage"},
	}

	var plain strings.Builder
	var rich strings.Builder

	plain.WriteString("AgeAge commands:\n")
	rich.WriteString("<strong>AgeAge commands</strong><ul>")
	for _, item := range lines {
		fmt.Fprintf(&plain, "%s - %s\n", item.cmd, item.desc)
		fmt.Fprintf(&rich, "<li><code>%s</code> - %s</li>", html.EscapeString(item.cmd), html.EscapeString(item.desc))
	}
	rich.WriteString("</ul>")

	if len(skills) > 0 {
		plain.WriteString("Skills: " + strings.Join(skills, ", ") + "\n")
		rich.WriteString("<p><strong>Skills:</strong> " + html.EscapeString(strings.Join(skills, ", ")) + "</p>")
	}
	if len(workflows) > 0 {
		plain.WriteString("Workflows: " + strings.Join(workflows, ", ") + "\n")
		rich.WriteString("<p><strong>Workflows:</strong> " + html.EscapeString(strings.Join(workflows, ", ")) + "</p>")
	}

	return FormattedMessage{
		Body: strings.TrimRight(plain.String(), "\n"),
		HTML: rich.String(),
	}
}

// MCPHealthView summarizes one MCP server's runtime health.
type MCPHealthView struct {
	Server    string
	State     string
	LastError string
}

// StatusView holds redacted telemetry rendered by FormatStatus.
type StatusView struct {
	Model            string
	ConfigVersion    int
	RestartRequired  bool
	LastSyncAt       time.Time
	PendingEvents    int
	BacklogEvents    int
	CacheHitRatio    float64
	LastPromptTokens int
	DBBytes          int64
	StagedBytes      int64
	StagedQuotaBytes int64
	ActivePacks      []string
	MCPHealth        []MCPHealthView
	RecentError      string
}

// FormatStatus renders the !status summary message.
func FormatStatus(s StatusView) FormattedMessage {
	lastSync := "never"
	if !s.LastSyncAt.IsZero() {
		lastSync = s.LastSyncAt.UTC().Format(time.RFC3339)
	}
	packs := "none"
	if len(s.ActivePacks) > 0 {
		packs = strings.Join(s.ActivePacks, ", ")
	}
	cfgLine := fmt.Sprintf("v%d", s.ConfigVersion)
	if s.RestartRequired {
		cfgLine += " (restart required)"
	}

	rows := []struct {
		k string
		v string
	}{
		{"Model", s.Model},
		{"Config", cfgLine},
		{"Last sync", lastSync},
		{"Pending / backlog", fmt.Sprintf("%d / %d", s.PendingEvents, s.BacklogEvents)},
		{"Cache hit ratio", fmt.Sprintf("%.1f%%", s.CacheHitRatio*100)},
		{"Last prompt tokens", fmt.Sprintf("%d", s.LastPromptTokens)},
		{"Disk usage", fmt.Sprintf("db=%s, staged=%s / %s", formatBytes(s.DBBytes), formatBytes(s.StagedBytes), formatBytes(s.StagedQuotaBytes))},
		{"Active packs", packs},
	}

	var plain strings.Builder
	var rich strings.Builder

	plain.WriteString("AgeAge status:\n")
	rich.WriteString("<strong>AgeAge status</strong><ul>")
	for _, r := range rows {
		fmt.Fprintf(&plain, "- %s: %s\n", r.k, r.v)
		fmt.Fprintf(&rich, "<li><strong>%s:</strong> %s</li>", html.EscapeString(r.k), html.EscapeString(r.v))
	}

	if len(s.MCPHealth) == 0 {
		plain.WriteString("- MCP: none\n")
		rich.WriteString("<li><strong>MCP:</strong> none</li>")
	} else {
		var parts []string
		for _, m := range s.MCPHealth {
			entry := fmt.Sprintf("%s=%s", m.Server, m.State)
			if m.LastError != "" {
				entry += fmt.Sprintf(" (%s)", m.LastError)
			}
			parts = append(parts, entry)
		}
		joined := strings.Join(parts, "; ")
		fmt.Fprintf(&plain, "- MCP: %s\n", joined)
		fmt.Fprintf(&rich, "<li><strong>MCP:</strong> %s</li>", html.EscapeString(joined))
	}

	if s.RecentError != "" {
		fmt.Fprintf(&plain, "- Recent error: %s\n", s.RecentError)
		fmt.Fprintf(&rich, "<li><strong>Recent error:</strong> %s</li>", html.EscapeString(s.RecentError))
	}
	rich.WriteString("</ul>")

	return FormattedMessage{
		Body: strings.TrimRight(plain.String(), "\n"),
		HTML: rich.String(),
	}
}

// SessionView describes one session row for !sessions.
type SessionView struct {
	ID          string
	DisplayName string
	IsActive    bool
	Messages    int
	UpdatedAt   time.Time
}

// FormatSessions renders a concise list of sessions.
func FormatSessions(entries []SessionView) FormattedMessage {
	if len(entries) == 0 {
		return FormattedMessage{
			Body: "No sessions found.",
			HTML: "<p>No sessions found.</p>",
		}
	}

	var plain strings.Builder
	var rich strings.Builder

	plain.WriteString("Sessions:\n")
	rich.WriteString("<strong>Sessions</strong><ul>")
	for _, e := range entries {
		marker := " "
		badge := ""
		if e.IsActive {
			marker = "*"
			badge = " (active)"
		}
		name := e.DisplayName
		if name == "" {
			name = e.ID
		}
		ts := ""
		if !e.UpdatedAt.IsZero() {
			ts = ", updated " + e.UpdatedAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(&plain, "%s %s [%s]%s - %d messages%s\n", marker, name, e.ID, badge, e.Messages, ts)
		fmt.Fprintf(&rich, "<li><code>%s</code> %s%s - %d messages%s</li>",
			html.EscapeString(e.ID),
			html.EscapeString(name),
			html.EscapeString(badge),
			e.Messages,
			html.EscapeString(ts),
		)
	}
	rich.WriteString("</ul>")

	return FormattedMessage{
		Body: strings.TrimRight(plain.String(), "\n"),
		HTML: rich.String(),
	}
}

// ReloadView describes the outcome of !reload.
type ReloadView struct {
	Success          bool
	PreviousVersion  int
	ConfigVersion    int
	RestartRequired  bool
	RestartFields    []string
	RevokedApprovals int
	ErrorMessage     string
	ErrorFile        string
	ErrorLine        int
}

// FormatReloadResult formats either a successful config reload summary (with
// restart notice when required) or a failure pointing at file:line.
func FormatReloadResult(res ReloadView) FormattedMessage {
	if res.Success {
		var plain strings.Builder
		var rich strings.Builder
		fmt.Fprintf(&plain, "Reload succeeded: config v%d -> v%d.", res.PreviousVersion, res.ConfigVersion)
		fmt.Fprintf(&rich, "<strong>Reload succeeded:</strong> config v%d &rarr; v%d.", res.PreviousVersion, res.ConfigVersion)
		if res.RevokedApprovals > 0 {
			fmt.Fprintf(&plain, " Revoked %d pending approval(s).", res.RevokedApprovals)
			fmt.Fprintf(&rich, " Revoked %d pending approval(s).", res.RevokedApprovals)
		}
		if res.RestartRequired {
			fields := ""
			if len(res.RestartFields) > 0 {
				fields = " (" + strings.Join(res.RestartFields, ", ") + ")"
			}
			fmt.Fprintf(&plain, " Restart required for full effect%s.", fields)
			fmt.Fprintf(&rich, " <em>Restart required for full effect%s.</em>", html.EscapeString(fields))
		}
		return FormattedMessage{Body: plain.String(), HTML: rich.String()}
	}

	loc := ""
	if res.ErrorFile != "" {
		loc = res.ErrorFile
		if res.ErrorLine > 0 {
			loc = fmt.Sprintf("%s:%d", loc, res.ErrorLine)
		}
	}
	msg := res.ErrorMessage
	if msg == "" {
		msg = "validation failed"
	}
	if loc != "" {
		plain := fmt.Sprintf("Reload failed at %s: %s. Previous config remains active.", loc, msg)
		rich := fmt.Sprintf("<strong>Reload failed</strong> at <code>%s</code>: %s. Previous config remains active.",
			html.EscapeString(loc), html.EscapeString(msg))
		return FormattedMessage{Body: plain, HTML: rich}
	}
	plain := fmt.Sprintf("Reload failed: %s. Previous config remains active.", msg)
	rich := fmt.Sprintf("<strong>Reload failed:</strong> %s. Previous config remains active.", html.EscapeString(msg))
	return FormattedMessage{Body: plain, HTML: rich}
}

// FormatCronDelivery renders a scheduled or manual cron result notification.
func FormatCronDelivery(jobName, summary string, errText string) FormattedMessage {
	if errText != "" {
		plain := fmt.Sprintf("Cron job [%s] failed: %s", jobName, errText)
		rich := fmt.Sprintf("<strong>Cron job [<code>%s</code>] failed:</strong> %s",
			html.EscapeString(jobName), html.EscapeString(errText))
		return FormattedMessage{Body: plain, HTML: rich}
	}
	if summary == "" {
		summary = "Completed."
	}
	plain := fmt.Sprintf("Cron job [%s]: %s", jobName, summary)
	rich := fmt.Sprintf("<strong>Cron job [<code>%s</code>]:</strong> %s",
		html.EscapeString(jobName), html.EscapeString(summary))
	return FormattedMessage{Body: plain, HTML: rich}
}

func formatBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
