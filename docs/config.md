# AgeAge v3 Configuration Reference

Each instance reads a single strict TOML file at:

```text
~/.config/ageage/<instance>/config.toml
```

Unknown keys are rejected at load time via `toml.MetaData.Undecoded()`. Run `ageage config check --instance <name>` to validate environment variables, mount paths, required host binaries (`bwrap`, `rg`, `fd`/`fdfind`), name collisions across skills/workflows/commands, and a live `bwrap` smoke test.

Online reloads (`!reload`, `ageage reload`, or `SIGHUP`) validate the candidate snapshot first; if validation fails, the previous snapshot keeps running untouched. Changes to Matrix identity (`homeserver`, `user_id`, `access_token`) require a daemon restart.

## Path Expansion

- `~` expands to the current user's home directory.
- `$DATA` expands to `~/.local/share/ageage/<instance>`.
- `$CONFIG` (`~/.config/ageage/<instance>`) is never mountable as a whole directory (an explicit single-file `$CONFIG/config.toml` entry is allowed).
- File tools protect the instance’s `$CONFIG/master.key`, `$CONFIG/credentials.toml`, `$DATA/ageage.db` and its SQLite sidecars, `$DATA/staged/`, `$DATA/MEMORY.md`, and the runtime directory containing `instance.lock` and `daemon.sock`. Unrelated files with the same names remain accessible within their grants. The `.git` path component is reserved everywhere.

## `[llm]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `provider` | string | `"openai"` | `"openai"` or `"gemini"`. |
| `base_url` | string | required | Provider API base URL. |
| `api_key` | string | required | Secret reference, e.g. `"env:AGEAGE_API_KEY"`. |
| `model` | string | required | Default model name. |
| `context_window` | int | required | Total model context window in tokens. |
| `temperature` | float | `0` | Optional sampling temperature. |
| `max_tokens` | int | `0` | Optional max completion tokens per request. |
| `summary_model` | string | `model` | Optional model used for Stage 2 compaction. |
| `[llm.tiers.<name>]` | table | `{}` | Optional named model overrides (`provider`, `base_url`, `api_key`, `model`, `context_window`, `temperature`, `max_tokens`) used by workflows. |

## `[matrix]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `homeserver` | string | required | Matrix homeserver URL (no E2EE). |
| `user_id` | string | required | Bot Matrix user ID, e.g. `"@bot:example.org"`. |
| `access_token` | string | required | Secret reference, e.g. `"env:MATRIX_TOKEN"`. |
| `rooms` | string[] | required | Allowed room IDs (`"!room:server"`). |
| `admin_users` | string[] | required | Users allowed to run `!reload` and admin operations. |
| `approver_users` | string[] | `admin_users` | Users allowed to approve interactive `ask` requests (`y`/`n`/`a`). |
| `trigger_users` | string[] | `[]` | Users allowed to trigger runs. An empty list denies all triggers. |
| `observe_users` | string[] | `[]` | Users whose messages are recorded in `room_log` for ambient context without triggering runs or commands. |
| `auto_join` | bool | `false` | Accept unencrypted room invitations from `admin_users` and `trigger_users`. Invitations from other users are declined even when auto-join is disabled. |
| `progress_card` | string | `"details"` | `"details"` (collapsible `<details><summary>`), `"minimal"` (single-line status), or `"off"`. |

## `[tools]`

Declarative tool pack lists (`ageage init --minimal` populates the standard starter sets).

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `deny_network` | bool | `false` | Block tools classified as network operations and cross-domain sends (including Matrix file uploads). Local file output remains available. This does not disable the Matrix or LLM clients. |
| `always` | string[] | `[]` | Packs always mounted in `tools[]` (e.g. `["fs", "bash", "web", "send_file", "memory"]`). `open_pack` is always available. |
| `on_demand` | string[] | `[]` | Packs loaded into a session via `open_pack(name)` (e.g. `["interact", "cron", "workflow", "delegate", "browser"]`). |
| `max_open_packs` | int | `2` | Maximum concurrently open on-demand/MCP packs per session. |

## `[sandbox]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `backend` | string | `"bwrap"` | `"bwrap"` (fail-closed) or `"none"` (explicit opt-out with `Setpgid` process-group kill; requires `network = "allow"`). |
| `rw` | string[] | `[]` | Directories mounted read-write into the sandbox and writable by `fs` tools. |
| `ro` | string[] | `[]` | Directories mounted read-only into the sandbox and readable by `fs` tools. |
| `network` | string | `"deny"` | `"deny"` or `"allow"`. Applies to `bash` only. With `bwrap`, `allow` provides a proxy for public HTTP on port 80 and CONNECT on port 443. Direct connections stay isolated. HTTP tools always enforce `netpolicy` (blocking private, loopback, link-local, and special-use IPv4/IPv6 ranges). |
| `system_ro` | string[] | `[]` | Extra read-only system paths appended after auto-detected host paths. |

### `bwrap` FHS and NixOS Behavior

- `--tmpfs $HOME` and `--tmpfs /tmp` are always mounted **before** any sub-path `--bind` or `--ro-bind` so user mounts are never shadowed.
- Each command requires a user systemd manager, `systemd-run` with `--expand-environment=no`, cgroup v2 memory and pids controllers, and bubblewrap with `--disable-userns` and `--size`. Startup checks the effective limits for the whole command tree (512 MiB, no swap, 128 tasks). The private home and `/tmp` have 64 MiB and 128 MiB limits respectively.
- Every command has an isolated network namespace. With `network = "allow"`, install `socat` for the in-sandbox relay. Proxy-aware clients use `http_proxy` and `https_proxy`. The proxy rejects private and local interface addresses after DNS resolution. CONNECT payloads are opaque. Raw TCP, UDP, and SSH clients have no direct egress. Keep host Unix sockets out of mounted directories.
- Mount a standalone repository at its root for read-only `git status`, `diff`, and `log`. The index, refs and object history are visible to commands. Local Git configuration, logs and hooks are hidden. Linked worktrees with a `.git` file are rejected. This filtering covers mount roots only, so do not mount a parent containing sensitive nested repositories.
- Host executable and library paths are auto-detected for FHS (`/usr`, `/lib*`, `/bin`, `/sbin`, `/etc/ssl`, `/etc/ld.so.cache`, `/etc/alternatives`, `/etc/resolv.conf`) and NixOS (`/nix/store`, `/run/current-system/sw`, `/etc/static`, `~/.nix-profile`).
- `grep` (`rg`), `glob` (`fd`/`fdfind`), and document converters run read-only with `--unshare-net`.
- All subprocesses run with `--unshare-pid --unshare-ipc --unshare-uts --new-session --die-with-parent` and a strict environment allowlist (never `os.Environ()`).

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

- `match`: optional fields `tool` (glob), `risk` (`"low" | "medium" | "high"`), `read_only` (bool), `path` (`doublestar/v4` glob), `command` (whole command, with `*` and `?` wildcards for `ask` and `deny`).
- Bash auto-approval requires `tool = "bash"` and an exact, nonempty `command`, e.g. `match = { tool = "bash", command = "git status" }`. Broader allow rules are skipped for Bash. Shell expansion, working directory, and repository settings still affect an exact command. Restrict `path` to a trusted working directory or keep interactive approval.
- `action`: `"allow"`, `"ask"`, or `"deny"`.
- Built-in read-only tools and `memory_write` default to `allow` inside hard boundaries. External MCP tools default to `ask` unless `trusted = true` is set on the server.
- `open_pack` never expands authorization.

## `[memory]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `preload` | bool | `true` | Embeds `$DATA/MEMORY.md` in the session-start `messages[0]` prefix. `memory_read` remains available for live reads after mid-session edits. |
| `max_bytes` | int | `6144` | Hard byte cap for `$DATA/MEMORY.md` (max 6144). |
| `context_max_chars` | int | `2000` | Hard character cap for session `context_md` (max 2000). |

## `[storage]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `staged_max_bytes` | int64 | `536870912` | Byte quota for `$DATA/staged/` (512 MiB). |
| `staged_ttl_days` | int | `30` | Expiration window for staged uploads. |
| `room_log_max_per_room` | int | `10000` | Maximum `room_log` rows retained per Matrix room. |

## `[web_search]` & `[web_fetch]`

- `[web_search]`: `backend` (`"brave" | "tavily" | "searxng" | "duckduckgo"`), `base_url` / `searxng_url`, `api_key` / `brave_api_key` / `tavily_api_key`, `max_results`, `allowed_domains`, `blocked_domains`, `timeout_sec`.
- `[web_fetch]`: `allowed_domains`, `timeout_sec`, `max_bytes`, `max_characters`.

## `[multimodal]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `vision` | bool | `false` | Enables image inspection across `file_read`, `browser_screenshot`, and MCP `ImageContent` under runtime vision guard limits. |
| `max_attachment_bytes` | int64 | `10485760` | Maximum single attachment size (10 MiB). |
| `max_turn_attachment_bytes` | int64 | `41943040` | Maximum combined decoded attachment bytes per turn (40 MiB). |
| `[multimodal.converters.<name>]` | table | `{}` | Converter command (`extensions`, `command`, `args`, `timeout_sec`) run inside read-only, network-isolated `bwrap` with a temp output dir. |

## `[mcp]` (Optional)

Lazy-connected MCP servers loaded on first `open_pack(name)` and exposed under `mcp__<server>__<tool>`.

```toml
[mcp.servers.example]
command     = "my-mcp-server"
args        = []
env         = { API_TOKEN = "cred:example_token" }
trusted     = false   # default: false (all tools require approval unless trusted = true)
timeout_sec = 30
```

## `[browser]` (Optional)

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `binary` | string | `""` | Optional Chrome/Chromium executable path. |
| `headless` | bool | `true` | Run Chromium headless over local CDP. |
| `timeout_sec` | int | `30` | Per-action timeout in seconds. |
| `idle_timeout_sec` | int | `300` | Idle shutdown TTL in seconds. |
| `allowed_domains` | string[] | `[]` | Optional domain allowlist enforced on top of `netpolicy`. |

## `[cron]` (Optional)

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `catch_up` | bool | `false` | When `true`, replays at most one missed due occurrence on startup. |
| `timeout_sec` | int | `300` | Execution timeout per scheduled run. |
| `max_output` | int | `4096` | Max bytes recorded in run summary. |

Unattended cron runs auto-deny `ask` rules and cannot recursively modify or trigger cron jobs.

## `[limits]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `max_iterations` | int | `25` | Max LLM loop iterations per run. |
| `max_run_tokens` | int | `0` | Optional total token cap per run (`0` = default runtime cap). |
| `run_timeout_sec` | int | `300` | Max wall-clock seconds per run. |
| `max_delegate_depth` | int | `2` | Maximum sub-agent delegation nesting depth. |
