package store

const schemaV1 = `
CREATE TABLE IF NOT EXISTS counters (
	name TEXT PRIMARY KEY,
	val  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS spaces (
	name        TEXT PRIMARY KEY,
	parent      TEXT NOT NULL DEFAULT '',
	lead_agent  TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS agents (
	id                   TEXT PRIMARY KEY,
	canonical_name       TEXT NOT NULL,
	space                TEXT NOT NULL DEFAULT 'default',
	cwd                  TEXT NOT NULL DEFAULT '',
	role                 TEXT NOT NULL DEFAULT '',
	summary              TEXT NOT NULL DEFAULT '',
	headline             TEXT NOT NULL DEFAULT '',
	cli_kind             TEXT NOT NULL DEFAULT 'mcp',
	is_worker            INTEGER NOT NULL DEFAULT 0,
	hired_by             TEXT NOT NULL DEFAULT '',
	muted                INTEGER NOT NULL DEFAULT 0,
	active_generation    INTEGER NOT NULL DEFAULT 0,
	last_conversation_id TEXT NOT NULL DEFAULT '',
	status               TEXT NOT NULL DEFAULT 'offline',
	busy                 INTEGER NOT NULL DEFAULT 0,
	model                TEXT NOT NULL DEFAULT '',
	branch               TEXT NOT NULL DEFAULT '',
	capabilities_json    TEXT NOT NULL DEFAULT '{}',
	created_at           INTEGER NOT NULL,
	last_seen_at         INTEGER NOT NULL DEFAULT 0,
	retired_at           INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_agents_space ON agents(space);
CREATE INDEX IF NOT EXISTS idx_agents_cwd ON agents(cwd);
CREATE UNIQUE INDEX IF NOT EXISTS idx_agents_space_name_live ON agents(space, lower(canonical_name)) WHERE retired_at = 0;

CREATE TABLE IF NOT EXISTS launches (
	token          TEXT PRIMARY KEY,
	agent_id       TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
	generation     INTEGER NOT NULL,
	bound_pid      INTEGER NOT NULL DEFAULT 0,
	bound_started  INTEGER NOT NULL DEFAULT 0,
	intent         TEXT NOT NULL DEFAULT 'launch',
	fenced_at      INTEGER NOT NULL DEFAULT 0,
	created_at     INTEGER NOT NULL,
	UNIQUE(agent_id, generation)
);
CREATE INDEX IF NOT EXISTS idx_launches_agent ON launches(agent_id);

CREATE TABLE IF NOT EXISTS messages (
	id             TEXT PRIMARY KEY,
	ts             INTEGER NOT NULL,
	from_agent_id  TEXT NOT NULL DEFAULT '',
	from_name      TEXT NOT NULL DEFAULT '',
	to_kind        TEXT NOT NULL, -- 'agent', 'user', 'space'
	to_ref         TEXT NOT NULL,
	kind           TEXT NOT NULL DEFAULT 'message', -- 'message', 'task', 'announcement'
	text           TEXT NOT NULL,
	expects_reply  INTEGER NOT NULL DEFAULT 0,
	reply_to       TEXT NOT NULL DEFAULT '',
	task_id        TEXT NOT NULL DEFAULT '',
	options_json   TEXT NOT NULL DEFAULT '[]',
	files_json     TEXT NOT NULL DEFAULT '[]',
	wake           INTEGER NOT NULL DEFAULT 1,
	handled        INTEGER NOT NULL DEFAULT 0,
	inbox_done     INTEGER NOT NULL DEFAULT 0,
	default_value  TEXT NOT NULL DEFAULT '',
	default_at     INTEGER NOT NULL DEFAULT 0,
	default_done   INTEGER NOT NULL DEFAULT 0,
	close_reason   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages(ts);
CREATE INDEX IF NOT EXISTS idx_messages_to ON messages(to_kind, to_ref);

CREATE TABLE IF NOT EXISTS deliveries (
	msg_id          TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
	target_agent_id TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
	state           TEXT NOT NULL DEFAULT 'queued', -- queued, pushed, delivered_transport, seen_in_turn, holding, stuck, completed, dead_letter
	attempts        INTEGER NOT NULL DEFAULT 0,
	next_retry_at   INTEGER NOT NULL DEFAULT 0,
	pushed_at       INTEGER NOT NULL DEFAULT 0,
	acked_at        INTEGER NOT NULL DEFAULT 0,
	seen_at         INTEGER NOT NULL DEFAULT 0,
	holding_until   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (msg_id, target_agent_id)
);
CREATE INDEX IF NOT EXISTS idx_deliveries_agent_state ON deliveries(target_agent_id, state);

CREATE TABLE IF NOT EXISTS tasks (
	id                 TEXT PRIMARY KEY,
	parent_id          TEXT NOT NULL DEFAULT '',
	owner_agent_id     TEXT NOT NULL DEFAULT '',
	requester_agent_id TEXT NOT NULL DEFAULT '',
	space              TEXT NOT NULL DEFAULT 'default',
	status             TEXT NOT NULL DEFAULT 'open', -- open, in_progress, done, failed, cancelled
	title              TEXT NOT NULL,
	notes_json         TEXT NOT NULL DEFAULT '[]',
	blocked            INTEGER NOT NULL DEFAULT 0,
	created_at         INTEGER NOT NULL,
	updated_at         INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tasks_owner ON tasks(owner_agent_id, status);

CREATE TABLE IF NOT EXISTS rules (
	id          TEXT PRIMARY KEY,
	space       TEXT NOT NULL DEFAULT '', -- '' = global
	text        TEXT NOT NULL,
	status      TEXT NOT NULL DEFAULT 'pending', -- pending, active, off
	proposed_by TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS inbox_items (
	id            TEXT PRIMARY KEY,
	kind          TEXT NOT NULL, -- permission, question, spawn, proposal, task, fyi
	agent_id      TEXT NOT NULL DEFAULT '',
	space         TEXT NOT NULL DEFAULT 'default',
	ref_id        TEXT NOT NULL DEFAULT '',
	title         TEXT NOT NULL,
	body          TEXT NOT NULL DEFAULT '',
	payload_json  TEXT NOT NULL DEFAULT '{}',
	options_json  TEXT NOT NULL DEFAULT '[]',
	default_value TEXT NOT NULL DEFAULT '',
	default_at    INTEGER NOT NULL DEFAULT 0,
	status        TEXT NOT NULL DEFAULT 'open', -- open, resolved, dismissed
	resolution    TEXT NOT NULL DEFAULT '',
	created_at    INTEGER NOT NULL,
	resolved_at   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_inbox_status ON inbox_items(status, created_at);

CREATE TABLE IF NOT EXISTS kv_config (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

const schemaV2 = `
ALTER TABLE agents ADD COLUMN run_style TEXT NOT NULL DEFAULT 'workday';
ALTER TABLE agents ADD COLUMN idle_timeout_hours INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agents ADD COLUMN schedule_expr TEXT NOT NULL DEFAULT '';
ALTER TABLE agents ADD COLUMN last_session_day TEXT NOT NULL DEFAULT '';
ALTER TABLE agents ADD COLUMN context_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agents ADD COLUMN context_source TEXT NOT NULL DEFAULT 'unknown';
ALTER TABLE agents ADD COLUMN context_limit_tokens INTEGER NOT NULL DEFAULT 120000;
ALTER TABLE agents ADD COLUMN total_tokens_in INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agents ADD COLUMN total_tokens_out INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agents ADD COLUMN last_activity_at INTEGER NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS agent_handoffs (
	id              TEXT PRIMARY KEY,
	agent_id        TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
	created_at      INTEGER NOT NULL,
	reason          TEXT NOT NULL DEFAULT 'manual',
	source          TEXT NOT NULL DEFAULT 'snapshot_fallback',
	summary         TEXT NOT NULL,
	open_tasks_json TEXT NOT NULL DEFAULT '[]',
	session_id      TEXT NOT NULL DEFAULT '',
	context_tokens  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_handoffs_agent ON agent_handoffs(agent_id, created_at DESC);

CREATE TABLE IF NOT EXISTS pipelines (
	id          TEXT PRIMARY KEY,
	name        TEXT NOT NULL UNIQUE,
	space       TEXT NOT NULL DEFAULT 'default',
	description TEXT NOT NULL DEFAULT '',
	concurrency TEXT NOT NULL DEFAULT 'serial',
	steps_json  TEXT NOT NULL DEFAULT '[]',
	created_at  INTEGER NOT NULL,
	updated_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS pipeline_runs (
	id               TEXT PRIMARY KEY,
	pipeline_id      TEXT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
	status           TEXT NOT NULL DEFAULT 'queued',
	current_step     INTEGER NOT NULL DEFAULT 0,
	step_states_json TEXT NOT NULL DEFAULT '[]',
	input_text       TEXT NOT NULL DEFAULT '',
	created_at       INTEGER NOT NULL,
	finished_at      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_pipeline_runs_pipe ON pipeline_runs(pipeline_id, created_at);
`

const schemaV3 = `
ALTER TABLE agents ADD COLUMN terminal_ref TEXT NOT NULL DEFAULT '';
`

const schemaV4 = `
ALTER TABLE agents ADD COLUMN effort TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS workflow_revisions (
	id             TEXT PRIMARY KEY,
	workflow_id    TEXT NOT NULL,
	version        INTEGER NOT NULL,
	content_sha256 TEXT NOT NULL,
	approved_by    TEXT NOT NULL DEFAULT '',
	approved_at    INTEGER NOT NULL DEFAULT 0,
	snapshot_text  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_wf_rev_wf ON workflow_revisions(workflow_id, version DESC);

CREATE TABLE IF NOT EXISTS workflow_runs (
	id               TEXT PRIMARY KEY,
	workflow_id      TEXT NOT NULL,
	version          INTEGER NOT NULL DEFAULT 1,
	status           TEXT NOT NULL DEFAULT 'queued',
	input_json       TEXT NOT NULL DEFAULT '{}',
	node_states_json TEXT NOT NULL DEFAULT '{}',
	created_at       INTEGER NOT NULL,
	finished_at      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_wf_runs_wf ON workflow_runs(workflow_id, created_at DESC);
`

const schemaV5 = `
ALTER TABLE agents ADD COLUMN permission_mode TEXT NOT NULL DEFAULT 'ask';
`

const schemaV6 = `
CREATE TABLE IF NOT EXISTS devices (
	id                   TEXT PRIMARY KEY,
	name                 TEXT NOT NULL,
	public_key           TEXT NOT NULL DEFAULT '',
	token_hash           TEXT NOT NULL DEFAULT '',
	capabilities_json    TEXT NOT NULL DEFAULT '[]',
	push_sub_json        TEXT NOT NULL DEFAULT '',
	drive_unlocked_until INTEGER NOT NULL DEFAULT 0,
	created_at           INTEGER NOT NULL,
	last_seen_at         INTEGER NOT NULL DEFAULT 0,
	revoked_at           INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_devices_token ON devices(token_hash);
`

const schemaV7 = `
CREATE TABLE IF NOT EXISTS schedules (
	id               TEXT PRIMARY KEY,
	name             TEXT NOT NULL DEFAULT '',
	space            TEXT NOT NULL DEFAULT 'default',
	target_agent_id  TEXT NOT NULL DEFAULT '',
	target_name      TEXT NOT NULL DEFAULT '',
	cwd              TEXT NOT NULL DEFAULT '',
	kind             TEXT NOT NULL DEFAULT 'cron',
	cron_expr        TEXT NOT NULL DEFAULT '',
	at_unix          INTEGER NOT NULL DEFAULT 0,
	prompt           TEXT NOT NULL DEFAULT '',
	prompt_file      TEXT NOT NULL DEFAULT '',
	gate_cmd         TEXT NOT NULL DEFAULT '',
	start_if_offline INTEGER NOT NULL DEFAULT 0,
	enabled          INTEGER NOT NULL DEFAULT 0,
	approval_status  TEXT NOT NULL DEFAULT 'approved',
	created_by       TEXT NOT NULL DEFAULT 'owner',
	last_run_at      INTEGER NOT NULL DEFAULT 0,
	last_status      TEXT NOT NULL DEFAULT '',
	last_note        TEXT NOT NULL DEFAULT '',
	created_at       INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_schedules_enabled ON schedules(enabled, approval_status);
`

const schemaV8 = `
CREATE TABLE IF NOT EXISTS owner_sessions (
	token_hash TEXT PRIMARY KEY,
	expires_at INTEGER NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_owner_sessions_exp ON owner_sessions(expires_at);
`

const schemaV9 = `
CREATE VIRTUAL TABLE IF NOT EXISTS inbox_fts USING fts5(
	title,
	body,
	resolution,
	content='inbox_items',
	content_rowid='rowid',
	tokenize='unicode61'
);
CREATE TRIGGER IF NOT EXISTS trg_inbox_fts_ai AFTER INSERT ON inbox_items BEGIN
	INSERT INTO inbox_fts(rowid, title, body, resolution) VALUES (new.rowid, new.title, new.body, new.resolution);
END;
CREATE TRIGGER IF NOT EXISTS trg_inbox_fts_ad AFTER DELETE ON inbox_items BEGIN
	INSERT INTO inbox_fts(inbox_fts, rowid, title, body, resolution) VALUES ('delete', old.rowid, old.title, old.body, old.resolution);
END;
CREATE TRIGGER IF NOT EXISTS trg_inbox_fts_au AFTER UPDATE ON inbox_items BEGIN
	INSERT INTO inbox_fts(inbox_fts, rowid, title, body, resolution) VALUES ('delete', old.rowid, old.title, old.body, old.resolution);
	INSERT INTO inbox_fts(rowid, title, body, resolution) VALUES (new.rowid, new.title, new.body, new.resolution);
END;
INSERT INTO inbox_fts(inbox_fts) VALUES('rebuild');
`

const schemaV10 = `
CREATE TABLE IF NOT EXISTS inbox_embeddings (
	item_id TEXT PRIMARY KEY,
	model TEXT NOT NULL,
	dim INTEGER NOT NULL,
	vec BLOB NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_inbox_embeddings_model ON inbox_embeddings(model);
`

const schemaV11 = `
ALTER TABLE agents ADD COLUMN avatar_hash TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS agent_avatars (
	agent_id     TEXT PRIMARY KEY REFERENCES agents(id) ON DELETE CASCADE,
	content_type TEXT NOT NULL,
	data         BLOB NOT NULL,
	sha256       TEXT NOT NULL,
	updated_at   INTEGER NOT NULL
);
`

const schemaV12 = `
ALTER TABLE schedules ADD COLUMN enabled_at INTEGER NOT NULL DEFAULT 0;
`

const schemaV13 = `
ALTER TABLE schedules ADD COLUMN max_late_minutes INTEGER NOT NULL DEFAULT 0;
`

// CurrentSchemaVersion is the highest SQLite schema version this build understands.
const CurrentSchemaVersion = 17

// MinReaderConfigKey stores the oldest schema version permitted to open this database.
// Additive migrations leave it unchanged; breaking migrations raise it in their transaction.
const MinReaderConfigKey = "db_min_reader_version"

const schemaV14 = `
INSERT OR IGNORE INTO kv_config(key, value) VALUES('db_min_reader_version', '11');
`

const schemaV15 = `
ALTER TABLE rules ADD COLUMN title TEXT NOT NULL DEFAULT '';
ALTER TABLE rules ADD COLUMN topic TEXT NOT NULL DEFAULT '';
ALTER TABLE rules ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE rules ADD COLUMN removed_at INTEGER NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS rule_history (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	rule_id    TEXT NOT NULL,
	action     TEXT NOT NULL,
	old_title  TEXT NOT NULL DEFAULT '',
	old_text   TEXT NOT NULL DEFAULT '',
	old_space  TEXT NOT NULL DEFAULT '',
	old_topic  TEXT NOT NULL DEFAULT '',
	old_status TEXT NOT NULL DEFAULT '',
	changed_by TEXT NOT NULL DEFAULT 'owner',
	changed_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_rule_history_rule ON rule_history(rule_id, changed_at DESC);
`

const schemaV16 = `
ALTER TABLE devices ADD COLUMN push_expired_at INTEGER NOT NULL DEFAULT 0;
`

const schemaV17 = `
ALTER TABLE agents ADD COLUMN private_conversation INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agents ADD COLUMN last_transcript_path TEXT NOT NULL DEFAULT '';
`
