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
