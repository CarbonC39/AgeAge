# AgeAge v3 Configuration Reference

Each instance reads a single strict TOML file at:

```text
~/.config/ageage/<instance>/config.toml
```

Run `ageage init --full` to write the [full example](../config.example.toml). The root example links to the canonical file embedded by the config package. [env.example](../env.example) lists environment variables for the sample secret references. Secret fields accept `env:NAME` and `cred:name`.

Unknown keys are rejected at load time via `toml.MetaData.Undecoded()`. Run `ageage config check --instance <name>` to validate environment variables, mount paths, required host binaries (`bwrap`, `rg`, `fd`/`fdfind`), name collisions across skills/workflows/commands, and a live `bwrap` smoke test.

Online reloads (`!reload`, `ageage reload`, or `SIGHUP`) validate the candidate snapshot first; if validation fails, the previous snapshot keeps running untouched. Changes to Matrix identity (`homeserver`, `user_id`, `access_token`) require a daemon restart.

## Path Expansion

- `~` expands to the current user's home directory.
- `$DATA` expands to `~/.local/share/ageage/<instance>`.
- `$CONFIG` (`~/.config/ageage/<instance>`) is never mountable as a whole directory (an explicit single-file `$CONFIG/config.toml` entry is allowed).
- File tools protect the instance’s `$CONFIG/master.key`, `$CONFIG/credentials.toml`, `$DATA/ageage.db` and its SQLite sidecars, `$DATA/staged/`, `$DATA/MEMORY.md`, and the runtime directory containing `instance.lock` and `daemon.sock`. Unrelated files with the same names remain accessible within their grants. The `.git` path component is reserved everywhere.

## `[agent]`

Optional assistant identity settings.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `name` | string | `""` | Preferred assistant name. Injected into the system prompt only when `SOUL.md` is empty, and displayed as the title in `!status` (falls back to `"AgeAge"` when empty). Must not contain control characters. |
| `aliases` | string[] | `[]` | Alternate names for the assistant. Trimmed, deduplicated case-insensitively (preserving order), and rejected if empty or containing control characters. Injected into the system prompt only when `SOUL.md` is empty. |

When `SOUL.md` is non-empty, neither `agent.name` nor `agent.aliases` is injected into the system prompt (`SOUL.md` owns the persona completely). Changes to `agent.name` update `!status` immediately on reload; system prompt changes apply on the next session.

## `[llm]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `provider` | string | `"openai"` | `"openai"` or `"gemini"`. |
| `base_url` | string | provider endpoint | Defaults to OpenAI or the Gemini OpenAI-compatible endpoint. |
| `api_key` | string | `""` | Secret reference, e.g. `"env:AGEAGE_API_KEY"`. |
| `model` | string | required | Default model name. |
| `context_window` | int | `131072` | Total model context window in tokens. |
| `temperature` | float | `0` | Optional sampling temperature. |
| `max_tokens` | int | `0` | Completion token cap. The agent defaults to the smaller of 4096 tokens and one eighth of the context window, with a minimum of one token. |
| `summary_model` | string | `model` | Optional model used for Stage 2 compaction. |
| `[llm.tiers.<name>]` | table | `{}` | Optional named model overrides (`provider`, `base_url`, `api_key`, `model`, `temperature`, `max_tokens`) used by workflows. The tier field `context_window` is accepted and currently unused. |

## `[matrix]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `homeserver` | string | `""` | Matrix homeserver URL (no E2EE). An empty URL disables Matrix. |
| `user_id` | string | required with Matrix | Bot Matrix user ID, e.g. `"@bot:example.org"`. |
| `access_token` | string | required with Matrix | Secret reference, e.g. `"env:MATRIX_TOKEN"`. |
| `rooms` | string[] | `[]` | Allowed room IDs (`"!room:server"`). |
| `admin_users` | string[] | `[]` | Users allowed to run `!reload` and admin operations. |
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

### `[tools.bash]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `approval` | string | `"dangerous"` | `"dangerous"` asks for flagged commands, `"always"` asks for every command, and `"never"` allows every command by default and logs flags. |
| `extra_dangerous` | string[] | `[]` | Additional case-sensitive whole-string patterns. `*` matches any sequence and `?` matches one character, including spaces and slashes. |

```toml
[tools.bash]
approval = "dangerous"
extra_dangerous = ["kubectl delete *", "terraform apply*"]
```

Permission rules run in their configured order before the mode default. With `sandbox.backend = "none"`, set `approval = "always"`. Changes to either Bash setting take effect on reload and invalidate approval grants from the previous policy version. Bash risk is `medium` for unflagged commands and `high` for flagged commands. Only medium-risk Bash approvals can offer `a`, and the grant covers the same canonical arguments and session. Unattended runs deny operations that require approval.

The classifier checks patterns against the original script and each simple command, including commands nested in pipelines, substitutions, function bodies, and control flow. Simple commands use the program basename and quote-resolved arguments joined by spaces. Unresolved arguments retain their shell spelling. Known wrappers are also checked after unwrapping. The classifier unwraps `env`, `command`, `builtin`, `exec`, `nice`, `nohup`, `time`, `timeout`, `stdbuf`, `ionice`, `setsid`, `xargs`, and `busybox`. It checks `find -exec`, `-execdir`, `-ok`, and `-okdir`, and parses literal `sh`, `bash`, `zsh`, and `dash` scripts passed with `-c`.

| Operations | Flagged forms |
| --- | --- |
| Deletion | `rm` with recursive or force flags, globs or other unresolved targets, parent traversal, or a target resolving lexically to `/`. Also `find -delete` and `find` directly executing `rm`. A plain `rm tmp.txt` and `rmdir` can run inside the sandbox. |
| Disk and file changes | `dd`, `mkfs*`, `shred`, `wipefs`, `fdisk`, `sfdisk`, `parted`, `truncate`, recursive `chmod`/`chown`/`chgrp`, and `mv` targeting writable mount roots. |
| Output destinations | Devices matching `/dev/sd*` or `/dev/nvme*`, paths under `/proc`, `/sys`, and `/etc`, home dotfiles, and unresolved destinations. The same path checks cover shell output redirection and destinations of `cp`, `mv`, `ln`, `install`, `tee`, `dd of=`, `truncate`, and `touch`, including explicit target-directory options. |
| Privileges and system administration | `sudo`, `su`, `doas`, `pkexec`, `kill`, `pkill`, `killall`, `systemctl`, `service`, `shutdown`, `reboot`, `poweroff`, `crontab`, `mount`, and `umount`. |
| Git | `push`, `reset --hard`, forced `clean`, `checkout --`, `restore`, `branch -D`, `rebase`, `filter-branch`, and `stash drop` or `clear`. All `git -c` and `--config-env` overrides, and `git config` writes to execution-capable keys such as `alias.*`, `core.sshCommand`, `core.pager`, `core.editor`, `core.hooksPath`, `core.fsmonitor`, `*.helper`, `diff.external`, `filter.*`, `uploadpack.*`, and `protocol.*`. Ordinary reads such as `git config --get user.name` are allowed. |
| Network | `ssh`, `scp`, `sftp`, remote `rsync`, `nc`, `ncat`, and `socat`. Also `curl`/`wget` uploads, data or form submissions, write methods such as POST, PUT, and DELETE, and output piped into a shell. |
| Packages and containers | `npm publish`, Docker or Podman `rm`, privileged `run`, and `system prune`. Use `extra_dangerous` to ask for `pip install`. |
| Inline code | Inline Python, Perl, Node, and Ruby code. Literal `awk`, `gawk`, `mawk`, `nawk`, and `busybox awk` programs containing `system(...)` or a command pipe, including piped `getline` and `print`. GNU `sed` scripts with an `e` command or a substitution `e` flag are flagged. An ordinary `sed -i` substitution is allowed. |
| Editor command execution | `vi`, `vim`, `nvim`, `ex`, and `view` with `-c`, `--cmd`, `+<cmd>`, or `-S`. |
| Unanalyzable execution | Parse errors, dynamic command names, unresolved wrappers, `eval`, `source`/`.`, `alias`, `trap`, `command -p`, `coproc`, `enable -f`, `bind -x`, and `complete -C`. Also shell invocations with unresolved scripts or input from pipes, files, or here-documents, Python or Perl reading code from standard input, and awk or sed programs supplied dynamically or through a script file. |
| Shell environment | Assignments or exports of `PROMPT_COMMAND`, `BASH_ENV`, `ENV`, `LD_PRELOAD`, `LD_LIBRARY_PATH`, `GIT_*`, `PAGER`, and `EDITOR`, including assignments through the `env` wrapper. |

The classifier uses shell syntax and literal arguments. It intentionally allows local script and build invocations such as `./build.sh`, `make`, and `python3 x.py` under the default approval policy. Static classification does not inspect those files or predict what they run. The `bwrap` sandbox enforces the filesystem and network boundaries.

## `[sandbox]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `backend` | string | `"bwrap"` | `"bwrap"` (fail-closed) or `"none"` (explicit opt-out with `Setpgid` process-group kill; requires `network = "allow"` and `tools.bash.approval = "always"`). |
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
- An explicit Bash `allow` rule requires `tool = "bash"` and an exact, nonempty `command`, e.g. `match = { tool = "bash", command = "git status" }`. Broader allow rules are skipped for Bash. Shell expansion, working directory, and repository settings still affect an exact command. Restrict `path` to a trusted working directory or keep interactive approval.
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

- `[web_search]` defaults to `backend = "duckduckgo"`. Other backends are `"brave"`, `"tavily"`, and `"searxng"`. Use `base_url` to override the endpoint. `searxng_url` takes precedence for SearXNG, and `brave_api_key` or `tavily_api_key` overrides `api_key` for the respective backend. The endpoint and secret overrides default to empty. The default `max_results` cap is 20, the default `timeout_sec` is 20, and `allowed_domains` and `blocked_domains` default to empty lists.
- `[web_fetch]` defaults to an empty `allowed_domains` list, a 20-second `timeout_sec`, and a 32 MiB `max_bytes` cap for binary staging. `max_characters` is accepted and currently unused. Text responses have a fixed 4 MiB input cap.

## `[multimodal]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `vision` | bool | `false` | Enables image inspection across `file_read`, `browser_screenshot`, and MCP `ImageContent` under runtime vision guard limits. |
| `max_attachment_bytes` | int64 | `10485760` | Maximum single attachment size (10 MiB). |
| `max_turn_attachment_bytes` | int64 | `41943040` | Maximum combined decoded attachment bytes per turn (40 MiB). |
| `[multimodal.converters.<name>]` | table | `{}` | Converter command (`extensions`, `command`, `args`, `timeout_sec`) run inside read-only, network-isolated `bwrap` with a temp output dir. An empty `extensions` list uses the table name, and the default timeout is 60 seconds. |

## `[mcp]` (Optional)

Lazy-connected MCP servers loaded on first `open_pack(name)` and exposed under `mcp__<server>__<tool>`.

```toml
[mcp.servers.example]
command     = "my-mcp-server"
args        = []
env         = { API_TOKEN = "cred:example_token" }
trusted     = false   # default: false (all tools require approval unless trusted = true)
timeout_sec = 120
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
| `max_output` | int | `8192` | Max bytes recorded in run summary. |

Unattended cron runs auto-deny `ask` rules and cannot recursively modify or trigger cron jobs.

## `[limits]`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `max_iterations` | int | `32` | Max LLM loop iterations per run. |
| `max_run_tokens` | int | `0` | Optional total token cap per run (`0` uses 1,000,000 for agent runs). |
| `run_timeout_sec` | int | `300` | Max wall-clock seconds per run. |
| `max_delegate_depth` | int | `2` | Maximum sub-agent delegation nesting depth. |
