// Package cli implements the headless AgeAge command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"ageage/internal/app"
	"ageage/internal/config"
	"ageage/internal/ctl"
	"ageage/internal/store"

	"github.com/spf13/cobra"
)

type options struct {
	instance, configDir, dataDir, runtimeDir string
	json                                     bool
}

func Execute() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return NewRootCmd().ExecuteContext(ctx)
}

func NewRootCmd() *cobra.Command {
	instance := os.Getenv("AGEAGE_INSTANCE")
	if instance == "" {
		instance = "default"
	}
	opts := &options{instance: instance}
	root := &cobra.Command{Use: "ageage", Short: "Run and control an AgeAge assistant instance",
		Version: app.Version, SilenceUsage: true, SilenceErrors: true, Args: cobra.NoArgs}
	flags := root.PersistentFlags()
	flags.StringVar(&opts.instance, "instance", instance, "Instance name")
	flags.StringVar(&opts.configDir, "config-dir", "", "Instance configuration directory")
	flags.StringVar(&opts.dataDir, "data-dir", "", "Instance data directory")
	flags.StringVar(&opts.runtimeDir, "runtime-dir", "", "Instance runtime directory")
	flags.BoolVar(&opts.json, "json", false, "Print JSON output")
	root.AddCommand(opts.connect(), opts.initCommand(), opts.configCommand(), opts.run(), opts.status(), opts.reload(),
		opts.gc(), opts.workflow(), opts.cron(), opts.cred())
	return root
}

func (o *options) paths() (config.InstancePaths, error) {
	return config.ResolvePaths(o.instance, o.configDir, o.dataDir, o.runtimeDir)
}

func (o *options) control(fn func(*cobra.Command, []string, *ctl.Client) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		paths, err := o.paths()
		if err != nil {
			return err
		}
		client := ctl.NewClient(paths.SocketPath())
		defer client.Close()
		return fn(cmd, args, client)
	}
}

func printJSON(cmd *cobra.Command, value any) error {
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func printLine(cmd *cobra.Command, text string) error {
	_, err := fmt.Fprintln(cmd.OutOrStdout(), text)
	return err
}

func (o *options) connect() *cobra.Command {
	return &cobra.Command{Use: "connect", Short: "Run the instance daemon in the foreground", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := o.paths()
			if err != nil {
				return err
			}
			return app.RunDaemon(cmd.Context(), app.Options{Paths: paths})
		}}
}

func (o *options) initCommand() *cobra.Command {
	var force, full bool
	cmd := &cobra.Command{Use: "init", Short: "Initialize the instance directories and configuration", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := o.paths()
			if err != nil {
				return err
			}
			if err := paths.EnsureDirectories(); err != nil {
				return err
			}
			for _, dir := range []string{filepath.Join(paths.ExtDir(), "skills"), filepath.Join(paths.ExtDir(), "workflows"), paths.StagedDir()} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					return err
				}
			}
			template := config.MinimalConfigTemplate()
			if full {
				template = config.FullConfigTemplate()
			}
			if err := writePrivate(paths.ConfigFile(), template, force); err != nil {
				return err
			}
			if err := writePrivate(paths.MemoryFile(), "", false); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			for name, text := range map[string]string{
				"SOUL.md":  config.DefaultSoulTemplate(),
				"AGENT.md": config.DefaultAgentTemplate(),
			} {
				if err := writePrivate(filepath.Join(paths.ExtDir(), name), text, false); err != nil && !errors.Is(err, os.ErrExist) {
					return err
				}
			}
			if o.json {
				return printJSON(cmd, map[string]any{"config_path": paths.ConfigFile(), "data_dir": paths.DataDir})
			}
			return printLine(cmd, "Initialized "+paths.ConfigFile())
		}}
	cmd.Flags().Bool("minimal", false, "Use the minimal configuration template (default)")
	cmd.Flags().BoolVar(&full, "full", false, "Use the full example configuration template")
	cmd.MarkFlagsMutuallyExclusive("minimal", "full")
	cmd.Flags().BoolVar(&force, "force", false, "Replace an existing configuration file")
	return cmd
}

func writePrivate(path, text string, replace bool) error {
	if !replace {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, err = file.WriteString(text)
		err = errors.Join(err, file.Close())
		if err != nil {
			err = errors.Join(err, os.Remove(path))
		}
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".ageage-init-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(text)
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (o *options) configCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "config", Short: "Validate instance configuration"}
	cmd.AddCommand(&cobra.Command{Use: "check", Short: "Check configuration, extensions, and host dependencies", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := o.paths()
			if err != nil {
				return err
			}
			if err := app.CheckConfig(cmd.Context(), paths); err != nil {
				return err
			}
			if o.json {
				return printJSON(cmd, map[string]bool{"ok": true})
			}
			return printLine(cmd, "Configuration is valid.")
		}})
	return cmd
}

func (o *options) status() *cobra.Command {
	return &cobra.Command{Use: "status", Short: "Show instance health and activity", Args: cobra.NoArgs,
		RunE: o.control(func(cmd *cobra.Command, _ []string, client *ctl.Client) error {
			var result app.StatusResult
			if err := client.Status(cmd.Context(), &result); err != nil {
				return err
			}
			if o.json {
				return printJSON(cmd, result)
			}
			state := "running"
			if result.Draining {
				state = "draining"
			}
			matrix := "disabled"
			if result.Matrix.Enabled {
				matrix = "waiting for sync"
				if result.Matrix.Connected {
					matrix = "connected"
				}
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(),
				"AgeAge %s (%s) is %s, PID %d\nUptime %s, configuration version %d\nModel %s, prompt tokens %d, cache hit ratio %.1f%%\nMatrix %s\nActive runs %d, pending approvals %d, cron jobs %d enabled\nStaged files %d, %d bytes\n",
				result.Version, result.Instance, state, result.PID, time.Duration(result.UptimeSeconds)*time.Second, result.Config.Version,
				result.LLM.Model, result.LLM.LastPromptTokens, 100*result.LLM.CacheHitRatio, matrix, result.Runtime.ActiveRuns,
				result.Runtime.PendingApprovals, result.Cron.EnabledJobs, result.Storage.StagedFiles, result.Storage.StagedBytes); err != nil {
				return err
			}
			if result.Config.RestartRequired {
				if err := printLine(cmd, "Restart required for "+strings.Join(result.Config.RestartFields, ", ")); err != nil {
					return err
				}
			}
			if result.RecentError != nil {
				return printLine(cmd, "Recent error from "+result.RecentError.Component+" - "+result.RecentError.Message)
			}
			return nil
		})}
}

func (o *options) reload() *cobra.Command {
	var request ctl.ReloadRequest
	cmd := &cobra.Command{Use: "reload", Short: "Validate and reload the running instance", Args: cobra.NoArgs,
		RunE: o.control(func(cmd *cobra.Command, _ []string, client *ctl.Client) error {
			var result app.ReloadResult
			if err := client.Reload(cmd.Context(), request, &result); err != nil {
				var api *ctl.APIError
				if errors.As(err, &api) && api.Details["reason"] != nil {
					return fmt.Errorf("%w %s", err, api.Details["reason"])
				}
				return err
			}
			if o.json {
				return printJSON(cmd, result)
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Loaded configuration version %d\nApplied immediately: %s\nApplied on new sessions: %s\n",
				result.ConfigVersion, strings.Join(result.AppliedImmediately, ", "), strings.Join(result.AppliedNextSession, ", ")); err != nil {
				return err
			}
			if result.RestartRequired {
				return printLine(cmd, "Restart required for "+strings.Join(result.RestartFields, ", "))
			}
			return nil
		})}
	cmd.Flags().BoolVar(&request.Force, "force", false, "Repeat the live sandbox probe even when sandbox settings are unchanged")
	return cmd
}

func (o *options) gc() *cobra.Command {
	var offline bool
	var request ctl.GCRequest
	cmd := &cobra.Command{Use: "gc", Short: "Collect unreferenced staged files and prune room history", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := o.paths()
			if err != nil {
				return err
			}
			var result app.GCResult
			if offline {
				result, err = offlineGC(cmd.Context(), paths, request)
			} else {
				client := ctl.NewClient(paths.SocketPath())
				defer client.Close()
				err = client.GC(cmd.Context(), request, &result)
			}
			if err != nil {
				return err
			}
			if o.json {
				return printJSON(cmd, result)
			}
			format := "Removed %d files and reclaimed %d bytes of staged data.\n"
			if result.DryRun {
				format = "Would remove %d files and reclaim %d bytes of staged data.\n"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), format, result.DeletedFiles, result.ReclaimedBytes)
			return err
		}}
	cmd.Flags().BoolVar(&offline, "offline", false, "Run GC directly while the daemon is stopped")
	cmd.Flags().BoolVar(&request.DryRun, "dry-run", false, "Report what would be removed")
	cmd.Flags().StringVar(&request.MaxAge, "max-age", "", "Reclaim unreferenced files older than this duration, such as 72h")
	return cmd
}

func offlineGC(ctx context.Context, paths config.InstancePaths, request ctl.GCRequest) (result app.GCResult, err error) {
	lock, err := ctl.AcquireInstanceLock(paths.LockPath())
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	cfg, err := config.Load(paths)
	if err != nil {
		return result, err
	}
	open := store.Open
	if request.DryRun {
		open = store.OpenGCPreview
	}
	db, err := open(paths.DBFile(), paths.StagedDir())
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	return app.RunGC(ctx, db, cfg.Storage, request)
}

func timeoutSeconds(value string) (*int, error) {
	if value == "" {
		return nil, nil
	}
	seconds, err := strconv.Atoi(value)
	if err != nil {
		duration, err := time.ParseDuration(value)
		if err != nil || duration <= 0 || duration > 10*time.Minute {
			return nil, errors.New("timeout must be between 1 and 600 seconds")
		}
		seconds = int((duration + time.Second - 1) / time.Second)
	}
	if seconds < 1 || seconds > 600 {
		return nil, errors.New("timeout must be between 1 and 600 seconds")
	}
	return &seconds, nil
}

func (o *options) executeRun(cmd *cobra.Command, client *ctl.Client, request ctl.RunRequest, timeout, key string) error {
	var err error
	request.TimeoutSeconds, err = timeoutSeconds(timeout)
	if err != nil {
		return err
	}
	var result app.RunResult
	if err := client.Run(cmd.Context(), request, key, &result); err != nil {
		return err
	}
	var runErr error
	if result.Status == "failed" {
		runErr = fmt.Errorf("run failed (%s)", result.StopReason)
		if result.Error != nil {
			runErr = fmt.Errorf("%w: %s (retryable=%t)", runErr, result.Error.Message, result.Error.Retryable)
		}
	}
	if o.json {
		return errors.Join(printJSON(cmd, result), runErr)
	}
	for _, note := range result.Notifications {
		if err := printLine(cmd, note); err != nil {
			return err
		}
	}
	if result.Reply != "" {
		if err := printLine(cmd, result.Reply); err != nil {
			return err
		}
	}
	for _, file := range result.OutboundFiles {
		if err := printLine(cmd, file.Path); err != nil {
			return err
		}
	}
	return runErr
}

func (o *options) run() *cobra.Command {
	var request ctl.RunRequest
	var files []string
	var timeout, key string
	cmd := &cobra.Command{Use: "run <prompt>", Short: "Submit a non-interactive prompt to the running daemon",
		Args: cobra.ExactArgs(1), RunE: o.control(func(cmd *cobra.Command, args []string, client *ctl.Client) error {
			run := request
			run.Prompt = args[0]
			for _, path := range files {
				if !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, "$DATA/") {
					var err error
					path, err = filepath.Abs(path)
					if err != nil {
						return err
					}
				}
				run.Attachments = append(run.Attachments, ctl.RunAttachment{Path: path})
			}
			return o.executeRun(cmd, client, run, timeout, key)
		})}
	cmd.Flags().StringVar(&request.RoomID, "room", "", "Room for the conversation scope")
	cmd.Flags().StringVar(&request.ThreadID, "thread", "", "Thread for the conversation scope")
	cmd.Flags().StringVar(&request.SessionID, "session", "", "Continue an existing session")
	cmd.Flags().StringArrayVar(&files, "file", nil, "Attach a local file (repeatable)")
	cmd.Flags().StringVar(&timeout, "timeout", "", "Maximum run time in seconds or as a duration")
	cmd.Flags().StringVar(&key, "idempotency-key", "", "Reuse the result of an identical request")
	return cmd
}
