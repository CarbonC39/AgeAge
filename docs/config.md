# Configuration Reference

AgeAge is configured through a single TOML file, typically `config.toml` in the workspace directory. Run `ageage init` to create a workspace through keyboard-driven setup pages. Use `Back` to revisit earlier pages; Escape or Ctrl+C cancels without creating files. Setup displays a masked final review and writes only after explicit confirmation. Existing `config.toml` files are never replaced unless replacement is explicitly selected at the final prompt.

When terminal forms are unavailable, `init` automatically uses its line-oriented mode. Pass `--plain` to select that mode explicitly and `--dir PATH` to set the target directory, for example `ageage init --plain --dir ./ageage`. Plain mode preserves the same defaults, validation, review, and final confirmation; its prompt order is linear rather than page-based. The final creation/replace answer defaults to No. Setup does not create the target directory or starter files until confirmation.

## Configuration commands

Use `ageage config` for the keyboard editor. It stages changes in memory and presents one review before saving. Escape or Ctrl+C leaves the file unchanged; when a draft exists, the editor asks whether to discard it. `ageage config tools` opens the tool allowlist directly, and `ageage tools` remains a compatibility alias. The tool selector distinguishes the default tool set (an empty `agent.tools` list) from a custom allowlist. An empty list means the default Agent tool set, with skill-only tools injected only when requested by a skill. A non-empty custom allowlist replaces that default set and may deliberately promote selected skill-only tools to global availability. It cannot be empty; select the default set to restore the default behavior. Configured MCP or unavailable tool names are retained until explicitly deselected.

`ageage config validate` parses the resolved config file and reports its path. It works without a terminal. `ageage config edit` opens the file using `$VISUAL`, then `$EDITOR`, then `vi` (or Notepad on Windows); editor command arguments are split on whitespace and the config path is passed as one argument. Interactive forms require stdin and stdout terminals. Other piped invocations fail with guidance to use the raw editor or `validate`.

The keyboard editor currently stages common model, Agent, router/planner/evaluator, web, tool, notification, and basic safety settings. Advanced or backend-specific settings remain available in the raw TOML editor. A save updates only the edited known keys, preserves unrelated TOML text and file permissions, and refuses to overwrite a file that changed while the editor was open.

### Memory administration

Use `ageage memory` for the interactive browse/search/add/edit/delete/export menu. The script-friendly commands are:

```sh
ageage memory list
ageage memory search "project preference"
ageage memory remove mem_123 --yes
ageage memory export ./memory-backup.jsonl
ageage memory export ./memory-backup.jsonl --force
```

`list`, `search`, and `export` do not require a terminal. `add` and `edit` require interactive forms. Removing IDs requires an interactive confirmation unless `--yes` is provided; the menu's multi-record delete always asks for a second confirmation. Export is an exact byte-for-byte JSONL snapshot, including malformed lines, and never changes the live memory file. It refuses an existing destination unless `--force` is explicit; interactive export also offers a replacement prompt whose default is No.

Agent memory tools and `ageage memory` use the same repository and a process-local mutex plus an operating-system file lock on `MEMORY.jsonl.lock`. Locks are held only while reading or applying a change, never while the user fills in a form. A stale edit or delete is rejected if the selected entry changed, while unrelated concurrent appends are retained. Lock contention has a bounded timeout, and operations also honor cancellation. The memory file, lock file, and exported backups use mode `0600`; edits, removals, and exports use atomic replacement, while appends are locked and synced.

> **Looking for a complete starting point?** The repo ships `example.config.toml` — a fully commented config covering the current feature set (including `[history]` compression, `[planner]`, `[cron]`, and `forbid_rm`). Copy it to your config directory and fill in the placeholders.

All paths in the config are resolved relative to the config file's location unless they are absolute.

> **CLI working directory:** In `ageage cli` mode the agent's file-operation root is the directory you launched the command from (not the config workspace). This means tools like `file_read`, `bash`, and `@path` attachments resolve paths relative to your shell's current directory. In `ageage serve` mode the workspace directory is used instead.

---

## `workspace`

```toml
workspace = "./workspace"
```

Root directory for all runtime data. AgeAge stores `data/AGENT.md`, `data/SOUL.md`, `data/MEMORY.jsonl`, `data/cron.json`, `data/tmp/`, and the `skills/` directory here. Created automatically if it doesn't exist.

**Default:** `"."` (config file's directory)

---

## `[llm]`

Primary language model used for all agent turns.

```toml
[llm]
api_key     = "sk-..."
base_url    = "https://api.openai.com/v1"
model       = "gpt-4o-mini"
temperature = 0.7
max_tokens  = 8192
```

| Key           | Type    | Default                          | Description |
|---------------|---------|----------------------------------|-------------|
| `api_key`     | string  | `$AGEAGE_API_KEY` or `$OPENAI_API_KEY` | API key. Can also be set via environment variable. |
| `base_url`    | string  | `https://api.openai.com/v1`     | OpenAI-compatible endpoint. Change this for Gemini, local Ollama, etc. |
| `model`       | string  | `gpt-4o-mini`                   | Model identifier passed in every request. |
| `temperature` | float   | `0.7`                           | Sampling temperature (0 = deterministic). |
| `max_tokens`  | int     | `8192`                          | Maximum tokens in each response. Set to `-1` to remove the limit. |

**Google Gemini example:**
```toml
[llm]
api_key  = "AIzaSy..."
base_url = "https://generativelanguage.googleapis.com/v1beta/openai/"
model    = "gemini-2.0-flash"
```

---

## `[agent]`

Controls the main agent loop.

```toml
[agent]
max_iterations   = 20
mode             = "supervised"
non_include_tools = []
```

| Key                  | Type         | Default        | Description |
|----------------------|--------------|----------------|-------------|
| `max_iterations`     | int          | `20`           | Hard limit on tool-call rounds per user turn. |
| `mode`               | string       | `"supervised"` | `"full"` allows all tools without confirmation. `"supervised"` prompts the user before destructive actions (bash, file_write, file_edit). |
| `non_include_tools`  | string list  | `[]`           | Tools to never register. Supports exact names (`"bash"`) and prefix matching (`"cron"` excludes all cron tools, `"memory_"` excludes all memory tools). `finish_task` cannot be excluded. |
| `tools`               | string list  | `[]`           | Optional positive allowlist. Empty means the default tool set; skill-only tools are injected only when a skill requests them. A non-empty custom list may promote skill-only tools globally. |
| `max_parallel_tools` | int          | `0`            | Maximum number of tool calls that may execute concurrently within a single LLM response. `0` or `1` = sequential (default). `>1` = parallel; when combined with streaming, tools whose JSON arguments complete during the stream are dispatched immediately without waiting for the full response. |

---

## `[subagent]`

Settings for agents spawned by the `delegate` and `escalate` tools.

```toml
[subagent]
enabled        = true
max_iterations = 10
timeout        = 300

[subagent.model]
model    = ""
api_key  = ""
base_url = ""
```

| Key             | Type   | Default | Description |
|-----------------|--------|---------|-------------|
| `enabled`       | bool   | `true`  | Whether the `delegate` tool is registered globally. |
| `max_iterations`| int    | `10`    | Iteration cap for each sub-agent. |
| `timeout`       | int    | `300`   | Seconds before a sub-agent run is cancelled. `0` = no timeout. |

**`[subagent.model]`** — if set, sub-agents use a different model than the main agent. All three fields fall back to the `[llm]` values when empty.

| Key       | Description |
|-----------|-------------|
| `model`   | Model name for sub-agents. |
| `api_key` | API key for sub-agents (defaults to `[llm].api_key`). |
| `base_url`| Endpoint for sub-agents (defaults to `[llm].base_url`). |

If the sub-agent model fails, the `delegate` tool automatically retries with the main `[llm]` model.

---

## `[pipeline]`

Controls the execution behavior of pipeline skills.

```toml
[pipeline]
foreach_concurrency = 1   # Max parallel iterations for foreach nodes

[pipeline.models]
# Model overrides for specific node complexities
simple = { model = "gpt-4o-mini" }
medium = { model = "claude-3-haiku" }
complex = { model = "gpt-4o" }
```

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `foreach_concurrency` | int | `1` | Max parallel iterations for foreach loops. `0` or `1` = sequential. `>1` runs iterations concurrently. |

**`[pipeline.models]`** — overrides the `[router]` models for specific pipeline node complexities. If left empty, pipeline execution falls back to `[router.medium]` or `[router.strong]`.

---

## `[router]`

The router is a lightweight LLM call that runs before each user turn. It classifies task complexity, selects the required tools, and optionally provides a direct answer for simple queries — all without loading the full agent.

```toml
[router]
enabled     = false
max_history = 8

[router.classifier]   # The lightweight classification model
model    = "gemini-2.0-flash"
api_key  = "..."
base_url = "https://generativelanguage.googleapis.com/v1beta/openai/"

[router.medium]   # Model for medium-complexity tasks
model = ""        # Falls back to [llm] if empty

[router.strong]   # Model for complex tasks and escalate tool
model = ""
```

| Key          | Type | Default | Description |
|--------------|------|---------|-------------|
| `enabled`    | bool | `false` | Enable the router. When disabled, all tools are available on every turn. |
| `max_history`| int  | `8`     | Number of recent user/assistant messages forwarded to the router for context. |

**Complexity levels:**

| Level     | Behaviour |
|-----------|-----------|
| `simple`  | Router returns a direct answer; no tool calls are made. |
| `medium`  | Uses `[router.medium]` model. `delegate` tool is NOT injected. |
| `complex` | Uses `[router.strong]` model. `delegate` tool IS injected. |

**Model config sections** — each accepts `model`, `api_key`, `base_url`. Any field left empty inherits from `[llm]`.

| Section          | Used for |
|------------------|----------|
| `[router.classifier]`| Router's own classification calls. Use a fast, cheap model. |
| `[router.medium]`| Agent execution on medium tasks. |
| `[router.strong]`| Agent execution on complex tasks; also used by the `escalate` skill-only tool. |

> **Note:** The router always sends requests with `response_format: {type: "json_object"}` to prevent markdown-wrapped output from causing parse failures.

---

## `[eval]`

Controls the background quality checker (Evaluator) that verifies auto-generated skills.

```toml
[eval]
success_threshold = 3

[eval.model]
model = "gpt-4o-mini"
```

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `success_threshold` | int | `3` | Number of consecutive successful evaluator passes before an auto-generated skill graduates and evaluation stops. `0` means always evaluate. |

**`[eval.model]`** — specifies a cheaper model to use for evaluation when the skill has passed at least once. If left empty, it falls back to `[router.medium]`.

---

## `[summarize]`

Automatically summarizes old conversation history at complete tool-batch boundaries.
Summaries persist in session history; only the rebuildable base system prompt is
excluded from storage. The current external user request and recent complete
exchanges remain intact.

```toml
[summarize]
enabled            = false
model              = ""
threshold          = 10
keep_recent        = 4
max_context_tokens = 24000
```

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `enabled` | bool | `false` | Enable model-generated summaries, including during a long run. |
| `model` | string | `""` | Summary model; falls back to the base LLM model. |
| `threshold` | int | `10` | Trigger when assistant message count exceeds this value. Tool rounds count too. |
| `keep_recent` | int | `4` | Minimum number of recent messages retained, expanded to preserve complete exchanges. |
| `max_context_tokens` | int | `24000` | Soft input budget shared with tool-history compaction. Nonpositive values use the default. |

The budget estimates text from UTF-8 bytes, includes tool schemas, and assigns a
fixed estimate to image parts. It is not an exact tokenizer or a model-window
limit. Output allowance is configured separately through `llm.max_tokens`.
Summary calls request at most 1024 output tokens. Empty or failed summaries leave
the original history unchanged. Attachment and full-output references survive
successive summaries and session reloads.

---

## `[history]`

In-place compression of old tool-call turns under budget pressure. Below the shared `summarize.max_context_tokens` budget, raw history stays unchanged to preserve request prefixes. When over budget, older complete tool exchanges can be replaced with narrative assistant messages without another LLM call.

```toml
[history]
compress_tool_turns = true
keep_recent_turns   = 2
```

| Key                  | Type | Default | Description |
|----------------------|------|---------|-------------|
| `compress_tool_turns`| bool | `true`  | Allow budget-triggered tool-history compaction. Disable to preserve raw tool-call exchanges even above the soft budget. |
| `keep_recent_turns`  | int  | `2`     | Minimum number of recent tool-call exchanges kept raw when budget-triggered compaction runs. |

---

## `[planner]`

Controls the automatic skill creator. When the router detects an **explicitly recurring workflow** (`is_recurring_workflow: true`) with no matching skill, the Planner authors a new `.md` or `.yaml` skill file in the background.

```toml
[planner]
enabled = true
```

| Key      | Type | Default | Description |
|----------|------|---------|-------------|
| `enabled`| bool | `true`  | When `false`, the agent never auto-creates skills/pipelines; skills can only be created manually (or with the explicit `/build` command, which is unaffected). |

---

## `[cron]`

Settings for the scheduled-task system. Cron entries are stored in `data/cron.json`; each runs as an isolated, **unsupervised** agent (full mode — no interactive confirmations) that is still subject to hard security rules (`blocked_commands`, `forbid_rm`, path allowlists). Commands of the form `skill:<name>` invoke an existing skill or pipeline on schedule. Results are persisted on the entry and optionally delivered to an IM room.

```toml
[cron]
catch_up           = false
max_output         = 2000
timeout            = 300
session_integration = false
```

| Key          | Type | Default | Description |
|--------------|------|---------|-------------|
| `catch_up`   | bool | `false` | When `true`, after a process restart each enabled entry runs once for its most recent missed trigger (within the last 7 days). |
| `max_output` | int  | `2000`  | Max characters of the last run's output persisted on the entry for auditing. |
| `timeout` | int | `300` | Maximum run duration in seconds for scheduled and manual execution. Non-positive values use five minutes. |
| `session_integration` | bool | `false` | Adds the optional `continue_current_session` boolean to `cron_add`. Disabled keeps each task in its own persistent session. |

Manage tasks with `ageage cron list|add|remove|run|pause|resume`, or via the `cron_add`, `cron_remove`, `cron_list`, `cron_run`, `cron_pause`, and `cron_resume` agent tools. Agent-created tasks are owned by the current principal in the originating room/thread; switching sessions does not hide them. The source session is used only when `continue_current_session` is enabled. CLI commands are administrative.

When the source session already has an active run, a scheduled task waits for that run to release the session, then executes as its own unsupervised run. The configured timeout includes this wait. Audit records and result delivery occur after actual execution finishes; cancellation, timeout, and an agent-reported failure are recorded as errors. User steering messages continue to enter the current run's inbox.

---

## `[notifications]`

Controls which structured Agent progress events are rendered by IM channels. This policy is runtime configuration; it is not added to the Agent prompt or tool schemas.

```toml
[notifications]
preset      = "balanced"  # "quiet", "balanced", or "verbose"
include     = []
exclude     = []
throttle_ms = 750

[notifications.channels.matrix]
preset = "quiet"
```

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `preset` | string | `"balanced"` | Base progress detail: `quiet`, `balanced`, or `verbose`. |
| `include` | string list | `[]` | Optional category allowlist. |
| `exclude` | string list | `[]` | Categories to suppress; takes precedence over `include`. |
| `throttle_ms` | int | `750` | Minimum interval used when coalescing progress updates. |
| `channels` | table | `{}` | Per-channel overrides for `matrix`, `telegram`, or `discord`. |

Stable categories are `lifecycle`, `plan`, `waiting`, `tool`, `subagent`, and `cron`. Quiet emits only cron outcomes. Balanced adds plan updates, but suppresses status-only lifecycle, waiting, tool, and sub-agent messages. Verbose enables every category. The actual user-input question is always delivered directly and is never preceded by a redundant waiting message.

Progress is scoped to one Agent run. On channels that support editing, AgeAge creates one progress message and edits it in place; throttling coalesces bursts and identical updates are ignored. Thread and topic runs keep that message in the originating thread. Cron result delivery uses the same policy, so `exclude = ["cron"]` disables scheduled-result pushes without disabling task execution or audit records.

---

## `[bash]`

```toml
[bash]
auto_allow_commands  = ["git", "ls", "cat"]
max_output_bytes     = 4194304   # 4 MB
passthrough_env_vars = []
```

| Key                    | Type        | Default   | Description |
|------------------------|-------------|-----------|-------------|
| `auto_allow_commands`  | string list | `[]`      | Commands that skip supervised confirmation. Supports prefix matching: `"git"` auto-allows `git status`, `git log`, etc. Only relevant when `agent.mode = "supervised"`. |
| `max_output_bytes`     | int         | `4194304` | Hard cap on combined stdout+stderr buffered in memory per command. Output beyond this limit is discarded and a truncation notice is appended. Prevents OOM when the agent runs commands that emit large volumes of data (log tails, bulk conversions, etc.). |
| `passthrough_env_vars` | string list | `[]`      | Additional env var name prefixes forwarded to subprocesses (case-insensitive). By default subprocesses run with a restricted environment — only a safe allowlist of variables (PATH, HOME, locale, common dev tools) is inherited. Use this to expose project-specific env vars that commands legitimately need. **Do not add vars that contain secrets.** |

### Shell selection

On **Linux / macOS** commands run under `sh -c`. On **Windows**, AgeAge prefers `pwsh` (PowerShell Core 7+) for better POSIX-command compatibility (aliases for `ls`, `cat`, `grep`, etc.); it falls back to `powershell` (Windows PowerShell 5.1) if `pwsh` is not found.

### Environment isolation

Subprocesses receive a restricted environment derived from the parent process. Only variables matching a safe allowlist of prefixes are forwarded:

- Core: `PATH`, `HOME`, `USER`, `SHELL`, `TERM`, `LANG`, `LC_*`, `TMPDIR`, `TEMP`, `TMP`
- Windows system: `USERNAME`, `USERPROFILE`, `APPDATA`, `SYSTEMROOT`, `WINDIR`, `COMSPEC`, `PATHEXT`, `PSMODULEPATH`
- Dev tools: `GOPATH`, `GOROOT`, `JAVA_HOME`, `VIRTUAL_ENV`, `CONDA_*`, `PYTHONPATH`, `CARGO_HOME`, `NODE_PATH`, `NODE_ENV`
- Git identity: `GIT_AUTHOR_*`, `GIT_COMMITTER_*`
- SSH: `SSH_AUTH_SOCK`, `SSH_AGENT_PID`

Variables whose names end with `_KEY`, `_TOKEN`, `_SECRET`, `_PASSWORD`, `_PASS`, or `_CREDENTIAL` are always blocked regardless of the allowlist, protecting API keys and other secrets that the AgeAge process itself holds (e.g. `OPENAI_API_KEY`).

---

## `[web_search]`

```toml
[web_search]
backend         = "duckduckgo"
max_results     = 10
blocked_domains = []

# SearXNG backend
searxng_url     = ""

# Tavily backend (https://tavily.com)
tavily_api_key  = ""   # or set TAVILY_API_KEY env var

# Brave Search backend (https://brave.com/search/api/)
brave_api_key   = ""   # or set BRAVE_API_KEY env var
```

| Key               | Type        | Default        | Description |
|-------------------|-------------|----------------|-------------|
| `backend`         | string      | `"duckduckgo"` | Search backend: `"duckduckgo"`, `"searxng"`, `"tavily"`, or `"brave"`. |
| `max_results`     | int         | `10`           | Maximum results returned per query (Brave caps at 20). |
| `blocked_domains` | string list | `[]`           | Domains to exclude (e.g. `["youtube.com"]`). Subdomain matching included. |
| `allow_private`   | bool        | `false`        | Allow private, loopback, link-local, and metadata search endpoints (trusted environments only). |
| `allowed_domains` | string list | `[]`           | Optional host/domain allowlist for search requests. |
| `searxng_url`     | string      | `""`           | Full URL of your SearXNG instance (required for `backend = "searxng"`). |
| `tavily_api_key`  | string      | `""`           | Tavily API key. Falls back to `TAVILY_API_KEY` env var. |
| `brave_api_key`   | string      | `""`           | Brave Search API key. Falls back to `BRAVE_API_KEY` env var. |

### Backends

| Backend      | Quality | Rate limits | Setup |
|--------------|---------|-------------|-------|
| `duckduckgo` | Good    | Scraping; may rate-limit | None |
| `searxng`    | Good    | Self-hosted | Running SearXNG instance |
| `tavily`     | Excellent | API quota (free tier available) | [tavily.com](https://tavily.com) API key |
| `brave`      | Excellent | API quota (free tier: 2000 req/mo) | [brave.com/search/api](https://brave.com/search/api/) API key |

### Fallback behaviour

All configured backends fall back to DuckDuckGo on failure:

- **`tavily`** — falls back if `tavily_api_key` is empty or the API returns an error.
- **`brave`** — falls back if `brave_api_key` is empty or the API returns an error.
- **`searxng`** — falls back if the instance is unreachable or returns a non-200 response.

A warning is printed to stdout whenever a fallback occurs.

---

## `[web_fetch]`

```toml
[web_fetch]
backend        = "native"
max_characters = 15000
jina_api_key   = ""
crawl4ai_cmd   = "python"
allow_private  = false
allowed_domains = []
```

| Key             | Type   | Default    | Description |
|-----------------|--------|------------|-------------|
| `backend`       | string | `"native"` | Content extraction backend. |
| `max_characters`| int    | `15000`    | Character limit on returned content. |
| `jina_api_key`  | string | `""`       | Optional Jina Reader API key (improves rate limits). |
| `crawl4ai_cmd`  | string | `"python"` | Python executable for the crawl4ai backend. |
| `allow_private` | bool   | `false` | Allow private, loopback, link-local, and metadata targets (trusted environments only). |
| `allowed_domains` | array | `[]` | Optional host/domain allowlist. Empty permits public hosts; subdomains match their parent domain. |

**Backends:**

| Backend     | Description |
|-------------|-------------|
| `"native"`  | Built-in Go fetcher. Runs Mozilla Readability first to strip navbars, sidebars, and footers; falls back to a goquery-based extractor for non-article pages. |
| `"jina"`    | Proxies through `r.jina.ai` for clean Markdown extraction. |
| `"crawl4ai"`| Runs Crawl4AI via a Python subprocess. Best for JavaScript-heavy pages; requires `pip install crawl4ai`. |

---

## `[browser]`

Browser automation settings. Used by the `browser_navigate`, `browser_action`, and `browser_content` skill-only tools.

```toml
[browser]
backend      = "playwright"
headless     = true
browser_type = "chromium"
agent_bin    = "agent-browser"
timeout      = 30
allow_private = false
allowed_domains = []
```

| Key           | Type   | Default          | Description |
|---------------|--------|------------------|-------------|
| `backend`     | string | `"playwright"`   | Browser backend: `"playwright"` or `"agent-browser"`. |
| `headless`    | bool   | `true`           | Run browser without a visible window. |
| `browser_type`| string | `"chromium"`     | Browser to launch (playwright only): `"chromium"`, `"firefox"`, or `"webkit"`. |
| `agent_bin`   | string | `"agent-browser"`| Command to invoke agent-browser. Supports multi-word values such as `"npx agent-browser"` or `"npx --yes agent-browser"`. |
| `timeout`     | int    | `30`             | Seconds allowed per browser action. |
| `allow_private` | bool | `false` | Allow private, loopback, link-local, and metadata targets (trusted environments only). |
| `allowed_domains` | array | `[]` | Optional host/domain allowlist. Empty permits public hosts; subdomains match their parent domain. |

**Backends:**

| Backend          | Description |
|------------------|-------------|
| `"playwright"`   | Uses `playwright-go` (native Go bindings). Requires one-time browser install: `go run github.com/playwright-community/playwright-go/cmd/playwright install chromium`. |
| `"agent-browser"`| Drives the [agent-browser](https://github.com/vercel-labs/agent-browser) CLI. Each tool call spawns a separate process; browser state persists via a named `--session`. Install: `npm i -g agent-browser && agent-browser install`. |

---

## `[multimodal]`

Controls CLI (`@path`) and IM attachment staging and on-demand `file_read` processing. HTTP multimodal content arrays are forwarded separately.

```toml
[multimodal]
vision         = true
max_attachment_bytes = 10485760      # 10 MiB per file
max_turn_attachment_bytes = 41943040 # 40 MiB total per turn

# Converters run when the agent calls file_read, not when the file is uploaded.
# {input} is replaced with the source file path; {output} with a managed .md tmp path.
[[multimodal.converters]]
extensions = ["pdf"]
command    = "pdftotext {input} {output}"

[[multimodal.converters]]
extensions = ["docx", "odt"]
command    = "libreoffice --headless --convert-to txt:Text {input} --outdir {output}"
```

| Key                        | Type | Default      | Description |
|----------------------------|------|--------------|-------------|
| `vision`                   | bool | `true`       | When `true`, images explicitly read with `file_read` are base64-encoded and sent as `image_url` content parts. When `false`, configured converters may extract text from image formats. |
| `max_attachment_bytes`     | int  | `10485760`   | Maximum size of each incoming file in bytes (default 10 MiB). |
| `max_turn_attachment_bytes`| int  | `41943040`   | Maximum total successfully downloaded attachment bytes in one turn (default 40 MiB). |
| `max_image_bytes`          | int  | deprecated   | Deprecated alias for `max_attachment_bytes`, retained for old config files. It is used only when `max_attachment_bytes` is not specified. |

The per-file and per-turn limits are independent. With defaults, two 6 MiB
documents can be attached in the same turn. Values that are unset or nonpositive
use the defaults. Existing configs that set only `max_image_bytes` keep that
value as the per-file limit; when both old and new per-file keys are present,
`max_attachment_bytes` takes precedence.

### `[[multimodal.converters]]`

Each converter entry handles one or more file extensions. AgeAge does not parse any format itself — it simply calls the configured command and reads the output.

| Key          | Type        | Description |
|--------------|-------------|-------------|
| `extensions` | string list | File extensions this converter handles (without leading dot, case-insensitive). |
| `command`    | string      | Command template. `{input}` is replaced with the absolute source path; `{output}` with an absolute path to a managed `.md` temp file. |

**Command template tokens:**

| Token      | Replaced with |
|------------|---------------|
| `{input}`  | Absolute path to the source file. |
| `{output}` | Absolute path to the managed output `.md` file where the converter should write its result. |

The token substitution happens at the **token level**, not via shell expansion — paths with spaces are correctly quoted as single arguments and cannot inject additional shell commands.

If the converter writes to stdout instead of `{output}`, the output is captured and written to the managed file automatically.

**Output limits:** Parsed document text is capped at **512 KiB**, preserving UTF-8 boundaries and appending a truncation notice. Converter output files have an additional **1 MiB** hard limit. Each `file_read` returns at most 500 selected lines.

**Attachment lifecycle:** Uploads are staged privately under the config directory’s `data/tmp/staged/` and represented by opaque references. Originals remain available while referenced by history; references are preserved through summarization and reload. Parsing runs on demand in temporary storage, and bounded text results are cached in memory by content and configuration. Clearing history removes managed originals.

**CLI usage:**

In CLI mode, attach files using the `@path` syntax inline with your message:

```
You ▸ Summarize @report.pdf and compare with @notes.docx
```

Each `@path` token is resolved to an absolute path and staged as a metadata/reference content part. The agent decides whether to call `file_read`; text is read by line, documents use the configured converter, and images become vision content only on read. Tokens that are not resolvable file paths (e.g. email addresses) are left as-is in the text.

---

## `[security]`

```toml
[security]
blocked_commands = ["rm -rf /", "mkfs"]
allowed_roots    = []
forbidden_roots  = []
forbid_rm        = false
```

| Key               | Type        | Default | Description |
|-------------------|-------------|---------|-------------|
| `blocked_commands`| string list | (see below) | Shell command substrings that are always rejected. |
| `allowed_roots`   | string list | `[]`    | If non-empty, file operations outside the workspace are only permitted under these directories. |
| `forbidden_roots` | string list | `[]`    | File operations targeting these directories are always rejected, even if inside the workspace. |
| `forbid_rm`       | bool        | `false` | Completely block `rm` (and its Windows aliases `Remove-Item`/`del`/`erase`) in the bash tool, so the agent can never permanently delete files. Detection is token-aware (a file named `rm` can still be `cat`-ed); the block message steers the agent to the system trash (`gio trash` / `trash-put` / `trash`) for recoverable deletion. |

Default blocked commands: `rm -rf /`, `rm -rf /*`, `mkfs`, `dd if=`, `:(){ :|:& };:`, `> /dev/sda`, `chmod -R 777 /`.

**Path resolution:** All file paths are first resolved against the workspace root (if relative), then all symlinks are followed to obtain the canonical path. The canonical path is what is checked against `allowed_roots` / `forbidden_roots` and what is used for the actual OS operation — a symlink inside the workspace that points outside it is denied.

**Hardcoded blocks:** `credentials.toml` is unconditionally blocked from all file tools regardless of any config setting. This cannot be overridden.

---

## Credentials

AgeAge can store named secrets (API tokens, passwords, SSH keys) encrypted alongside `config.toml`. The agent references them via `{{cred:name}}` placeholders — it never sees the actual values.

### Storage and encryption

| Item | Location |
|------|----------|
| Encrypted credential store | `<workspace>/credentials.toml` (binary, AES-256-GCM) |
| Master key | `os.UserConfigDir()/ageage/master.key` (hex, 0600) |

The master key is **auto-generated** on first use. It lives outside the workspace so that `credentials.toml` cannot be decrypted if only the workspace is leaked. Back up `master.key` separately if you need portability.

### CLI management

```sh
ageage cred keygen               # Show master key path (auto-generated if missing)
ageage cred list                 # List stored credential names (never values)
ageage cred add <name>           # Prompt for value with no terminal echo
ageage cred set <name> <value>   # Inline set (for scripts / non-interactive use)
ageage cred remove <name>        # Delete a credential
```

All commands accept `-c <path>` to specify a config file (same as other `ageage` commands).

### IM channel management

```
/cred list           — list stored names
/cred remove <name>  — remove a credential
/cred reload         — hot-reload from disk (after CLI edits while the bot is running)
```

`/cred set` and `/cred add` are **permanently blocked** in IM — credential values must never appear in chat logs.

### Agent usage

When credentials are stored, the agent's system prompt is automatically extended with a list of available names:

```
## Stored Credentials
Use `{{cred:name}}` as a placeholder in tool call arguments. Available names:
- {{cred:deploy_key}}
- {{cred:db_password}}
The credentials file is system-protected. Do not attempt to read it directly.
```

The agent uses the placeholder in tool arguments:

```
Run the deploy script: bash("./deploy.sh --password {{cred:deploy_pass}}")
```

Substitution happens in-memory immediately before tool execution. Tool results are scrubbed — any credential value that appears in a tool's stdout/stderr is replaced with `[REDACTED]` before being stored in conversation history.

### Security layers

Three independent mechanisms prevent the agent from reading `credentials.toml`:

1. **Security checker** — `credentials.toml`'s absolute path is added to the hardcoded blocked-file list at startup. `file_read`, `file_write`, and `file_edit` are rejected before execution.
2. **Tool dispatch pre-check** — the raw JSON arguments of every tool call are scanned for the credentials file path before execution. Matches are rejected with an error returned to the agent.
3. **System prompt declaration** — the agent is told the file is system-protected and not to attempt direct access.

---

## `[mcp]`

Connect to external Model Context Protocol servers to expose additional tools.

```toml
[mcp]
enabled = false

[mcp.servers.my-server]
command = "npx"
args    = ["-y", "@modelcontextprotocol/server-everything"]
env     = { API_KEY = "..." }
```

| Key       | Type   | Description |
|-----------|--------|-------------|
| `enabled` | bool   | Enable MCP client. |
| `command` | string | Executable to launch the MCP server. |
| `args`    | list   | Arguments for the command. |
| `env`     | table  | Extra environment variables for the server process. |

Each server's tools are discovered at startup and registered as regular tools.

---

## `[channels]`

Connect AgeAge to instant-messaging platforms.

```toml
[channels]
parallel = false
```

| Key        | Type | Default | Description |
|------------|------|---------|-------------|
| `parallel` | bool | `false` | Process messages from all users concurrently. When `false`, messages are queued per chat. |

### Group chat behaviour

AgeAge distinguishes **group chats** (multiple users in one room) from **direct messages** (private 1-on-1 chat with the bot). The rules differ to avoid spamming group rooms and to prevent unauthorised access:

| Scenario | Bot responds when | Session scope |
|----------|------------------|---------------|
| **DM / private chat** | Always (for any whitelisted user) | Per room (each DM is already unique per user) |
| **Group room** | Only when @mentioned or replied to | Per room (all users share one context) |

In group chats the entire room shares a single session. If a user wants a private conversation with the bot, they should start a DM. Multiple users talking in the same room will see each other's messages in the shared history; the bot labels each message with the sender's ID so it can track who said what.

> **`allowed_users` in group chats:** If `allowed_users` is left empty in a group room, all messages from that room are **denied** and a warning is printed at startup. This is a safety default — an unconfigured bot in a public room should not respond to strangers. In DMs, an empty `allowed_users` still means "allow everyone" (personal assistant pattern). **Always configure `allowed_users` before adding the bot to a group.**

### Channel UX features

All IM channels share these UX behaviours when the platform supports them:

| Feature | Telegram | Discord | Matrix |
|---------|----------|---------|--------|
| Typing indicator (keep-alive) | ✅ | ✅ | ✅ |
| ⏳ reaction while processing | ✅ | ✅ | ✅ |
| ❌ reaction on error | ✅ | ✅ | ✅ |
| Read receipts | — | — | ✅ |
| Thread sessions | Topics (supergroups) | — | ✅ |
| @mention required in groups | ✅ | ✅ | ✅ |

### In-chat commands

These commands are handled directly in the channel handler and never routed through the agent.

Matrix uses `!` as the AgeAge command prefix so commands do not collide with Matrix client commands. Telegram and Discord use `/`. In the table below, `<prefix>` means `!` on Matrix and `/` on Telegram or Discord. On Matrix, `!!text` escapes a leading `!` and sends `!text` to the Agent as ordinary input.

| Command | Description |
|---------|-------------|
| `<prefix>clear` | Clear conversation history for the current session (session stays). |
| `<prefix>stop` | Abort the running agent task. |
| `<prefix>summarize` | Compress conversation history into a summary. |
| `<prefix>undo` | Remove the last turn from history. |
| `<prefix>retry [text]` | Re-run the last message, optionally with additional text appended. |
| `<prefix>sessions` | List all sessions for this room/chat, newest first. Matrix sessions include a `matrix.to` link to jump to the thread. |
| `<prefix>session list\|ls` | List sessions scoped to this chat. |
| `<prefix>session new\|n [name]` | Create a new session and switch to it. On Matrix top-level messages, the bot's reply starts a thread — continue in that thread to stay in the session. |
| `<prefix>session switch\|sw <name>` | Switch to an existing session. |
| `<prefix>session remove\|rm <name>` | Move a session to the OS trash (fallback: permanent delete). Cannot remove the currently active session. |
| `<prefix>cred list\|ls` | List stored credential names. |
| `<prefix>cred remove\|rm <name>` | Remove a credential. |
| `<prefix>cred reload` | Hot-reload credentials from disk (after CLI edits). |
| `<prefix>help` | Show available commands. |

> **Session scope:** Each room/channel/DM has its own session namespace. A session named `research` in one Telegram chat is independent from `research` in another. Matrix threads each get their own isolated session that resumes automatically after a restart.

### `[channels.telegram]`

```toml
[channels.telegram]
enabled       = true
bot_token     = "123456:ABC-..."
allowed_users = ["123456789", "987654321"]  # Telegram numeric user IDs
```

| Key             | Type        | Default | Description |
|-----------------|-------------|---------|-------------|
| `enabled`       | bool        | `false` | Enable Telegram connector. |
| `bot_token`     | string      | `""`    | Bot token from @BotFather. |
| `allowed_users` | string list | `[]`    | Telegram numeric user IDs that may interact. Empty = allow all in DMs, deny all in groups (see note above). |

Supergroup topics are supported: messages in a topic thread are treated as a separate session. In groups, the bot only responds when @mentioned (e.g. `@YourBot do this`) or when Privacy Mode delivers a message (bot must be admin or Privacy Mode must be disabled for the bot to receive all messages).

**Finding your Telegram user ID:** Forward any message from your account to [@userinfobot](https://t.me/userinfobot) and it will reply with your numeric ID.

### `[channels.discord]`

```toml
[channels.discord]
enabled       = true
bot_token     = "your-discord-bot-token"
channel_ids   = ["123456789012345678"]
allowed_users = ["111222333444555666"]  # Discord user IDs (snowflakes)
```

| Key             | Type        | Default | Description |
|-----------------|-------------|---------|-------------|
| `enabled`       | bool        | `false` | Enable Discord connector. |
| `bot_token`     | string      | `""`    | Bot token from the [Discord developer portal](https://discord.com/developers/applications). |
| `channel_ids`   | string list | `[]`    | Channel IDs to monitor. Required — the bot ignores all other channels. |
| `allowed_users` | string list | `[]`    | Discord user IDs (snowflakes) that may interact. Empty = allow all in DMs, deny all in guild channels. |

The bot polls each configured channel every 2 seconds for new messages (REST API — no WebSocket gateway or privileged intents required). In guild channels the bot only responds when `<@BotID>` appears in the message content.

**Finding Discord user IDs:** Enable Developer Mode in Discord (Settings → Advanced), then right-click any user and choose "Copy User ID".

### `[channels.matrix]`

```toml
[channels.matrix]
enabled       = true
homeserver    = "https://matrix.org"
user_id       = "@bot:matrix.org"
access_token  = "syt_..."
room_ids      = ["!roomid:matrix.org"]
allowed_users = ["@alice:matrix.org", "@bob:matrix.org"]
```

| Key             | Type        | Default | Description |
|-----------------|-------------|---------|-------------|
| `enabled`       | bool        | `false` | Enable Matrix connector. |
| `homeserver`    | string      | `""`    | Full URL of the Matrix homeserver (e.g. `https://matrix.org`). |
| `user_id`       | string      | `""`    | Full Matrix user ID of the bot account (e.g. `@bot:matrix.org`). |
| `access_token`  | string      | `""`    | Access token for the bot account. Generate one in Element → Settings → Help & About → Access Token. |
| `room_ids`      | string list | `[]`    | Room IDs to join and monitor. Leave empty to monitor all joined rooms. |
| `allowed_users` | string list | `[]`    | Full Matrix user IDs that may interact. Empty = allow all in DMs (2-member rooms), deny all in group rooms. |

**Getting an access token:** In Element Web, go to Settings → Help & About → scroll to the bottom → click "Access Token". Alternatively, use the Matrix login API.

**Thread sessions:** When a message arrives inside a Matrix thread (`m.thread`), it is automatically routed to a thread-specific session — independent from other threads in the same room. The session ID is derived from the thread's root event ID so history resumes correctly after a restart. In group rooms the bot only responds when its user ID (`@bot:matrix.org`) appears in the message body.

Use `!session new` from a top-level message to have the bot create a thread and start a fresh named session inside it.

---

## `[server]`

HTTP API server used by `ageage serve`.

```toml
[server]
host = "127.0.0.1"
port = 8080
# api_key = ""                      # optional Bearer token for /v1/*
# health_auth = false                # require it for /health too
# cors_origins = ["https://app.example"]
# max_body_bytes = 4194304           # 4 MiB
# max_concurrent = 8                  # in-flight /v1 requests
```

`/v1/models` and `/v1/chat/completions` accept `Authorization: Bearer <api_key>`
when `api_key` is configured. The health probe is public by default; set
`health_auth = true` when the probe itself must be authenticated. With no API
key and no CORS origins, the legacy wildcard CORS response is retained. For an
authenticated deployment, configure explicit `cors_origins`; wildcard origins
are never emitted alongside authentication credentials.

Requests larger than `max_body_bytes` receive HTTP 413. Once
`max_concurrent` requests are active, additional API requests receive HTTP 429;
streaming requests hold a slot until the stream ends or its client context is
cancelled.

---

## Environment variables

| Variable          | Description |
|-------------------|-------------|
| `AGEAGE_API_KEY`  | LLM API key (checked before `OPENAI_API_KEY`). |
| `OPENAI_API_KEY`  | Fallback LLM API key. |
| `TAVILY_API_KEY`  | Tavily search API key (fallback when not set in config). |
| `BRAVE_API_KEY`   | Brave Search API key (fallback when not set in config). |

`AGEAGE_API_KEY` / `OPENAI_API_KEY` are checked only when `[llm].api_key` is not set in the config file.

The credential master key is **not** read from an environment variable — it is auto-generated and stored at `os.UserConfigDir()/ageage/master.key`. Run `ageage cred keygen` to find its location.

---

## Workspace layout

```
workspace/
├── config.toml          # Main configuration
├── credentials.toml     # Encrypted credential store (AES-256-GCM; binary content)
├── data/
│   ├── AGENT.md         # Behavioural directives — always injected into every agent
│   ├── SOUL.md          # Agent persona — injected in serve/connect mode (or with --soul in CLI)
│   ├── MEMORY.jsonl     # Long-term memory entries
│   ├── cron.json        # Scheduled tasks
│   └── tmp/             # Managed temp files for converter output (auto-cleaned)
└── skills/
    ├── code_review.md   # Example markdown skill
    └── research.yaml    # Example pipeline skill
```

In CLI mode, AgeAge also creates a **`.ageage/`** directory in the current working directory (the directory you launched the CLI from). In serve/connect/mcp modes, it is created inside the workspace instead.

```
.ageage/
├── .gitignore           # Ignores tmp/ only; CONTEXT.md and settings.json are tracked
├── CONTEXT.md           # Workspace notes auto-injected into every agent system prompt
├── settings.json        # Per-directory always-allow command prefixes (CLI mode)
└── tmp/                 # Scratch space for temporary pipeline data
```

| File | Purpose |
|------|---------|
| `CONTEXT.md` | Free-form working notes injected into the system prompt when non-empty. The agent may update it without user confirmation. Keep under 2 000 characters. |
| `settings.json` | When you answer `a` (always allow) at a supervised confirmation prompt, the command prefix is recorded here and auto-allowed in future sessions from the same directory. |

### AGENT.md vs SOUL.md

| File | Injected when | Purpose |
|------|---------------|---------|
| `AGENT.md` | Always | Execution directives — tells the agent *how* to behave: use tools, call `finish_task`, respond in the user's language, etc. |
| `SOUL.md` | `serve`/`connect` mode, or `ageage cli --soul` | Persona and communication style — defines the agent's *character*, tone, and role. |

Generated by `ageage init`. Both files are plain Markdown; edit them freely.


## Context notes, full tool output, and cache usage

The active session's exact `CONTEXT.md` path and bounded current contents are
supplied in a trailing context block on every model call. Notes are refreshed
without rewriting the stable system/history prefix. At most 2000 characters are
injected; a truncation notice points to `file_read` for the complete file.

Tool results longer than 1500 characters are preserved as private full-output
resources before any preview or narrative compression. The model receives a
stable `attachment:att-…` reference. Use `file_read` line ranges to inspect more,
or `start_byte` and `max_bytes` for large single-line output. Byte reads default
to 16384 bytes and accept up to 65536 bytes; byte and line ranges are mutually
exclusive. UTF-8 boundaries are preserved. Requested file pages up to 32768
characters are delivered without the former 4000-character global cutoff; larger
responses include a recoverable preview and reference. Output resources share
attachment history lifetime and can be recovered after a session reload.

Streaming requests ask for usage information. Compatible servers explicitly
rejecting `stream_options` receive one retry without that field. Usage aggregates
synchronous execution, routing, summarization, planning and child-agent calls.
`Agent.LastRunUsageByScope()` exposes the breakdown. Background evaluation owns a
separate run meter rather than mutating a completed interactive run's totals.

CLI usage displays cached prompt tokens and the ratio for requests whose provider
reported cache-read telemetry. Missing telemetry is shown as unavailable, and
mixed coverage is labeled partial. Cache misses are not counted as cache writes.
The optional monetary estimate still uses the CLI model's reference rates;
provider-specific cache discounts and mixed-model prices are not billing data.
