# AgeAge v3 Control API Contract

The daemon exposes a single-writer HTTP/1.1 control plane over a Unix Domain Socket. All mutating runtime operations (reloads, GC, ad-hoc runs, cron management, credential updates) go through this socket. Only `init`, `config check`, `cred keygen`, and explicit `--offline gc` may run without the daemon.

## Transport & Security

- **Socket path**: `$XDG_RUNTIME_DIR/ageage/<instance>/daemon.sock`
  - Parent directory permissions: `0700`
  - Socket file permissions: `0600`
  - Stale socket cleanup on startup after acquiring `$XDG_RUNTIME_DIR/ageage/<instance>/instance.lock` (`LOCK_EX | LOCK_NB`)
- **Peer authentication**: Linux `SO_PEERCRED` check executed on every accepted connection. Requests whose peer UID does not match the daemon process UID are rejected immediately with connection close (or HTTP `403` `permission_denied` when reading HTTP headers).
- **Content type**: `application/json; charset=utf-8` for all JSON request and response bodies. Unknown request fields are rejected with `400 invalid_argument` (`DisallowUnknownFields`).
- **Base URL**: `http://unix` (synthetic host; dialer connects to `daemon.sock`).
- **API version prefix**: `/v1`.

## Standard Error Envelope

All non-2xx responses return:

```json
{
  "error": {
    "code": "invalid_argument",
    "message": "Human-readable summary of the error.",
    "retryable": false,
    "details": {
      "field": "schedule"
    }
  }
}
```

| Field | Type | Description |
| --- | --- | --- |
| `error.code` | string | Stable machine-readable code (see table below). |
| `error.message` | string | Concise English explanation safe for CLI/logs (never includes secret values). |
| `error.retryable` | boolean | Whether retrying the identical request may succeed. |
| `error.details` | object (optional) | Structured diagnostic metadata (e.g. `file`, `line`, `job_id`, `restart_required`). |

### Error Codes

| HTTP Status | `error.code` | Typical Cause | `retryable` |
| --- | --- | --- | --- |
| `400` | `invalid_argument` | Malformed JSON, unknown fields, invalid cron expr, invalid path, secret policy violation | `false` |
| `403` | `permission_denied` | Peer UID mismatch or forbidden operation | `false` |
| `404` | `not_found` | Unknown cron job ID or credential name | `false` |
| `405` | `invalid_argument` | Unsupported HTTP method for endpoint | `false` |
| `409` | `conflict` | Reload already in progress, GC already running, duplicate job name, active run conflict | `true` |
| `412` | `precondition_failed` | `config.toml` validation failed during reload; active snapshot retained | `false` |
| `429` | `busy` | Concurrency cap reached for `/v1/run` | `true` |
| `499` | `cancelled` | Client disconnected or request context cancelled | `true` |
| `500` | `internal` | Unexpected storage, filesystem, or runtime failure | `false` |
| `503` | `shutting_down` | Daemon is draining and rejecting new work | `true` |
| `504` | `timeout` | Operation exceeded server/request timeout | `true` |

## Common Conventions

### Timeouts
- Fast control endpoints (`GET /v1/status`, `GET/POST/DELETE /v1/cron*`, `GET/POST/DELETE /v1/cred*`): server timeout `15s`.
- `POST /v1/reload`: server timeout `30s` (includes config validation, `bwrap` smoke test if sandbox changed, and bounded MCP drain).
- `POST /v1/gc`: server timeout `60s`.
- `POST /v1/run`: default server timeout `10m`, capped by caller `timeout_seconds` or daemon `runtime.max_wall_seconds`.

### Cancellation
- Closing the Unix socket connection cancels the server-side `context.Context` for the in-flight request.
- For `POST /v1/run`, cancellation aborts the active run, cancels pending tool calls/downloads/approvals, and persists terminal turn state before returning.
- For `POST /v1/reload`, cancellation before commit discards the candidate snapshot without altering the active configuration. Once atomic swap begins, completion is finished to preserve invariants.

### Idempotency
- Clients may pass `Idempotency-Key: <opaque-string>` on `POST /v1/run`, `POST /v1/cron`, and `POST /v1/cron/{id}/run`.
- Keys are scoped to `(method, path, key)` and held in daemon memory for `10m`.
- Replaying a completed request with the same key and identical body hash returns the original status code and JSON body.
- Replaying with the same key and a different body hash returns `409 conflict`.
- `POST /v1/cron/{id}/pause`, `POST /v1/cron/{id}/resume`, and `DELETE /v1/cron/{id}` are naturally idempotent when targeting an already paused/active job; `DELETE` on a missing job returns `404 not_found`.

---

## Endpoints

### `GET /v1/status`

Returns a redacted snapshot of daemon health, configuration version, Matrix sync state, token/cache telemetry, storage usage, active packs, MCP health, and recent error.

- **Request**: no body.
- **Timeout**: `15s`.
- **Response `200 OK`**:

```json
{
  "instance": "personal",
  "version": "3.0.0",
  "pid": 4123,
  "started_at": "2026-12-18T10:00:00Z",
  "uptime_seconds": 3600,
  "draining": false,
  "config": {
    "version": 4,
    "loaded_at": "2026-12-18T10:45:12Z",
    "path": "/home/user/.config/ageage/personal/config.toml",
    "restart_required": false,
    "restart_fields": []
  },
  "llm": {
    "provider": "openai",
    "model": "qwen4-35b",
    "context_window": 131072,
    "last_prompt_tokens": 18420,
    "cache_hit_ratio": 0.87
  },
  "matrix": {
    "enabled": true,
    "connected": true,
    "user_id": "@bot:example.org",
    "last_sync_at": "2026-12-18T10:59:58Z",
    "next_batch_present": true,
    "encrypted_rooms_blocked": []
  },
  "runtime": {
    "active_runs": 1,
    "pending_approvals": 0,
    "pending_events": 0,
    "backlog_events": 0,
    "active_packs": ["fs", "bash", "web", "send_file", "memory", "cron"]
  },
  "storage": {
    "db_bytes": 4194304,
    "staged_bytes": 12582912,
    "staged_files": 7,
    "staged_quota_bytes": 536870912,
    "memory_md_bytes": 1840
  },
  "mcp": [
    {
      "server": "github",
      "state": "idle",
      "last_error": ""
    }
  ],
  "cron": {
    "enabled_jobs": 2,
    "paused_jobs": 1,
    "running_runs": 0,
    "next_run_at": "2026-12-18T12:00:00Z"
  },
  "recent_error": {
    "at": "2026-12-18T10:40:00Z",
    "component": "web_fetch",
    "message": "upstream returned HTTP 429"
  }
}
```

`recent_error` is `null` when no error has been recorded since startup. `mcp` is `[]` when no MCP servers are configured.

---

### `POST /v1/reload`

Serializes configuration, extension (`SOUL.md`, `AGENT.md`, skills, workflows), and permission reload. On validation failure, the candidate snapshot is discarded and the currently active snapshot continues serving unaffected.

- **Request** (optional empty body or `{}`):

```json
{
  "dry_run": false
}
```

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `dry_run` | boolean | `false` | Validate candidate config/extensions and report diff without committing. |
| `force` | boolean | `false` | Force reload even when config content appears unchanged. |

- **Timeout**: `30s`.
- **Responses**:
  - `200 OK`:

```json
{
  "applied": true,
  "dry_run": false,
  "previous_version": 4,
  "config_version": 5,
  "reloaded_at": "2026-12-18T11:02:00Z",
  "revoked_approvals": 1,
  "drained_mcp_servers": ["github"],
  "warnings": [],
  "restart_required": false,
  "restart_fields": []
}
```

  - `409 conflict`: another reload is currently executing.
  - `412 precondition_failed`: candidate config or extension validation failed. `error.details` includes `file`, `line`, `column` (when available), and `reason`.
  - `503 shutting_down`: daemon is draining.

**Effective Boundaries**:
- Skills, workflows, `SOUL.md`, `AGENT.md`, and model parameters apply to new runs.
- Permission tightening and user revocations take effect immediately and invalidate matching pending approvals and `a` session grants.
- MCP definitions apply to new tool calls after bounded draining of old connections.
- Changes to Matrix identity (`matrix.homeserver`, `matrix.user_id`, `matrix.access_token`) set `restart_required: true` and list affected keys in `restart_fields`.

---

### `POST /v1/gc`

Runs safe reference-counted garbage collection on `$DATA/staged/`, removes orphaned files following `mark deleting -> unlink disk -> delete DB row`, recovers stale `pending`/`deleting` entries, and optionally prunes `room_log` beyond retention limits.

- **Request** (optional empty body or `{}`):

```json
{
  "dry_run": false,
  "force_expired_uploads": false
}
```

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `dry_run` | boolean | `false` | Compute reclaimable files and bytes without mutating disk or database. |
| `force_expired_uploads` | boolean | `false` | Reclaim `upload` records past TTL even if disk usage is below quota. |
| `max_age` | string | `""` | Optional duration override for upload expiration (e.g. `"24h"`). |

- **Timeout**: `60s`.
- **Responses**:
  - `200 OK`:

```json
{
  "dry_run": false,
  "started_at": "2026-12-18T11:05:00Z",
  "duration_ms": 42,
  "deleted_files": 5,
  "reclaimed_bytes": 8388608,
  "recovered_pending": 1,
  "recovered_deleting": 0,
  "skipped_active_refs": 2,
  "room_log_pruned": 0,
  "staged_bytes_after": 4194304
}
```

  - `409 conflict`: another GC pass is already running.

---

### `POST /v1/run`

Executes a headless one-shot agent task (CLI `ageage run`) through the daemon's single writer and `ToolDispatcher`. Unattended runs reject any tool call that resolves to `ask` unless explicitly pre-approved by policy.

- **Request**:

```json
{
  "prompt": "Summarize the latest changes in ~/notes/log.md",
  "session_id": "",
  "display_name": "cli-run",
  "timeout_seconds": 300,
  "max_iterations": 25,
  "allow_ask": false,
  "attachments": [
    {
      "path": "/home/user/notes/diagram.png",
      "mime": "image/png"
    }
  ]
}
```

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `prompt` | string | conditional | Non-empty user instruction (required unless `workflow` or `workflow_source` is set). |
| `workflow` / `workflow_source` | string | conditional | Optional installed workflow name or inline Starlark source to execute instead of an agent prompt. |
| `args` | string | no | Optional string argument passed to `run(input)` when running a workflow. |
| `room_id` / `thread_id` | string | no | Optional conversation scope metadata. |
| `session_id` | string | no | Existing CLI session ID to continue; omitted creates a new ephemeral session. |
| `display_name` | string | no | Optional label for a newly created session. |
| `timeout_seconds` | integer | no | Per-run wall-clock cap (must be `> 0` and `<=` daemon limit). |
| `max_iterations` | integer | no | Per-run LLM loop iteration cap. |
| `allow_ask` | boolean | no | Defaults to `false`; headless runs auto-deny `ask` permissions and return structured denial context. |
| `attachments` | array | no | Optional readable local file paths to stage as `attachment:att-...` before starting the run. |

- **Idempotency**: supports `Idempotency-Key`.
- **Timeout**: `timeout_seconds` (default `600s`, capped by daemon config).
- **Responses**:
  - `200 OK`:

```json
{
  "run_id": "run_01jf8z...",
  "session_id": "sess_01jf8z...",
  "status": "succeeded",
  "reply": "Here is the summary...",
  "outbound_files": [
    {
      "path": "/home/user/.local/share/ageage/personal/staged/att-123",
      "mime": "text/markdown",
      "bytes": 1024,
      "caption": "summary.md"
    }
  ],
  "usage": {
    "iterations": 3,
    "prompt_tokens": 9420,
    "cached_prompt_tokens": 7100,
    "completion_tokens": 412,
    "total_tokens": 9832,
    "duration_ms": 4820
  },
  "stop_reason": "end_turn"
}
```

  - `status` values: `succeeded | failed | cancelled | timed_out`.
  - `400 invalid_argument`: empty prompt, unreadable attachment, or out-of-range timeout.
  - `429 busy`: daemon concurrent run cap reached.
  - `499 cancelled`: client disconnected before completion.
  - `504 timeout`: run exceeded deadline.

---

### Cron Endpoints

Cron jobs are stored in SQLite (`jobs` and `job_runs`). Scheduling uses `robfig/cron/v3` (no `@every`); one-shot jobs persist an absolute RFC3339 `next_run_at`. Cron executions cannot modify or trigger other cron jobs.

#### `GET /v1/cron`

Lists all cron jobs ordered by `name`.

- **Query parameters**:
  - `include_paused`: `true|false` (default `true`).
  - `limit_runs`: integer `0..20` (default `1`) number of recent `job_runs` to include per job.
- **Response `200 OK`**:

```json
{
  "jobs": [
    {
      "id": "job_01jf8...",
      "name": "daily-digest",
      "enabled": true,
      "paused": false,
      "kind": "cron",
      "schedule": "0 9 * * *",
      "timezone": "UTC",
      "target_type": "workflow",
      "target": "digest.star",
      "args": {},
      "room_id": "!roomid:example.org",
      "thread_id": "",
      "session_id": "",
      "next_run_at": "2026-12-19T09:00:00Z",
      "last_run_at": "2026-12-18T09:00:00Z",
      "created_at": "2026-12-01T10:00:00Z",
      "updated_at": "2026-12-18T09:00:05Z",
      "recent_runs": [
        {
          "id": 42,
          "scheduled_at": "2026-12-18T09:00:00Z",
          "started_at": "2026-12-18T09:00:00Z",
          "finished_at": "2026-12-18T09:00:05Z",
          "status": "succeeded",
          "summary": "Delivered 4 items.",
          "error": ""
        }
      ]
    }
  ]
}
```

#### `POST /v1/cron`

Creates or replaces a cron job (upsert by `name` when `id` is omitted, or update by `id`).

- **Request**:

```json
{
  "name": "daily-digest",
  "schedule": "0 9 * * *",
  "at": "",
  "after": "",
  "timezone": "UTC",
  "target_type": "workflow",
  "target": "digest.star",
  "args": {},
  "room_id": "!roomid:example.org",
  "thread_id": "",
  "enabled": true
}
```

Exactly one of `schedule` (5-field cron expression), `at` (RFC3339 absolute timestamp), or `after` (Go duration string like `30m`, resolved to absolute `next_run_at` server-side) must be non-empty. `target_type` is `workflow` or `task`. Expressions whose `Next(now).IsZero()` are rejected with `400 invalid_argument`.

- **Idempotency**: supports `Idempotency-Key`.
- **Responses**:
  - `201 Created` (new job) or `200 OK` (updated existing job): returns the created/updated job object (same schema as items in `GET /v1/cron`).
  - `400 invalid_argument`: invalid schedule, unreachable cron expression, missing/multiple timing fields, unknown workflow target, or invalid room.
  - `409 conflict`: duplicate job name when explicit `id` does not match.

#### `POST /v1/cron/{id}/pause`

Pauses scheduled triggers for the job without deleting it.

- **Request**: empty body or `{}`.
- **Responses**:
  - `200 OK`: returns updated job object with `"paused": true`.
  - `404 not_found`: unknown job `id`.

#### `POST /v1/cron/{id}/resume`

Resumes scheduled triggers for a paused job and recomputes `next_run_at` if it is a recurring cron job (expired one-shot jobs return `400 invalid_argument` unless updated with a new time).

- **Request**: empty body or `{}`.
- **Responses**:
  - `200 OK`: returns updated job object with `"paused": false`.
  - `400 invalid_argument`: one-shot job timestamp is in the past.
  - `404 not_found`: unknown job `id`.

#### `DELETE /v1/cron/{id}`

Deletes a job and cancels future scheduled triggers. An already-running `job_run` is allowed to finish unless the daemon shuts down.

- **Request**: no body.
- **Responses**:
  - `200 OK`:

```json
{
  "deleted": true,
  "id": "job_01jf8..."
}
```

  - `404 not_found`: unknown job `id`.

#### `POST /v1/cron/{id}/run`

Triggers an immediate manual execution using the same non-reentrant entry point and `job_runs` locking as scheduled runs.

- **Request** (optional empty body or `{}`):

```json
{
  "wait": false
}
```

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `wait` | boolean | `false` | If `true`, wait for execution completion (bounded by timeout); if `false`, return `202 Accepted` once claimed. |

- **Idempotency**: supports `Idempotency-Key`.
- **Responses**:
  - `202 Accepted` (when `wait: false`):

```json
{
  "job_id": "job_01jf8...",
  "run_id": 43,
  "status": "running",
  "scheduled_at": "2026-12-18T11:10:00Z"
}
```

  - `200 OK` (when `wait: true`): same object with terminal `status` (`succeeded | failed | interrupted`), `finished_at`, `summary`, and `error`.
  - `404 not_found`: unknown job `id`.
  - `409 conflict`: job already has an active `running` execution (non-reentrant guard).

---

### Credential Endpoints

Credentials are encrypted at rest in `$CONFIG/credentials.toml` using the per-instance `master.key`. Secret values are write-only and are never returned by any endpoint.

#### `GET /v1/cred`

Lists credential metadata only (never plaintext values).

- **Response `200 OK`**:

```json
{
  "credentials": [
    {
      "name": "brave_search",
      "description": "Brave Search API token",
      "allowed_tools": ["web_search"],
      "allowed_hosts": ["api.search.brave.com"],
      "updated_at": "2026-12-10T08:15:00Z"
    }
  ]
}
```

#### `POST /v1/cred`

Creates or updates an encrypted credential atomically (copy, encrypt, write temp file, fsync, rename, swap in-memory map).

- **Request**:

```json
{
  "name": "brave_search",
  "value": "BSA-example-secret",
  "description": "Brave Search API token",
  "allowed_tools": ["web_search"],
  "allowed_hosts": ["api.search.brave.com"]
}
```

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | yes | Matches `^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`. |
| `value` | string | yes | Non-empty secret material. Never logged or echoed. |
| `description` | string | no | Optional human-readable label. |
| `allowed_tools` | string[] | no | Tools permitted to inject this credential (default empty; `bash` is never auto-injected). |
| `allowed_hosts` | string[] | no | Target hosts permitted to receive this credential. |

- **Responses**:
  - `201 Created` (new) or `200 OK` (updated): returns metadata object (identical to an item in `GET /v1/cred`, with **no** `value` field).
  - `400 invalid_argument`: invalid credential name, empty value, or missing `master.key`.
  - `500 internal`: atomic write or encryption failure (previous credential map remains active).

#### `DELETE /v1/cred/{name}`

Removes a credential from the encrypted store and in-memory map atomically.

- **Responses**:
  - `200 OK`:

```json
{
  "deleted": true,
  "name": "brave_search"
}
```

  - `404 not_found`: unknown credential `name`.
