// Package index maintains the rebuildable SQLite index of archived sessions.
package index

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Aj002Th/opencode-session-sync/internal/archive"
	"github.com/Aj002Th/opencode-session-sync/internal/transfer"
)

// ErrInvalidGroupBy is returned when Stats receives an unsupported grouping
// dimension. Callers classify it with errors.Is.
var ErrInvalidGroupBy = errors.New("invalid group_by")

//go:embed schema.sql
var schemaSQL string

// Index is an open index.db database handle.
type Index struct {
	db *sql.DB
}

func sqliteDSN(path string) string {
	// Escape the filesystem path as a URL path so '?', '#', spaces, or '%'
	// cannot be mistaken for DSN query/fragment syntax.
	escaped := (&url.URL{Path: path}).EscapedPath()
	return "file:" + escaped + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
}

// Open opens or initializes the rebuildable index at path.
func Open(path string) (*Index, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("index path must not be empty")
	}
	if path != ":memory:" {
		if dir := filepath.Dir(path); dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create index directory: %w", err)
			}
		}
	}
	dsn := sqliteDSN(path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open index database: %w", err)
	}
	if path == ":memory:" {
		db.SetMaxOpenConns(1)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping index database: %w", err)
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize index schema: %w", err)
	}
	if err := ensureSourceOwnerColumn(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate index schema: %w", err)
	}
	return &Index{db: db}, nil
}

// ensureSourceOwnerColumn adds sessions.source_owner to index databases created
// before provenance tracking was introduced. Fresh databases already have it
// from schema.sql.
func ensureSourceOwnerColumn(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(sessions)`)
	if err != nil {
		return fmt.Errorf("inspect sessions schema: %w", err)
	}
	found := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("scan sessions schema: %w", err)
		}
		if name == "source_owner" {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate sessions schema: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close sessions schema rows: %w", err)
	}
	if found {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE sessions ADD COLUMN source_owner TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add sessions.source_owner: %w", err)
	}
	return nil
}

// sessionSourceOwner derives the provenance owner stored on a live session row.
// Pull-owned sessions are keyed by their configured pull target name; push
// sessions (and pull records lacking a source id) are owned by "push".
func sessionSourceOwner(rec archive.Record) string {
	if rec.Source == "pull" && rec.SourceID != "" {
		return "pull:" + rec.SourceID
	}
	return "push"
}

// Close closes the underlying database handle.
func (ix *Index) Close() error {
	if ix == nil || ix.db == nil {
		return nil
	}
	return ix.db.Close()
}

// Database exposes the underlying database handle for tests only.
func (ix *Index) Database() *sql.DB {
	return ix.db
}

func totalParts(messages []transfer.FlatMessage) int {
	total := 0
	for _, m := range messages {
		total += m.PartCount
	}
	return total
}

func nullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Apply indexes one archive record/raw document in a single transaction. It
// records the object and session version (insert-or-ignore) and replaces the
// session's metadata, messages, FTS rows, and tool calls only when the session
// is absent or the incoming version is at least as new as the stored one.
func (ix *Index) Apply(rec archive.Record, raw []byte) error {
	doc, err := transfer.Parse(raw)
	if err != nil {
		return err
	}
	return ix.ApplyParsed(rec, raw, doc)
}

// ApplyParsed is Apply for callers that already parsed raw. doc must be the
// result of parsing raw; the raw bytes are still measured for object size but
// are not parsed again.
func (ix *Index) ApplyParsed(rec archive.Record, raw []byte, doc *transfer.Document) error {
	if doc == nil {
		return fmt.Errorf("parsed document is required")
	}
	flatMessages, flatTools := doc.Flatten()
	info := doc.Info

	tx, err := ix.db.Begin()
	if err != nil {
		return fmt.Errorf("begin index transaction: %w", err)
	}
	defer tx.Rollback()

	createdAt := rec.ExportedAt
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO objects(hash, bytes, created_at) VALUES (?, ?, ?)`,
		rec.Hash, len(raw), createdAt,
	); err != nil {
		return fmt.Errorf("insert object: %w", err)
	}

	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO session_versions
			(hash, machine_id, session_id, hostname_snapshot, source, session_updated, exported_at, agent_version)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.Hash, rec.MachineID, rec.SessionID, rec.Hostname, rec.Source,
		rec.SessionUpdated, rec.ExportedAt, rec.AgentVersion,
	); err != nil {
		return fmt.Errorf("insert session version: %w", err)
	}
	// A later ingest restores a previously deleted session.
	if _, err := tx.Exec(
		`DELETE FROM deletions WHERE machine_id = ? AND session_id = ?`,
		rec.MachineID, rec.SessionID,
	); err != nil {
		return fmt.Errorf("clear session deletion: %w", err)
	}

	shouldReplace := true
	var storedUpdated sql.NullInt64
	err = tx.QueryRow(
		`SELECT time_updated FROM sessions WHERE machine_id = ? AND session_id = ?`,
		rec.MachineID, rec.SessionID,
	).Scan(&storedUpdated)
	if err == nil {
		if storedUpdated.Valid && rec.SessionUpdated < storedUpdated.Int64 {
			shouldReplace = false
		}
	} else if err != sql.ErrNoRows {
		return fmt.Errorf("lookup session: %w", err)
	}

	if shouldReplace {
		if err := replaceSession(tx, rec, doc, info, flatMessages, flatTools); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit index transaction: %w", err)
	}
	return nil
}

func replaceSession(
	tx *sql.Tx,
	rec archive.Record,
	doc *transfer.Document,
	info transfer.Info,
	flatMessages []transfer.FlatMessage,
	flatTools []transfer.FlatToolCall,
) error {
	// Remove the previous FTS entries before the external-content rows vanish.
	if _, err := tx.Exec(
		`INSERT INTO messages_fts(messages_fts, rowid, text)
		 SELECT 'delete', rowid, text FROM messages WHERE machine_id = ? AND session_id = ?`,
		rec.MachineID, rec.SessionID,
	); err != nil {
		return fmt.Errorf("delete old fts rows: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM messages WHERE machine_id = ? AND session_id = ?`,
		rec.MachineID, rec.SessionID,
	); err != nil {
		return fmt.Errorf("delete old messages: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM tool_calls WHERE machine_id = ? AND session_id = ?`,
		rec.MachineID, rec.SessionID,
	); err != nil {
		return fmt.Errorf("delete old tool calls: %w", err)
	}

	modelID, modelProvider := "", ""
	if info.Model != nil {
		modelID = info.Model.ID
		modelProvider = info.Model.ProviderID
	}
	lastIngested := rec.ExportedAt
	if lastIngested == 0 {
		lastIngested = time.Now().UnixMilli()
	}

	if _, err := tx.Exec(
		`INSERT INTO sessions
			(machine_id, session_id, project_id, directory, subpath, title, parent_id, agent,
			 model_id, model_provider, outcome, cost,
			 tokens_input, tokens_output, tokens_reasoning, tokens_cache_read, tokens_cache_write,
			 time_created, time_updated, time_busy, time_idle, time_viewed, time_archived,
			 latest_hash, source_owner, message_count, part_count, last_ingested_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(machine_id, session_id) DO UPDATE SET
			project_id = excluded.project_id,
			directory = excluded.directory,
			subpath = excluded.subpath,
			title = excluded.title,
			parent_id = excluded.parent_id,
			agent = excluded.agent,
			model_id = excluded.model_id,
			model_provider = excluded.model_provider,
			outcome = excluded.outcome,
			cost = excluded.cost,
			tokens_input = excluded.tokens_input,
			tokens_output = excluded.tokens_output,
			tokens_reasoning = excluded.tokens_reasoning,
			tokens_cache_read = excluded.tokens_cache_read,
			tokens_cache_write = excluded.tokens_cache_write,
			time_created = excluded.time_created,
			time_updated = excluded.time_updated,
			time_busy = excluded.time_busy,
			time_idle = excluded.time_idle,
			time_viewed = excluded.time_viewed,
			time_archived = excluded.time_archived,
			latest_hash = excluded.latest_hash,
			source_owner = excluded.source_owner,
			message_count = excluded.message_count,
			part_count = excluded.part_count,
			last_ingested_at = excluded.last_ingested_at`,
		rec.MachineID, rec.SessionID, info.ProjectID, info.Location.Directory, info.Subpath,
		info.Title, info.ParentID, info.Agent, modelID, modelProvider, info.Outcome, info.Cost,
		info.Tokens.Input, info.Tokens.Output, info.Tokens.Reasoning,
		info.Tokens.CacheRead, info.Tokens.CacheWrite,
		info.Time.Created, info.Time.Updated,
		nullableInt64(info.Time.Busy), nullableInt64(info.Time.Idle),
		nullableInt64(info.Time.Viewed), nullableInt64(info.Time.Archived),
		rec.Hash, sessionSourceOwner(rec), len(flatMessages), totalParts(flatMessages), lastIngested,
	); err != nil {
		return fmt.Errorf("upsert session: %w", err)
	}

	for _, m := range flatMessages {
		if _, err := tx.Exec(
			`INSERT INTO messages
				(machine_id, session_id, message_id, seq, type, time_created, agent, model_id,
				 text, has_tool, cost, tokens_input, tokens_output)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rec.MachineID, rec.SessionID, m.MessageID, m.Seq, m.Type, m.TimeCreated,
			m.Agent, m.ModelID, m.Text, boolInt(m.HasTool), m.Cost, m.TokensInput, m.TokensOutput,
		); err != nil {
			return fmt.Errorf("insert message %q: %w", m.MessageID, err)
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO messages_fts(rowid, text)
		 SELECT rowid, text FROM messages WHERE machine_id = ? AND session_id = ?`,
		rec.MachineID, rec.SessionID,
	); err != nil {
		return fmt.Errorf("populate fts rows: %w", err)
	}

	for _, tc := range flatTools {
		if _, err := tx.Exec(
			`INSERT INTO tool_calls
				(machine_id, session_id, message_id, ordinal, tool_name, status, time_created, truncated)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			rec.MachineID, rec.SessionID, tc.MessageID, tc.Ordinal, tc.ToolName,
			tc.Status, tc.TimeCreated, boolInt(tc.Truncated),
		); err != nil {
			return fmt.Errorf("insert tool call %q: %w", tc.ToolName, err)
		}
	}
	return nil
}

// ApplyDeletion removes the live index rows for one session and records a
// tombstone so deleted sessions no longer appear in reads/search/stats.
// Archived objects and session_versions history are intentionally retained.
func (ix *Index) ApplyDeletion(rec archive.Record) error {
	machineID := strings.TrimSpace(rec.MachineID)
	sessionID := strings.TrimSpace(rec.SessionID)
	if machineID == "" || sessionID == "" {
		return fmt.Errorf("deletion requires machine_id and session_id")
	}
	tx, err := ix.db.Begin()
	if err != nil {
		return fmt.Errorf("begin deletion transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`INSERT INTO messages_fts(messages_fts, rowid, text)
		 SELECT 'delete', rowid, text FROM messages WHERE machine_id = ? AND session_id = ?`,
		machineID, sessionID,
	); err != nil {
		return fmt.Errorf("delete fts rows for deleted session: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM messages WHERE machine_id = ? AND session_id = ?`,
		machineID, sessionID,
	); err != nil {
		return fmt.Errorf("delete messages for deleted session: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM tool_calls WHERE machine_id = ? AND session_id = ?`,
		machineID, sessionID,
	); err != nil {
		return fmt.Errorf("delete tool calls for deleted session: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM sessions WHERE machine_id = ? AND session_id = ?`,
		machineID, sessionID,
	); err != nil {
		return fmt.Errorf("delete session row: %w", err)
	}
	deletedAt := rec.SessionUpdated
	if deletedAt == 0 {
		deletedAt = rec.ExportedAt
	}
	if _, err := tx.Exec(
		`INSERT INTO deletions(machine_id, session_id, deleted_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(machine_id, session_id) DO UPDATE SET
			deleted_at = CASE WHEN excluded.deleted_at > deletions.deleted_at
			                  THEN excluded.deleted_at ELSE deletions.deleted_at END`,
		machineID, sessionID, deletedAt,
	); err != nil {
		return fmt.Errorf("record deletion tombstone: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit deletion transaction: %w", err)
	}
	return nil
}

// ApplyManifestRecord dispatches a manifest record to the appropriate index
// operation. For delete and merge records raw is ignored and may be nil.
func (ix *Index) ApplyManifestRecord(rec archive.Record, raw []byte) error {
	switch rec.Source {
	case "delete":
		return ix.ApplyDeletion(rec)
	case "merge":
		return ix.ApplyMerge(rec.FromMachineID, rec.IntoMachineID)
	default:
		return ix.Apply(rec, raw)
	}
}

func deleteLiveSession(tx *sql.Tx, machineID, sessionID string) error {
	if _, err := tx.Exec(
		`INSERT INTO messages_fts(messages_fts, rowid, text)
		 SELECT 'delete', rowid, text FROM messages WHERE machine_id = ? AND session_id = ?`,
		machineID, sessionID,
	); err != nil {
		return fmt.Errorf("delete fts rows for %s/%s: %w", machineID, sessionID, err)
	}
	if _, err := tx.Exec(
		`DELETE FROM messages WHERE machine_id = ? AND session_id = ?`,
		machineID, sessionID,
	); err != nil {
		return fmt.Errorf("delete messages for %s/%s: %w", machineID, sessionID, err)
	}
	if _, err := tx.Exec(
		`DELETE FROM tool_calls WHERE machine_id = ? AND session_id = ?`,
		machineID, sessionID,
	); err != nil {
		return fmt.Errorf("delete tool calls for %s/%s: %w", machineID, sessionID, err)
	}
	if _, err := tx.Exec(
		`DELETE FROM sessions WHERE machine_id = ? AND session_id = ?`,
		machineID, sessionID,
	); err != nil {
		return fmt.Errorf("delete session %s/%s: %w", machineID, sessionID, err)
	}
	return nil
}

// ApplyMerge moves all live data and version history from fromMachineID into
// intoMachineID. Duplicate sessions keep the newer time_updated (target wins
// ties); FTS rows for moved messages are rebuilt so search stays consistent.
func (ix *Index) ApplyMerge(fromMachineID, intoMachineID string) error {
	fromID := strings.TrimSpace(fromMachineID)
	intoID := strings.TrimSpace(intoMachineID)
	if fromID == "" || intoID == "" {
		return fmt.Errorf("merge requires from_machine_id and into_machine_id")
	}
	if fromID == intoID {
		return fmt.Errorf("cannot merge machine %q into itself", fromID)
	}
	tx, err := ix.db.Begin()
	if err != nil {
		return fmt.Errorf("begin merge transaction: %w", err)
	}
	defer tx.Rollback()

	// Collect source sessions and resolve duplicate-session winners before
	// moving any rows.
	rows, err := tx.Query(
		`SELECT session_id, COALESCE(time_updated, 0) FROM sessions WHERE machine_id = ?`,
		fromID,
	)
	if err != nil {
		return fmt.Errorf("query source sessions: %w", err)
	}
	type mergeSession struct {
		id      string
		updated int64
	}
	var sourceSessions []mergeSession
	for rows.Next() {
		var s mergeSession
		if err := rows.Scan(&s.id, &s.updated); err != nil {
			rows.Close()
			return fmt.Errorf("scan source session: %w", err)
		}
		sourceSessions = append(sourceSessions, s)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate source sessions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close source session rows: %w", err)
	}

	for _, src := range sourceSessions {
		var targetUpdated sql.NullInt64
		err := tx.QueryRow(
			`SELECT time_updated FROM sessions WHERE machine_id = ? AND session_id = ?`,
			intoID, src.id,
		).Scan(&targetUpdated)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return fmt.Errorf("lookup duplicate session %s: %w", src.id, err)
		}
		if targetUpdated.Valid && src.updated > targetUpdated.Int64 {
			// Source is strictly newer: drop the target's live rows so the
			// source rows can move into the target machine.
			if err := deleteLiveSession(tx, intoID, src.id); err != nil {
				return err
			}
		} else {
			// Target wins on newer-or-equal timestamp: drop the source's live rows.
			if err := deleteLiveSession(tx, fromID, src.id); err != nil {
				return err
			}
		}
	}

	if _, err := tx.Exec(`UPDATE sessions SET machine_id = ? WHERE machine_id = ?`, intoID, fromID); err != nil {
		return fmt.Errorf("move sessions: %w", err)
	}
	if _, err := tx.Exec(`UPDATE tool_calls SET machine_id = ? WHERE machine_id = ?`, intoID, fromID); err != nil {
		return fmt.Errorf("move tool calls: %w", err)
	}

	// Rebuild FTS rows for all remaining source messages around the machine_id
	// update (rowids and text stay identical; explicit delete+reinsert keeps the
	// external-content FTS index consistent even across large moves).
	if _, err := tx.Exec(`CREATE TEMP TABLE IF NOT EXISTS opencode_sync_merge_rows (rowid INTEGER PRIMARY KEY)`); err != nil {
		return fmt.Errorf("create merge temp table: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM opencode_sync_merge_rows`); err != nil {
		return fmt.Errorf("clear merge temp table: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO opencode_sync_merge_rows(rowid) SELECT rowid FROM messages WHERE machine_id = ?`,
		fromID,
	); err != nil {
		return fmt.Errorf("collect moved message rowids: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO messages_fts(messages_fts, rowid, text)
		 SELECT 'delete', m.rowid, m.text FROM messages m
		 JOIN opencode_sync_merge_rows r ON r.rowid = m.rowid`,
	); err != nil {
		return fmt.Errorf("remove moved fts rows: %w", err)
	}
	if _, err := tx.Exec(`UPDATE messages SET machine_id = ? WHERE machine_id = ?`, intoID, fromID); err != nil {
		return fmt.Errorf("move messages: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO messages_fts(rowid, text)
		 SELECT m.rowid, m.text FROM messages m
		 JOIN opencode_sync_merge_rows r ON r.rowid = m.rowid`,
	); err != nil {
		return fmt.Errorf("reinsert moved fts rows: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM opencode_sync_merge_rows`); err != nil {
		return fmt.Errorf("cleanup merge temp table: %w", err)
	}

	// Version history moves too; duplicate (machine_id, hash) rows collapse to
	// the target's existing row.
	if _, err := tx.Exec(
		`DELETE FROM session_versions
		  WHERE machine_id = ? AND hash IN (SELECT hash FROM session_versions WHERE machine_id = ?)`,
		fromID, intoID,
	); err != nil {
		return fmt.Errorf("dedupe moved session versions: %w", err)
	}
	if _, err := tx.Exec(`UPDATE session_versions SET machine_id = ? WHERE machine_id = ?`, intoID, fromID); err != nil {
		return fmt.Errorf("move session versions: %w", err)
	}

	// Source tombstones no longer belong to any live machine; clear stale target
	// tombstones for sessions that are now live after the merge.
	if _, err := tx.Exec(`DELETE FROM deletions WHERE machine_id = ?`, fromID); err != nil {
		return fmt.Errorf("clear source deletion tombstones: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM deletions
		  WHERE machine_id = ? AND session_id IN (SELECT session_id FROM sessions WHERE machine_id = ?)`,
		intoID, intoID,
	); err != nil {
		return fmt.Errorf("clear stale target deletion tombstones: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit merge transaction: %w", err)
	}
	return nil
}

// Latest returns the stored time_updated and latest_hash for a session.
func (ix *Index) Latest(machineID, sessionID string) (sessionUpdated int64, hash string, ok bool, err error) {
	var updated sql.NullInt64
	err = ix.db.QueryRow(
		`SELECT time_updated, latest_hash FROM sessions WHERE machine_id = ? AND session_id = ?`,
		machineID, sessionID,
	).Scan(&updated, &hash)
	if err == sql.ErrNoRows {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, fmt.Errorf("lookup latest session version: %w", err)
	}
	return updated.Int64, hash, true, nil
}

// SessionUpdate is the latest indexed update timestamp for one session.
type SessionUpdate struct {
	SessionID      string `json:"session_id"`
	SessionUpdated int64  `json:"session_updated"`
}

// SessionUpdates returns the latest time_updated for every session of a
// machine. Agents use it to reconcile local push state after restart.
func (ix *Index) SessionUpdates(machineID string) ([]SessionUpdate, error) {
	rows, err := ix.db.Query(
		`SELECT session_id, COALESCE(time_updated, 0) FROM sessions WHERE machine_id = ? ORDER BY session_id`,
		machineID,
	)
	if err != nil {
		return nil, fmt.Errorf("query session updates: %w", err)
	}
	defer rows.Close()
	updates := []SessionUpdate{}
	for rows.Next() {
		var u SessionUpdate
		if err := rows.Scan(&u.SessionID, &u.SessionUpdated); err != nil {
			return nil, fmt.Errorf("scan session update: %w", err)
		}
		updates = append(updates, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session updates: %w", err)
	}
	return updates, nil
}

// CountSessions returns the number of live indexed sessions, optionally
// restricted to machineID when non-empty.
func (ix *Index) CountSessions(machineID string) (int, error) {
	query := `SELECT COUNT(*) FROM sessions`
	var args []any
	if strings.TrimSpace(machineID) != "" {
		query += ` WHERE machine_id = ?`
		args = append(args, machineID)
	}
	var count int
	if err := ix.db.QueryRow(query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("count sessions: %w", err)
	}
	return count, nil
}

// SessionIDs returns the live session IDs for machineID ordered by session_id.
func (ix *Index) SessionIDs(machineID string) ([]string, error) {
	rows, err := ix.db.Query(
		`SELECT session_id FROM sessions WHERE machine_id = ? ORDER BY session_id`,
		machineID,
	)
	if err != nil {
		return nil, fmt.Errorf("query session ids: %w", err)
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session ids: %w", err)
	}
	return ids, nil
}

// SessionOwner pairs a live session ID with its provenance owner
// ("pull:<target name>" or "push").
type SessionOwner struct {
	SessionID   string `json:"session_id"`
	SourceOwner string `json:"source_owner"`
}

// SessionOwners returns live session IDs and their provenance owners for
// machineID ordered by session_id. Pull deletion uses this to only delete
// sessions owned by the configured target.
func (ix *Index) SessionOwners(machineID string) ([]SessionOwner, error) {
	rows, err := ix.db.Query(
		`SELECT session_id, source_owner FROM sessions WHERE machine_id = ? ORDER BY session_id`,
		machineID,
	)
	if err != nil {
		return nil, fmt.Errorf("query session owners: %w", err)
	}
	defer rows.Close()
	owners := []SessionOwner{}
	for rows.Next() {
		var owner SessionOwner
		if err := rows.Scan(&owner.SessionID, &owner.SourceOwner); err != nil {
			return nil, fmt.Errorf("scan session owner: %w", err)
		}
		owners = append(owners, owner)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session owners: %w", err)
	}
	return owners, nil
}

// SessionRawMeta returns the latest_hash for raw fetch.
func (ix *Index) SessionRawMeta(machineID, sessionID string) (hash string, ok bool, err error) {
	err = ix.db.QueryRow(
		`SELECT latest_hash FROM sessions WHERE machine_id = ? AND session_id = ?`,
		machineID, sessionID,
	).Scan(&hash)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("lookup session hash: %w", err)
	}
	return hash, true, nil
}

// SessionFilter narrows session lists and message searches. Zero values mean
// no filter; Limit <= 0 applies the method's default.
type SessionFilter struct {
	MachineID string
	ProjectID string
	Query     string
	Limit     int
	Offset    int
	From      int64
	To        int64
}

// SessionSummary is one session row with snake_case JSON tags for API/MCP use.
type SessionSummary struct {
	MachineID          string  `json:"machine_id"`
	MachineDisplayName string  `json:"machine_display_name,omitempty"`
	MachineHostname    string  `json:"machine_hostname,omitempty"`
	SessionID          string  `json:"session_id"`
	ProjectID          string  `json:"project_id"`
	Directory          string  `json:"directory"`
	Subpath            string  `json:"subpath"`
	Title              string  `json:"title"`
	ParentID           string  `json:"parent_id"`
	Agent              string  `json:"agent"`
	ModelID            string  `json:"model_id"`
	ModelProvider      string  `json:"model_provider"`
	Outcome            string  `json:"outcome"`
	LatestHash         string  `json:"latest_hash"`
	Cost               float64 `json:"cost"`
	TokensInput        int64   `json:"tokens_input"`
	TokensOutput       int64   `json:"tokens_output"`
	TokensReasoning    int64   `json:"tokens_reasoning"`
	TokensCacheRead    int64   `json:"tokens_cache_read"`
	TokensCacheWrite   int64   `json:"tokens_cache_write"`
	TimeCreated        int64   `json:"time_created"`
	TimeUpdated        int64   `json:"time_updated"`
	MessageCount       int     `json:"message_count"`
	PartCount          int     `json:"part_count"`
}

// ListSessions returns sessions with the newest time_updated first.
func (ix *Index) ListSessions(f SessionFilter) ([]SessionSummary, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	var where []string
	var args []any
	if f.MachineID != "" {
		where = append(where, "machine_id = ?")
		args = append(args, f.MachineID)
	}
	if f.ProjectID != "" {
		where = append(where, "project_id = ?")
		args = append(args, f.ProjectID)
	}
	if query := strings.TrimSpace(f.Query); query != "" {
		where = append(where, `COALESCE(title, '') LIKE ? ESCAPE '\'`)
		args = append(args, likePattern(query))
	}
	if f.From > 0 {
		where = append(where, "time_updated >= ?")
		args = append(args, f.From)
	}
	if f.To > 0 {
		where = append(where, "time_updated <= ?")
		args = append(args, f.To)
	}

	const selectCols = `SELECT machine_id, session_id, COALESCE(project_id, ''), COALESCE(directory, ''),
		COALESCE(subpath, ''), COALESCE(title, ''), COALESCE(parent_id, ''), COALESCE(agent, ''),
		COALESCE(model_id, ''), COALESCE(model_provider, ''), COALESCE(outcome, ''), latest_hash,
		cost, tokens_input, tokens_output, tokens_reasoning, tokens_cache_read, tokens_cache_write,
		COALESCE(time_created, 0), COALESCE(time_updated, 0), message_count, part_count
		FROM sessions`
	query := selectCols
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY COALESCE(time_updated, 0) DESC, machine_id, session_id LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	return ix.querySessions(query, args...)
}

// LookupSession returns the session summaries with session_id, restricted to
// machineID when non-empty, ordered by machine_id. A session ID may exist on
// more than one machine.
func (ix *Index) LookupSession(sessionID, machineID string) ([]SessionSummary, error) {
	query := `SELECT machine_id, session_id, COALESCE(project_id, ''), COALESCE(directory, ''),
		COALESCE(subpath, ''), COALESCE(title, ''), COALESCE(parent_id, ''), COALESCE(agent, ''),
		COALESCE(model_id, ''), COALESCE(model_provider, ''), COALESCE(outcome, ''), latest_hash,
		cost, tokens_input, tokens_output, tokens_reasoning, tokens_cache_read, tokens_cache_write,
		COALESCE(time_created, 0), COALESCE(time_updated, 0), message_count, part_count
		FROM sessions WHERE session_id = ?`
	args := []any{sessionID}
	if machineID != "" {
		query += " AND machine_id = ?"
		args = append(args, machineID)
	}
	query += " ORDER BY machine_id"
	return ix.querySessions(query, args...)
}

func (ix *Index) querySessions(query string, args ...any) ([]SessionSummary, error) {
	rows, err := ix.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query sessions: %w", err)
	}
	defer rows.Close()

	sessions := []SessionSummary{}
	for rows.Next() {
		var s SessionSummary
		if err := rows.Scan(
			&s.MachineID, &s.SessionID, &s.ProjectID, &s.Directory,
			&s.Subpath, &s.Title, &s.ParentID, &s.Agent,
			&s.ModelID, &s.ModelProvider, &s.Outcome, &s.LatestHash,
			&s.Cost, &s.TokensInput, &s.TokensOutput, &s.TokensReasoning,
			&s.TokensCacheRead, &s.TokensCacheWrite,
			&s.TimeCreated, &s.TimeUpdated, &s.MessageCount, &s.PartCount,
		); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions: %w", err)
	}
	return sessions, nil
}

// MessageHit is one flattened message search result. On search paths Text is
// a bounded snippet around the first query match; get_session remains the full
// text path.
type MessageHit struct {
	MachineID          string `json:"machine_id"`
	MachineDisplayName string `json:"machine_display_name,omitempty"`
	MachineHostname    string `json:"machine_hostname,omitempty"`
	SessionID          string `json:"session_id"`
	SessionTitle       string `json:"session_title"`
	MessageID          string `json:"message_id"`
	Type               string `json:"type"`
	Text               string `json:"text"`
	TimeCreated        int64  `json:"time_created"`
}

const snippetRunes = 240

func escapeLike(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + replacer.Replace(s) + "%"
}

func likePattern(s string) string {
	return escapeLike(s)
}

// makeSnippet bounds long message text to a window around the first match.
func makeSnippet(text, query string) string {
	runes := []rune(text)
	if len(runes) <= snippetRunes {
		return text
	}
	matchIdx := -1
	qRunes := []rune(strings.ToLower(query))
	if len(qRunes) > 0 {
		lower := []rune(strings.ToLower(text))
		for i := 0; i+len(qRunes) <= len(lower); i++ {
			ok := true
			for j := range qRunes {
				if lower[i+j] != qRunes[j] {
					ok = false
					break
				}
			}
			if ok {
				matchIdx = i
				break
			}
		}
	}
	if matchIdx < 0 {
		matchIdx = 0
	}
	start := matchIdx - snippetRunes/3
	if start < 0 {
		start = 0
	}
	end := start + snippetRunes
	if end > len(runes) {
		end = len(runes)
		start = end - snippetRunes
		if start < 0 {
			start = 0
		}
	}
	prefix, suffix := "", ""
	if start > 0 {
		prefix = "..."
	}
	if end < len(runes) {
		suffix = "..."
	}
	return prefix + string(runes[start:end]) + suffix
}

// SearchMessages searches flattened message text. Queries shorter than 3 runes
// use LIKE (FTS5 trigram cannot match them); longer queries use FTS5 MATCH with
// the query quoted as a phrase. Queries are trimmed and LIKE wildcards are
// escaped; returned Text is a bounded snippet around the first match.
func (ix *Index) SearchMessages(q string, f SessionFilter) ([]MessageHit, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return []MessageHit{}, nil
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	var join, match string
	var args []any
	if len([]rune(q)) < 3 {
		match = `m.text LIKE ? ESCAPE '\'`
		args = append(args, likePattern(q))
	} else {
		join = `JOIN messages_fts ON messages_fts.rowid = m.rowid`
		match = `messages_fts MATCH ?`
		args = append(args, `"`+strings.ReplaceAll(q, `"`, `""`)+`"`)
	}

	var where []string
	if f.MachineID != "" {
		where = append(where, "m.machine_id = ?")
		args = append(args, f.MachineID)
	}
	if f.ProjectID != "" {
		where = append(where, "s.project_id = ?")
		args = append(args, f.ProjectID)
	}
	if f.From > 0 {
		where = append(where, "s.time_updated >= ?")
		args = append(args, f.From)
	}
	if f.To > 0 {
		where = append(where, "s.time_updated <= ?")
		args = append(args, f.To)
	}

	query := `SELECT m.machine_id, m.session_id, COALESCE(s.title, ''), m.message_id, m.type, m.text,
		COALESCE(m.time_created, 0)
		FROM messages m
		` + join + `
		LEFT JOIN sessions s ON s.machine_id = m.machine_id AND s.session_id = m.session_id
		WHERE ` + match
	if len(where) > 0 {
		query += " AND " + strings.Join(where, " AND ")
	}
	query += " ORDER BY COALESCE(m.time_created, 0) DESC, m.rowid DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := ix.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("search messages: %w", err)
	}
	defer rows.Close()

	hits := []MessageHit{}
	for rows.Next() {
		var h MessageHit
		if err := rows.Scan(
			&h.MachineID, &h.SessionID, &h.SessionTitle, &h.MessageID,
			&h.Type, &h.Text, &h.TimeCreated,
		); err != nil {
			return nil, fmt.Errorf("scan message hit: %w", err)
		}
		h.Text = makeSnippet(h.Text, q)
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate message hits: %w", err)
	}
	return hits, nil
}

// StatRow is one grouped statistics row. MCP machine grouping populates
// MachineID/MachineDisplayName and uses the display name in Key; other paths
// leave those fields empty.
type StatRow struct {
	Key                string  `json:"key"`
	MachineID          string  `json:"machine_id,omitempty"`
	MachineDisplayName string  `json:"machine_display_name,omitempty"`
	Sessions           int64   `json:"sessions"`
	Messages           int64   `json:"messages"`
	Cost               float64 `json:"cost"`
	TokensInput        int64   `json:"tokens_input"`
	TokensOutput       int64   `json:"tokens_output"`
	TokensReasoning    int64   `json:"tokens_reasoning"`
	TokensCacheRead    int64   `json:"tokens_cache_read"`
	TokensCacheWrite   int64   `json:"tokens_cache_write"`
}

// Stats aggregates sessions grouped by machine, project, or model, optionally
// restricted to sessions with time_updated in [from, to] (zero = unbounded).
func (ix *Index) Stats(from, to int64, groupBy string) ([]StatRow, error) {
	var keyExpr string
	switch groupBy {
	case "machine":
		keyExpr = "machine_id"
	case "project":
		keyExpr = "COALESCE(project_id, '')"
	case "model":
		keyExpr = "COALESCE(model_id, '')"
	default:
		return nil, fmt.Errorf("%w %q: must be machine, project, or model", ErrInvalidGroupBy, groupBy)
	}

	var where []string
	var args []any
	if from > 0 {
		where = append(where, "time_updated >= ?")
		args = append(args, from)
	}
	if to > 0 {
		where = append(where, "time_updated <= ?")
		args = append(args, to)
	}

	query := `SELECT ` + keyExpr + ` AS key,
		COUNT(*),
		COALESCE(SUM(message_count), 0),
		COALESCE(SUM(cost), 0),
		COALESCE(SUM(tokens_input), 0),
		COALESCE(SUM(tokens_output), 0),
		COALESCE(SUM(tokens_reasoning), 0),
		COALESCE(SUM(tokens_cache_read), 0),
		COALESCE(SUM(tokens_cache_write), 0)
		FROM sessions`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " GROUP BY key ORDER BY key"

	rows, err := ix.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("aggregate stats: %w", err)
	}
	defer rows.Close()

	stats := []StatRow{}
	for rows.Next() {
		var r StatRow
		if err := rows.Scan(
			&r.Key, &r.Sessions, &r.Messages, &r.Cost,
			&r.TokensInput, &r.TokensOutput, &r.TokensReasoning,
			&r.TokensCacheRead, &r.TokensCacheWrite,
		); err != nil {
			return nil, fmt.Errorf("scan stat row: %w", err)
		}
		stats = append(stats, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate stat rows: %w", err)
	}
	return stats, nil
}

// Reset drops all rows from every index table, leaving the schema intact.
func (ix *Index) Reset() error {
	tx, err := ix.db.Begin()
	if err != nil {
		return fmt.Errorf("begin reset transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`INSERT INTO messages_fts(messages_fts, rowid, text)
		 SELECT 'delete', rowid, text FROM messages`,
	); err != nil {
		return fmt.Errorf("clear fts index: %w", err)
	}
	for _, stmt := range []string{
		`DELETE FROM messages`,
		`DELETE FROM tool_calls`,
		`DELETE FROM sessions`,
		`DELETE FROM deletions`,
		`DELETE FROM session_versions`,
		`DELETE FROM objects`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("reset index: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit reset: %w", err)
	}
	return nil
}
