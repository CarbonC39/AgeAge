# AgeAge v3 Starlark Workflows

Workflows live in `$DATA/ext/workflows/<name>.star` and run deterministically inside a bounded Starlark interpreter. Validate with `ageage workflow check <file>` before running.

## Host Primitives
- `tool(name, **kwargs)`: invoke any authorized tool through `ToolDispatcher`. Inherits the caller's permissions and hard boundaries.
- `llm(prompt, tier="base", json=False)`: single-shot completion. When `json=True`, returns parsed JSON data.
- `notify(text)`: send a concise status or delivery message to the current room/thread (or stdout in CLI mode).
- `pmap(fn, items, max_workers=4)`: bounded parallel map. Each worker runs in an independent Starlark thread with frozen inputs, no nested `pmap`, and shared parent run budgets.
- `attempt(fn, *args, **kwargs)`: call `fn` and capture failure, returning `struct(ok=bool, value=..., error=str_or_None)`.
- `retry(fn, attempts=3, backoff_ms=500, idempotent=True)`: retry transient failures only for idempotent operations.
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
    return tool("web_fetch", url=url, max_bytes=4096)

def run(args):
    urls = args.get("urls", [])
    results = []
    for url in urls:
        res = attempt(retry, lambda: fetch_page(url), attempts=2, idempotent=True)
        if not res.ok:
            results.append({"url": url, "error": res.error})
            continue
        summary = llm(
            "Return JSON {\"url\": str, \"takeaway\": str} for:\n" + res.value["body"],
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
