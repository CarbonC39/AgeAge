# AgeAge v3 Troubleshooting Guide

## Tool Errors
- `invalid_args`: check strict JSON field names and types (`additionalProperties` is false). Re-read the tool schema; never guess missing args for high-risk tools.
- `not_found` / `conflict` on `file_edit`: zero matches returns `not_found`; multiple matches returns `conflict` with matching line numbers. Widen context or set `replace_all: true` intentionally.
- `conflict` on `file_write` / `file_edit`: file changed externally since `last_read_mtime`. Re-read with `file_read` before retrying.
- `limit_exceeded` on `memory_write`: `MEMORY.md` exceeds 6 KB or `context_md` exceeds 2,000 chars. Summarize and replace instead of appending.
- `not_found` on `open_pack`: check spelling against the returned candidate list and verify the extension was loaded with `!reload`.
- `permission_denied`: target is outside `ro`/`rw` mounts, hits a blocked path (`.git`, config, DB, keys, socket), or approval was denied/revoked.

## Sandbox & Host CLI Errors
- `bwrap` missing or fails smoke test (`sandbox_error`): `sandbox.backend = "bwrap"` is fail-closed. Run `ageage config check` to inspect user-namespace support on restricted VPS kernels and verify `bwrap` is installed.
- `rg` / `fd` / `fdfind` missing: tools fail explicitly only when their module is enabled. Install the missing binary or disable the module.
- Empty `$HOME` path inside `bash`: confirm sub-path binds are declared in `sandbox.rw`/`sandbox.ro`; framework mounts `--tmpfs $HOME` and `--tmpfs /tmp` before sub-path binds.
- Missing interpreter/libs on NixOS: add extra host paths to `sandbox.system_ro`.

## Attachment & Media Errors
- Staged ref not found: confirm the ref belongs to the **current session** and has not been removed by `!clear` or GC.
- Media download fails or returns redirect error: cross-origin `302` redirects strip `Authorization` and re-check `network_policy` (private/loopback/link-local targets are blocked).
- Upload exceeds limit (`limit_exceeded`): file is larger than the homeserver's `m.upload.size` from `/_matrix/client/v1/media/config`. Compress or split the file before calling `send_file`.
- Vision guard error: reduce the number or size of images read in a single turn.

## Matrix Errors
- No response in room: verify `matrix.rooms` includes the room, sender is in `trigger_users` (empty denies all), and message addresses the bot (mention, `matrix.to` pill, or real reply with `is_falling_back = false`).
- Encrypted room blocked: AgeAge v3 runs without E2EE. Remove `m.room.encryption` rooms from `matrix.rooms`; the daemon stops reading/sending once encryption is observed.
- Bare `y`/`a`/`n` ignored: verify sender is in `approver_users` and only one approval is pending in that room/thread/session; when multiple approvals exist, reply directly to the target card or quote `#<ID>`.
- Stale config after edit: run `!reload` (admin only) and inspect the returned `file:line` on validation failure.

## Cron Errors
- Unreachable cron expression: `robfig/cron/v3` rejected an expression whose `Next(now).IsZero()`. Fix the 5-field schedule or use `at` / `after` (no `@every`).
- Job stuck or skipped: `job_runs` prevents re-entrant execution with `UNIQUE(job_id, scheduled_at)`. Runs interrupted by daemon restart are marked `interrupted` and are not auto-retried; trigger manually via `ageage cron run <id>` if safe.
- Permission denied calling cron tools inside a job: Cron runs are recursively forbidden from modifying or triggering other Cron jobs.
- Unattended job failed with `permission_denied`: background runs auto-deny `ask` rules; grant narrow `[[permissions]]` only if safe.
