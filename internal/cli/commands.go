package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"ageage/internal/app"
	"ageage/internal/creds"
	"ageage/internal/ctl"
	"ageage/internal/workflow"

	"github.com/spf13/cobra"
)

func (o *options) workflow() *cobra.Command {
	group := &cobra.Command{Use: "workflow", Short: "Check and run Starlark workflows"}
	group.AddCommand(&cobra.Command{Use: "check <file>", Short: "Check workflow syntax and tool names", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			findings := workflow.CheckFile(args[0], app.KnownTools())
			if o.json {
				if findings == nil {
					findings = []workflow.CheckError{}
				}
				if err := printJSON(cmd, findings); err != nil {
					return err
				}
			}
			if len(findings) == 0 {
				if o.json {
					return nil
				}
				return printLine(cmd, "Workflow is valid.")
			}
			if o.json {
				return errors.New("workflow check failed")
			}
			var issues []error
			for _, finding := range findings {
				issues = append(issues, finding)
			}
			return errors.Join(issues...)
		}})
	var request ctl.RunRequest
	var timeout string
	run := &cobra.Command{Use: "run <file>", Short: "Run an installed or local workflow through the daemon", Args: cobra.ExactArgs(1),
		RunE: o.control(func(cmd *cobra.Command, args []string, client *ctl.Client) error {
			req := request
			req.Workflow = filepath.Base(args[0])
			paths, err := o.paths()
			if err != nil {
				return err
			}
			abs, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}
			installed := filepath.Join(paths.ExtDir(), "workflows", req.Workflow)
			if abs != installed {
				file, err := os.Open(abs)
				if err == nil {
					defer file.Close()
					info, err := file.Stat()
					if err != nil || !info.Mode().IsRegular() {
						return errors.New("workflow must be a regular file")
					}
					source, err := io.ReadAll(io.LimitReader(file, (512<<10)+1))
					if err != nil {
						return err
					}
					if len(source) > 512<<10 {
						return errors.New("local workflow exceeds 512 KiB")
					}
					text := string(source)
					req.WorkflowSource = &text
				} else if !errors.Is(err, os.ErrNotExist) || args[0] != req.Workflow {
					return err
				}
			}
			return o.executeRun(cmd, client, req, timeout, "")
		})}
	run.Flags().StringVar(&request.Args, "args", "", "Input passed to the workflow")
	run.Flags().StringVar(&request.RoomID, "room", "", "Room for the workflow scope")
	run.Flags().StringVar(&request.ThreadID, "thread", "", "Thread for the workflow scope")
	run.Flags().StringVar(&timeout, "timeout", "", "Maximum run time in seconds or as a duration")
	group.AddCommand(run)
	return group
}

func (o *options) cron() *cobra.Command {
	group := &cobra.Command{Use: "cron", Short: "Manage scheduled jobs"}
	group.AddCommand(&cobra.Command{Use: "list", Short: "List scheduled jobs", Args: cobra.NoArgs,
		RunE: o.control(func(cmd *cobra.Command, _ []string, client *ctl.Client) error {
			var result struct {
				Jobs []map[string]any `json:"jobs"`
			}
			if err := client.ListCron(cmd.Context(), ctl.CronListOptions{IncludePaused: true, LimitRuns: 1}, &result); err != nil {
				return err
			}
			if o.json {
				return printJSON(cmd, result)
			}
			if len(result.Jobs) == 0 {
				return printLine(cmd, "No scheduled jobs.")
			}
			for _, job := range result.Jobs {
				state := "enabled"
				if job["paused"] == true {
					state = "paused"
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n", job["id"], job["name"], state); err != nil {
					return err
				}
			}
			return nil
		})})

	var request ctl.CronUpsertRequest
	var task, workflowName, args, key string
	add := &cobra.Command{Use: "add", Short: "Create or update a scheduled task or workflow", Args: cobra.NoArgs,
		RunE: o.control(func(cmd *cobra.Command, _ []string, client *ctl.Client) error {
			req := request
			switch {
			case task != "" && workflowName == "":
				req.TargetType, req.Target = "task", task
			case task == "" && workflowName != "":
				req.TargetType, req.Target = "workflow", workflowName
			default:
				return errors.New("specify exactly one of --task or --workflow")
			}
			if args != "" && (json.Unmarshal([]byte(args), &req.Args) != nil || req.Args == nil) {
				return errors.New("--args must be a JSON object")
			}
			var result map[string]any
			if err := client.UpsertCron(cmd.Context(), req, key, &result); err != nil {
				return err
			}
			if o.json {
				return printJSON(cmd, result)
			}
			return printLine(cmd, fmt.Sprintf("Saved job %s (%s)", result["name"], result["id"]))
		})}
	flags := add.Flags()
	flags.StringVar(&request.Name, "name", "", "Job name")
	flags.StringVar(&request.ID, "id", "", "Update an existing job ID")
	flags.StringVar(&request.Schedule, "schedule", "", "Five-field cron expression")
	flags.StringVar(&request.At, "at", "", "One-shot timestamp in RFC3339 format")
	flags.StringVar(&request.After, "after", "", "One-shot delay, such as 30m")
	flags.StringVar(&request.Timezone, "timezone", "UTC", "Schedule time zone")
	flags.StringVar(&task, "task", "", "Prompt to run on schedule")
	flags.StringVar(&workflowName, "workflow", "", "Installed workflow to run on schedule")
	flags.StringVar(&args, "args", "", "Workflow arguments as a JSON object")
	flags.StringVar(&request.RoomID, "room", "", "Destination room")
	flags.StringVar(&request.ThreadID, "thread", "", "Destination thread")
	flags.StringVar(&request.OwnerID, "owner", "", "Job owner")
	flags.StringVar(&key, "idempotency-key", "", "Reuse the result of an identical request")
	group.AddCommand(add)

	for _, item := range []struct{ name, help string }{
		{"remove", "Remove a scheduled job"}, {"pause", "Pause a scheduled job"},
		{"resume", "Resume a scheduled job"}, {"run", "Trigger a scheduled job immediately"},
	} {
		var wait bool
		var runKey string
		cmd := &cobra.Command{Use: item.name + " <id>", Short: item.help, Args: cobra.ExactArgs(1),
			RunE: o.control(func(cmd *cobra.Command, args []string, client *ctl.Client) error {
				id := args[0]
				var result map[string]any
				var err error
				switch item.name {
				case "remove":
					err = client.DeleteCron(cmd.Context(), id)
					result = map[string]any{"id": id, "deleted": true}
				case "pause":
					err = client.PauseCron(cmd.Context(), id, &result)
				case "resume":
					err = client.ResumeCron(cmd.Context(), id, &result)
				case "run":
					err = client.RunCron(cmd.Context(), id, ctl.CronRunRequest{Wait: wait}, runKey, &result)
				}
				if err != nil {
					return err
				}
				if item.name == "run" && wait && (result["status"] == "failed" || result["status"] == "interrupted") {
					return errors.Join(printJSON(cmd, result), fmt.Errorf("cron job %s %s", id, result["status"]))
				}
				if o.json || item.name == "run" {
					return printJSON(cmd, result)
				}
				if item.name == "remove" {
					return printLine(cmd, fmt.Sprintf("Removed job %s", id))
				}
				return printLine(cmd, fmt.Sprintf("Updated job %s", id))
			})}
		if item.name == "run" {
			cmd.Flags().BoolVar(&wait, "wait", false, "Wait for the run to finish")
			cmd.Flags().StringVar(&runKey, "idempotency-key", "", "Reuse the result of an identical request")
		}
		group.AddCommand(cmd)
	}
	return group
}

func (o *options) cred() *cobra.Command {
	group := &cobra.Command{Use: "cred", Short: "Manage the instance credential vault"}
	group.AddCommand(&cobra.Command{Use: "keygen", Short: "Create or verify the instance master key", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := o.paths()
			if err != nil {
				return err
			}
			key, err := creds.EnsureKey(paths.MasterKeyFile(), paths.CredentialsFile())
			clear(key)
			if err != nil {
				return err
			}
			if o.json {
				return printJSON(cmd, map[string]any{"path": paths.MasterKeyFile()})
			}
			return printLine(cmd, "Master key is ready at "+paths.MasterKeyFile())
		}})
	group.AddCommand(&cobra.Command{Use: "list", Short: "List credential names and metadata", Args: cobra.NoArgs,
		RunE: o.control(func(cmd *cobra.Command, _ []string, client *ctl.Client) error {
			list, err := client.ListCredentials(cmd.Context())
			if err != nil {
				return err
			}
			if o.json {
				return printJSON(cmd, map[string]any{"credentials": list})
			}
			if len(list) == 0 {
				return printLine(cmd, "No credentials configured.")
			}
			for _, entry := range list {
				if err := printLine(cmd, entry.Name); err != nil {
					return err
				}
			}
			return nil
		})})
	var stdin bool
	var env, value string
	set := &cobra.Command{Use: "set <name>", Aliases: []string{"add"}, Short: "Write an encrypted credential", Args: cobra.ExactArgs(1),
		RunE: o.control(func(cmd *cobra.Command, args []string, client *ctl.Client) error {
			sources := 0
			for _, enabled := range []bool{stdin, cmd.Flags().Changed("env"), cmd.Flags().Changed("value")} {
				if enabled {
					sources++
				}
			}
			if sources != 1 {
				return errors.New("specify exactly one of --stdin, --env, or --value")
			}
			secret := value
			switch {
			case stdin:
				data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), (256<<10)+1))
				if err != nil {
					return errors.New("could not read the credential from stdin")
				}
				secret = strings.TrimRight(string(data), "\r\n")
				clear(data)
			case cmd.Flags().Changed("env"):
				secret = os.Getenv(env)
			}
			if secret == "" || len(secret) > 256<<10 {
				return errors.New("credential value must be nonempty and at most 256 KiB")
			}
			meta, err := client.SetCredential(cmd.Context(), ctl.CredentialRequest{Name: args[0], Value: secret})
			if err != nil {
				return err
			}
			if o.json {
				return printJSON(cmd, meta)
			}
			return printLine(cmd, "Saved credential "+meta.Name)
		})}
	set.Flags().BoolVar(&stdin, "stdin", false, "Read the value from standard input")
	set.Flags().StringVar(&env, "env", "", "Read the value from an environment variable")
	set.Flags().StringVar(&value, "value", "", "Use the value from the command line")
	group.AddCommand(set)
	group.AddCommand(&cobra.Command{Use: "remove <name>", Short: "Delete a credential", Args: cobra.ExactArgs(1),
		RunE: o.control(func(cmd *cobra.Command, args []string, client *ctl.Client) error {
			if err := client.DeleteCredential(cmd.Context(), args[0]); err != nil {
				return err
			}
			if o.json {
				return printJSON(cmd, map[string]any{"name": args[0], "deleted": true})
			}
			return printLine(cmd, "Removed credential "+args[0])
		})})
	return group
}
