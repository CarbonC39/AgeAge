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

	fmt.Fprintf(&plain, "Approve %s?  #%s\n", req.Tool, id)
	fmt.Fprintf(&rich, "<strong>Approve %s?</strong> · <code>#%s</code><br/>", html.EscapeString(req.Tool), html.EscapeString(id))
	if req.ActionSummary != "" {
		fmt.Fprintf(&plain, "%s\n", req.ActionSummary)
		fmt.Fprintf(&rich, "<pre><code>%s</code></pre>", html.EscapeString(req.ActionSummary))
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

	plain.WriteString("✅ Allow once · ❌ Deny\nReply to card or include #ID: y / n")
	rich.WriteString("<strong>✅ Allow once · ❌ Deny</strong><br/><em>Reply to card or include #ID</em> <code>y</code> / <code>n</code>")
	if req.AllowAlways {
		plain.WriteString(" · a (allow scope for session)")
		rich.WriteString(" · <code>a</code> allow scope for session")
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
	sections := []struct {
		title    string
		commands []string
	}{
		{"Chat", []string{"!help", "!status", "!stop", "!retry [text]", "!undo", "!!literal"}},
		{"Sessions", []string{"!sessions", "!session list|new|switch|remove|abort", "!clear", "!summarize"}},
		{"Tools", []string{"!cred list", "!<skill>", "!<workflow> [args]", "!reload (admin)"}},
	}
	var plain, rich strings.Builder
	for _, section := range sections {
		fmt.Fprintf(&plain, "%s · %s\n", section.title, strings.Join(section.commands, " · "))
		fmt.Fprintf(&rich, "<p><strong>%s</strong><br/>", section.title)
		for i, cmd := range section.commands {
			if i > 0 {
				rich.WriteString(" · ")
			}
			fmt.Fprintf(&rich, "<code>%s</code>", html.EscapeString(cmd))
		}
		rich.WriteString("</p>")
	}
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
			marker = "●"
			badge = " (active)"
		}
		name := e.DisplayName
		if name == "" {
			name = e.ID
		}
		ts := ""
		if !e.UpdatedAt.IsZero() {
			ts = " · " + e.UpdatedAt.UTC().Format("Jan 2 15:04 UTC")
		}
		fmt.Fprintf(&plain, "%s %s [%s]%s · %d messages%s\n", marker, name, e.ID, badge, e.Messages, ts)
		fmt.Fprintf(&rich, "<li><code>%s</code> %s%s · %d messages%s</li>",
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
