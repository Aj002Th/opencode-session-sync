-- Rebuildable SQLite index schema (design appendix A).

CREATE TABLE IF NOT EXISTS objects (
	hash TEXT PRIMARY KEY,
	bytes INTEGER NOT NULL,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS session_versions (
	ingest_id INTEGER PRIMARY KEY AUTOINCREMENT,
	hash TEXT NOT NULL REFERENCES objects(hash),
	machine_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	hostname_snapshot TEXT,
	source TEXT NOT NULL,
	session_updated INTEGER NOT NULL,
	exported_at INTEGER NOT NULL,
	agent_version TEXT,
	UNIQUE(machine_id, hash)
);

CREATE INDEX IF NOT EXISTS idx_session_versions_lookup
	ON session_versions(machine_id, session_id, session_updated DESC);
CREATE INDEX IF NOT EXISTS idx_session_versions_hash
	ON session_versions(hash);

CREATE TABLE IF NOT EXISTS sessions (
	machine_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	project_id TEXT,
	directory TEXT,
	subpath TEXT,
	title TEXT,
	parent_id TEXT,
	agent TEXT,
	model_id TEXT,
	model_provider TEXT,
	outcome TEXT,
	cost REAL NOT NULL DEFAULT 0,
	tokens_input INTEGER NOT NULL DEFAULT 0,
	tokens_output INTEGER NOT NULL DEFAULT 0,
	tokens_reasoning INTEGER NOT NULL DEFAULT 0,
	tokens_cache_read INTEGER NOT NULL DEFAULT 0,
	tokens_cache_write INTEGER NOT NULL DEFAULT 0,
	time_created INTEGER,
	time_updated INTEGER,
	time_busy INTEGER,
	time_idle INTEGER,
	time_viewed INTEGER,
	time_archived INTEGER,
	latest_hash TEXT NOT NULL REFERENCES objects(hash),
	source_owner TEXT NOT NULL DEFAULT '',
	message_count INTEGER NOT NULL DEFAULT 0,
	part_count INTEGER NOT NULL DEFAULT 0,
	last_ingested_at INTEGER NOT NULL,
	PRIMARY KEY (machine_id, session_id)
);

CREATE INDEX IF NOT EXISTS idx_sessions_machine_updated
	ON sessions(machine_id, time_updated DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_project
	ON sessions(project_id);
CREATE INDEX IF NOT EXISTS idx_sessions_directory
	ON sessions(directory);
CREATE INDEX IF NOT EXISTS idx_sessions_updated
	ON sessions(time_updated DESC);

CREATE TABLE IF NOT EXISTS messages (
	rowid INTEGER PRIMARY KEY AUTOINCREMENT,
	machine_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	type TEXT NOT NULL,
	time_created INTEGER,
	agent TEXT,
	model_id TEXT,
	text TEXT NOT NULL DEFAULT '',
	has_tool INTEGER NOT NULL DEFAULT 0,
	cost REAL NOT NULL DEFAULT 0,
	tokens_input INTEGER NOT NULL DEFAULT 0,
	tokens_output INTEGER NOT NULL DEFAULT 0,
	UNIQUE(machine_id, session_id, message_id)
);

CREATE INDEX IF NOT EXISTS idx_messages_session_seq
	ON messages(session_id, seq);
CREATE INDEX IF NOT EXISTS idx_messages_machine_created
	ON messages(machine_id, time_created);

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
	text,
	content='messages',
	content_rowid='rowid',
	tokenize='trigram'
);

CREATE TABLE IF NOT EXISTS tool_calls (
	machine_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	ordinal INTEGER NOT NULL,
	tool_name TEXT NOT NULL,
	status TEXT,
	time_created INTEGER,
	truncated INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (machine_id, session_id, message_id, ordinal)
);

CREATE INDEX IF NOT EXISTS idx_tool_calls_tool_name
	ON tool_calls(tool_name);
CREATE INDEX IF NOT EXISTS idx_tool_calls_session
	ON tool_calls(machine_id, session_id);

CREATE TABLE IF NOT EXISTS deletions (
	machine_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	deleted_at INTEGER NOT NULL,
	PRIMARY KEY (machine_id, session_id)
);
