// Package archive stores OpenCode session exports in a content-addressed
// object directory and an append-only manifest.
package archive

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Aj002Th/opencode-session-sync/internal/transfer"
)

// Record is one line in manifest.jsonl describing an ingested export.
type Record struct {
	Hash           string `json:"hash"`
	SessionID      string `json:"session_id"`
	MachineID      string `json:"machine_id"`
	Hostname       string `json:"hostname"`
	ProjectID      string `json:"project_id"`
	Directory      string `json:"directory"`
	SessionUpdated int64  `json:"session_updated"`
	ExportedAt     int64  `json:"exported_at"`
	Source         string `json:"source"`
	SourceID       string `json:"source_id,omitempty"`
	AgentVersion   string `json:"agent_version"`
	FromMachineID  string `json:"from_machine_id,omitempty"`
	IntoMachineID  string `json:"into_machine_id,omitempty"`
}

// Repo is an archive repository rooted at a data directory.
type Repo struct {
	root string
}

// Per-manifest mutexes serialize read/check/append across goroutines in this
// process, including when multiple Repo values point at the same directory.
var manifestLocks sync.Map // map[string]*sync.Mutex

func lockFor(path string) *sync.Mutex {
	mu, _ := manifestLocks.LoadOrStore(path, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// Open opens or initializes the archive at root, creating objects/ and an
// empty manifest.jsonl when absent.
func Open(root string) (*Repo, error) {
	if root == "" {
		return nil, fmt.Errorf("archive root must not be empty")
	}
	root = filepath.Clean(root)
	if err := os.MkdirAll(filepath.Join(root, "objects"), 0o755); err != nil {
		return nil, fmt.Errorf("create archive objects directory: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(root, "manifest.jsonl"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open manifest: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close manifest: %w", err)
	}
	repo := &Repo{root: root}
	mu := lockFor(repo.manifestPath())
	mu.Lock()
	defer mu.Unlock()
	if _, err := repo.readRecords(); err != nil {
		return nil, err
	}
	return repo, nil
}

func (r *Repo) manifestPath() string {
	return filepath.Join(r.root, "manifest.jsonl")
}

func (r *Repo) objectPath(hash string) string {
	return filepath.Join(r.root, "objects", hash[:2], hash+".json")
}

func validHash(hash string) bool {
	if len(hash) != sha256.Size*2 {
		return false
	}
	for _, c := range hash {
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func hashBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Ingest validates raw, stores it in objects/ if absent, and appends a manifest
// record unless (machine_id, hash) is already present.
func (r *Repo) Ingest(rec Record, raw []byte) (hash string, duplicate bool, err error) {
	doc, err := transfer.Parse(raw)
	if err != nil {
		return "", false, err
	}
	return r.IngestParsed(rec, raw, doc)
}

// IngestParsed is Ingest for callers that already parsed raw (for example pull
// validates the export document before writing it). doc must be the result of
// parsing raw; raw bytes are stored verbatim and hashed as before.
func (r *Repo) IngestParsed(rec Record, raw []byte, doc *transfer.Document) (hash string, duplicate bool, err error) {
	if doc == nil {
		return "", false, fmt.Errorf("parsed document is required")
	}
	hash = hashBytes(raw)

	mu := lockFor(r.manifestPath())
	mu.Lock()
	defer mu.Unlock()

	if err := r.writeObject(hash, raw); err != nil {
		return "", false, err
	}

	records, err := r.readRecords()
	if err != nil {
		return "", false, err
	}
	for _, existing := range records {
		if existing.MachineID == rec.MachineID && existing.Hash == hash {
			return hash, true, nil
		}
	}

	rec.Hash = hash
	if err := r.appendRecordLocked(rec); err != nil {
		return "", false, err
	}
	return hash, false, nil
}

// appendRecordLocked appends one fsynced JSON line to the manifest, rolling
// back the partial write on failure. The caller must hold the manifest lock
// and must have read/validated the manifest first so a torn tail is repaired.
func (r *Repo) appendRecordLocked(rec Record) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal manifest record: %w", err)
	}
	line = append(line, '\n')

	f, err := os.OpenFile(r.manifestPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open manifest for append: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("stat manifest before append: %w", err)
	}
	priorSize := info.Size()
	rollback := func() {
		_ = f.Truncate(priorSize)
		_ = f.Sync()
	}
	if _, err := manifestWriteLine(f, line); err != nil {
		rollback()
		f.Close()
		return fmt.Errorf("append manifest: %w", err)
	}
	if err := f.Sync(); err != nil {
		rollback()
		f.Close()
		return fmt.Errorf("sync manifest: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close manifest: %w", err)
	}
	return nil
}

// AppendDeletion appends a tombstone record for a session that disappeared from
// its source OpenCode. No object is written; archived objects remain untouched.
func (r *Repo) AppendDeletion(machineID, sessionID string, at int64) (Record, error) {
	if strings.TrimSpace(machineID) == "" {
		return Record{}, fmt.Errorf("deletion machine_id must not be empty")
	}
	if strings.TrimSpace(sessionID) == "" {
		return Record{}, fmt.Errorf("deletion session_id must not be empty")
	}
	rec := Record{
		MachineID:      machineID,
		SessionID:      sessionID,
		SessionUpdated: at,
		ExportedAt:     at,
		Source:         "delete",
	}
	mu := lockFor(r.manifestPath())
	mu.Lock()
	defer mu.Unlock()
	if _, err := r.readRecords(); err != nil {
		return Record{}, err
	}
	if err := r.appendRecordLocked(rec); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// AppendMerge appends a machine-merge record. No object is written; the index
// applies the merge on replay.
func (r *Repo) AppendMerge(fromMachineID, intoMachineID string, at int64) (Record, error) {
	fromMachineID = strings.TrimSpace(fromMachineID)
	intoMachineID = strings.TrimSpace(intoMachineID)
	if fromMachineID == "" || intoMachineID == "" {
		return Record{}, fmt.Errorf("merge from_machine_id and into_machine_id must not be empty")
	}
	if fromMachineID == intoMachineID {
		return Record{}, fmt.Errorf("merge source and target machines must differ")
	}
	rec := Record{
		FromMachineID: fromMachineID,
		IntoMachineID: intoMachineID,
		ExportedAt:    at,
		Source:        "merge",
	}
	mu := lockFor(r.manifestPath())
	mu.Lock()
	defer mu.Unlock()
	if _, err := r.readRecords(); err != nil {
		return Record{}, err
	}
	if err := r.appendRecordLocked(rec); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// manifestWriteLine is a seam for tests to inject append failures. Production
// code writes the full line and fsyncs; on failure Ingest truncates back.
var manifestWriteLine = func(f *os.File, line []byte) (int, error) {
	return f.Write(line)
}

// writeObject stores raw at its content-addressed path if that file is absent.
// The caller must hold the manifest lock.
func (r *Repo) writeObject(hash string, raw []byte) error {
	path := r.objectPath(hash)
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat object %s: %w", hash, err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create object directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp object: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return fmt.Errorf("write temp object: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync temp object: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close temp object: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename object into place: %w", err)
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("sync object directory: %w", err)
	}
	return nil
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// Get returns the archived bytes for hash.
func (r *Repo) Get(hash string) ([]byte, error) {
	if !validHash(hash) {
		return nil, fmt.Errorf("invalid object hash %q", hash)
	}
	data, err := os.ReadFile(r.objectPath(hash))
	if err != nil {
		return nil, fmt.Errorf("read object %s: %w", hash, err)
	}
	return data, nil
}

// Has reports whether an object file exists for hash.
func (r *Repo) Has(hash string) bool {
	if !validHash(hash) {
		return false
	}
	info, err := os.Stat(r.objectPath(hash))
	return err == nil && !info.IsDir()
}

// Records returns all manifest records in append order.
func (r *Repo) Records() ([]Record, error) {
	mu := lockFor(r.manifestPath())
	mu.Lock()
	defer mu.Unlock()
	return r.readRecords()
}

// readRecords reads and validates the manifest. The caller must hold the
// manifest lock. A torn trailing line (crash during append) is repaired: invalid
// partial JSON is truncated back to the previous newline, while a complete JSON
// record lacking its trailing newline is normalized by appending one. Corrupt
// lines in the middle still return an error.
func (r *Repo) readRecords() ([]Record, error) {
	path := r.manifestPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	if data[len(data)-1] != '\n' {
		lastNL := bytes.LastIndexByte(data, '\n')
		tailStart := lastNL + 1
		tail := bytes.TrimSpace(data[tailStart:])
		validTail := false
		if len(tail) > 0 && tail[0] == '{' {
			var rec Record
			if err := json.Unmarshal(tail, &rec); err == nil {
				validTail = true
			}
		}
		if validTail {
			if err := appendManifestNewline(path); err != nil {
				return nil, fmt.Errorf("normalize manifest tail: %w", err)
			}
			data = append(data, '\n')
		} else {
			if err := truncateManifest(path, int64(tailStart)); err != nil {
				return nil, fmt.Errorf("recover manifest tail: %w", err)
			}
			data = data[:tailStart]
		}
	}
	if len(data) == 0 {
		return nil, nil
	}
	lines := bytes.Split(data, []byte("\n"))
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	records := make([]Record, 0, len(lines))
	for i, line := range lines {
		var rec Record
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, fmt.Errorf("manifest line %d: %w", i+1, err)
		}
		records = append(records, rec)
	}
	return records, nil
}

func appendManifestNewline(path string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte("\n")); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func truncateManifest(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Verify checks that every manifest record's object exists and hashes to the
// recorded value.
func (r *Repo) Verify() error {
	records, err := r.Records()
	if err != nil {
		return err
	}
	checked := make(map[string]bool)
	for i, rec := range records {
		if rec.Source == "delete" || rec.Source == "merge" {
			continue
		}
		if !validHash(rec.Hash) {
			return fmt.Errorf("manifest line %d: invalid object hash %q", i+1, rec.Hash)
		}
		if checked[rec.Hash] {
			continue
		}
		raw, err := os.ReadFile(r.objectPath(rec.Hash))
		if err != nil {
			return fmt.Errorf("manifest line %d: object %s missing: %w", i+1, rec.Hash, err)
		}
		if got := hashBytes(raw); got != rec.Hash {
			return fmt.Errorf("manifest line %d: object %s corrupt (sha256 %s)", i+1, rec.Hash, got)
		}
		checked[rec.Hash] = true
	}
	return nil
}
