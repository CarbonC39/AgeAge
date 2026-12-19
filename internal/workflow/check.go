package workflow

import (
	"errors"
	"fmt"
	"strings"

	"go.starlark.net/resolve"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

type CheckError struct {
	File    string `json:"file"`
	Line    int32  `json:"line"`
	Column  int32  `json:"column"`
	Message string `json:"message"`
}

func (e CheckError) Error() string {
	return fmt.Sprintf("%s:%d:%d: %s", e.File, e.Line, e.Column, e.Message)
}

func CheckFile(path string, knownTools map[string]bool) []CheckError {
	return check(path, nil, knownTools)
}

func CheckSource(path string, source []byte, knownTools map[string]bool) []CheckError {
	return check(path, source, knownTools)
}

func check(path string, source any, knownTools map[string]bool) []CheckError {
	var findings []CheckError
	report := func(pos syntax.Position, msg string) {
		findings = append(findings, CheckError{pos.Filename(), pos.Line, pos.Col, msg})
	}
	globals := (&execution{}).globals()
	file, _, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, path, source, globals.Has)
	if err != nil {
		var parse syntax.Error
		var unresolved resolve.ErrorList
		switch {
		case errors.As(err, &parse):
			report(parse.Pos, parse.Msg)
		case errors.As(err, &unresolved):
			for _, issue := range unresolved {
				report(issue.Pos, issue.Msg)
			}
		default:
			findings = append(findings, CheckError{path, 1, 1, err.Error()})
		}
	}
	if file == nil {
		return findings
	}
	hasRun := false
	for _, stmt := range file.Stmts {
		if def, ok := stmt.(*syntax.DefStmt); ok && def.Name.Name == "run" {
			hasRun = true
			break
		}
	}
	if !hasRun {
		findings = append(findings, CheckError{path, 1, 1, "expected a top-level def run entry point"})
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch expr := node.(type) {
		case *syntax.LoadStmt:
			pos, _ := expr.Span()
			report(pos, "workflow modules cannot be loaded")
		case *syntax.CallExpr:
			ident, ok := expr.Fn.(*syntax.Ident)
			if !ok || ident.Name != "tool" || knownTools == nil || len(expr.Args) == 0 {
				break
			}
			if binding, ok := ident.Binding.(*resolve.Binding); ok && binding.Scope != resolve.Predeclared {
				break
			}
			literal, ok := expr.Args[0].(*syntax.Literal)
			if !ok {
				break
			}
			if name, ok := literal.Value.(string); ok && !knownTools[name] && (!knownTools["mcp::*"] || !strings.HasPrefix(name, "mcp__")) {
				pos, _ := literal.Span()
				report(pos, fmt.Sprintf("unknown tool %q", name))
			}
		}
		return true
	})
	return findings
}
