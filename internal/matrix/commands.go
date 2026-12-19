package matrix

import (
	"strings"
	"unicode"
)

// Command is a parsed bang command or an escaped prompt.
type Command struct {
	Name    string
	Args    string
	Escaped bool
	Literal string
}

// ParseCommand reads the first token without changing the case of the arguments.
func ParseCommand(text string) Command {
	if strings.HasPrefix(text, "!!") {
		return Command{Escaped: true, Literal: text[1:]}
	}
	if !strings.HasPrefix(text, "!") {
		return Command{}
	}
	token := text[1:]
	if i := strings.IndexFunc(token, unicode.IsSpace); i >= 0 {
		return Command{Name: strings.ToLower(token[:i]), Args: strings.TrimSpace(token[i:])}
	}
	return Command{Name: strings.ToLower(token)}
}

func (c Command) builtin() bool {
	switch c.Name {
	case "help", "stop", "session", "sessions", "clear", "summarize", "undo", "retry", "cred", "reload", "status":
		return true
	default:
		return false
	}
}

func (c Command) extension(skills, workflows []string) (skill, workflow string) {
	if c.Name == "" || c.builtin() {
		return "", ""
	}
	for _, name := range skills {
		if strings.EqualFold(name, c.Name) {
			return name, ""
		}
	}
	for _, name := range workflows {
		if strings.EqualFold(name, c.Name) {
			return "", name
		}
	}
	return "", ""
}

func (c Command) stop() bool {
	return c.Name == "stop" || (c.Name == "session" && strings.EqualFold(c.Args, "abort"))
}
