// Package state stores runtime state that cannot be rebuilt from the archive:
// registered machines, hashed agent tokens, and the restore audit log.
package state

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Sentinel errors for state lookups and naming conflicts. Callers classify
// failures with errors.Is instead of matching driver or message strings.
var (
	ErrNotFound  = errors.New("not found")
	ErrAmbiguous = errors.New("ambiguous")
	ErrDuplicate = errors.New("already exists")
)

// Machine is a registered machine. JSON tags are snake_case so the same struct
// serves API and MCP responses.
type Machine struct {
	MachineID           string `json:"machine_id"`
	DisplayName         string `json:"display_name"`
	Hostname            string `json:"hostname"`
	OpencodeVersion     string `json:"opencode_version"`
	Mode                string `json:"mode"`
	CreatedAt           int64  `json:"created_at"`
	LastSeenAt          *int64 `json:"last_seen_at"`
	LastError           string `json:"last_error"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	ArchivedAt          *int64 `json:"archived_at"`
}

// State is an open state.db database handle.
type State struct {
	db *sql.DB
}

const machineCols = `machine_id, display_name, hostname, opencode_version, mode, created_at, last_seen_at, last_error, consecutive_failures, archived_at`

var schemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS machines (
		machine_id TEXT PRIMARY KEY,
		display_name TEXT NOT NULL,
		hostname TEXT NOT NULL DEFAULT '',
		opencode_version TEXT NOT NULL DEFAULT '',
		mode TEXT NOT NULL DEFAULT 'pull',
		created_at INTEGER NOT NULL,
		last_seen_at INTEGER,
		last_error TEXT NOT NULL DEFAULT '',
		consecutive_failures INTEGER NOT NULL DEFAULT 0,
		archived_at INTEGER
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_machines_active_display_name
		ON machines(display_name COLLATE NOCASE) WHERE archived_at IS NULL`,
	`CREATE INDEX IF NOT EXISTS idx_machines_hostname ON machines(hostname)`,
	`CREATE TABLE IF NOT EXISTS pull_targets (
		target_name TEXT PRIMARY KEY,
		machine_id TEXT NOT NULL REFERENCES machines(machine_id),
		created_at INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_pull_targets_machine ON pull_targets(machine_id)`,
	`CREATE TABLE IF NOT EXISTS machine_sources (
		machine_id TEXT NOT NULL REFERENCES machines(machine_id),
		source TEXT NOT NULL,
		PRIMARY KEY (machine_id, source)
	)`,
	`CREATE TABLE IF NOT EXISTS agent_tokens (
		token_id TEXT PRIMARY KEY,
		machine_id TEXT NOT NULL REFERENCES machines(machine_id),
		token_hash TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL,
		revoked_at INTEGER
	)`,
	`CREATE TABLE IF NOT EXISTS restores (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id TEXT NOT NULL,
		from_machine_id TEXT,
		hash TEXT,
		to_target TEXT NOT NULL,
		time INTEGER NOT NULL,
		result TEXT NOT NULL
	)`,
}

func sqliteDSN(path string) string {
	// Escape the filesystem path as a URL path so '?', '#', spaces, or '%'
	// cannot be mistaken for DSN query/fragment syntax.
	escaped := (&url.URL{Path: path}).EscapedPath()
	return "file:" + escaped + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
}

// Open opens or initializes state.db at path with WAL, foreign keys, and the
// runtime schema.
func Open(path string) (*State, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("state path must not be empty")
	}
	if path != ":memory:" {
		if dir := filepath.Dir(path); dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create state directory: %w", err)
			}
		}
	}
	dsn := sqliteDSN(path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open state database: %w", err)
	}
	if path == ":memory:" {
		db.SetMaxOpenConns(1)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping state database: %w", err)
	}
	for _, stmt := range schemaStatements {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("initialize state schema: %w", err)
		}
	}
	return &State{db: db}, nil
}

// Close closes the underlying database handle.
func (s *State) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMachine(row rowScanner) (Machine, error) {
	var (
		m                  Machine
		lastSeen, archived sql.NullInt64
	)
	err := row.Scan(
		&m.MachineID,
		&m.DisplayName,
		&m.Hostname,
		&m.OpencodeVersion,
		&m.Mode,
		&m.CreatedAt,
		&lastSeen,
		&m.LastError,
		&m.ConsecutiveFailures,
		&archived,
	)
	if err != nil {
		return Machine{}, err
	}
	if lastSeen.Valid {
		v := lastSeen.Int64
		m.LastSeenAt = &v
	}
	if archived.Valid {
		v := archived.Int64
		m.ArchivedAt = &v
	}
	return m, nil
}

func (s *State) queryMachines(query string, args ...any) ([]Machine, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query machines: %w", err)
	}
	defer rows.Close()

	machines := []Machine{}
	for rows.Next() {
		m, err := scanMachine(rows)
		if err != nil {
			return nil, fmt.Errorf("scan machine: %w", err)
		}
		machines = append(machines, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate machines: %w", err)
	}
	return machines, nil
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func isUniqueConstraint(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		// Primary SQLite result code is the low byte; extended constraint
		// codes share SQLITE_CONSTRAINT (19).
		return sqliteErr.Code()&0xff == sqlite3.SQLITE_CONSTRAINT
	}
	return false
}

func normalizeMode(mode string) string {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return "pull"
	}
	return mode
}

func cleanDisplayName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("machine display name must not be empty")
	}
	return name, nil
}

// AddMachine registers a new active machine with a random UUID v4. Display
// names are unique case-insensitively among non-archived machines.
func (s *State) AddMachine(name, mode string) (Machine, error) {
	name, err := cleanDisplayName(name)
	if err != nil {
		return Machine{}, err
	}
	mode = normalizeMode(mode)
	createdAt := time.Now().UnixMilli()

	for attempt := 0; attempt < 4; attempt++ {
		id, err := newUUID()
		if err != nil {
			return Machine{}, fmt.Errorf("generate machine id: %w", err)
		}
		_, err = s.db.Exec(
			`INSERT INTO machines(machine_id, display_name, mode, created_at) VALUES (?, ?, ?, ?)`,
			id, name, mode, createdAt,
		)
		if err == nil {
			return Machine{
				MachineID:   id,
				DisplayName: name,
				Mode:        mode,
				CreatedAt:   createdAt,
			}, nil
		}
		if isUniqueConstraint(err) {
			// Determine whether the active display-name unique index rejected
			// the insert; otherwise it was the (astronomically unlikely)
			// machine_id collision and another UUID should be tried.
			existing, lookupErr := s.queryMachines(
				`SELECT `+machineCols+` FROM machines WHERE display_name COLLATE NOCASE = ? AND archived_at IS NULL LIMIT 1`,
				name,
			)
			if lookupErr != nil {
				return Machine{}, lookupErr
			}
			if len(existing) > 0 {
				return Machine{}, fmt.Errorf("machine display name %q %w", name, ErrDuplicate)
			}
			continue
		}
		return Machine{}, fmt.Errorf("add machine: %w", err)
	}
	return Machine{}, fmt.Errorf("add machine: could not generate a unique machine id")
}

// EnsureMachine returns the existing active machine with the given display name
// (case-insensitive), or adds it when absent.
func (s *State) EnsureMachine(name, mode string) (Machine, error) {
	name, err := cleanDisplayName(name)
	if err != nil {
		return Machine{}, err
	}
	existing, err := s.queryMachines(
		`SELECT `+machineCols+` FROM machines WHERE display_name COLLATE NOCASE = ? AND archived_at IS NULL LIMIT 1`,
		name,
	)
	if err != nil {
		return Machine{}, err
	}
	if len(existing) == 1 {
		return existing[0], nil
	}
	m, err := s.AddMachine(name, mode)
	if err != nil {
		if errors.Is(err, ErrDuplicate) {
			// A concurrent EnsureMachine/AddMachine won the race.
			existing, lookupErr := s.queryMachines(
				`SELECT `+machineCols+` FROM machines WHERE display_name COLLATE NOCASE = ? AND archived_at IS NULL LIMIT 1`,
				name,
			)
			if lookupErr != nil {
				return Machine{}, lookupErr
			}
			if len(existing) == 1 {
				return existing[0], nil
			}
		}
		return Machine{}, err
	}
	return m, nil
}

// GetMachine returns a machine by exact machine_id, including archived ones.
func (s *State) GetMachine(machineID string) (Machine, error) {
	row := s.db.QueryRow(`SELECT `+machineCols+` FROM machines WHERE machine_id = ?`, machineID)
	m, err := scanMachine(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Machine{}, fmt.Errorf("machine %q %w", machineID, ErrNotFound)
	}
	if err != nil {
		return Machine{}, fmt.Errorf("get machine: %w", err)
	}
	return m, nil
}

// ListMachines returns machines ordered by display name. Archived machines are
// included only when includeArchived is true.
func (s *State) ListMachines(includeArchived bool) ([]Machine, error) {
	query := `SELECT ` + machineCols + ` FROM machines`
	if !includeArchived {
		query += ` WHERE archived_at IS NULL`
	}
	query += ` ORDER BY display_name COLLATE NOCASE, machine_id`
	return s.queryMachines(query)
}

func ambiguousMachineError(ref string, matches []Machine) error {
	candidates := make([]string, 0, len(matches))
	for _, m := range matches {
		candidates = append(candidates, fmt.Sprintf("%s (%s)", m.MachineID, m.DisplayName))
	}
	return fmt.Errorf("%w machine reference %q: matches %s", ErrAmbiguous, ref, strings.Join(candidates, ", "))
}

// ResolveMachine resolves a user-supplied reference in order: exact machine_id,
// exact display_name (case-insensitive), exact hostname, then a unique prefix of
// machine_id. Ambiguous matches return an error listing the candidates.
func (s *State) ResolveMachine(ref string) (Machine, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Machine{}, fmt.Errorf("machine reference must not be empty")
	}

	// 1. Exact machine_id (unique, any state).
	matches, err := s.queryMachines(`SELECT `+machineCols+` FROM machines WHERE machine_id = ?`, ref)
	if err != nil {
		return Machine{}, err
	}
	if len(matches) == 1 {
		return matches[0], nil
	}

	// Prefer active machines for name/hostname/prefix; fall back to archived
	// machines only when no active machine matches. This is intentional: an
	// archived machine's display name can be reused, so when an active machine
	// has the same name it shadows the archived one. Archived-only references
	// (exact machine_id always, or unique name/hostname/prefix) still resolve.
	for _, archived := range []bool{false, true} {
		scope := `archived_at IS NULL`
		order := `created_at, machine_id`
		if archived {
			scope = `archived_at IS NOT NULL`
			order = `archived_at DESC, machine_id`
		}

		// 2. Exact display_name (case-insensitive).
		matches, err = s.queryMachines(
			`SELECT `+machineCols+` FROM machines WHERE display_name COLLATE NOCASE = ? AND `+scope+` ORDER BY `+order,
			ref,
		)
		if err != nil {
			return Machine{}, err
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			return Machine{}, ambiguousMachineError(ref, matches)
		}

		// 3. Exact hostname.
		matches, err = s.queryMachines(
			`SELECT `+machineCols+` FROM machines WHERE hostname = ? AND `+scope+` ORDER BY `+order,
			ref,
		)
		if err != nil {
			return Machine{}, err
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			return Machine{}, ambiguousMachineError(ref, matches)
		}

		// 4. Unique prefix of machine_id.
		matches, err = s.queryMachines(
			`SELECT `+machineCols+` FROM machines WHERE substr(machine_id, 1, length(?)) = ? AND `+scope+` ORDER BY machine_id`,
			ref, ref,
		)
		if err != nil {
			return Machine{}, err
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			return Machine{}, ambiguousMachineError(ref, matches)
		}
	}

	return Machine{}, fmt.Errorf("machine %q %w", ref, ErrNotFound)
}

// RenameMachine changes a machine's display name without changing its
// machine_id.
func (s *State) RenameMachine(ref, newName string) error {
	newName, err := cleanDisplayName(newName)
	if err != nil {
		return err
	}
	m, err := s.ResolveMachine(ref)
	if err != nil {
		return err
	}
	if m.ArchivedAt != nil {
		return fmt.Errorf("machine %q is archived", m.DisplayName)
	}
	duplicates, err := s.queryMachines(
		`SELECT `+machineCols+` FROM machines WHERE display_name COLLATE NOCASE = ? AND archived_at IS NULL AND machine_id != ?`,
		newName, m.MachineID,
	)
	if err != nil {
		return err
	}
	if len(duplicates) > 0 {
		return fmt.Errorf("machine display name %q %w", newName, ErrDuplicate)
	}
	if _, err := s.db.Exec(`UPDATE machines SET display_name = ? WHERE machine_id = ?`, newName, m.MachineID); err != nil {
		if isUniqueConstraint(err) {
			return fmt.Errorf("machine display name %q %w", newName, ErrDuplicate)
		}
		return fmt.Errorf("rename machine: %w", err)
	}
	return nil
}

// ArchiveMachine marks a machine archived, freeing its display name for reuse.
func (s *State) ArchiveMachine(ref string) error {
	m, err := s.ResolveMachine(ref)
	if err != nil {
		return err
	}
	if m.ArchivedAt != nil {
		return fmt.Errorf("machine %q is already archived", m.DisplayName)
	}
	res, err := s.db.Exec(
		`UPDATE machines SET archived_at = ? WHERE machine_id = ? AND archived_at IS NULL`,
		time.Now().UnixMilli(), m.MachineID,
	)
	if err != nil {
		return fmt.Errorf("archive machine: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("archive machine: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("machine %q is already archived", m.DisplayName)
	}
	return nil
}

// MergeMachines folds a duplicate source machine into an active target machine:
// tokens and pull-target bindings move to the target, observed pull/push sources
// (and mode) are unioned, and the source row is kept archived at timestamp at.
// Restore audit rows are intentionally left immutable for historical accuracy.
func (s *State) MergeMachines(fromID, intoID string, at int64) error {
	fromID = strings.TrimSpace(fromID)
	intoID = strings.TrimSpace(intoID)
	if fromID == "" || intoID == "" {
		return fmt.Errorf("merge machine ids must not be empty")
	}
	if fromID == intoID {
		return fmt.Errorf("cannot merge machine %q into itself", fromID)
	}
	from, err := s.GetMachine(fromID)
	if err != nil {
		return fmt.Errorf("merge source: %w", err)
	}
	into, err := s.GetMachine(intoID)
	if err != nil {
		return fmt.Errorf("merge target: %w", err)
	}
	if from.ArchivedAt != nil {
		return fmt.Errorf("source machine %q is archived", from.DisplayName)
	}
	if into.ArchivedAt != nil {
		return fmt.Errorf("target machine %q is archived", into.DisplayName)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin machine merge transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`UPDATE agent_tokens SET machine_id = ? WHERE machine_id = ?`, intoID, fromID); err != nil {
		return fmt.Errorf("move agent tokens: %w", err)
	}
	if _, err := tx.Exec(`UPDATE pull_targets SET machine_id = ? WHERE machine_id = ?`, intoID, fromID); err != nil {
		return fmt.Errorf("move pull targets: %w", err)
	}

	sources := make(map[string]bool)
	addMode := func(mode string) {
		switch strings.TrimSpace(mode) {
		case "pull":
			sources["pull"] = true
		case "push":
			sources["push"] = true
		case "both":
			sources["pull"] = true
			sources["push"] = true
		}
	}
	addMode(from.Mode)
	addMode(into.Mode)
	rows, err := tx.Query(
		`SELECT machine_id, source FROM machine_sources WHERE machine_id IN (?, ?)`,
		fromID, intoID,
	)
	if err != nil {
		return fmt.Errorf("query machine sources: %w", err)
	}
	for rows.Next() {
		var machineID, source string
		if err := rows.Scan(&machineID, &source); err != nil {
			rows.Close()
			return fmt.Errorf("scan machine source: %w", err)
		}
		source = strings.TrimSpace(source)
		if source == "pull" || source == "push" {
			sources[source] = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate machine sources: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close machine sources rows: %w", err)
	}

	if _, err := tx.Exec(`DELETE FROM machine_sources WHERE machine_id IN (?, ?)`, fromID, intoID); err != nil {
		return fmt.Errorf("clear merged machine sources: %w", err)
	}
	for _, source := range []string{"pull", "push"} {
		if !sources[source] {
			continue
		}
		if _, err := tx.Exec(
			`INSERT INTO machine_sources(machine_id, source) VALUES (?, ?)`,
			intoID, source,
		); err != nil {
			return fmt.Errorf("record merged machine source %q: %w", source, err)
		}
	}
	mode := normalizeMode(into.Mode)
	switch {
	case sources["pull"] && sources["push"]:
		mode = "both"
	case sources["pull"]:
		mode = "pull"
	case sources["push"]:
		mode = "push"
	}
	if _, err := tx.Exec(`UPDATE machines SET mode = ? WHERE machine_id = ?`, mode, intoID); err != nil {
		return fmt.Errorf("update merged machine mode: %w", err)
	}
	if _, err := tx.Exec(
		`UPDATE machines SET archived_at = ? WHERE machine_id = ? AND archived_at IS NULL`,
		at, fromID,
	); err != nil {
		return fmt.Errorf("archive merged source machine: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit machine merge transaction: %w", err)
	}
	return nil
}

// PullTargetMachine returns the machine bound to a configured pull target
// name. Bindings are stable across display-name renames and server restarts.
func (s *State) PullTargetMachine(targetName string) (Machine, error) {
	targetName = strings.TrimSpace(targetName)
	if targetName == "" {
		return Machine{}, fmt.Errorf("pull target name must not be empty")
	}
	var machineID string
	err := s.db.QueryRow(`SELECT machine_id FROM pull_targets WHERE target_name = ?`, targetName).Scan(&machineID)
	if errors.Is(err, sql.ErrNoRows) {
		return Machine{}, fmt.Errorf("pull target %q has no machine binding: %w", targetName, ErrNotFound)
	}
	if err != nil {
		return Machine{}, fmt.Errorf("lookup pull target %q: %w", targetName, err)
	}
	return s.GetMachine(machineID)
}

// BindPullTarget resolves or creates a stable machine binding for targetName.
// If a binding already exists it is returned unchanged; otherwise configMachineID
// is used when supplied, or an active machine named targetName is ensured.
func (s *State) BindPullTarget(targetName, configMachineID string) (Machine, error) {
	targetName = strings.TrimSpace(targetName)
	if targetName == "" {
		return Machine{}, fmt.Errorf("pull target name must not be empty")
	}
	var boundID string
	err := s.db.QueryRow(`SELECT machine_id FROM pull_targets WHERE target_name = ?`, targetName).Scan(&boundID)
	if err == nil {
		return s.GetMachine(boundID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Machine{}, fmt.Errorf("lookup pull target %q: %w", targetName, err)
	}

	configMachineID = strings.TrimSpace(configMachineID)
	var m Machine
	if configMachineID != "" {
		m, err = s.GetMachine(configMachineID)
		if err != nil {
			return Machine{}, fmt.Errorf("pull target %q: %w", targetName, err)
		}
	} else {
		m, err = s.EnsureMachine(targetName, "pull")
		if err != nil {
			return Machine{}, fmt.Errorf("ensure pull target %q: %w", targetName, err)
		}
	}
	if m.ArchivedAt != nil {
		return Machine{}, fmt.Errorf("pull target %q: machine %q is archived", targetName, m.DisplayName)
	}
	if _, err := s.db.Exec(
		`INSERT OR IGNORE INTO pull_targets(target_name, machine_id, created_at) VALUES (?, ?, ?)`,
		targetName, m.MachineID, time.Now().UnixMilli(),
	); err != nil {
		return Machine{}, fmt.Errorf("bind pull target %q: %w", targetName, err)
	}
	return s.GetMachine(m.MachineID)
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateToken creates an agent token for an active machine, returning the
// plaintext token and its token_id once; only the SHA-256 hash is stored.
func (s *State) CreateToken(machineRef string) (token string, tokenID string, err error) {
	m, err := s.ResolveMachine(machineRef)
	if err != nil {
		return "", "", err
	}
	if m.ArchivedAt != nil {
		return "", "", fmt.Errorf("machine %q is archived", m.DisplayName)
	}

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", fmt.Errorf("generate token: %w", err)
	}
	token = "ocs_" + hex.EncodeToString(raw[:])

	tokenID, err = newUUID()
	if err != nil {
		return "", "", fmt.Errorf("generate token id: %w", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO agent_tokens(token_id, machine_id, token_hash, created_at) VALUES (?, ?, ?, ?)`,
		tokenID, m.MachineID, hashToken(token), time.Now().UnixMilli(),
	); err != nil {
		return "", "", fmt.Errorf("create token: %w", err)
	}
	return token, tokenID, nil
}

// RevokeToken marks a token revoked in one atomic UPDATE. Revoking an already
// revoked token is a no-op that preserves its original revoked_at; an unknown
// token_id is an error.
func (s *State) RevokeToken(tokenID string) error {
	if strings.TrimSpace(tokenID) == "" {
		return fmt.Errorf("token id must not be empty")
	}
	res, err := s.db.Exec(
		`UPDATE agent_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE token_id = ?`,
		time.Now().UnixMilli(), tokenID,
	)
	if err != nil {
		return fmt.Errorf("revoke token: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("revoke token: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("token %q %w", tokenID, ErrNotFound)
	}
	return nil
}

// TokenInfo is the safe, user-facing view of an agent token. It never exposes
// the token hash or plaintext.
type TokenInfo struct {
	TokenID     string `json:"token_id"`
	MachineID   string `json:"machine_id"`
	DisplayName string `json:"display_name"`
	CreatedAt   int64  `json:"created_at"`
	RevokedAt   *int64 `json:"revoked_at"`
}

// ListTokens lists agent tokens, optionally filtered by machine reference. The
// returned rows expose metadata only, never token_hash.
func (s *State) ListTokens(machineRef string) ([]TokenInfo, error) {
	query := `SELECT t.token_id, t.machine_id, m.display_name, t.created_at, t.revoked_at
		FROM agent_tokens t
		JOIN machines m ON m.machine_id = t.machine_id`
	var args []any
	if ref := strings.TrimSpace(machineRef); ref != "" {
		m, err := s.ResolveMachine(ref)
		if err != nil {
			return nil, err
		}
		query += ` WHERE t.machine_id = ?`
		args = append(args, m.MachineID)
	}
	query += ` ORDER BY t.created_at, t.token_id`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list tokens: %w", err)
	}
	defer rows.Close()

	tokens := []TokenInfo{}
	for rows.Next() {
		var (
			t       TokenInfo
			revoked sql.NullInt64
		)
		if err := rows.Scan(&t.TokenID, &t.MachineID, &t.DisplayName, &t.CreatedAt, &revoked); err != nil {
			return nil, fmt.Errorf("scan token: %w", err)
		}
		if revoked.Valid {
			v := revoked.Int64
			t.RevokedAt = &v
		}
		tokens = append(tokens, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tokens: %w", err)
	}
	return tokens, nil
}

// VerifyAgentToken maps a plaintext token to its machine_id, rejecting unknown,
// revoked, and archived machines. A failed verification returns ok=false with a
// nil error.
func (s *State) VerifyAgentToken(token string) (machineID string, ok bool, err error) {
	if token == "" {
		return "", false, nil
	}
	var revokedAt, archivedAt sql.NullInt64
	err = s.db.QueryRow(
		`SELECT t.machine_id, t.revoked_at, m.archived_at
		   FROM agent_tokens t
		   JOIN machines m ON m.machine_id = t.machine_id
		  WHERE t.token_hash = ?`,
		hashToken(token),
	).Scan(&machineID, &revokedAt, &archivedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("verify agent token: %w", err)
	}
	if revokedAt.Valid || archivedAt.Valid {
		return "", false, nil
	}
	return machineID, true, nil
}

// RecordMachineCheck records a pull/agent health check. Success resets
// consecutive_failures, clears last_error, and sets last_seen_at; failure
// increments consecutive_failures and stores errMsg. Non-empty hostname and
// version update the machine's last observed values.
func (s *State) RecordMachineCheck(machineID, hostname, version string, ok bool, errMsg string, now int64) error {
	hostname = strings.TrimSpace(hostname)
	version = strings.TrimSpace(version)
	var res sql.Result
	var err error
	if ok {
		res, err = s.db.Exec(
			`UPDATE machines
			    SET last_seen_at = ?,
			        last_error = '',
			        consecutive_failures = 0,
			        hostname = CASE WHEN ? != '' THEN ? ELSE hostname END,
			        opencode_version = CASE WHEN ? != '' THEN ? ELSE opencode_version END
			  WHERE machine_id = ?`,
			now, hostname, hostname, version, version, machineID,
		)
	} else {
		res, err = s.db.Exec(
			`UPDATE machines
			    SET last_error = ?,
			        consecutive_failures = consecutive_failures + 1,
			        hostname = CASE WHEN ? != '' THEN ? ELSE hostname END,
			        opencode_version = CASE WHEN ? != '' THEN ? ELSE opencode_version END
			  WHERE machine_id = ?`,
			errMsg, hostname, hostname, version, version, machineID,
		)
	}
	if err != nil {
		return fmt.Errorf("record machine check: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("record machine check: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("machine %q %w", machineID, ErrNotFound)
	}
	return nil
}

// RecordMachineSource observes a successful ingest from source ("pull" or
// "push") for machineID and updates the machine's mode from the set of sources
// actually seen (pull, push, or both).
func (s *State) RecordMachineSource(machineID, source string) error {
	source = strings.TrimSpace(source)
	if source != "pull" && source != "push" {
		return fmt.Errorf("invalid machine source %q: must be pull or push", source)
	}
	if _, err := s.GetMachine(machineID); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin source transaction: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO machine_sources(machine_id, source) VALUES (?, ?)`,
		machineID, source,
	); err != nil {
		return fmt.Errorf("record machine source: %w", err)
	}
	var seenPull, seenPush int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM machine_sources WHERE machine_id = ? AND source = 'pull'`, machineID,
	).Scan(&seenPull); err != nil {
		return fmt.Errorf("query pull source: %w", err)
	}
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM machine_sources WHERE machine_id = ? AND source = 'push'`, machineID,
	).Scan(&seenPush); err != nil {
		return fmt.Errorf("query push source: %w", err)
	}
	mode := "push"
	switch {
	case seenPull > 0 && seenPush > 0:
		mode = "both"
	case seenPull > 0:
		mode = "pull"
	}
	if _, err := tx.Exec(`UPDATE machines SET mode = ? WHERE machine_id = ?`, mode, machineID); err != nil {
		return fmt.Errorf("update machine mode: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit machine source: %w", err)
	}
	return nil
}

// RecordRestore appends a restore audit record with the current time in epoch
// milliseconds.
func (s *State) RecordRestore(sessionID, fromMachineID, hash, toTarget, result string) error {
	if _, err := s.db.Exec(
		`INSERT INTO restores(session_id, from_machine_id, hash, to_target, time, result) VALUES (?, ?, ?, ?, ?, ?)`,
		sessionID, fromMachineID, hash, toTarget, time.Now().UnixMilli(), result,
	); err != nil {
		return fmt.Errorf("record restore: %w", err)
	}
	return nil
}
