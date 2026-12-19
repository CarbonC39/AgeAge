package shellrisk

import (
	"regexp"
	"strings"
)

// AWK's single pipe starts a command, including the gawk coprocess form |&.
// Match conservatively inside literals too, since AWK's regex and string
// syntax varies by implementation.
var awkCommand = regexp.MustCompile(`\bsystem[[:space:]]*\(|(^|[^|])\|([^|]|$)`)

func awkScript(c *classifier, args []word, _ bool) bool {
	return scriptOperands(c, args,
		"-b -c -D -g -M -N -O -P -r -S -t -V --characters-as-bytes --traditional --posix --re-interval --version --help --lint --sandbox",
		"-F -v -W -e --source -f --file -E --exec -i --include -l --load --assign --field-separator",
		"", "-f --file -E --exec -i --include -l --load -W", false, awkCommand.MatchString)
}

func sedScript(c *classifier, args []word, _ bool) bool {
	return scriptOperands(c, args,
		"-n -E -r -s -u -z -b --quiet --silent --regexp-extended --separate --unbuffered --null-data --binary --posix --sandbox --help --version",
		"-e --expression -f --file -l --line-length", "-i --in-place", "-f --file", true, sedCommand)
}

func scriptOperands(c *classifier, args []word, flags, values, optional, externalFlags string, interspersed bool, executes func(string) bool) bool {
	var explicit, external, dangerous, endOptions bool
	visit := func(name string, value word) {
		switch name {
		case "--":
			endOptions = true
		case "-e", "--source", "--expression":
			explicit = true
			if value.dynamic {
				c.flag("unanalyzable")
			} else {
				dangerous = executes(value.text) || dangerous
			}
		default:
			external = external || option(externalFlags, name)
		}
	}
	var program *word
	for len(args) > 0 {
		rest, ok := parseOptions(args, flags, values, optional, visit)
		if !ok {
			c.flag("unanalyzable")
			break
		}
		if len(rest) == 0 {
			break
		}
		if !endOptions && rest[0].dynamic {
			c.flag("unanalyzable")
		}
		if program == nil {
			program = &rest[0]
		}
		if endOptions || !interspersed {
			break
		}
		args = rest[1:]
	}
	if external || !explicit && program != nil && program.dynamic {
		c.flag("unanalyzable")
	}
	if !explicit && !external && program != nil && !program.dynamic {
		dangerous = executes(program.text)
	}
	return dangerous
}

var sedAddress = regexp.MustCompile(`^(\$|[0-9]+(~[0-9]+)?|[+~][0-9]+)`)

// sedCommand inspects commands and substitution flags. It skips address regexes
// and command arguments so an 'e' in a pattern, replacement, or text is harmless.
func sedCommand(script string) bool {
	for script != "" {
		script = strings.TrimLeft(script, " \t\r\n;{}")
		if script == "" {
			break
		}
		script = sedSkipAddress(script)
		if rest, ok := strings.CutPrefix(script, ","); ok {
			script = sedSkipAddress(strings.TrimLeft(rest, " \t"))
		}
		script = strings.TrimLeft(strings.TrimPrefix(script, "!"), " \t")
		if script == "" {
			break
		}
		command := script[0]
		script = script[1:]
		switch command {
		case '{', '}':
			continue
		case 'e':
			return true
		case 's', 'y':
			if script == "" {
				return false
			}
			delim := script[0]
			var ok bool
			script, ok = sedField(script[1:], delim, command == 's')
			if !ok {
				return true
			}
			script, ok = sedField(script, delim, false)
			if !ok {
				return true
			}
			if command == 's' {
				script = strings.TrimLeft(script, " \t0123456789gpIMim")
				if strings.HasPrefix(script, "e") {
					return true
				}
				if strings.HasPrefix(script, "w") {
					_, script, _ = strings.Cut(script, "\n")
				}
			}
		case 'a', 'c', 'i':
			script = sedLineEnd(script)
		case 'r', 'R', 'w', 'W', '#':
			_, script, _ = strings.Cut(script, "\n")
		default:
			if i := strings.IndexAny(script, ";\n}"); i >= 0 {
				script = script[i:]
			} else {
				return false
			}
		}
	}
	return false
}

func sedSkipAddress(script string) string {
	if address := sedAddress.FindString(script); address != "" {
		return strings.TrimLeft(script[len(address):], " \t")
	}
	var delimiter byte
	switch {
	case strings.HasPrefix(script, "/"):
		delimiter, script = '/', script[1:]
	case len(script) > 1 && script[0] == '\\':
		delimiter, script = script[1], script[2:]
	default:
		return script
	}
	rest, _ := sedField(script, delimiter, true)
	return strings.TrimLeft(rest, " \tIM")
}

func sedField(script string, delimiter byte, regex bool) (string, bool) {
	for i := 0; i < len(script); i++ {
		switch {
		case script[i] == '\\':
			i++
		case script[i] == delimiter:
			return script[i+1:], true
		case regex && script[i] == '[':
			// A delimiter inside a bracket expression is ordinary regex text.
			j := i + 1
			if j < len(script) && script[j] == '^' {
				j++
			}
			if j < len(script) && script[j] == ']' {
				j++
			}
			for ; j < len(script) && script[j] != ']'; j++ {
				if script[j] == '[' && j+1 < len(script) && strings.ContainsRune(":=.", rune(script[j+1])) {
					if end := strings.Index(script[j+2:], script[j+1:j+2]+"]"); end >= 0 {
						j += end + 3
					}
				}
			}
			i = j
		}
	}
	return "", false
}

func sedLineEnd(script string) string {
	for i := 0; i < len(script); i++ {
		switch script[i] {
		case '\\':
			i++
		case '\n':
			return script[i+1:]
		}
	}
	return ""
}
