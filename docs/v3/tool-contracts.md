# AgeAge v3 Tool Contracts

Every built-in tool, MCP tool, Cron trigger, and Starlark workflow call executes through the single `ToolDispatcher`:

```text
instance hard boundary
  -> parent/child auth intersection
  -> argument normalization & strict JSON validation
  -> tool/action risk classification
  -> [[permissions]] evaluation
  -> interactive approval (if action == "ask")
  -> scoped credential injection
  -> execution & secret redaction
  -> bounded streaming archive to staged/ (if over budget)
```

## Unified Error Structure

All tool failures return a structured error envelope (never unstructured panics or silent fallbacks):

```json
{
  "error": {
    "category": "permission_denied",
    "retryable": false,
    "message": "Write access to /etc/passwd is outside allowed rw mounts.",
    "hint": "Write within an allowed workspace path or ask the user to update sandbox.rw."
  }
}
```

| `category` | Typical Cause | `retryable` |
| --- | --- | --- |
| `invalid_args` | Malformed JSON, unknown field, invalid regex, bad line range, missing file extension | `false` |
| `permission_denied` | Outside `ro`/`rw` mount, blocked `.git`/config/DB path, unauthorized credential scope | `false` |
| `approval_denied` | Approver denied or revoked approval, or unattended run encountered `ask` | `false` |
| `approval_timeout` | Approval card timed out before resolution | `true` |
| `not_found` | File, attachment ref, cron job, `file_edit` match, or pack does not exist | `false` |
| `conflict` | External concurrent modification (`last_read_mtime` mismatch), non-unique `file_edit` match, cron job already running | `true` |
| `sandbox_error` | `bwrap` missing/failed (fail-closed) or required CLI (`rg`/`fd`) missing | `false` |
| `timeout` | Command, HTTP fetch, upload, or MCP call exceeded deadline | `true` |
| `rate_limited` | Upstream HTTP 429 or Matrix rate limit | `true` |
| `limit_exceeded` | Upload exceeds `m.upload.size`, `MEMORY.md` > 6 KB, `context_md` > 2,000 chars, `max_open_packs` reached, vision limit exceeded | `false` |
| `network_blocked` | Blocked by `netpolicy` (private/loopback/link-local/special-use IP or disallowed domain) | `false` |
| `upstream_error` | Upstream HTTP, MCP, converter or process error | Only for transient failures |
| `internal` | Unexpected runtime or storage error | `false` |

## Output Truncation Budgets

- **`file_read`**: dedicated **16–20 KB** contiguous budget (default `200` lines). `next_line` / `next_start_byte` align strictly to the last byte actually returned to the model. Never applies head+tail secondary truncation.
- **`bash` / `web_fetch` / `grep`**: strict **<= 8 KB** inline return budget (2 KB head + ~5.5 KB tail + `attachment:att-...` staged reference). Full output streams to `staged/`; if archival fails (quota full), returns bounded truncation without inlining full output.

## Risk & Permission Classes

| Class | Default Policy (built-in) | Approval `a` (Allow Always) |
| --- | --- | --- |
| `read` | `allow` inside `ro`/`rw` mounts | N/A |
| `write` | `allow` or `ask` per `[[permissions]]` inside `rw` mounts | Allowed for scoped path patterns |
| `exec` | `ask` (unless matched by `[[permissions]]`) | Allowed for safe scopes; **disabled** for high-risk commands |
| `network_read` | `allow` (enforces `network_policy`) | N/A |
| `outbound_send` | `ask` or `allow` per `[[permissions]]` | **Disabled** for cross-domain sends |
| `memory` | `allow` (enforces hard byte caps) | N/A |
| `interact` | `allow` | N/A |
| `control` | `allow` / `ask` per policy (cron blocked inside cron runs) | Per rule |
| `mcp` | `ask` by default (`trusted = true` respects annotations) | Per rule |

---

## Pack: `fs` (Always-on default)

All `fs` tools use Go `os.OpenRoot` scoped to configured `ro`/`rw` roots, reject non-regular files (devices, FIFOs, sockets), and exclude `.git` components and configured instance paths for the database, credentials, runtime files, memory and staged data. Unrelated files with the same names remain accessible.

### `file_read`
- **Risk**: `read` · **Idempotent**: `true`
- **Behavior**: Reads UTF-8 text files with line numbers (default 200 lines, 16–20 KB contiguous budget) in `line` or `byte` mode, **or** reads multimodal images (`image/png`, `image/jpeg`, `image/gif`, `image/webp`) and `[multimodal.converters]` documents from local paths or `attachment:att-...`. Records `last_read_mtime` for local files. Enforces centralized `multimodal.vision` limits on image count, single image size, and total decoded bytes.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["path"],
  "properties": {
    "path": { "type": "string", "description": "Readable local path or session attachment ref (attachment:att-...)." },
    "mode": { "type": "string", "enum": ["line", "byte"], "default": "line" },
    "start_line": { "type": "integer", "minimum": 1, "default": 1 },
    "line_count": { "type": "integer", "minimum": 1, "maximum": 1000, "default": 200 },
    "start_byte": { "type": "integer", "minimum": 0, "default": 0 },
    "max_bytes": { "type": "integer", "minimum": 1, "maximum": 20480, "default": 20480 }
  }
}
```
- **Output metadata**: includes `eof`, `total_bytes`, and exact `next_line` (line mode) or `next_start_byte` (byte mode) aligned to the last byte returned.

### `file_write`
- **Risk**: `write` · **Idempotent**: `true` (same content)
- **Behavior**: Writes full file atomically via temp file + rename, preserving mode bits on overwrite. Checks `last_read_mtime` when overwriting an existing file read earlier in the session; returns `conflict` on external modification. Approval card displays overwrite byte count.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["path", "content"],
  "properties": {
    "path": { "type": "string", "description": "Destination path within sandbox.rw." },
    "content": { "type": "string", "description": "Full UTF-8 file content to write." }
  }
}
```

### `file_edit`
- **Risk**: `write` · **Idempotent**: `false`
- **Behavior**: Atomic search-and-replace preserving file mode bits. Checks `last_read_mtime`. Requires **exact unique match** unless `replace_all` is `true`; on multiple matches returns `conflict` listing all matching line numbers.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["path", "old_text", "new_text"],
  "properties": {
    "path": { "type": "string" },
    "old_text": { "type": "string", "minLength": 1 },
    "new_text": { "type": "string" },
    "replace_all": { "type": "boolean", "default": false }
  }
}
```

### `file_delete`
- **Risk**: `high` · **Idempotent**: `false`
- **Behavior**: Deletes a regular file within `sandbox.rw` (requires approval unless allowed by `[[permissions]]`; `a` disabled) and clears its `last_read_mtime` entry.
- **JSON Schema**: `required: ["path"]`, `properties: { "path": { "type": "string" } }`.

### `grep`
- **Risk**: `read` · **Idempotent**: `true`
- **Behavior**: Executes host `rg` inside read-only, `--unshare-net` `bwrap` sandbox with hardcoded `--` and `--glob '!.git/**'`. Never forwards arbitrary flags; forbids `--pre`, `--hidden`, and `--no-ignore`. Fails explicitly if `rg` is missing. Output capped at `<= 8 KB` with staged overflow ref.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["pattern"],
  "properties": {
    "pattern": { "type": "string", "minLength": 1, "description": "Regular expression pattern." },
    "path": { "type": "string", "default": ".", "description": "Directory or file within allowed mounts." },
    "include": { "type": "string", "description": "Positive filename glob filter (e.g. '*.go')." },
    "case_sensitive": { "type": "boolean", "default": true },
    "context_lines": { "type": "integer", "minimum": 0, "maximum": 100, "default": 0 }
  }
}
```

### `glob`
- **Risk**: `read` · **Idempotent**: `true`
- **Behavior**: Executes host `fd` (or `fdfind`) inside read-only, `--unshare-net` `bwrap` sandbox with hardcoded `--exclude .git` and `--`. Never forwards arbitrary flags; forbids `--hidden` and `--no-ignore`. Fails explicitly if `fd`/`fdfind` is missing.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["pattern"],
  "properties": {
    "pattern": { "type": "string", "minLength": 1, "description": "Glob or filename pattern." },
    "path": { "type": "string", "default": ".", "description": "Base directory within allowed mounts." },
    "type": { "type": "string", "enum": ["file", "dir", "any"], "default": "any" },
    "max_results": { "type": "integer", "minimum": 1, "maximum": 1000, "default": 200 }
  }
}
```

---

## Pack: `bash` (Always-on default)

### `bash`
- **Risk**: `exec` · **Idempotent**: `false`
- **Behavior**: Runs `/bin/sh -c <command>` inside `bwrap` (`sandbox.backend = "bwrap"`, fail-closed; `--tmpfs $HOME` and `--tmpfs /tmp` mounted before sub-path binds; `--unshare-pid --die-with-parent`; strict env whitelist). When `sandbox.backend = "none"` is explicitly set, uses `Setpgid` + process-group kill. Output streams to `staged/` and returns `<= 8 KB` (2 KB head + ~5.5 KB tail + ref). The approval card lists the quoted command, working directory, network setting and writable mounts. See [sandbox limits and proxy requirements](../config.md#bwrap-fhs-and-nixos-behavior). Credentials are **never** auto-injected into `bash`.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["command"],
  "properties": {
    "command": { "type": "string", "minLength": 1 },
    "cwd": { "type": "string", "description": "Working directory inside allowed mounts." },
    "timeout_seconds": { "type": "integer", "minimum": 1, "maximum": 600, "default": 60 }
  }
}
```

---

## Pack: `web` (Always-on default)

Both tools share an `http.Transport` protected by `network_policy`, which blocks private, loopback, link-local, `0.0.0.0/8`, `240.0.0.0/4`, and `64:ff9b::/96` addresses on every dial and redirect hop.

### `web_fetch`
- **Risk**: `network_read` · **Idempotent**: `true`
- **Behavior**: Dispatches by `Content-Type`: HTML passes through `go-readability/v2` -> `html-to-markdown/v2` (falling back to direct `html-to-markdown/v2` for non-article HTML); text/JSON/XML returned as text; binary responses are staged to `staged/` and returned as `attachment:att-...` metadata. Inline body strictly capped at `<= 8 KB` (2 KB head + ~5.5 KB tail + ref). Response metadata includes `final_url`, `status_code`, `content_type`, and block diagnostics.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["url"],
  "properties": {
    "url": { "type": "string", "format": "uri" },
    "timeout_seconds": { "type": "integer", "minimum": 1, "maximum": 60, "default": 20 }
  }
}
```

### `web_search`
- **Risk**: `network_read` · **Idempotent**: `true`
- **Behavior**: Executes configured web search provider (`brave`, `tavily`, `searxng`, `duckduckgo`) with optional scoped credential injection for Brave and Tavily via `credential: "{{cred:<name>}}"`. Plaintext keys are rejected. Configured keys remain the default.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["query"],
  "properties": {
    "query": { "type": "string", "minLength": 1 },
    "count": { "type": "integer", "minimum": 1, "maximum": 20, "default": 5 },
    "max_results": { "type": "integer", "minimum": 1, "maximum": 20, "default": 5 },
    "credential": { "type": "string", "description": "Optional credential placeholder {{cred:name}}." }
  }
}
```

---

## Pack: `send_file` (Always-on default)

### `send_file`
- **Risk**: `outbound_send` · **Idempotent**: `false`
- **Behavior**: Sends a readable local file or current-session `attachment:att-...` to the current Matrix room/thread (or prints the output path in headless CLI mode). Queries and caches Matrix v1.11 `GET /_matrix/client/v1/media/config` `m.upload.size` before upload to prevent HTTP 413. Uploads via `/_matrix/media/v3/upload` and sends `m.image` (for image MIME types) or MSC2530 `m.file`.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["path"],
  "properties": {
    "path": { "type": "string", "description": "Readable local path or current-session attachment:att-... ref." },
    "caption": { "type": "string", "maxLength": 1000 }
  }
}
```

---

## Pack: `memory` (Always-on default)

### `memory_write`
- **Risk**: `memory` · **Idempotent**: `false` (`append`), `true` (`replace`)
- **Behavior**: Updates either long-term `$DATA/MEMORY.md` (hard cap **6 KB**; edits do **not** mutate the current session's `messages[0]` prefix) or session-scoped `sessions.context_md` (hard cap **2,000 characters**). Rejects writes exceeding the hard limit with `limit_exceeded`.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["target", "mode", "content"],
  "properties": {
    "target": { "type": "string", "enum": ["memory", "context"] },
    "mode": { "type": "string", "enum": ["append", "edit", "replace"] },
    "search": { "type": "string", "description": "Required exact match when mode is edit." },
    "content": { "type": "string" }
  }
}
```

### `chat_history`
- **Risk**: `read` · **Idempotent**: `true`
- **Behavior**: Searches local, non-redacted messages after the session clear boundary, newest first. The default scope is the current thread or the main timeline. Use `scope="room"` for all threads, optionally restricted by `thread_id`.
- Filter by exact `sender`, `event_id`, or case-insensitive literal substring `query`. The exclusive bounds `before_seq` and `after_seq` support paging. For older messages, pass the last result’s `seq` as `before_seq`.
- Results include event and thread IDs and XML-escaped bodies with original whitespace. The default `limit` is 10 (maximum 100). Pages stop between messages at about 16 KiB, always including the first match in full.

### `memory_read`
- **Risk**: `read` · **Idempotent**: `true`
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "target": { "type": "string", "enum": ["memory", "context"], "default": "memory" }
  }
}
```

---

## Always-on Pack Loader

### `open_pack`
- **Risk**: `read` · **Idempotent**: `true`
- **Behavior**: Opens an on-demand tool pack, skill, workflow, or MCP server by exact name. Never expands authorization.
  - **Skill**: returns `.md` content inside the tool result (exempt from Stage 1 prune for the current turn), does **not** alter `tools[]`, and auto-mounts declared `requires`.
  - **Tool pack / MCP**: mounts pack tools in the session subject to `max_open_packs`; lazy-connects MCP servers on first open.
  - Unknown name returns `not_found` with closest candidate suggestions.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["name"],
  "properties": {
    "name": { "type": "string", "minLength": 1, "description": "Name of an on-demand tool pack, skill, or MCP server." }
  }
}
```

---

## Pack: `interact` (On-demand default)

### `ask_user`
- **Risk**: `interact` · **Idempotent**: `false`
- **Behavior**: Sends a scoped question card to the current `(room_id, thread_id, session_id)` and blocks waiting on the independent `ask_user` coalescing queue. Rejected in headless `allow_ask = false` and unattended cron runs.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["question"],
  "properties": {
    "question": { "type": "string", "minLength": 1 },
    "options": {
      "type": "array",
      "items": { "type": "string" },
      "maxItems": 8
    }
  }
}
```

## Always-mounted control

### `update_todos`
- **Risk**: `interact` · **Idempotent**: `true`
- **Behavior**: Replaces the session todo list, rendered in the progress card and trailing `<todos>` block. Unfinished todos carry over to the next turn.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["items"],
  "properties": {
    "items": {
      "type": "array",
      "maxItems": 32,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["task", "status"],
        "properties": {
          "task": { "type": "string", "minLength": 1 },
          "status": { "type": "string", "enum": ["pending", "in_progress", "done"] }
        }
      }
    }
  }
}
```

---

## Pack: `delegate` (On-demand default)

### `delegate`
- **Risk**: `exec` · **Idempotent**: `false`
- **Behavior**: Launches a lightweight child sub-agent (strips `SOUL.md`, `MEMORY.md`, and `Available Packs Index`). Enforces permission intersection with parent, depth cap, and shared/bounded iteration, token, and wall-clock budgets. Supports parallel fan-out via multiple tool calls in one assistant turn.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["task"],
  "properties": {
    "task": { "type": "string", "minLength": 1 },
    "allowed_packs": {
      "type": "array",
      "items": { "type": "string" },
      "description": "Optional subset of parent-authorized packs."
    },
    "timeout_seconds": { "type": "integer", "minimum": 1, "maximum": 300, "default": 120 },
    "max_iterations": { "type": "integer", "minimum": 1, "maximum": 20, "default": 10 }
  }
}
```

---

## Pack: `cron` (On-demand default)

Cron tools are recursively denied inside cron-initiated runs (`permission_denied`).

### `cron_list`
- **Risk**: `read` · **Idempotent**: `true`
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "include_paused": { "type": "boolean", "default": true }
  }
}
```

### `cron_upsert`
- **Risk**: `control` · **Idempotent**: `true` (by `name` / `id`)
- **Behavior**: Creates or updates a recurring cron job (`schedule` parsed by `robfig/cron/v3`, no `@every`, rejects unreachable expressions where `Next(now).IsZero()`) or a one-shot job (`at` RFC3339 or `after` duration persisted as absolute `next_run_at`). Target is `workflow` or `task`.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["name", "target_type", "target"],
  "properties": {
    "id": { "type": "string" },
    "name": { "type": "string", "minLength": 1 },
    "schedule": { "type": "string", "description": "5-field cron expression." },
    "at": { "type": "string", "description": "RFC3339 timestamp for one-shot run." },
    "after": { "type": "string", "description": "Relative duration (e.g. '30m') persisted as absolute next_run_at." },
    "timezone": { "type": "string", "default": "UTC" },
    "target_type": { "type": "string", "enum": ["workflow", "task"] },
    "target": { "type": "string", "minLength": 1 },
    "args": { "type": "object" },
    "enabled": { "type": "boolean", "default": true }
  }
}
```

### `cron_manage`
- **Risk**: `control` · **Idempotent**: `true` (`pause`/`resume`/`remove`), `false` (`run`)
- **Behavior**: Performs lifecycle actions using the same non-reentrant locking and `job_runs` idempotency guard as the scheduler.
- **JSON Schema**:
```json
{
  "type": "object",
  "additionalProperties": false,
  "required": ["id", "action"],
  "properties": {
    "id": { "type": "string", "minLength": 1 },
    "action": { "type": "string", "enum": ["pause", "resume", "remove", "run"] }
  }
}
```

---

## Pack: `workflow` (On-demand default)

- **`workflow_list`** (`read`, idempotent): Lists installed workflows from `$DATA/ext/workflows/*.star`.
- **`workflow_check`** (`read`, idempotent): Statically validates a workflow (`name` or `source`) for forbidden Starlark syntax, top-level `def run`, and known tools.
- **`workflow_run`** (`control`, non-idempotent): Executes an installed workflow by `name` with optional `input` string.

---

## Pack: `browser` (On-demand default)

- **`browser_navigate`** (`network_read`, idempotent): Opens an HTTP/HTTPS `url` in headless Chromium over local CDP enforced by `netpolicy`.
- **`browser_action`** (`high`, non-idempotent, `a` disabled): Performs `click`, `type`, `scroll`, or `wait` on the current page (`action`, optional `selector`/`value`).
- **`browser_content`** (`read`, idempotent): Extracts page or element HTML converted to Markdown (optional `selector`).
- **`browser_screenshot`** (`read`, idempotent): Captures PNG screenshot (optional `full_page`) subject to `multimodal.vision` limits.
