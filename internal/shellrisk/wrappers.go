package shellrisk

import (
	"slices"
	"strings"
)

type wrapper struct {
	flags, values, optional string // space-separated options
	operands                int
	assignments             bool
}

var wrappers = map[string]wrapper{
	"env":     {flags: "- -i --ignore-environment -0 --null -v --debug", values: "-u --unset -C --chdir -a --argv0", assignments: true},
	"command": {flags: "-p"},
	"builtin": {},
	"exec":    {flags: "-c -l", values: "-a"},
	"nice":    {values: "-n --adjustment"},
	"nohup":   {},
	"time":    {flags: "-p --portability -v --verbose -a --append", values: "-f --format -o --output"},
	"timeout": {flags: "--foreground --preserve-status --verbose -v", values: "-k --kill-after -s --signal", operands: 1},
	"stdbuf":  {values: "-i --input -o --output -e --error"},
	"ionice":  {flags: "-t --ignore", values: "-c --class -n --classdata"},
	"setsid":  {flags: "-c --ctty -f --fork -w --wait"},
	"xargs": {flags: "-0 --null -r --no-run-if-empty -t --verbose -p --interactive -x --exit -o --open-tty",
		values:   "-a --arg-file -d --delimiter -E -I -L --max-lines -n --max-args -P --max-procs -s --max-chars",
		optional: "-e --eof -i --replace -l"},
	"busybox": {},
}

func (c *classifier) unwrap(args []word, spec wrapper) ([]word, bool) {
	rest, ok := skipOptions(args, spec.flags, spec.values, spec.optional)
	if !ok {
		return nil, false
	}
	if spec.assignments {
		for len(rest) > 0 && !rest[0].dynamic && isAssignment(rest[0].text) {
			c.checkAssignmentWord(rest[0])
			rest = rest[1:]
		}
	}
	if len(rest) <= spec.operands || slices.ContainsFunc(rest[:spec.operands+1], func(w word) bool { return w.dynamic }) || rest[spec.operands].text == "" {
		return nil, false
	}
	return rest[spec.operands:], true
}

func isAssignment(s string) bool {
	name, _, ok := strings.Cut(s, "=")
	return ok && name != "" && !strings.Contains(name, "/")
}

// skipOptions accepts only switches whose argument layout is known.
func skipOptions(args []word, flags, values, optional string) ([]word, bool) {
	return parseOptions(args, flags, values, optional, nil)
}

func scanOptions(args []word, flags, values string, visit func(string, word)) ([]word, bool) {
	return parseOptions(args, flags, values, "", visit)
}

func parseOptions(args []word, flags, values, optional string, visit func(string, word)) ([]word, bool) {
	report := func(name string, value word) {
		if visit != nil {
			visit(name, value)
		}
	}
options:
	for len(args) > 0 {
		arg := args[0]
		if arg.dynamic {
			name, operand, attached := strings.Cut(arg.source, "=")
			if visit != nil && attached && strings.HasPrefix(name, "--") && option(values, name) {
				report(name, word{source: operand, dynamic: true})
				args = args[1:]
				continue
			}
			return args, visit != nil
		}
		if arg.text == "--" {
			report("--", word{})
			return args[1:], true
		}
		if !strings.HasPrefix(arg.text, "-") || arg.text == "-" && !option(flags, "-") {
			break
		}
		args = args[1:]
		if strings.HasPrefix(arg.text, "--") || arg.text == "-" {
			name, value, attached := strings.Cut(arg.text, "=")
			operand := word{text: value}
			switch {
			case option(values, name):
				if !attached {
					if len(args) == 0 || (visit == nil && args[0].dynamic) {
						return nil, false
					}
					operand, args = args[0], args[1:]
				}
			case option(optional, name), !attached && option(flags, name):
			default:
				return nil, false
			}
			report(name, operand)
			continue
		}
		for i := 1; i < len(arg.text); i++ {
			name := "-" + arg.text[i:i+1]
			if option(values, name) {
				operand := word{text: arg.text[i+1:]}
				if operand.text == "" {
					if len(args) == 0 || (visit == nil && args[0].dynamic) {
						return nil, false
					}
					operand, args = args[0], args[1:]
				}
				report(name, operand)
				continue options
			}
			if option(optional, name) && visit != nil {
				report(name, word{text: arg.text[i+1:]})
				continue options
			}
			if !option(optional, name) && !option(flags, name) {
				return nil, false
			}
			report(name, word{})
		}
	}
	return args, true
}

func option(list, name string) bool {
	return name != "" && !strings.Contains(name, " ") && strings.Contains(" "+list+" ", " "+name+" ")
}
