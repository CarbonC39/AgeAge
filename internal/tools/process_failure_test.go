//go:build unix

package tools

import (
	"context"
	"testing"

	"ageage/internal/policy"
	"ageage/internal/sandbox"
)

func TestBashSignalDiagnostics(t *testing.T) {
	dir, roots := workspace(t)
	bash := NewBash(sandbox.Config{Backend: "none", RW: []string{dir}}, roots)
	result, err := invoke(t.Context(), bash, map[string]any{"command": "printf partial; printf diagnostic >&2; kill -TERM $$"})
	requireText(t, result.Text, "partial", "diagnostic")
	failure := requireCategory(t, err, "upstream_error")
	requireText(t, failure.Message, "Shell command", "SIGTERM", "15", "diagnostic")
	if failure.Retryable {
		t.Fatal("signal death is not known to be transient")
	}
	result = execute(t, t.Context(), bash, map[string]any{"command": "exit 137"})
	requireText(t, result.Text, "exit_code: 137", "possible child signal SIGKILL")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = invoke(ctx, bash, map[string]any{"command": "true"})
	if requireCategory(t, err, policy.Timeout).Retryable {
		t.Fatal("canceled command was marked retryable")
	}
}

func TestConverterFailures(t *testing.T) {
	dir, roots := workspace(t)
	writeFixture(t, dir, "document.pdf", "%PDF-1.7\nfixture", 0600)
	for _, tc := range []struct {
		name             string
		command          ConverterCommand
		category, detail string
	}{
		{"missing output", ConverterCommand{Command: "sh", Args: []string{"-c", "printf misleading", "sh", "{output}"}}, "upstream_error", "{output}"},
		{"invalid UTF-8", ConverterCommand{Command: "sh", Args: []string{"-c", `printf '\377'`}}, "upstream_error", "UTF-8"},
		{"bad input", ConverterCommand{Command: "sh", Args: []string{"-c", "printf invalid >&2; exit 3"}}, "upstream_error", "exit status 3. Standard error: invalid"},
		{"missing executable", ConverterCommand{Command: "ageage-no-such-executable"}, policy.SandboxError, "ageage-no-such-executable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			converter := NewConverter(ConverterOptions{
				Sandbox: sandbox.Config{Backend: "none"}, TempDir: t.TempDir(),
				Commands: map[string]ConverterCommand{"pdf": tc.command},
			})
			tool := NewFileRead(FileReadOptions{Roots: roots, Converter: converter})
			_, err := invoke(t.Context(), tool, map[string]any{"path": "document.pdf"})
			failure := requireCategory(t, err, tc.category)
			requireText(t, failure.Message, ".pdf", tc.detail)
			if failure.Retryable {
				t.Fatal("converter failure was marked retryable")
			}
		})
	}
}
