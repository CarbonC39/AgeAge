package rendering

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"ageage/event"
)

const recentActivityLimit = 4

// Activity retains the arguments from a call's start after the call returns.
// Completion means returned, not successful: legacy events do not carry errors.
type Activity struct {
	CallID   string
	Name     string
	Content  string
	Started  time.Time
	Duration time.Duration
}

func (s *State) startActivity(ev event.Event) {
	name := strings.TrimSpace(ev.Name)
	if name == "" {
		name = "subagent"
	}
	at := ev.At
	if at.IsZero() {
		at = time.Now()
	}
	s.Activity = ""
	s.Active = append(s.Active, Activity{CallID: ev.CallID, Name: name, Content: argumentContent(ev.Arguments), Started: at})
}

func (s *State) finishActivity(ev event.Event) {
	name := strings.TrimSpace(ev.Name)
	if name == "" {
		name = "subagent"
	}
	activity := Activity{Name: name}
	for i, active := range s.Active {
		if ev.CallID != "" && active.CallID != ev.CallID || ev.CallID == "" && (active.CallID != "" || active.Name != name) {
			continue
		}
		activity = active
		at := ev.At
		if at.IsZero() {
			at = time.Now()
		}
		activity.Duration = at.Sub(active.Started)
		s.Active = append(s.Active[:i], s.Active[i+1:]...)
		break
	}
	s.Activity = ""
	s.Recent = append(s.Recent, activity)
	if len(s.Recent) > recentActivityLimit {
		s.Recent = s.Recent[len(s.Recent)-recentActivityLimit:]
	}
}

func (a Activity) render(finished bool) string {
	heading := "**" + oneLine(a.Name) + "**"
	if finished {
		heading += " · Returned"
		if a.Duration >= time.Second {
			heading += fmt.Sprintf(" · %ds", int(a.Duration.Seconds()))
		}
	}
	if a.Content != "" {
		return heading + "\n" + a.Content
	}
	return heading
}

// Use the same parameter layout for built-in and MCP tools. Parameters arrive
// redacted from the dispatcher; limit each value and the whole card entry.
func argumentContent(args string) string {
	if strings.TrimSpace(args) == "" {
		return ""
	}
	var values map[string]json.RawMessage
	if json.Unmarshal([]byte(args), &values) != nil || values == nil {
		return codeBlock(limitContent(args, 800))
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var lines []string
	for _, key := range keys {
		value := string(values[key])
		var str string
		if strings.HasPrefix(value, "\"") && json.Unmarshal(values[key], &str) == nil {
			value = str
		} else {
			var compact bytes.Buffer
			_ = json.Compact(&compact, values[key])
			value = compact.String()
		}
		lines = append(lines, key+": "+limitContent(value, 500))
	}
	if len(lines) == 0 {
		return ""
	}
	return codeBlock(limitContent(strings.Join(lines, "\n"), 1000))
}

func codeBlock(content string) string {
	// Keep command or file contents containing fences inside the code block.
	fence := "```"
	for strings.Contains(content, fence) {
		fence += "`"
	}
	return fence + "\n" + content + "\n" + fence
}

func limitContent(content string, max int) string {
	runes := []rune(content)
	if len(runes) <= max {
		return content
	}
	return string(runes[:max]) + "…"
}
