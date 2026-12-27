package archive

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func validRaw(sessionID, text string) []byte {
	return []byte(`{
		"info": {
			"id": "` + sessionID + `",
			"projectID": "proj_1",
			"location": {"directory": "/tmp/proj"},
			"time": {"created": 1000, "updated": 2000}
		},
		"messages": [
			{"id": "msg_1", "type": "user", "time": {"created": 1100}, "text": "` + text + `"}
		]
	}`)
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func newTestRepo(t *testing.T) *Repo {
	t.Helper()
	repo, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	return repo
}

func objectFiles(t *testing.T, repo *Repo) []string {
	t.Helper()
	var files []string
	err := filepath.Walk(filepath.Join(repo.root, "objects"), func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk objects: %v", err)
	}
	return files
}

func TestIngestPreservesBytes(t *testing.T) {
	repo := newTestRepo(t)

	// Deliberately unusual key order and whitespace must survive untouched.
	raw := []byte("{\n  \"messages\" : [ {\"text\":\"hello\", \"type\":\"user\", \"id\":\"msg_1\"} ],\n\t\"info\": {\"time\":{\"updated\":2000,\"created\":1000}, \"location\":{\"directory\":\"/tmp/proj\"}, \"projectID\":\"proj_1\", \"id\":\"ses_1\"}\n}\n")
	rec := Record{
		SessionID:      "ses_1",
		MachineID:      "machine-a",
		Hostname:       "host-a",
		ProjectID:      "proj_1",
		Directory:      "/tmp/proj",
		SessionUpdated: 2000,
		ExportedAt:     1234567890,
		Source:         "push",
		AgentVersion:   "0.0.1",
	}

	hash, duplicate, err := repo.Ingest(rec, raw)
	if err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}
	if duplicate {
		t.Error("Ingest() duplicate = true, want false")
	}
	wantHash := sha256Hex(raw)
	if hash != wantHash {
		t.Errorf("Ingest() hash = %q, want %q", hash, wantHash)
	}
	if _, err := os.Stat(filepath.Join(repo.root, "objects", wantHash[:2], wantHash+".json")); err != nil {
		t.Errorf("object file missing: %v", err)
	}

	got, err := repo.Get(hash)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Errorf("Get() bytes differ from raw:\ngot:  %q\nwant: %q", got, raw)
	}
	if !repo.Has(hash) {
		t.Error("Has(hash) = false, want true")
	}

	records, err := repo.Records()
	if err != nil {
		t.Fatalf("Records() error = %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("len(Records()) = %d, want 1", len(records))
	}
	wantRec := rec
	wantRec.Hash = wantHash
	if records[0] != wantRec {
		t.Errorf("record = %+v, want %+v", records[0], wantRec)
	}
}

func TestIngestMalformedWritesNothing(t *testing.T) {
	tests := []struct {
		name string
		raw  []byte
	}{
		{name: "not json", raw: []byte(`not json`)},
		{name: "missing location directory", raw: []byte(`{"info":{"id":"ses_1","projectID":"proj_1","time":{"updated":2000}},"messages":[]}`)},
		{name: "messages not array", raw: []byte(`{"info":{"id":"ses_1","projectID":"proj_1","location":{"directory":"/tmp/proj"},"time":{"updated":2000}},"messages":{}}`)},
		{name: "missing messages", raw: []byte(`{"info":{"id":"ses_1","projectID":"proj_1","location":{"directory":"/tmp/proj"},"time":{"updated":2000}}}`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newTestRepo(t)
			_, _, err := repo.Ingest(Record{SessionID: "ses_1", MachineID: "machine-a"}, tt.raw)
			if err == nil {
				t.Fatal("Ingest() error = nil, want error")
			}
			if files := objectFiles(t, repo); len(files) != 0 {
				t.Errorf("objects written on malformed input: %v", files)
			}
			info, statErr := os.Stat(filepath.Join(repo.root, "manifest.jsonl"))
			if statErr != nil {
				t.Fatalf("stat manifest.jsonl: %v", statErr)
			}
			if info.Size() != 0 {
				t.Errorf("manifest.jsonl size = %d, want 0", info.Size())
			}
		})
	}
}

func TestIngestDuplicateSameMachineHash(t *testing.T) {
	repo := newTestRepo(t)
	raw := validRaw("ses_1", "hello")
	rec := Record{SessionID: "ses_1", MachineID: "machine-a", Hostname: "host-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "pull", AgentVersion: "0.0.1"}

	hash1, dup1, err := repo.Ingest(rec, raw)
	if err != nil {
		t.Fatalf("first Ingest() error = %v", err)
	}
	if dup1 {
		t.Error("first Ingest() duplicate = true, want false")
	}
	hash2, dup2, err := repo.Ingest(rec, raw)
	if err != nil {
		t.Fatalf("second Ingest() error = %v", err)
	}
	if !dup2 {
		t.Error("second Ingest() duplicate = false, want true")
	}
	if hash1 != hash2 {
		t.Errorf("hashes differ: %q != %q", hash1, hash2)
	}
	records, err := repo.Records()
	if err != nil {
		t.Fatalf("Records() error = %v", err)
	}
	if len(records) != 1 {
		t.Errorf("len(Records()) = %d, want 1", len(records))
	}

	// Same raw content from a different machine is a distinct record but shares
	// the single content-addressed object.
	rec2 := rec
	rec2.MachineID = "machine-b"
	hash3, dup3, err := repo.Ingest(rec2, raw)
	if err != nil {
		t.Fatalf("third Ingest() error = %v", err)
	}
	if dup3 {
		t.Error("different-machine Ingest() duplicate = true, want false")
	}
	if hash3 != hash1 {
		t.Errorf("hash = %q, want %q", hash3, hash1)
	}
	records, err = repo.Records()
	if err != nil {
		t.Fatalf("Records() error = %v", err)
	}
	if len(records) != 2 {
		t.Errorf("len(Records()) = %d, want 2", len(records))
	}
	if files := objectFiles(t, repo); len(files) != 1 {
		t.Errorf("len(object files) = %d, want 1", len(files))
	}
}

func TestIngestConcurrentDuplicate(t *testing.T) {
	repo := newTestRepo(t)
	raw := validRaw("ses_1", "concurrent")
	rec := Record{SessionID: "ses_1", MachineID: "machine-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "push"}

	const n = 8
	var wg sync.WaitGroup
	hashes := make([]string, n)
	dups := make([]bool, n)
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			hashes[i], dups[i], errs[i] = repo.Ingest(rec, raw)
		}(i)
	}
	close(start)
	wg.Wait()

	wantHash := sha256Hex(raw)
	nonDup := 0
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Errorf("goroutine %d Ingest() error = %v", i, errs[i])
		}
		if hashes[i] != wantHash {
			t.Errorf("goroutine %d hash = %q, want %q", i, hashes[i], wantHash)
		}
		if !dups[i] {
			nonDup++
		}
	}
	if nonDup != 1 {
		t.Errorf("non-duplicate ingests = %d, want 1", nonDup)
	}

	data, err := os.ReadFile(filepath.Join(repo.root, "manifest.jsonl"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 1 {
		t.Errorf("manifest lines = %d, want 1", len(lines))
	}
	if files := objectFiles(t, repo); len(files) != 1 {
		t.Errorf("len(object files) = %d, want 1", len(files))
	}
}

func TestVerifyDetectsCorruption(t *testing.T) {
	repo := newTestRepo(t)
	raw := validRaw("ses_1", "verify me")
	rec := Record{SessionID: "ses_1", MachineID: "machine-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "pull"}
	hash, _, err := repo.Ingest(rec, raw)
	if err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}
	if err := repo.Verify(); err != nil {
		t.Fatalf("Verify() before corruption error = %v", err)
	}

	objectPath := filepath.Join(repo.root, "objects", hash[:2], hash+".json")
	tampered := bytes.Replace(raw, []byte("verify me"), []byte("tampered!"), 1)
	if err := os.WriteFile(objectPath, tampered, 0o644); err != nil {
		t.Fatalf("overwrite object: %v", err)
	}
	if err := repo.Verify(); err == nil {
		t.Fatal("Verify() after corruption error = nil, want error")
	}
}

func TestIngestLargeDocument(t *testing.T) {
	repo := newTestRepo(t)

	var b strings.Builder
	b.WriteString(`{"info":{"id":"ses_large","projectID":"proj_1","location":{"directory":"/tmp/proj"},"time":{"created":1000,"updated":2000}},"messages":[`)
	chunk := strings.Repeat("large-payload-0123456789", 1024) // ~25 KB
	const count = 100                                         // ~2.5 MB
	for i := 0; i < count; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"id":"msg_`)
		b.WriteString(strconv.Itoa(i))
		b.WriteString(`","type":"user","text":"`)
		b.WriteString(chunk)
		b.WriteString(`"}`)
	}
	b.WriteString(`]}`)
	raw := []byte(b.String())
	if len(raw) < 2*1024*1024 {
		t.Fatalf("test document is %d bytes, want >2MB", len(raw))
	}

	rec := Record{SessionID: "ses_large", MachineID: "machine-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "push"}
	hash, dup, err := repo.Ingest(rec, raw)
	if err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}
	if dup {
		t.Error("Ingest() duplicate = true, want false")
	}
	got, err := repo.Get(hash)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if len(got) != len(raw) || !bytes.Equal(got, raw) {
		t.Errorf("round-trip mismatch: got %d bytes, want %d bytes", len(got), len(raw))
	}
	if err := repo.Verify(); err != nil {
		t.Errorf("Verify() error = %v", err)
	}

	// Sanity-check that the record line is valid JSON.
	data, err := os.ReadFile(filepath.Join(repo.root, "manifest.jsonl"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var line map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(data), &line); err != nil {
		t.Fatalf("manifest line invalid JSON: %v", err)
	}
}

func TestTornManifestTailRecovery(t *testing.T) {
	t.Run("records recovers partial tail then ingest and verify succeed", func(t *testing.T) {
		repo := newTestRepo(t)
		rec := Record{SessionID: "ses_1", MachineID: "machine-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "pull"}
		if _, _, err := repo.Ingest(rec, validRaw("ses_1", "first")); err != nil {
			t.Fatalf("first Ingest() error = %v", err)
		}
		manifestPath := filepath.Join(repo.root, "manifest.jsonl")
		f, err := os.OpenFile(manifestPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatalf("open manifest: %v", err)
		}
		if _, err := f.WriteString(`{"hash":"deadbeef`); err != nil {
			f.Close()
			t.Fatalf("append torn tail: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close manifest: %v", err)
		}

		records, err := repo.Records()
		if err != nil {
			t.Fatalf("Records() after torn tail error = %v", err)
		}
		if len(records) != 1 || records[0].SessionID != "ses_1" {
			t.Fatalf("Records() = %+v, want the one complete record", records)
		}
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatalf("read manifest: %v", err)
		}
		if len(data) == 0 || data[len(data)-1] != '\n' || bytes.Contains(data, []byte("deadbeef")) {
			t.Errorf("manifest not truncated cleanly: %q", data)
		}

		rec2 := rec
		rec2.SessionID = "ses_2"
		if _, _, err := repo.Ingest(rec2, validRaw("ses_2", "second")); err != nil {
			t.Fatalf("Ingest() after torn tail error = %v", err)
		}
		records, err = repo.Records()
		if err != nil {
			t.Fatalf("Records() final error = %v", err)
		}
		if len(records) != 2 {
			t.Errorf("len(Records()) = %d, want 2", len(records))
		}
		if err := repo.Verify(); err != nil {
			t.Errorf("Verify() error = %v", err)
		}
	})

	t.Run("open recovers partial tail", func(t *testing.T) {
		root := t.TempDir()
		repo, err := Open(root)
		if err != nil {
			t.Fatalf("Open() error = %v", err)
		}
		rec := Record{SessionID: "ses_1", MachineID: "machine-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "pull"}
		if _, _, err := repo.Ingest(rec, validRaw("ses_1", "first")); err != nil {
			t.Fatalf("Ingest() error = %v", err)
		}
		manifestPath := filepath.Join(root, "manifest.jsonl")
		f, err := os.OpenFile(manifestPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatalf("open manifest: %v", err)
		}
		if _, err := f.WriteString(`{"partial`); err != nil {
			f.Close()
			t.Fatalf("append torn tail: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close manifest: %v", err)
		}

		reopened, err := Open(root)
		if err != nil {
			t.Fatalf("re-open after torn tail error = %v", err)
		}
		records, err := reopened.Records()
		if err != nil || len(records) != 1 {
			t.Fatalf("Records() after reopen = %+v, %v; want 1 record", records, err)
		}
		if err := reopened.Verify(); err != nil {
			t.Errorf("Verify() after reopen error = %v", err)
		}
	})

	t.Run("valid json tail without newline is normalized", func(t *testing.T) {
		repo := newTestRepo(t)
		rec := Record{SessionID: "ses_1", MachineID: "machine-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "pull"}
		hash, _, err := repo.Ingest(rec, validRaw("ses_1", "first"))
		if err != nil {
			t.Fatalf("Ingest() error = %v", err)
		}
		manifestPath := filepath.Join(repo.root, "manifest.jsonl")
		info, err := os.Stat(manifestPath)
		if err != nil {
			t.Fatalf("stat manifest: %v", err)
		}
		if err := os.Truncate(manifestPath, info.Size()-1); err != nil {
			t.Fatalf("strip trailing newline: %v", err)
		}

		records, err := repo.Records()
		if err != nil {
			t.Fatalf("Records() error = %v", err)
		}
		if len(records) != 1 || records[0].Hash != hash {
			t.Fatalf("Records() = %+v, want record hash %s", records, hash)
		}
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatalf("read manifest: %v", err)
		}
		if len(data) == 0 || data[len(data)-1] != '\n' {
			t.Errorf("manifest tail not normalized with newline: %q", data)
		}
	})

	t.Run("middle corrupt line still errors", func(t *testing.T) {
		repo := newTestRepo(t)
		rec := Record{SessionID: "ses_1", MachineID: "machine-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "pull"}
		if _, _, err := repo.Ingest(rec, validRaw("ses_1", "first")); err != nil {
			t.Fatalf("Ingest() error = %v", err)
		}
		manifestPath := filepath.Join(repo.root, "manifest.jsonl")
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatalf("read manifest: %v", err)
		}
		corrupt := append(append(append([]byte(nil), data...), []byte("not json\n")...), data...)
		if err := os.WriteFile(manifestPath, corrupt, 0o644); err != nil {
			t.Fatalf("write corrupt manifest: %v", err)
		}
		if _, err := repo.Records(); err == nil {
			t.Fatal("Records() with middle corrupt line succeeded, want error")
		} else if !strings.Contains(err.Error(), "manifest line 2") {
			t.Errorf("Records() error = %q, want manifest line 2", err.Error())
		}
	})
}

func TestAppendDeletionAndMergeRecords(t *testing.T) {
	repo := newTestRepo(t)
	raw := validRaw("ses_1", "keep object")
	rec := Record{SessionID: "ses_1", MachineID: "machine-a", Hostname: "host-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "pull"}
	hash, _, err := repo.Ingest(rec, raw)
	if err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}

	del, err := repo.AppendDeletion("machine-a", "ses_1", 5000)
	if err != nil {
		t.Fatalf("AppendDeletion() error = %v", err)
	}
	if del.Source != "delete" || del.MachineID != "machine-a" || del.SessionID != "ses_1" ||
		del.Hash != "" || del.SessionUpdated != 5000 {
		t.Errorf("deletion record = %+v", del)
	}
	merge, err := repo.AppendMerge("machine-a", "machine-b", 6000)
	if err != nil {
		t.Fatalf("AppendMerge() error = %v", err)
	}
	if merge.Source != "merge" || merge.FromMachineID != "machine-a" || merge.IntoMachineID != "machine-b" ||
		merge.ExportedAt != 6000 || merge.Hash != "" {
		t.Errorf("merge record = %+v", merge)
	}
	if _, err := repo.AppendDeletion("", "ses_1", 1); err == nil {
		t.Error("AppendDeletion(empty machine) succeeded, want error")
	}
	if _, err := repo.AppendMerge("m", "m", 1); err == nil {
		t.Error("AppendMerge(same machines) succeeded, want error")
	}

	records, err := repo.Records()
	if err != nil {
		t.Fatalf("Records() error = %v", err)
	}
	if len(records) != 3 || records[0].Hash != hash || records[1].Source != "delete" || records[2].Source != "merge" {
		t.Fatalf("Records() = %+v", records)
	}
	if !repo.Has(hash) {
		t.Error("object file removed by delete/merge record")
	}
	if err := repo.Verify(); err != nil {
		t.Errorf("Verify() with delete/merge records error = %v", err)
	}

	// New record types still repair a torn tail before appending.
	manifestPath := filepath.Join(repo.root, "manifest.jsonl")
	f, err := os.OpenFile(manifestPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open manifest: %v", err)
	}
	if _, err := f.WriteString(`{"source":"delete","session_id":"torn`); err != nil {
		f.Close()
		t.Fatalf("append torn tail: %v", err)
	}
	f.Close()
	if _, err := repo.AppendDeletion("machine-a", "ses_2", 7000); err != nil {
		t.Fatalf("AppendDeletion after torn tail error = %v", err)
	}
	records, err = repo.Records()
	if err != nil {
		t.Fatalf("Records() after torn tail + deletion error = %v", err)
	}
	if len(records) != 4 || records[3].SessionID != "ses_2" || records[3].Source != "delete" {
		t.Fatalf("Records() after torn tail + deletion = %+v", records)
	}
}

func TestAppendFailureTruncatesManifest(t *testing.T) {
	repo := newTestRepo(t)
	rec := Record{SessionID: "ses_1", MachineID: "machine-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "pull"}
	if _, _, err := repo.Ingest(rec, validRaw("ses_1", "first")); err != nil {
		t.Fatalf("first Ingest() error = %v", err)
	}
	manifestPath := filepath.Join(repo.root, "manifest.jsonl")
	before, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest before: %v", err)
	}

	orig := manifestWriteLine
	t.Cleanup(func() { manifestWriteLine = orig })
	manifestWriteLine = func(f *os.File, line []byte) (int, error) {
		n, _ := f.Write(line[:8])
		return n, errors.New("injected write failure")
	}
	rec2 := rec
	rec2.SessionID = "ses_2"
	if _, _, err := repo.Ingest(rec2, validRaw("ses_2", "second")); err == nil {
		t.Fatal("Ingest() with injected write failure succeeded, want error")
	}
	manifestWriteLine = orig

	after, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest after: %v", err)
	}
	if !bytes.Equal(after, before) {
		t.Errorf("manifest after failed append = %q, want unchanged %q", after, before)
	}
	records, err := repo.Records()
	if err != nil {
		t.Fatalf("Records() after failed append error = %v", err)
	}
	if len(records) != 1 {
		t.Errorf("len(Records()) after failed append = %d, want 1", len(records))
	}
	if _, _, err := repo.Ingest(rec2, validRaw("ses_2", "second")); err != nil {
		t.Fatalf("Ingest() retry error = %v", err)
	}
	if err := repo.Verify(); err != nil {
		t.Errorf("Verify() after retry error = %v", err)
	}
}

func TestVerifyDetectsMissingObject(t *testing.T) {
	repo := newTestRepo(t)
	raw := validRaw("ses_1", "delete my object")
	rec := Record{SessionID: "ses_1", MachineID: "machine-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "pull"}
	hash, _, err := repo.Ingest(rec, raw)
	if err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}
	objectPath := filepath.Join(repo.root, "objects", hash[:2], hash+".json")
	if err := os.Remove(objectPath); err != nil {
		t.Fatalf("remove object: %v", err)
	}
	if err := repo.Verify(); err == nil {
		t.Fatal("Verify() with missing object error = nil, want error")
	} else if !strings.Contains(err.Error(), "missing") || !strings.Contains(err.Error(), hash) {
		t.Errorf("Verify() error = %q, want missing object %s", err.Error(), hash)
	}
}

func TestIngestParsedRejectsNilDocument(t *testing.T) {
	repo := newTestRepo(t)
	rec := Record{SessionID: "ses_1", MachineID: "machine-a", ProjectID: "proj_1", Directory: "/tmp/proj", SessionUpdated: 2000, ExportedAt: 100, Source: "pull"}
	if _, _, err := repo.IngestParsed(rec, validRaw("ses_1", "x"), nil); err == nil {
		t.Error("IngestParsed(nil doc) succeeded, want error")
	}
}
