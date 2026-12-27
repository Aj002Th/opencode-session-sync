package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aj002Th/opencode-session-sync/internal/archive"
	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/state"
)

func TestMachinesMergeEndToEndAndRebuild(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	source, err := st.AddMachine("duplicate-box", "push")
	if err != nil {
		t.Fatalf("AddMachine(source) error = %v", err)
	}
	target, err := st.AddMachine("canonical-box", "push")
	if err != nil {
		t.Fatalf("AddMachine(target) error = %v", err)
	}
	token, _, err := st.CreateToken(source.MachineID)
	if err != nil {
		t.Fatalf("CreateToken(source) error = %v", err)
	}
	if _, err := st.BindPullTarget("dup-target", source.MachineID); err != nil {
		t.Fatalf("BindPullTarget() error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("state.Close() error = %v", err)
	}

	repo, err := archive.Open(dir)
	if err != nil {
		t.Fatalf("archive.Open() error = %v", err)
	}
	idx, err := index.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("index.Open() error = %v", err)
	}
	ingest := func(machineID, sessionID, title, text string, updated int64) {
		t.Helper()
		raw := makeRawDoc(t, sessionID, title, updated, []map[string]any{
			{"id": "m_" + sessionID, "type": "user", "text": text, "time": map[string]any{"created": updated - 1}},
		})
		rec := archive.Record{
			SessionID: sessionID, MachineID: machineID, Hostname: "host",
			ProjectID: "proj", Directory: "/work/proj", SessionUpdated: updated,
			ExportedAt: updated + 100, Source: "push",
		}
		hash, dup, err := repo.Ingest(rec, raw)
		if err != nil || dup {
			t.Fatalf("repo.Ingest(%s) = (%q, %v, %v)", sessionID, hash, dup, err)
		}
		rec.Hash = hash
		if err := idx.Apply(rec, raw); err != nil {
			t.Fatalf("idx.Apply(%s) error = %v", sessionID, err)
		}
	}
	ingest(source.MachineID, "ses_only_source", "source session", "unique source move needle", 2000)
	ingest(target.MachineID, "ses_only_target", "target session", "target unique body", 1500)
	ingest(source.MachineID, "ses_dup", "source older", "old duplicate body", 3000)
	ingest(target.MachineID, "ses_dup", "target newer", "new duplicate body", 5000)
	if err := idx.Close(); err != nil {
		t.Fatalf("idx.Close() error = %v", err)
	}

	code, out, errOut := runCLI(t, "--data-dir", dir, "machines", "merge", "duplicate-box", "canonical-box")
	if code != 0 {
		t.Fatalf("machines merge exit = %d, stderr = %q", code, errOut)
	}
	for _, want := range []string{
		"source_machine_id: " + source.MachineID,
		"target_machine_id: " + target.MachineID,
		"merged_sessions: 2",
		"target_sessions: 3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("machines merge output missing %q:\n%s", want, out)
		}
	}

	// Manifest contains merge record and state moved tokens/pull targets/archive.
	records, err := repo.Records()
	if err != nil {
		t.Fatalf("repo.Records() error = %v", err)
	}
	if len(records) != 5 {
		t.Fatalf("manifest records = %d, want 5: %+v", len(records), records)
	}
	mergeRec := records[4]
	if mergeRec.Source != "merge" || mergeRec.FromMachineID != source.MachineID ||
		mergeRec.IntoMachineID != target.MachineID || mergeRec.ExportedAt <= 0 || mergeRec.Hash != "" {
		t.Errorf("merge record = %+v", mergeRec)
	}
	if err := repo.Verify(); err != nil {
		t.Errorf("repo.Verify() after merge error = %v", err)
	}
	st2, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("state.Open() after merge error = %v", err)
	}
	archivedSource, err := st2.GetMachine(source.MachineID)
	if err != nil || archivedSource.ArchivedAt == nil {
		t.Errorf("source machine after merge = %+v, %v; want archived", archivedSource, err)
	}
	if machineID, ok, err := st2.VerifyAgentToken(token); err != nil || !ok || machineID != target.MachineID {
		t.Errorf("token after merge = (%q, %v, %v), want target %q", machineID, ok, err, target.MachineID)
	}
	if m, err := st2.PullTargetMachine("dup-target"); err != nil || m.MachineID != target.MachineID {
		t.Errorf("pull target after merge = %+v, %v; want target %s", m, err, target.MachineID)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("state.Close() error = %v", err)
	}

	// Verify merged index read/search behavior.
	idx2, err := index.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("index.Open() after merge error = %v", err)
	}
	checkMerged := func(ix *index.Index) {
		t.Helper()
		sessions, err := ix.ListSessions(index.SessionFilter{MachineID: target.MachineID})
		if err != nil {
			t.Fatalf("ListSessions(target) error = %v", err)
		}
		if len(sessions) != 3 {
			t.Errorf("target sessions = %d, want 3: %+v", len(sessions), sessions)
		}
		sourceSessions, err := ix.ListSessions(index.SessionFilter{MachineID: source.MachineID})
		if err != nil || len(sourceSessions) != 0 {
			t.Errorf("source sessions after merge = %+v, %v; want none", sourceSessions, err)
		}
		hits, err := ix.SearchMessages("unique source move needle", index.SessionFilter{})
		if err != nil || len(hits) != 1 || hits[0].MachineID != target.MachineID || hits[0].SessionID != "ses_only_source" {
			t.Errorf("search moved message after merge = %+v, %v", hits, err)
		}
		if hits, err := ix.SearchMessages("old duplicate body", index.SessionFilter{}); err != nil || len(hits) != 0 {
			t.Errorf("search dropped duplicate body = %+v, %v; want none", hits, err)
		}
		if hits, err := ix.SearchMessages("new duplicate body", index.SessionFilter{}); err != nil || len(hits) != 1 {
			t.Errorf("search winning duplicate body = %+v, %v; want 1 hit", hits, err)
		}
	}
	checkMerged(idx2)
	if err := idx2.Close(); err != nil {
		t.Fatalf("idx2.Close() error = %v", err)
	}

	// Rebuild from archive+manifest reproduces the merged index and does not
	// touch state.db.
	stateBefore, err := os.ReadFile(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("read state.db before rebuild: %v", err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(filepath.Join(dir, "index.db"+suffix))
	}
	code, out, errOut = runCLI(t, "--data-dir", dir, "repo", "rebuild")
	if code != 0 {
		t.Fatalf("repo rebuild after merge exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(out, "replayed 5 records") {
		t.Errorf("repo rebuild output = %q, want replayed 5 records", out)
	}
	stateAfter, err := os.ReadFile(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("read state.db after rebuild: %v", err)
	}
	if !bytes.Equal(stateBefore, stateAfter) {
		t.Error("state.db bytes changed during repo rebuild")
	}
	idx3, err := index.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("index.Open() after rebuild error = %v", err)
	}
	defer idx3.Close()
	checkMerged(idx3)
}

func TestMachinesMergeRejectsInvalidAndArchived(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"source-box", "target-box", "other-box"} {
		code, _, errOut := runCLI(t, "--data-dir", dir, "machines", "add", "--name", name)
		if code != 0 {
			t.Fatalf("machines add %s exit = %d, stderr = %q", name, code, errOut)
		}
	}
	// Same source/target ref.
	code, _, errOut := runCLI(t, "--data-dir", dir, "machines", "merge", "target-box", "target-box")
	if code == 0 || !strings.Contains(errOut, "same machine") {
		t.Fatalf("merge same exit=%d stderr=%q, want same machine error", code, errOut)
	}
	// Missing ref.
	code, _, errOut = runCLI(t, "--data-dir", dir, "machines", "merge", "nope", "target-box")
	if code == 0 || !strings.Contains(errOut, "not found") {
		t.Fatalf("merge missing exit=%d stderr=%q, want not found", code, errOut)
	}
	// Archive source, then reject merging archived source.
	if code, _, errOut := runCLI(t, "--data-dir", dir, "machines", "archive", "source-box"); code != 0 {
		t.Fatalf("archive source exit=%d stderr=%q", code, errOut)
	}
	code, _, errOut = runCLI(t, "--data-dir", dir, "machines", "merge", "source-box", "target-box")
	if code == 0 || !strings.Contains(errOut, "archived") {
		t.Fatalf("merge archived source exit=%d stderr=%q, want archived error", code, errOut)
	}
	// Archive target, then reject merging active source into archived target.
	if code, _, errOut := runCLI(t, "--data-dir", dir, "machines", "archive", "target-box"); code != 0 {
		t.Fatalf("archive target exit=%d stderr=%q", code, errOut)
	}
	code, _, errOut = runCLI(t, "--data-dir", dir, "machines", "merge", "other-box", "target-box")
	if code == 0 || !strings.Contains(errOut, "archived") {
		t.Fatalf("merge into archived target exit=%d stderr=%q, want archived error", code, errOut)
	}
	// No merge record should have been appended by rejected attempts.
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.jsonl"))
	if err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var rec archive.Record
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("parse manifest line %q: %v", line, err)
			}
			if rec.Source == "merge" {
				t.Errorf("rejected merge appended manifest record: %+v", rec)
			}
		}
	}
}
