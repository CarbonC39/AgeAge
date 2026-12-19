// Package shellrisk classifies shell commands for approval inside the sandbox.
package shellrisk

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

type Result struct {
	Dangerous bool
	Reasons   []string
}

// Options describe the sandbox paths and extra command patterns.
type Options struct {
	Home, WorkDir string
	WritableRoots []string
	ExtraPatterns []string
}

type classifier struct {
	Options
	Result
	extra []*regexp.Regexp
}

func Classify(script string, opts Options) Result {
	c := classifier{Options: opts}
	for _, pattern := range opts.ExtraPatterns {
		expr := strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(pattern))
		glob, err := regexp.Compile("(?s)^" + expr + "$")
		if err != nil {
			c.flag("unanalyzable")
			continue
		}
		c.extra = append(c.extra, glob)
	}
	c.script(script, 0)
	return c.Result
}

func (c *classifier) flag(reason string) {
	c.Dangerous = true
	if !slices.Contains(c.Reasons, reason) {
		c.Reasons = append(c.Reasons, reason)
	}
}

func (c *classifier) patterns(command string) {
	for _, pattern := range c.extra {
		if pattern.MatchString(command) {
			c.flag("extra_dangerous pattern matched")
			return
		}
	}
}

func (c *classifier) script(script string, depth int) {
	c.patterns(script)
	if depth >= 32 || strings.ContainsRune(script, 0) {
		c.flag("unanalyzable")
		return
	}
	tree, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(script), "")
	if err != nil {
		c.flag("unanalyzable")
		return
	}
	// Track whether the current subtree receives input from a pipeline.
	var stack []bool
	right := make(map[*syntax.Stmt]bool)
	syntax.Walk(tree, func(node syntax.Node) bool {
		if node == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		piped := len(stack) > 0 && stack[len(stack)-1]
		if stmt, ok := node.(*syntax.Stmt); ok {
			piped = piped || right[stmt]
		}
		stack = append(stack, piped)
		switch node := node.(type) {
		case *syntax.BinaryCmd:
			if node.Op == syntax.Pipe || node.Op == syntax.PipeAll {
				right[node.Y] = true
			}
		case *syntax.CoprocClause:
			c.flag("unanalyzable")
		case *syntax.CallExpr:
			c.assignments(node.Assigns)
			c.command(words(node.Args), piped, depth)
		case *syntax.DeclClause:
			c.assignments(node.Assigns)
			c.assignments(node.Args)
		case *syntax.Redirect:
			c.redirect(node)
		}
		return true
	})
}

type word struct {
	text    string
	source  string
	dynamic bool
}

func words(input []*syntax.Word) []word {
	result := make([]word, len(input))
	for i, w := range input {
		result[i] = literal(w)
	}
	return result
}

func literal(w *syntax.Word) word {
	if w == nil {
		return word{dynamic: true}
	}
	for _, part := range w.Parts {
		if !literalPart(part, false) {
			var source strings.Builder
			_ = syntax.NewPrinter().Print(&source, w)
			return word{source: source.String(), dynamic: true}
		}
	}
	text, err := expand.Literal(nil, w)
	return word{text: text, dynamic: err != nil}
}

func literalPart(part syntax.WordPart, quoted bool) bool {
	switch part := part.(type) {
	case *syntax.Lit:
		if quoted {
			return true
		}
		for i := 0; i < len(part.Value); i++ {
			switch part.Value[i] {
			case '\\':
				i++
			case '*', '?', '[', '{', '~':
				return false
			}
		}
		return true
	case *syntax.SglQuoted:
		return true
	case *syntax.DblQuoted:
		return !part.Dollar && !slices.ContainsFunc(part.Parts, func(child syntax.WordPart) bool {
			return !literalPart(child, true)
		})
	}
	return false
}

func (c *classifier) command(args []word, piped bool, depth int) {
	if len(args) == 0 {
		return
	}
	if depth >= 32 || args[0].dynamic {
		c.flag("unanalyzable")
		return
	}
	name := filepath.Base(args[0].text)
	tokens := []string{name}
	for _, arg := range args[1:] {
		if arg.dynamic {
			tokens = append(tokens, arg.source)
		} else {
			tokens = append(tokens, arg.text)
		}
	}
	c.patterns(strings.Join(tokens, " "))
	args = args[1:]
	if name == "command" && len(args) > 0 {
		if hasFlags(args[:1], "p", "") {
			c.flag("unanalyzable")
		}
		if option("-v -V -pv -pV", args[0].text) {
			return
		}
	}
	if option("export declare typeset readonly local", name) {
		for _, arg := range args {
			c.checkAssignmentWord(arg)
		}
	}
	if spec, ok := wrappers[name]; ok {
		wrapped, ok := c.unwrap(args, spec)
		if !ok {
			c.flag("unanalyzable")
			return
		}
		if name == "xargs" {
			for _, arg := range args[:len(args)-len(wrapped)] {
				name, _, _ := strings.Cut(arg.text, "=")
				if name == "--replace" || strings.HasPrefix(name, "-I") || strings.HasPrefix(name, "-i") {
					c.flag("unanalyzable")
				}
			}
			// Arguments read from stdin may include options or subcommands.
			wrapped = append(slices.Clone(wrapped), word{dynamic: true})
		}
		c.command(wrapped, piped, depth+1)
		return
	}
	if shells[name] {
		if piped {
			c.flag("unanalyzable")
		}
		for i, arg := range args {
			if arg.dynamic || !strings.HasPrefix(arg.text, "-") || arg.text == "-" ||
				strings.Trim(arg.text[1:], "ceufxvn") != "" {
				break
			}
			if strings.Contains(arg.text, "c") && i+1 < len(args) && !args[i+1].dynamic {
				c.script(args[i+1].text, depth+1)
				return
			}
		}
		c.flag("unanalyzable")
		return
	}
	if name == "find" {
		c.find(args, depth)
	}
	c.fileOutputs(name, args)
	for _, rule := range commandRules {
		if rule.program(name) && rule.matches(c, args, piped) {
			c.flag(rule.reason)
		}
	}
}

func (c *classifier) find(args []word, depth int) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg.dynamic {
			c.flag("unanalyzable")
		}
		switch arg.text {
		case "-name", "-iname", "-path", "-ipath", "-wholename", "-iwholename", "-regex", "-iregex",
			"-lname", "-ilname", "-type", "-xtype", "-maxdepth", "-mindepth", "-perm", "-user",
			"-group", "-uid", "-gid", "-size", "-links", "-inum", "-mtime", "-mmin", "-atime",
			"-amin", "-ctime", "-cmin", "-newer", "-samefile", "-fstype", "-printf", "-fprint", "-fls":
			if i+1 < len(args) && !args[i+1].dynamic {
				i++
			}
		case "-delete":
			c.flag("find -delete")
		case "-exec", "-execdir", "-ok", "-okdir":
			cmd := args[i+1:]
			end := slices.IndexFunc(cmd, func(w word) bool { return w.text == ";" || w.text == "+" })
			if end <= 0 {
				c.flag("unanalyzable")
				return
			}
			if filepath.Base(cmd[0].text) == "rm" {
				c.flag("find executes rm for each match")
			}
			c.command(cmd[:end], false, depth+1)
			i += end + 1
		}
	}
}

func (c *classifier) redirect(r *syntax.Redirect) {
	switch r.Op {
	case syntax.RdrOut, syntax.RdrClob, syntax.AppOut, syntax.RdrAll, syntax.AppAll:
	default:
		return
	}
	c.outputTarget(literal(r.Word))
}

func (c *classifier) outputTarget(target word) {
	if target.dynamic {
		if isHomeDotfile(target.source) {
			c.flag("output redirection to a home dotfile")
		} else {
			c.flag("unanalyzable")
		}
		return
	}
	paths := []string{filepath.Clean(target.text)}
	if !filepath.IsAbs(target.text) {
		paths = append(paths, filepath.Join(c.WorkDir, target.text), filepath.Join(c.Home, target.text))
	}
	for _, path := range paths {
		if strings.HasPrefix(path, "/dev/sd") || strings.HasPrefix(path, "/dev/nvme") ||
			under(path, "/proc") || under(path, "/sys") || under(path, "/etc") {
			c.flag("output redirection to a device or system path")
		}
		if rel, ok := strings.CutPrefix(path, strings.TrimSuffix(c.Home, "/")+"/"); c.Home != "" && ok && strings.HasPrefix(rel, ".") {
			c.flag("output redirection to a home dotfile")
		}
	}
}

func isHomeDotfile(source string) bool {
	text := strings.TrimPrefix(source, `"`)
	return strings.HasPrefix(text, "$HOME/.") || strings.HasPrefix(text, "${HOME}/.") || strings.HasPrefix(text, "~/.")
}

func under(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+"/")
}

var shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true}

func sensitiveVariable(name string) bool {
	return strings.HasPrefix(name, "GIT_") ||
		option("PROMPT_COMMAND BASH_ENV ENV LD_PRELOAD LD_LIBRARY_PATH PAGER EDITOR", name)
}

func (c *classifier) assignments(assigns []*syntax.Assign) {
	for _, assign := range assigns {
		if assign.Name != nil {
			if sensitiveVariable(assign.Name.Value) {
				c.flag("unanalyzable")
			}
		} else if assign.Value != nil {
			c.checkAssignmentWord(literal(assign.Value))
		}
	}
}

func (c *classifier) checkAssignmentWord(arg word) {
	name, _, _ := strings.Cut(arg.text, "=")
	if arg.dynamic {
		c.flag("unanalyzable")
	} else if sensitiveVariable(name) {
		c.flag("unanalyzable")
	}
}
