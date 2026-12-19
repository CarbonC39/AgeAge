# AgeAge v3

A minimal, high-control, **Matrix-first personal assistant harness** built for native Linux.

- **Single binary** with clean-room architecture and single-writer SQLite (`WAL` + `foreign_keys=ON`).
- **One daemon per instance**, isolated via `systemd` user template units (`ageage@<instance>`).
- **Unified `ToolDispatcher`**: built-in tools, sub-agents, MCP servers, cron jobs, and Starlark workflows share the same permission ceiling, approval pipeline, and sandbox.
- **KV-cache-friendly prompt layout**: byte-stable static system prefix, append-only turn envelopes, and hysteresis two-stage context compaction.
- **Fail-closed `bwrap` sandbox** with automatic FHS and NixOS host path detection.

## Quick Start (`systemd` Multi-Instance)

1. **Install the binary and unit template**

   ```sh
   go build -o /usr/local/bin/ageage ./cmd/ageage
   install -Dm644 deploy/ageage@.service ~/.config/systemd/user/ageage@.service
   ```

2. **Initialize an instance**

   ```sh
   ageage init --minimal --instance personal
   ageage cred keygen --instance personal
   ```

3. **Configure secrets and settings**

   Edit `~/.config/ageage/personal/config.toml` (see [docs/config.md](docs/config.md)) and optional `~/.config/ageage/personal/env`, then validate. Use `ageage init --full` to start with the [full config example](config.example.toml) and [env.example](env.example) for secret references.

   ```sh
   ageage config check --instance personal
   ```

4. **Enable and start**

   ```sh
   systemctl --user daemon-reload
   systemctl --user enable --now ageage@personal
   ageage status --instance personal
   ```

Multiple isolated instances (for example `personal` and `work`) run side by side with separate config, data, SQLite databases, master keys, and runtime sockets:

```text
~/.config/ageage/<instance>/          # config.toml, credentials.toml, master.key
~/.local/share/ageage/<instance>/     # ageage.db, MEMORY.md, staged/, ext/
$XDG_RUNTIME_DIR/ageage/<instance>/   # daemon.sock, instance.lock
```

## Minimal `config.toml`

```toml
[llm]
provider       = "openai"
base_url       = "https://api.example.com/v1"
api_key        = "env:AGEAGE_API_KEY"
model          = "qwen4-35b"
context_window = 131072

[matrix]
homeserver     = "https://chat.example.org"
user_id        = "@bot:example.org"
access_token   = "env:MATRIX_TOKEN"
rooms          = ["!roomid:example.org"]
admin_users    = ["@me:example.org"]
trigger_users  = ["@me:example.org"]

[tools]
always    = ["fs", "bash", "web", "send_file", "memory"]
on_demand = ["interact", "cron", "workflow", "delegate", "browser"]

[sandbox]
backend = "bwrap"
rw      = ["~/notes", "$DATA/ext/skills", "$DATA/ext/workflows"]
ro      = ["~/projects/ref"]
network = "allow"
```

With `[tools.bash]`, the default `approval = "dangerous"` asks before flagged commands and runs other commands in the sandbox without prompting. Use `extra_dangerous` to flag additional commands. With `sandbox.backend = "none"`, set `approval = "always"`. [Bash approval settings](docs/config.md#toolsbash)

## Matrix `!` Commands

| Command | Description |
| --- | --- |
| `!help` | Show available commands and active skills/workflows |
| `!stop` / `!session abort` | Cancel the active run and pending approvals |
| `!sessions` / `!session [list\|new\|switch\|remove]` | Manage sessions for the current room or thread |
| `!clear` | Clear session history and todos, then advance the room-log watermark |
| `!summarize` | Trigger immediate Stage 2 context compaction |
| `!undo` | Undo the last turn |
| `!retry [text]` | Retry the last prompt (optionally with edited text) |
| `!cred list` | List configured credential names (never values) |
| `!<skill>` / `!<workflow> [args]` | Invoke an installed skill or workflow |
| `!!<text>` | Bypass trigger prefix / force-send message |
| `!reload` | Validate and reload config and extensions (`admin_users` only) |
| `!status` | Show room or thread activity, prompt cache usage, Matrix sync, disk usage, and recent error status |

## CLI Commands

All commands accept `--instance <name>` and talk to the running daemon over `$XDG_RUNTIME_DIR/ageage/<instance>/daemon.sock` (except `init`, `config check`, `cred keygen`, and `gc --offline`).

```text
ageage connect --instance <name>
ageage run --instance <name> "<prompt>"
ageage init [--minimal | --full] --instance <name>
ageage config check --instance <name>
ageage reload --instance <name>
ageage status --instance <name>
ageage gc [--offline] --instance <name>
ageage workflow check|run --instance <name> <file>
ageage cron list|add|remove|pause|resume|run --instance <name>
ageage cred keygen|list|add|set|remove --instance <name>
```

## Packs, Skills, and Workflows

- **Always-on packs** keep the default tool schema compact (`fs`, `bash`, `web`, `send_file`, `memory`, plus `open_pack` and `update_todos`).
- **On-demand packs** (`interact`, `cron`, `workflow`, `delegate`, `browser`, and optional MCP servers) stay out of `tools[]` until loaded with `open_pack(name)`.
- **Skills** live in `$DATA/ext/skills/*.md`. Opening a skill returns its markdown body in a tool result without modifying `tools[]` or invalidating the prompt cache.
- **Workflows** live in `$DATA/ext/workflows/*.star` and run inside Starlark with bounded host primitives (`tool`, `llm`, `notify`, `pmap`, `attempt`, `retry`).
- Edits to `$DATA/ext/` (`SOUL.md`, `AGENT.md`, `skills/*.md`, `workflows/*.star`) or `config.toml` take effect only after an explicit `!reload`, `ageage reload`, or `SIGHUP`.

## Host Dependencies

Host binaries are probed only when their corresponding module is enabled:

- `bwrap` with user systemd and delegated cgroup v2 memory/pids controllers. Install `socat` for `network = "allow"`. See [sandbox requirements](docs/config.md#bwrap-fhs-and-nixos-behavior).
- `rg` and `fd` (or `fdfind`) (required when `fs` search tools are enabled)

## Development & Tests

```sh
gofmt -w .
go test -race ./...
```

## License

See [LICENSE](LICENSE).
