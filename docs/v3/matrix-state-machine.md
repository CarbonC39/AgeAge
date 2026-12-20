# AgeAge v3 Matrix State Machine Contract

This document freezes the event admission, synchronization, authorization, coalescing, approval binding, and session concurrency state machine for the native `maunium.net/go/mautrix` (non-E2EE) Matrix channel.

## Core Design Principles

1. **Commit before dispatch**: Every `/sync` response is committed to SQLite (`room_log`, `next_batch`, per-room `prev_batch`) in a single transaction before any live trigger is dispatched.
2. **At-most-once crash window**: If the daemon crashes after committing `/sync` and before persisting `messages` for a triggered event, the event is intentionally **not** replayed on restart. Avoiding duplicated side effects takes priority over re-running a single missed prompt.
3. **Explicit identity & scoping**: Authorization, approval matching, replies, and sessions use explicit Matrix IDs, database keys, and `ingest_seq` watermarks—never regexes over message prose.
4. **No self-deadlock**: Lock acquisition never re-enters a read lock while holding a write lock; long-running LLM calls, downloads, and approval waits never hold SQLite transactions or room mutexes.

---

## 1. Transactional `/sync` Pipeline

```text
GET /_matrix/client/v3/sync?since=<next_batch>&timeout=...
  │
  ▼
[Single SQLite Transaction]
  1. Upsert room_log rows (unique event_id, monotonic ingest_seq)
     - Apply edits (m.replace) to target row body/meta_json
     - Apply redactions (m.room.redaction, room v11 compatible: redacts field or event_id)
  2. Update per-room prev_batch (only if not yet set or advancing backfill anchor)
  3. Update sync_state.next_batch
  4. Update room encryption flags (if m.room.encryption state event observed)
  ▼
COMMIT
  │
  ▼
[Memory Dispatch — ONLY when is_initial_sync == false AND event is live timeline]
  - Initial sync (next_batch was empty before request): NEVER triggers runs, approvals, or commands.
  - Local history queries (`chat_history`): read `room_log` only; NEVER trigger runs, approvals, or commands.
  - Redacted or bot-authored events (sender == bot user_id): NEVER trigger.
```

### Crash Window Semantics

| Crash Point | State on Restart | Outcome |
| --- | --- | --- |
| Before `COMMIT` | Old `next_batch` remains | `/sync` redelivers batch; idempotent `INSERT OR IGNORE` on `room_log.event_id` |
| After `COMMIT`, before `messages` row created | New `next_batch` saved; event exists in `room_log` | Event is **at-most-once**; not replayed automatically |
| After `messages` row created, before outbound reply | Run recorded in DB | Outbound sends use stable `txn_id`; incomplete runs are not auto-replayed |
| During outbound send | Retryable transport failure | Same `txn_id` deduplicated by homeserver |

---

## 2. Room & Event Admission

1. **Auto-join**: Disabled by default (`matrix.auto_join = false`). When enabled, unencrypted room invites from `admin_users` and `trigger_users` are accepted. Other senders’ invites are actively declined regardless of this setting. A filtered sync checks outstanding invites on restart and after failed rejections without advancing the saved timeline cursor.
2. **Encryption blocking (E2EE)**:
   - On encountering an `m.room.encryption` state event (either in `/sync` state or timeline), mark `room.encrypted = true` in memory and persist it.
   - Immediately stop all agent triggers, command handling, attachment downloads, and outbound business replies in that room.
   - Emit a single non-repeating warning log (and reflect the room in `GET /v1/status` -> `matrix.encrypted_rooms_blocked`).
   - Optionally send one plaintext notice only if the room still accepts unencrypted notices; otherwise fail silently with structured log warning.
3. **Supported event types**:
   - `m.room.message` (`m.text`, `m.notice`, `m.image`, `m.file`, `m.audio`, `m.video`)
   - `m.room.redaction` (redacts target event in `room_log`; never triggers)
   - `m.room.encryption` (blocks room)
   - Edits (`m.relates_to.rel_type == "m.replace"`): update `room_log`, never start a new agent turn, and never substitute for a fresh approval reply.
4. **Wake-up / Addressing rules** (for `trigger_users`):
   - A message addresses the bot if **any** of the following holds:
     - Direct room with only bot + user (or configured DM trigger policy), OR
     - `m.mentions.user_ids` contains `bot_user_id`, OR
     - Plain `body` contains the exact full `user_id` (e.g. `@bot:example.org`) at non-identifier boundaries (bare `localpart` and room `displayname` never trigger), OR
     - `formatted_body` contains a `matrix.to` user pill pointing to `bot_user_id`, OR
     - **True** `m.in_reply_to.event_id` targets a bot-authored event (explicitly **excluding** thread fallback `m.relates_to.is_falling_back == true`).
   - Prefix `!` commands are admitted whenever the message starts with `!` and sender authorization passes.
   - Prefix `!!<text>` forces immediate non-command prompt admission (literal escape for leading `!`).

---

## 3. Authorization Matrix

Users are classified into explicit, non-overlapping policy checks derived from config arrays (re-evaluated on `!reload`):

| Role | Config Field | Default | Capabilities |
| --- | --- | --- | --- |
| Admin | `admin_users` | required | `!reload`, all `!` commands, trigger runs, implicit default for `approver_users` |
| Approver | `approver_users` | `admin_users` | React or reply to pending approval cards (decoupled from `trigger_users`) |
| Trigger | `trigger_users` | `[]` (deny all!) | Address bot, submit prompts, send attachments, run `!` commands except `!reload`, answer `ask_user` in own scope |
| Observe | `observe_users` | `[]` (disabled) | Events recorded in `room_log` for passive context only; edits/redactions mirrored; **never** download attachments, **never** enter command/approval/trigger pipeline |
| Unauthorized | (none) | — | Ignored silently (no reply, no download, optional debug log) |

Key invariants:
- Empty `trigger_users` denies **all** triggers by default (fail-closed).
- `observe_users` cannot trigger, approve, run `!` commands, or cause media downloads.
- `approver_users` may approve even if not in `trigger_users`, and `trigger_users` cannot approve unless also in `approver_users`.
- `room_log.trust_role` records the sender's role at ingest time (`bot | admin | trigger | observed`). Context injected into the LLM always marks `room_log` entries as `<room_context trust="untrusted">`.

---

## 4. Event Coalescing Rules

### Rule A — 500 ms merge window
- The first eligible message starts a fixed 500 ms window. Consecutive messages from the same sender, room and thread with the same reply target can join across `/sync` responses. Delivery follows ingest order.
- When both server timestamps are present, the incoming event must also fall within 500 ms of the first event. This separates older messages delivered together after reconnecting.
- Standalone commands bypass the window. Two commands never share a turn. A stop discards buffered turns and answers for that scope.

### Rule B: Group Attachment Pre-Arrival Buffer (`15s`)
- In group rooms, an attachment event (`m.image`, `m.file`, `m.audio`, `m.video`) without a trigger mention/caption does **not** download media immediately.
- Its event metadata (`event_id`, `mxc_uri`, `mime`, `filename`, `size`, `sender_id`, `thread_id`, `origin_ts`) is buffered in memory for **15 seconds** keyed by `(room_id, thread_id, sender_id)`.
- If the same sender triggers the bot within `15s` in the same `(room_id, thread_id)`, buffered attachment metadata is attached to that trigger and downloaded **on demand** after admission.
- If `15s` expires with no trigger, the buffer entry is dropped with zero media downloads.

### Rule C: Explicit replies
- When a trigger event has a true `m.in_reply_to.event_id` (not `is_falling_back: true`), look up the referenced event in local `room_log`.
- When the target is missing locally, the engine may fetch that single event from the same room. Only text from the current timeline or the thread root can be quoted. A quote can include an unlisted sender and is saved in the turn as untrusted context, capped at 4096 bytes plus a truncation marker. This lookup never adds an event to `room_log`, runs commands or downloads media.
- If the local target carries authorized attachment metadata (even if older than 15s), attach that reference to the turn and download on demand (using Matrix v1.11 authenticated endpoint `/_matrix/client/v1/media/download`, falling back to v3 only when the server returns endpoint-not-found; cross-origin `302` redirects strip `Authorization` and re-check `network_policy`).

### Rule D: `ask_user` Independent Coalescing
- When a run is blocked waiting on `ask_user` in `(room_id, thread_id, session_id)`, incoming messages from the authorized requester matching that scope enter an **independent `ask_user` coalescing queue** (not the general trigger queue) so multi-part replies and attachments resolve the pending question without spawning a competing run or hitting busy rejection.
- `ask_user` replies never satisfy approval requests, and approval replies never satisfy `ask_user`.

---

## 5. Approval Binding & Resolution

Every approval request is an independent Matrix message carrying a random 64-bit ID (e.g. `#73C0FABCC012785E`), tool/action summary, writable scope (for `bash`) or overwrite byte count (for file ops), and reply instructions (`y`, optionally `a`, `n`).

### Strong Binding Tuple

An approval object is bound to all 8 fields:

```text
(room_id, thread_id, session_id, run_id, approver_id, request_id, policy_version, args_hash)
```

### Reply Matching Rules

1. **Sender check**: If the request designates an approver, only that user may answer. `sender_id` MUST be in current `approver_users` (checked live, not from ingest cache).
2. **Scope check**: `room_id` and `thread_id` must match the approval card.
3. **Explicit reply**: If the user uses `m.in_reply_to` targeting the approval card's `event_id` (or includes `#<request_id>`), match that specific request.
4. **Bare reply**: Standalone letters follow ordinary chat routing. Text decisions require a card reply or explicit `#ID`. A ✅ or ❌ annotation on a pending card allows once or denies. The card supplies the annotation’s thread. Session grants require an explicit text decision.
5. **Atomic single-use consumption**: Transition `pending -> resolved` once via compare-and-swap. Duplicate replies are rejected/ignored.
6. **Pre-execution re-check**: Before executing the approved tool call, re-evaluate current `policy_version`, `args_hash`, and permission boundaries. If policy changed or `args_hash` differs, revoke the approval and fail closed.
7. **Session grant (`a`)**:
   - Disabled (`AllowAlways = false`) for high-risk commands, credentials, and cross-domain sends.
   - When allowed, cached under key `(approver_id, room_id, thread_id, session_id, policy_version, tool, action, canonical_scope)`.
8. **Immediate revocation triggers**: Any of `!stop`, `!reload` (when permissions tighten or approver is removed), session switch, `!clear`, timeout, or send failure immediately revokes pending approvals.

---

## 6. Threading, Session & Run Concurrency

### Session Identity
- Keyed by `(room_id, thread_id)`. Root timeline uses `thread_id = ""`. The prompt labels it `thread=main`. Ambient history is restricted to the current timeline and precedes the triggering event.
- SQLite partial unique index enforces at most **one active session** per `(room_id, thread_id)`.
- Reply vs thread payload construction:
  - In a thread: set `m.relates_to = {rel_type: "m.thread", event_id: thread_root_id, is_falling_back: true, m.in_reply_to: {event_id: reply_to_id}}`.
  - In main timeline replying to a message: set `m.relates_to = {m.in_reply_to: {event_id: reply_to_id}}`.
  - For edits (`m.replace`): set top-level `m.relates_to = {rel_type: "m.replace", event_id: target_event_id}` and **NEVER** place `m.thread` inside `m.new_content`.

### Concurrency States

Each active session owns a lightweight run slot with states:

`idle` -> `running` -> (`waiting_approval` | `waiting_ask`) -> `running` -> `cancelling` -> `idle`

| Current State | Incoming Event | Transition / Behavior |
| --- | --- | --- |
| `idle` | Trigger message / `!<skill>` / `!<workflow>` | Start new Run (`idle -> running`) |
| `running` | Normal trigger message | Queue or inject as steering input via `RunHandle` depending on mode; never spawn a second concurrent run in the same session |
| `running` / `waiting_*` | `!stop` or `!session abort` | Transition to `cancelling`, revoke approvals/ask, cancel `ctx`, wait boundedly, return to `idle` |
| `cancelling` | New trigger or first exclusive command | Queue until cleanup completes, then resume serial execution with a fresh context |
| `running` / `waiting_*` | `!clear` | Refused while busy (or user must `!stop` first) to prevent racing session state; when `idle`, clears `messages`, removes `message_files` links (marks unreferenced `tool_output` & `upload` as `deleting`), clears `opened_packs_json`, and advances `cleared_after_ingest_seq` to current max `room_log.ingest_seq` |
| `idle` | `!clear` | Advance `cleared_after_ingest_seq`; `chat_history` queries clamp results to `ingest_seq > cleared_after_ingest_seq` so cleared history is never re-injected |
| `waiting_approval` | Matching `y` / `a` / `n` from approver | Resolve approval atomically, re-verify policy, resume `running` |
| `waiting_approval` | Non-approver reaction | Leaves approval pending |
| `waiting_ask` | Authorized reply in same scope | Route to `ask_user` coalescing queue, resume `running` |
| `running` | `!session switch` / `!session new` | Prompt to `!stop` first (or cancel current run cleanly and revoke approvals before switching) |
| Any | `!reload` (from `admin_users`) | Serialized reload; revokes invalidated approvals while keeping unaffected runs draining |
| Any | `m.room.encryption` observed | Abort active run in that room, revoke pending approvals, transition room to `encrypted_blocked` |

---

## 7. State-Transition Test Matrix

| # | Scenario | Initial State | Input Event | Expected Outcome |
| --- | --- | --- | --- | --- |
| 1 | Initial sync safety | `next_batch=""` | `/sync` containing `@bot hello` | Written to `room_log`; `next_batch` saved; **0** runs started |
| 2 | Backfill safety | `next_batch="s10"` | `/messages` backfill with `@bot hello` | Written to `room_log`; **0** runs started |
| 3 | Crash after sync commit | `next_batch="s10"` | Process killed between `COMMIT` and `messages` insert | Restart resumes from `s11`; event is **not** replayed (at-most-once) |
| 4 | Empty `trigger_users` | `trigger_users=[]` | `@bot hello` from any user | Ignored silently; **0** runs started |
| 5 | Observe-only user | `observe_users=["@obs:x"]` | `@obs:x` sends `@bot !reload` + image | Recorded in `room_log` (`trust_role=observe`); no download; no reload; no run |
| 6 | Observe edit & redaction | `observe_users=["@obs:x"]` | `@obs:x` edits then redacts message | `room_log` updated then scrubbed (`redacted=1`, body cleared) |
| 7 | E2EE room admission | Room unencrypted | `m.room.encryption` state event | Active run aborted; room marked blocked; future messages dropped with warning |
| 8 | Thread fallback exclusion | Group room, bot spoke in thread | User sends thread msg with `is_falling_back=true` to bot msg, no mention | **Not** treated as bot wake-up; **0** runs started |
| 9 | Window coalescing | `idle` | Image + `@bot analyze` arrive within 500 ms from same sender | Single run receives text + staged attachment ref |
| 10 | 15s attachment buffer hit | `idle` | `t=0s` image (no mention); `t=8s` `@bot describe` same sender/thread | Single run attaches buffered image and downloads on demand |
| 11 | 15s attachment buffer miss | `idle` | `t=0s` image (no mention); `t=16s` `@bot describe` | Image buffer expired; **0** downloads for old image |
| 12 | Reply attachment lookup | `idle`, old image in `room_log` | `t=10m` user replies directly to old image with `@bot ocr` | Target attachment looked up from `room_log` and downloaded on demand |
| 13 | Cross-origin redirect download | `idle` | Media download gets `302` to external host | `Authorization` header stripped; target re-validated against `network_policy` |
| 14 | Approval bare reply (unique) | `waiting_approval` (`#7F2` only) | Approver sends `y` without a card or ID | Card stays pending |
| 15 | Approval bare reply (ambiguous) | `waiting_approval` (`#7F2` and `#8A1`) | Approver sends `y` without replying to card | Neither consumed |
| 16 | Approval wrong role | `waiting_approval` (`#7F2`) | `trigger_user` not in `approver_users` sends `y` | Ignored; `#7F2` remains pending |
| 17 | Approval policy drift | `waiting_approval` (`policy_v=1`) | `!reload` tightens rule (`policy_v=2`) then approver sends `y` | Revoked; tool does **not** execute |
| 18 | High-risk `a` suppression | `waiting_approval` (high-risk) | Approval card rendered | `AllowAlways=false`; card offers only `y` / `n`; sending `a` is rejected |
| 19 | `ask_user` isolation | `waiting_ask` | User replies with text + image | Routed to `ask_user` queue; does not start second run or resolve approvals |
| 20 | `!clear` watermark clamp | `idle`, `room_log` has seq 1..50 | `!clear`, then `chat_history` query | `cleared_after_ingest_seq=50`; seq <= 50 never returned or backfilled |
| 21 | Edit payload compliance | Running progress card | `BuildEditPayload` called in thread | Top-level `rel_type="m.replace"`; `m.new_content` contains **no** `m.thread` |
| 22 | `!stop` cancellation | `waiting_approval` | Authorized user sends `!stop` | Pending approval revoked; run cancelled; session returns to `idle` |
