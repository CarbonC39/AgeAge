package tools

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"ageage/internal/policy"
	"ageage/internal/sandbox"
)

const commandCaptureLimit = 4 << 20

type bashArgs struct {
	Command        string `json:"command"`
	CWD            string `json:"cwd"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

func NewBash(cfg sandbox.Config, roots *RootSet) policy.Tool {
	meta := policy.ToolMeta{Name: "bash", Risk: policy.High, Network: cfg.Network != "deny", Timeout: 10 * time.Minute}
	workDir := func(cwd string) (string, error) {
		if cwd == "" && roots != nil {
			cwd = roots.workDir
		}
		if cwd == "" {
			return "", nil
		}
		return directoryPath(roots, cwd)
	}
	return classifiedTool[bashArgs]{
		tool: tool[bashArgs]{meta, "Run a shell command inside the configured sandbox.",
			object(schema{"command": described("Shell command to execute.", nonempty()), "cwd": described("Working directory for the command.", nonempty()), "timeout_seconds": described("Maximum time to wait, in seconds.", integer(1, 600))}, "command"),
			func(ctx context.Context, args bashArgs) (policy.ToolResult, error) {
				dir, err := workDir(args.CWD)
				if err != nil {
					return policy.ToolResult{}, err
				}
				ctx, cancel := context.WithTimeout(ctx, seconds(args.TimeoutSeconds, time.Minute))
				defer cancel()
				cmd, err := sandbox.BuildCommand(ctx, cfg, sandbox.RunSpec{Args: []string{"/bin/sh", "-c", args.Command}, WorkDir: dir})
				if err != nil {
					return policy.ToolResult{}, fail(policy.SandboxError, err.Error())
				}
				stdout, stderr, truncated, err := sandbox.RunCaptured(ctx, cmd, commandCaptureLimit)
				result := policy.ToolResult{Text: commandOutput(stdout, stderr, truncated)}
				if err != nil {
					var exit *exec.ExitError
					sandboxFailure := cfg.Backend == "bwrap" && sandboxDiagnostic(strings.TrimSpace(string(stderr[:min(1024, len(stderr))])))
					if ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() > 0 && !sandboxFailure {
						result.Text = fmt.Sprintf("exit_code: %d%s\n%s", exit.ExitCode(), exitSignalHint(exit.ExitCode()), result.Text)
						return result, nil
					}
					return result, processFailure(ctx, err, stderr, "Shell command")
				}
				return result, nil
			}},
		classify: func(args bashArgs) (policy.ActionInfo, error) {
			dir, err := workDir(args.CWD)
			if err != nil {
				return policy.ActionInfo{}, err
			}
			summary := fmt.Sprintf("Shell %q in %q (backend=%s, network=%s)", args.Command, dir, cfg.Backend, cfg.Network)
			return action(meta, "execute", "", summary), nil
		},
	}
}

func commandOutput(stdout, stderr []byte, truncated bool) string {
	text := string(stdout)
	if len(stderr) != 0 {
		text += "\nStandard error:\n" + string(stderr)
	}
	if truncated {
		text += "\n[Output exceeded the 4 MiB capture limit.]"
	}
	return text
}

func processFailure(ctx context.Context, err error, stderr []byte, label string) error {
	diagnostic := strings.TrimSpace(string(stderr[:min(1024, len(stderr))]))
	var exit *exec.ExitError
	var failure *policy.ErrorEnvelope
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		failure = retry(policy.Timeout, label+" timed out.")
	case errors.Is(ctx.Err(), context.Canceled):
		failure = fail(policy.Timeout, label+" was canceled.")
	case sandboxDiagnostic(diagnostic):
		return fail(policy.SandboxError, label+" sandbox failed: "+diagnostic)
	case errors.As(err, &exit):
		message := fmt.Sprintf("%s failed: %s%s.", label, exit, exitSignalHint(exit.ExitCode()))
		if signal := processSignal(exit); signal != "" {
			message = fmt.Sprintf("%s terminated by signal %s.", label, signal)
		}
		failure = fail("upstream_error", message)
	default:
		failure = fail(policy.SandboxError, fmt.Sprintf("%s failed: %s.", label, err))
	}
	if diagnostic != "" {
		failure.Message += " Standard error: " + diagnostic
	}
	return failure
}

func sandboxDiagnostic(text string) bool {
	return strings.HasPrefix(text, "bwrap:") || strings.Contains(text, "\nbwrap:") || strings.HasPrefix(text, "Failed to connect to") || strings.HasPrefix(text, "Failed to start transient")
}
