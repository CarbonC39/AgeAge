package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"ageage/internal/policy"
	"ageage/internal/sandbox"
)

type grepArgs struct {
	Pattern       string `json:"pattern"`
	Path          string `json:"path"`
	Include       string `json:"include"`
	CaseSensitive *bool  `json:"case_sensitive"`
	ContextLines  int    `json:"context_lines"`
}

func NewGrep(cfg sandbox.Config, roots *RootSet) policy.Tool {
	meta := readMeta("grep")
	return classifiedTool[grepArgs]{
		tool: tool[grepArgs]{meta, "Search file contents with a regular expression.",
			object(schema{"pattern": described("Regular expression to match in file content.", nonempty()), "path": described("File or directory path, or a staged reference where supported.", nonempty()), "include": described("Glob that limits which files are searched.", nonempty()),
				"case_sensitive": described("Match letter case.", boolean()), "context_lines": described("Number of lines around each match.", integer(0, 100))}, "pattern"),
			func(ctx context.Context, args grepArgs) (policy.ToolResult, error) {
				path, err := searchPath(roots, args.Path, false)
				if err != nil {
					return policy.ToolResult{}, err
				}
				exe, err := lookupSearch("ripgrep", "rg")
				if err != nil {
					return policy.ToolResult{}, err
				}
				argv := []string{exe, "--no-config", "--color=never", "--line-number", "--with-filename", "--no-heading"}
				if args.CaseSensitive != nil && !*args.CaseSensitive {
					argv = append(argv, "--ignore-case")
				}
				if args.ContextLines > 0 {
					argv = append(argv, fmt.Sprintf("--context=%d", args.ContextLines))
				}
				if args.Include != "" {
					if strings.HasPrefix(args.Include, "!") {
						return policy.ToolResult{}, fail(policy.InvalidArgs, "include must be a positive filename glob.")
					}
					argv = append(argv, "--glob", args.Include)
				}
				argv = append(argv, "--iglob", "!**/.git", "--iglob", "!**/.git/**")
				return runSearch(ctx, cfg, roots, path, append(argv, "--", args.Pattern, path), true)
			}},
		classify: func(args grepArgs) (policy.ActionInfo, error) {
			return classifySearch(meta, roots, args.Path, false)
		},
	}
}

type globArgs struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path"`
	Type       string `json:"type"`
	MaxResults int    `json:"max_results"`
}

func NewGlob(cfg sandbox.Config, roots *RootSet) policy.Tool {
	meta := readMeta("glob")
	return classifiedTool[globArgs]{
		tool: tool[globArgs]{meta, "Find files or directories by glob pattern.",
			object(schema{"pattern": described("Glob pattern to match against paths.", nonempty()), "path": described("File or directory path, or a staged reference where supported.", nonempty()), "type": described("Choose the requested kind of result.", choice("file", "dir", "any")),
				"max_results": described("Maximum number of search results.", integer(1, 1000))}, "pattern"),
			func(ctx context.Context, args globArgs) (policy.ToolResult, error) {
				path, err := searchPath(roots, args.Path, true)
				if err != nil {
					return policy.ToolResult{}, err
				}
				exe, err := lookupSearch("fd", "fd", "fdfind")
				if err != nil {
					return policy.ToolResult{}, err
				}
				limit := args.MaxResults
				if limit == 0 {
					limit = 200
				}
				argv := []string{exe, "--glob", "--color=never", "--exclude", ".[gG][iI][tT]", fmt.Sprintf("--max-results=%d", limit)}
				if args.Type != "" && args.Type != "any" {
					argv = append(argv, "--type", args.Type)
				}
				return runSearch(ctx, cfg, roots, path, append(argv, "--", args.Pattern, path), false)
			}},
		classify: func(args globArgs) (policy.ActionInfo, error) {
			return classifySearch(meta, roots, args.Path, true)
		},
	}
}

func lookupSearch(packageName string, names ...string) (string, error) {
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", &policy.ErrorEnvelope{
		Category: policy.SandboxError,
		Message:  fmt.Sprintf("Required search executable %s is unavailable.", strings.Join(names, " or ")),
		Hint:     "Install " + packageName + " and make it available on PATH.",
	}
}

func classifySearch(meta policy.ToolMeta, roots *RootSet, path string, directory bool) (policy.ActionInfo, error) {
	resolved, err := searchPath(roots, path, directory)
	if err != nil {
		return policy.ActionInfo{}, err
	}
	return action(meta, "search", resolved, resolved), nil
}

func directoryPath(roots *RootSet, path string) (string, error) {
	resolved, _, err := roots.resolve(path, false)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fail(policy.InvalidArgs, "The working directory must name a permitted directory.")
	}
	return resolved, nil
}

func searchPath(roots *RootSet, path string, directory bool) (string, error) {
	if path == "" {
		path = "."
	}
	resolved, _, err := roots.resolve(path, false)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		for _, protected := range append([]string{roots.configDir}, roots.protected...) {
			if protected != "" && policy.WithinProtectedPath(resolved, protected) {
				return "", fail(policy.PermissionDenied, "The directory contains a protected path. Choose a narrower path.")
			}
		}
	} else if directory || !info.Mode().IsRegular() {
		return "", fail(policy.InvalidArgs, "The search path must name a permitted directory or regular file.")
	} else if err := checkProtectedFile(info, roots.protected); err != nil {
		return "", err
	}
	return resolved, nil
}

// rg and fd walk the directory outside RootSet. Check for aliases only
// when an instance file actually has additional links on the host.
func checkSearchLinks(ctx context.Context, dir string, protected []string) error {
	var linked []os.FileInfo
	for _, path := range protected {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect protected file: %w", err)
		}
		if info.Mode().IsRegular() && mayHaveLinks(info) {
			linked = append(linked, info)
		}
	}
	if len(linked) == 0 {
		return nil
	}
	return filepath.WalkDir(dir, func(_ string, entry os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		for _, target := range linked {
			if os.SameFile(info, target) {
				return fail(policy.PermissionDenied, "The directory contains a link to a protected instance file. Choose a narrower path.")
			}
		}
		return nil
	})
}

func runSearch(ctx context.Context, cfg sandbox.Config, roots *RootSet, path string, args []string, grep bool) (policy.ToolResult, error) {
	if err := checkSearchLinks(ctx, path, roots.protected); err != nil {
		return policy.ToolResult{}, err
	}
	cfg.RO, cfg.RW = nil, nil
	spec := sandbox.RunSpec{Args: args}
	if cfg.Backend == "bwrap" {
		spec.ExtraRO = []string{path}
		spec.DenyNet = true
	}
	if cfg.Backend == "none" {
		// The search executables receive fixed arguments and no writable mounts.
		cfg.Network = ""
	}
	cmd, err := sandbox.BuildCommand(ctx, cfg, spec)
	if err != nil {
		return policy.ToolResult{}, fail(policy.SandboxError, err.Error())
	}
	stdout, stderr, truncated, err := sandbox.RunCaptured(ctx, cmd, commandCaptureLimit)
	if err != nil {
		var exit *exec.ExitError
		if grep && errors.As(err, &exit) && exit.ExitCode() == 1 && len(stderr) == 0 && ctx.Err() == nil {
			return policy.ToolResult{Text: "No matches."}, nil
		}
		if grep && strings.Contains(string(stderr), "regex parse error") {
			return policy.ToolResult{}, fail(policy.InvalidArgs, strings.TrimSpace(string(stderr)))
		}
		return policy.ToolResult{}, processFailure(ctx, err, stderr, "File search")
	}
	if len(stdout) == 0 && len(stderr) == 0 {
		return policy.ToolResult{Text: "No matches."}, nil
	}
	return policy.ToolResult{Text: commandOutput(stdout, stderr, truncated)}, nil
}
