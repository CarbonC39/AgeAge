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
					if ctx.Err() != nil {
						return result, ctx.Err()
					}
					if cmd.Process == nil {
						return result, fail(policy.SandboxError, err.Error())
					}
					var exit *exec.ExitError
					sandboxFailure := cfg.Backend == "bwrap" && strings.HasPrefix(strings.TrimSpace(string(stderr[:min(1024, len(stderr))])), "bwrap:")
					if errors.As(err, &exit) && exit.ExitCode() > 0 && !sandboxFailure {
						result.Text = fmt.Sprintf("exit_code: %d\n%s", exit.ExitCode(), result.Text)
						return result, nil
					}
					return result, processFailure(ctx, err, stderr, "Shell command")
				}
				return result, nil
			}},
		classify: func(args bashArgs) (policy.ActionInfo, error) {
			if _, err := workDir(args.CWD); err != nil {
				return policy.ActionInfo{}, err
			}
			summary := args.Command + "\nWritable mounts: " + strings.Join(cfg.RW, ", ")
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
	if ctx.Err() != nil {
		return ctx.Err()
	}
	diagnostic := strings.TrimSpace(string(stderr[:min(1024, len(stderr))]))
	if strings.HasPrefix(diagnostic, "bwrap:") {
		return fail(policy.SandboxError, diagnostic)
	}
	message := fmt.Sprintf("%s failed: %s.", label, err)
	if diagnostic != "" {
		message += " " + diagnostic
	}
	return retry("upstream_error", message)
}
