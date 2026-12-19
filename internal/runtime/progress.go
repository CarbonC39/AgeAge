package runtime

import (
	"encoding/json"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

// Only display a literal first shell word. Expansions, assignments and compound syntax are omitted.
var shellProgram = regexp.MustCompile(`^([A-Za-z0-9_./][A-Za-z0-9_./+-]*)([ \t\r\n;|&<>()]|$)`)

func toolHint(name, raw string) string {
	if server, tool, ok := strings.Cut(strings.TrimPrefix(name, "mcp__"), "__"); strings.HasPrefix(name, "mcp__") && ok {
		return server + "/" + tool
	}
	var args struct {
		Path, Pattern, URL, Query, Task, Command string
	}
	if json.Unmarshal([]byte(raw), &args) != nil {
		return ""
	}
	switch name {
	case "file_read", "file_write", "file_edit", "file_delete", "send_file":
		if args.Path != "" {
			return filepath.Base(args.Path)
		}
	case "grep", "glob":
		return args.Pattern
	case "web_fetch":
		if u, err := url.Parse(args.URL); err == nil {
			return u.Hostname()
		}
	case "web_search":
		return args.Query
	case "delegate":
		return args.Task
	case "bash":
		if m := shellProgram.FindStringSubmatch(strings.TrimSpace(args.Command)); m != nil {
			return filepath.Base(m[1])
		}
	}
	return ""
}
