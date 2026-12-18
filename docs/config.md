# AgeAge v3 Configuration Reference

Each instance reads a single strict TOML file at:

```text
~/.config/ageage/<instance>/config.toml
```

Unknown keys are rejected at load time via `toml.MetaData.Undecoded()`. Run `ageage config check --instance <name>` to validate environment variables, mount paths, required host binaries (`bwrap`, `rg`, `fd`/`fdfind`), name collisions across skills/workflows/commands, and a live `bwrap` smoke test.

Online reloads (`!reload`, `ageage reload`, or `SIGHUP`) validate the candidate snapshot first; if validation fails, the previous snapshot keeps running untouched. Changes to Matrix identity, data directory, or socket paths require a daemon restart.

## Path Expansion

- `~` expands to the current user's home directory.
- `$DATA` expands to `~/.local/share/ageage/<instance>`.
- `$CONFIG` (`~/.config/ageage/<instance>`) is never mountable as a whole directory. `master.key`, `credentials.toml`, `ageage.db`, `daemon.sock`, and `.git/` subtrees are permanently excluded from ordinary file tools.

## `[llm]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `provider` | string | required | `"openai"` or `"gemini"`. |
| `base_url` | string | required | Provider API base URL. |
| `api_key` | string | required | Secret reference, e.g. `"env:AGEAGE_API_KEY"`. |
| `model` | string | required | Default model name. |
| `context_window` | int | required | Total model context window in tokens. |

## `[matrix]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `homeserver` | string | required | Matrix homeserver URL (no E2EE). |
| `user_id` | string | required | Bot Matrix user ID, e.g. `"@bot:example.org"`. |
| `access_token` | string | required | Secret reference, e.g. `"env:MATRIX_TOKEN"`. |
| `rooms` | string[] | required | Allowed room IDs (`"!room:server"`). Auto-join is disabled. |
| `admin_users` | string[] | required | Users allowed to run `!reload` and admin operations. |
| `approver_users` | string[] | `admin_users` | Users allowed to approve interactive `ask` requests (`y`/`n`/`a`). |
| `trigger_users` | string[] | `[]` | Users allowed to trigger runs. An empty list denies all triggers. |
| `observe_users` | string[] | `[]` | Users whose messages are recorded in `room_log` for ambient context without triggering runs or commands. |
| `progress_card` | string | `"details"` | `"details"` (collapsible `<details><summary>`), `"minimal"` (single-line status), or `"off"`. |

## `[tools]`

Declarative Nix-style tool pack lists.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `always` | string[] | `["fs", "bash", "web", "send_file", "memory"]` | Packs always mounted in `tools[]`. `open_pack` is always available. |
| `on_demand` | string[] | `["interact", "cron", "workflow", "delegate", "browser"]` | Packs loaded into a session via `open_pack(name)`. |

## `[sandbox]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `backend` | string | `"bwrap"` | `"bwrap"` (fail-closed) or `"none"` (explicit opt-out with `Setpgid` process-group kill). |
| `rw` | string[] | `[]` | Directories mounted read-write into the sandbox and writable by `fs` tools. |
| `ro` | string[] | `[]` | Directories mounted read-only into the sandbox and readable by `fs` tools. |
| `network` | string | `"deny"` | `"deny"` or `"allow"`. Applies to `bash` only; HTTP tools always enforce `network_policy` (blocking private, loopback, link-local, `0.0.0.0/8`, `240.0.0.0/4`, and `64:ff9b::/96`). |
| `system_ro` | string[] | `[]` | Extra read-only system paths appended after auto-detected host paths. |

### `bwrap` FHS and NixOS Behavior

- `--tmpfs $HOME` and `--tmpfs /tmp` are always mounted **before** any sub-path `--bind` or `--ro-bind` so user mounts are never shadowed.
- Host executable and library paths are auto-detected for both standard FHS layouts (`/usr`, `/lib*`, `/bin`, `/etc/ssl`, `/etc/resolv.conf`) and NixOS (`/nix/store`, `/run/current-system/sw`, `/etc/static`, `~/.nix-profile/bin`).
- `grep` (`rg`), `glob` (`fd`/`fdfind`), and document converters run read-only with `--unshare-net`.
- All subprocesses run with `--unshare-pid --die-with-parent` and a strict environment allowlist (never `os.Environ()`).

## `[[permissions]]`

Ordered policy rules evaluated after instance hard boundaries and parent/child authorization intersection.

```toml
[[permissions]]
match  = { tool = "file_*", path = "~/notes/**" }
action = "allow"

[[permissions]]
match  = { tool = "bash" }
action = "ask"
```

- `match`: object matching `tool` (glob) and optional scoped fields such as `path` (`doublestar/v4` glob).
- `action`: `"allow"`, `"ask"`, or `"deny"`.
- Built-in read-only tools default to `allow` inside configured mounts. External MCP tools default to `ask` unless `trusted = true` is set on the server.
- `open_pack` never expands authorization.

## `[memory]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `preload` | bool | `true` | When `true`, embeds `$DATA/MEMORY.md` verbatim in the session-start `messages[0]` prefix. Mid-session edits never rewrite `messages[0]`. When `false`, exposes `memory_read` for on-demand reads. |

Hard size caps are always enforced: `$DATA/MEMORY.md` <= 6 KB, session `context_md` <= 2,000 characters.

## `[multimodal]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `vision` | table | defaults | Centralized limits on images per turn, single image size, and total decoded bytes across `file_read`, `browser_screenshot`, and MCP `ImageContent`. |
| `converters` | map | `{}` | Optional document-to-text/image converter commands executed inside a read-only, network-isolated `bwrap` sandbox with a temporary writable output directory. |

## `[mcp]` (Optional)

Lazy-connected MCP servers loaded on first `open_pack(name)` and exposed under `mcp__<server>__<tool>`.

```toml
[mcp.servers.example]
command = "my-mcp-server"
args    = []
trusted = false   # default: false (all tools require approval unless trusted = true)
```

## `[browser]` (Optional)

Controls headless Chrome/Chromium automation via `go-rod/rod` over local CDP. Each session uses an isolated temporary profile, reuses `network_policy`, and shuts down automatically when idle.

## `[cron]` (Optional)

Configures the built-in scheduler (`robfig/cron/v3` 5-field expressions plus one-shot `at` / `after` persisted as absolute `next_run_at`).

- Missed runs replay at most once (latest due occurrence).
- Unattended cron runs deny interactive `ask` approvals and emit a notification instead.
- Cron-initiated runs are recursively denied from modifying or triggering cron jobs.

## `[limits]`

Guardrails enforced across the main loop, tool dispatcher, sub-agents, and storage:

- Per-run max iterations, total tokens, wall-clock duration, and identical-error loop cutoff.
- Sub-agent maximum delegation depth.
- Output truncation budgets: `file_read` 16–20 KB contiguous; `bash` / `web_fetch` / `grep` <= 8 KB inline with streaming archival to `$DATA/staged/`.
- `room_log` retention per room (default `10000` rows).
- Context compaction trigger at `context_window * 0.72` (Stage 1 prune first, Stage 2 4-slot summary only if still over threshold).
