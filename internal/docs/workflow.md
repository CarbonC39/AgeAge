# AgeAge v3 Starlark Workflows

Workflows live in `$DATA/ext/workflows/<name>.star` and run deterministically inside a bounded Starlark interpreter. Validate with `ageage workflow check <file>` before running.

## Host Primitives
- `tool(name, **kwargs)`: invoke any authorized tool through `ToolDispatcher`. Returns a string and inherits the caller's permissions and hard boundaries.
- `llm(prompt, tier="base", json=False)`: single-shot completion. When `json=True`, returns parsed JSON data.
- `notify(text)`: send a concise status or delivery message to the current room/thread (or stdout in CLI mode).
- `pmap(items, fn, concurrency=4)`: bounded parallel map. Each worker runs in an independent Starlark thread with frozen inputs, no nested `pmap`, and shared parent run budgets.
- `attempt(fn, *args, **kwargs)`: call `fn` and capture failure, returning `struct(ok=bool, value=..., error=str_or_None, category=str_or_None, retryable=bool_or_None)`. The last two fields are `None` when no classified failure occurred.
- `retry(fn, times=3, backoff=2.0, allow_non_idempotent=False)`: retry idempotent operations. Explicitly non-retryable failures stop immediately. Unclassified failures use the configured attempt limit.
- `json`: preloaded module (`json.encode(x)`, `json.decode(s)`).

## Forbidden Syntax
Starlark is intentionally restricted. Do **not** use:
- `try` / `except` / `finally` / `raise` (use `attempt()` instead)
- f-strings like `f"hello {name}"` (use `"hello {}".format(name)` or `%`)
- `import` statements (no external modules; `json` is preloaded)
- `while` loops (use bounded `for` loops over finite sequences or `range(...)`)
- Nested `pmap` calls, classes, or unbounded recursion

Execution is capped by `SetMaxExecutionSteps` and propagates `ctx` cancellation.

## Fallback Example
```python
def fetch_page(url):
    return tool("web_fetch", url=url)

def run(input):
    urls = input.split()
    results = []
    for url in urls:
        res = attempt(retry, fetch_page, url, times=2)
        if not res.ok:
            results.append({"url": url, "error": res.error})
            continue
        summary = llm(
            "Return JSON {\"url\": str, \"takeaway\": str} for:\n" + res.value,
            tier="base",
            json=True,
        )
        results.append(summary)

    payload = json.encode(results)
    notify("Processed {} URLs.".format(len(results)))
    return payload
```

## Operational Notes
- Trigger manually in Matrix with `!<workflow> [args]` or via Cron (`target_type = "workflow"`).
- Nested `agent()` and `ask()` calls are not supported inside Starlark workflows.
- Unattended workflow runs auto-deny tool calls that require interactive `ask` approval.
