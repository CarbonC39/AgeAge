CREATE TABLE schema_migrations (
    version INTEGER PRIMARY KEY,
    applied_at INTEGER NOT NULL
);

CREATE TABLE sessions (
    id TEXT PRIMARY KEY,
    room_id TEXT NOT NULL,
    thread_id TEXT NOT NULL DEFAULT '',
    display_name TEXT NOT NULL,
    is_active INTEGER NOT NULL DEFAULT 0 CHECK (is_active IN (0,1)),
    context_md TEXT NOT NULL DEFAULT '',
    opened_packs_json TEXT NOT NULL DEFAULT '[]',
    todos_json TEXT NOT NULL DEFAULT '[]',
    cleared_after_ingest_seq INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX idx_sessions_active_scope ON sessions(room_id, thread_id) WHERE is_active = 1;

CREATE TABLE messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    turn_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('user_input','assistant','tool_result','resource','ask_reply','summary','steering')),
    role TEXT NOT NULL CHECK (role IN ('system','user','assistant','tool')),
    payload_json TEXT NOT NULL,
    event_id TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    UNIQUE(session_id, seq)
);

CREATE TABLE staged_files (
    ref TEXT PRIMARY KEY,
    path TEXT NOT NULL,
    session_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('upload','tool_output')),
    state TEXT NOT NULL CHECK (state IN ('pending','ready','deleting')),
    mime TEXT NOT NULL DEFAULT 'application/octet-stream',
    filename TEXT NOT NULL DEFAULT '',
    bytes INTEGER NOT NULL CHECK (bytes >= 0),
    created_at INTEGER NOT NULL,
    last_accessed_at INTEGER NOT NULL
);

CREATE TABLE message_files (
    message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    ref TEXT NOT NULL REFERENCES staged_files(ref) ON DELETE CASCADE,
    PRIMARY KEY(message_id, ref)
);
CREATE INDEX idx_message_files_ref ON message_files(ref);
CREATE INDEX idx_staged_files_session ON staged_files(session_id);
CREATE INDEX idx_messages_session_turn ON messages(session_id, turn_id);

CREATE TABLE room_log (
    ingest_seq INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id TEXT NOT NULL UNIQUE,
    room_id TEXT NOT NULL,
    thread_id TEXT NOT NULL DEFAULT '',
    sender_id TEXT NOT NULL,
    sender_name TEXT NOT NULL,
    trust_role TEXT NOT NULL CHECK (trust_role IN ('admin','trigger','observed','bot')),
    body TEXT NOT NULL,
    meta_json TEXT NOT NULL DEFAULT '{}',
    origin_ts INTEGER NOT NULL,
    redacted INTEGER NOT NULL DEFAULT 0 CHECK (redacted IN (0,1))
);
CREATE INDEX idx_room_log_room_seq ON room_log(room_id, ingest_seq DESC);

CREATE TABLE room_event_receipts (
    event_id TEXT PRIMARY KEY,
    room_id TEXT NOT NULL
);
CREATE INDEX idx_room_event_receipts_room ON room_event_receipts(room_id);

CREATE TABLE sync_state (
    account_key TEXT NOT NULL,
    room_id TEXT NOT NULL DEFAULT '',
    since_token TEXT NOT NULL DEFAULT '',
    prev_batch TEXT NOT NULL DEFAULT '',
    room_meta_json TEXT NOT NULL DEFAULT '{}',
    updated_at INTEGER NOT NULL,
    PRIMARY KEY(account_key, room_id)
);

CREATE TABLE jobs (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    schedule_kind TEXT NOT NULL CHECK (schedule_kind IN ('cron','once')),
    schedule_expr TEXT NOT NULL DEFAULT '',
    timezone TEXT NOT NULL DEFAULT 'Local',
    next_run_at INTEGER NOT NULL,
    target_kind TEXT NOT NULL CHECK (target_kind IN ('task','workflow')),
    target_payload TEXT NOT NULL,
    room_id TEXT NOT NULL,
    thread_id TEXT NOT NULL DEFAULT '',
    owner_id TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX idx_jobs_due ON jobs(next_run_at) WHERE enabled = 1;

CREATE TABLE job_runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    scheduled_at INTEGER NOT NULL,
    idempotency_key TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN ('running','succeeded','failed','interrupted')),
    output TEXT NOT NULL DEFAULT '',
    error_text TEXT NOT NULL DEFAULT '',
    started_at INTEGER NOT NULL,
    finished_at INTEGER NOT NULL DEFAULT 0,
    UNIQUE(job_id, scheduled_at)
);
