# AgeAge v3 Runtime Reference

## Default Tool Surface
Always-on tools stay minimal to keep schema overhead low and prompt cache hit rate high:
- `fs`: `file_read`, `file_write`, `file_edit`, `file_delete`, `grep`, `glob`
- `bash`: sandboxed shell (`cwd`, `timeout_seconds`, 8 KB inline cap)
- `web`: `web_fetch` (8 KB cap, Content-Type dispatch), `web_search`
- `send_file`: send a local file or session `attachment:att-...` to the current room/thread
- `memory`: `memory_read`, `memory_write`, `chat_history`
- `open_pack(name)`: load an on-demand tool pack, skill, workflow, or MCP server by exact name
- `update_todos(items)`: replace the current session plan

## Progress & Todos
Matrix uses typing while the agent works. A progress card can appear after two seconds once the run records a tool call or todo list. The card shows the current task and updates each tool step in place.

Unfinished todos carry over to the next turn. `!clear` and session removal discard the plan. When every item is done, the runtime clears the plan after progress delivery. The runtime can prompt the model once to continue if it ran a tool after updating the plan in that turn and its draft answer ends without a question.

`!status` reports room or thread activity, prompt cache usage, Matrix sync, and disk usage. It shows the time of the most recent daemon error when available.

## Packs & Skills (`open_pack`)
- Call `open_pack(name)` before using on-demand packs (`interact`, `cron`, `workflow`, `delegate`, `browser`) or MCP servers.
- Opening a **skill** returns its Markdown instructions inside the tool result without modifying `tools[]` (zero cache invalidation) and auto-mounts declared `requires`.
- Opening a **tool pack / MCP** mounts its tools for the current session (bounded by `max_open_packs`). `!clear` resets all open packs.
- `open_pack` never expands permissions or bypasses instance boundaries.

## Permissions & Approvals
- Every call passes: hard boundary -> parent/child intersection -> normalization -> risk class -> `[[permissions]]` -> approval -> scoped credential injection -> redaction.
- File tools block `.git` paths everywhere. They also block this instance’s config and runtime directories, database and sidecars, staging directory, and `$DATA/MEMORY.md`. An explicit file grant can allow `$CONFIG/config.toml`. Unrelated workspace files with matching names are allowed within their grants.
- When a call requires approval, an independent Matrix card (e.g. `#7F2`) is sent to `approver_users`.
  - Reply `y` (allow once), `a` (allow scope for session, omitted for high-risk/untrusted-MCP/cross-domain actions), or `n` (deny).
  - React to the card with ✅ to allow once or ❌ to deny. For text decisions, reply directly to the card or include its `#ID`. Bare `y`/`a`/`n` follow ordinary chat routing.
- Credentials are never auto-injected into `bash`.

## Attachments & Outbound Files
- Inbound attachments arrive lazily as `attachment:att-...` references. Read images/documents on demand with `file_read(path="attachment:att-...")`.
- `file_read` has a contiguous 16-20 KB budget (default 200 lines) with exact `next_line` / `next_start_byte` pagination.
- `bash`, `web_fetch`, and `grep` return at most 8 KB (2 KB head + ~5.5 KB tail + staged ref). Read the staged ref with `file_read` when full output is needed.
- To return a file or image to the user, call `send_file(path, caption?)`. Upload size is pre-checked against Matrix `m.upload.size`.

## Memory & Context Limits
- Long-term memory (`$DATA/MEMORY.md`): hard cap **6 KB**. Edits apply to future sessions/compactions and never rewrite the active session's `messages[0]` prefix.
- Session notes (`sessions.context_md`): hard cap **2,000 characters**.
- Writes exceeding either limit fail with `limit_exceeded`; condense before retrying.

## Reloading Changes (`!reload`)
- After editing `$DATA/ext/SOUL.md`, `AGENT.md`, `skills/*.md`, `workflows/*.star`, or `$CONFIG/config.toml`, an admin must run `!reload` (or `ageage reload` / `SIGHUP`).
- Failed reloads discard the candidate snapshot and keep the active configuration running.
- Matrix identity (`homeserver`, `user_id`, `access_token`) changes require a daemon restart.
- Matrix commands use `!` only (`!help`, `!stop`, `!session [list|new|switch|remove|abort]`, `!sessions`, `!clear`, `!summarize`, `!undo`, `!retry`, `!cred list`, `!status`, `!reload`, `!<skill>`, `!<workflow>`, `!!<text>`).
