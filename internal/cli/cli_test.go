package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aj002Th/opencode-session-sync/internal/archive"
	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/server"
	"github.com/Aj002Th/opencode-session-sync/internal/state"
)

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Execute(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func makeRawDoc(t *testing.T, sessionID, title string, updated int64, msgs []map[string]any) []byte {
	t.Helper()
	if msgs == nil {
		msgs = []map[string]any{}
	}
	info := map[string]any{
		"id":        sessionID,
		"projectID": "proj",
		"title":     title,
		"agent":     "build",
		"outcome":   "succeeded",
		"model":     map[string]any{"id": "claude", "providerID": "anthropic"},
		"cost":      0.5,
		"tokens":    map[string]any{"input": 10, "output": 20},
		"time":      map[string]any{"created": updated - 10, "updated": updated},
		"location":  map[string]any{"directory": "/work/proj"},
	}
	raw, err := json.Marshal(map[string]any{"info": info, "messages": msgs})
	if err != nil {
		t.Fatalf("marshal doc: %v", err)
	}
	return raw
}

func TestMachinesAddRenameList(t *testing.T) {
	dir := t.TempDir()

	code, out, errOut := runCLI(t, "--data-dir", dir, "machines", "add", "--name", "我的台式机")
	if code != 0 {
		t.Fatalf("machines add exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(out, "我的台式机") || !strings.Contains(out, "machine_id") {
		t.Errorf("machines add output = %q, want machine_id and name", out)
	}

	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	m, err := st.ResolveMachine("我的台式机")
	if err != nil {
		st.Close()
		t.Fatalf("ResolveMachine() error = %v", err)
	}
	if m.Mode != "push" {
		t.Errorf("default mode = %q, want push", m.Mode)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("state.Close() error = %v", err)
	}
	if !strings.Contains(out, m.MachineID) {
		t.Errorf("machines add output = %q, want machine id %q", out, m.MachineID)
	}

	// Duplicate name fails non-zero.
	code, _, errOut = runCLI(t, "--data-dir", dir, "machines", "add", "--name", "我的台式机")
	if code == 0 {
		t.Error("duplicate machines add exit = 0, want non-zero")
	}
	if !strings.Contains(errOut, "already exists") {
		t.Errorf("duplicate stderr = %q, want already exists", errOut)
	}

	// Rename.
	code, _, errOut = runCLI(t, "--data-dir", dir, "machines", "rename", "我的台式机", "工作机")
	if code != 0 {
		t.Fatalf("machines rename exit = %d, stderr = %q", code, errOut)
	}

	// List shows table columns, new name, and machine id.
	code, out, errOut = runCLI(t, "--data-dir", dir, "machines", "list")
	if code != 0 {
		t.Fatalf("machines list exit = %d, stderr = %q", code, errOut)
	}
	for _, want := range []string{
		"NAME", "MACHINE_ID", "HOSTNAME", "MODE", "STATUS", "LAST_SEEN", "LAST_ERROR",
		"工作机", m.MachineID, "push", "never",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("machines list output = %q, want contains %q", out, want)
		}
	}

	// Bare "machines" defaults to list (spec section 6 example).
	code, bareOut, errOut := runCLI(t, "--data-dir", dir, "machines")
	if code != 0 {
		t.Fatalf("bare machines exit = %d, stderr = %q", code, errOut)
	}
	for _, want := range []string{"NAME", "MACHINE_ID", "工作机", m.MachineID} {
		if !strings.Contains(bareOut, want) {
			t.Errorf("bare machines output = %q, want contains %q", bareOut, want)
		}
	}

	// Archive hides from default list and appears with --all marked archived.
	code, _, errOut = runCLI(t, "--data-dir", dir, "machines", "archive", "工作机")
	if code != 0 {
		t.Fatalf("machines archive exit = %d, stderr = %q", code, errOut)
	}
	code, out, _ = runCLI(t, "--data-dir", dir, "machines", "list")
	if code != 0 {
		t.Errorf("machines list exit = %d", code)
	}
	if strings.Contains(out, "工作机") {
		t.Errorf("machines list (default) = %q, archived machine should be hidden", out)
	}
	code, out, _ = runCLI(t, "--data-dir", dir, "machines", "list", "--all")
	if code != 0 {
		t.Errorf("machines list --all exit = %d", code)
	}
	if !strings.Contains(out, "工作机") || !strings.Contains(out, "archived") {
		t.Errorf("machines list --all = %q, want archived machine", out)
	}
}

func TestMachinesListFormatsLastSeen(t *testing.T) {
	dir := t.TempDir()
	code, _, errOut := runCLI(t, "--data-dir", dir, "machines", "add", "--name", "seen-box")
	if code != 0 {
		t.Fatalf("machines add exit = %d, stderr = %q", code, errOut)
	}
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	m, err := st.ResolveMachine("seen-box")
	if err != nil {
		st.Close()
		t.Fatalf("ResolveMachine() error = %v", err)
	}
	if err := st.RecordMachineCheck(m.MachineID, "host", "1.0", true, "", 1700000000000); err != nil {
		st.Close()
		t.Fatalf("RecordMachineCheck() error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("state.Close() error = %v", err)
	}

	code, out, errOut := runCLI(t, "--data-dir", dir, "machines", "list")
	if code != 0 {
		t.Fatalf("machines list exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(out, "2023-11-14T22:13:20Z") {
		t.Errorf("machines list output = %q, want RFC3339 LAST_SEEN", out)
	}
	if strings.Contains(out, "1700000000000") {
		t.Errorf("machines list output = %q, should not contain raw epoch ms", out)
	}
}

func TestTokensCreateAndVerify(t *testing.T) {
	dir := t.TempDir()
	code, _, errOut := runCLI(t, "--data-dir", dir, "machines", "add", "--name", "agent-box")
	if code != 0 {
		t.Fatalf("machines add exit = %d, stderr = %q", code, errOut)
	}

	code, out, errOut := runCLI(t, "--data-dir", dir, "tokens", "create", "--machine", "agent-box")
	if code != 0 {
		t.Fatalf("tokens create exit = %d, stderr = %q", code, errOut)
	}
	var token, tokenID string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "token:"):
			token = strings.TrimSpace(strings.TrimPrefix(line, "token:"))
		case strings.HasPrefix(line, "token_id:"):
			tokenID = strings.TrimSpace(strings.TrimPrefix(line, "token_id:"))
		}
	}
	if !strings.HasPrefix(token, "ocs_") {
		t.Fatalf("tokens create output = %q, no ocs_ token found", out)
	}
	if tokenID == "" {
		t.Fatalf("tokens create output = %q, no token_id found", out)
	}

	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	defer st.Close()
	m, err := st.ResolveMachine("agent-box")
	if err != nil {
		t.Fatalf("ResolveMachine() error = %v", err)
	}
	machineID, ok, err := st.VerifyAgentToken(token)
	if err != nil {
		t.Fatalf("VerifyAgentToken() error = %v", err)
	}
	if !ok || machineID != m.MachineID {
		t.Errorf("VerifyAgentToken() = (%q, %v), want (%q, true)", machineID, ok, m.MachineID)
	}
}

func TestTokensListAndRevoke(t *testing.T) {
	dir := t.TempDir()
	code, _, errOut := runCLI(t, "--data-dir", dir, "machines", "add", "--name", "token-box")
	if code != 0 {
		t.Fatalf("machines add exit = %d, stderr = %q", code, errOut)
	}
	code, out, errOut := runCLI(t, "--data-dir", dir, "tokens", "create", "--machine", "token-box")
	if code != 0 {
		t.Fatalf("tokens create exit = %d, stderr = %q", code, errOut)
	}
	var token, tokenID string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "token:"):
			token = strings.TrimSpace(strings.TrimPrefix(line, "token:"))
		case strings.HasPrefix(line, "token_id:"):
			tokenID = strings.TrimSpace(strings.TrimPrefix(line, "token_id:"))
		}
	}
	if token == "" || tokenID == "" {
		t.Fatalf("tokens create output = %q, missing token or token_id", out)
	}

	code, listOut, errOut := runCLI(t, "--data-dir", dir, "tokens", "list", "--machine", "token-box")
	if code != 0 {
		t.Fatalf("tokens list exit = %d, stderr = %q", code, errOut)
	}
	for _, want := range []string{"TOKEN_ID", "MACHINE_ID", "MACHINE_NAME", "CREATED_AT", "REVOKED_AT", tokenID, "token-box"} {
		if !strings.Contains(listOut, want) {
			t.Errorf("tokens list output = %q, want contains %q", listOut, want)
		}
	}
	if strings.Contains(listOut, token) {
		t.Errorf("tokens list output = %q leaks plaintext token", listOut)
	}

	code, revokeOut, errOut := runCLI(t, "--data-dir", dir, "tokens", "revoke", tokenID)
	if code != 0 {
		t.Fatalf("tokens revoke exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(revokeOut, tokenID) {
		t.Errorf("tokens revoke output = %q, want token id", revokeOut)
	}

	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	defer st.Close()
	if _, ok, err := st.VerifyAgentToken(token); err != nil || ok {
		t.Errorf("VerifyAgentToken(revoked) = (_, %v, %v), want (_, false, nil)", ok, err)
	}
	code, listOut, errOut = runCLI(t, "--data-dir", dir, "tokens", "list")
	if code != 0 {
		t.Fatalf("tokens list after revoke exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(listOut, tokenID) || strings.Contains(listOut, token) {
		t.Errorf("tokens list after revoke = %q, want token id and no plaintext", listOut)
	}
	lines := strings.Split(strings.TrimSpace(listOut), "\n")
	if len(lines) < 2 {
		t.Fatalf("tokens list after revoke = %q, want header + row", listOut)
	}
	fields := strings.Fields(lines[1])
	if len(fields) == 0 || fields[len(fields)-1] == "-" {
		t.Errorf("tokens list after revoke row = %q, want non-empty REVOKED_AT", lines[1])
	}

	code, _, errOut = runCLI(t, "--data-dir", dir, "tokens", "revoke", "no-such-token")
	if code == 0 {
		t.Fatal("tokens revoke unknown token exit = 0, want non-zero")
	}
	if !strings.Contains(errOut, "not found") {
		t.Errorf("tokens revoke unknown stderr = %q, want not found", errOut)
	}
}

func TestRepoRebuildPreservesStateDb(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.db")

	st, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	m, err := st.AddMachine("保留我", "both")
	if err != nil {
		st.Close()
		t.Fatalf("AddMachine() error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("state.Close() error = %v", err)
	}
	beforeState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.db: %v", err)
	}

	repo, err := archive.Open(dir)
	if err != nil {
		t.Fatalf("archive.Open() error = %v", err)
	}
	idx, err := index.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("index.Open() error = %v", err)
	}
	docs := []struct {
		id      string
		title   string
		updated int64
	}{
		{"ses_a", "会话A", 1000},
		{"ses_b", "会话B", 2000},
	}
	for _, d := range docs {
		raw := makeRawDoc(t, d.id, d.title, d.updated, nil)
		rec := archive.Record{
			SessionID:      d.id,
			MachineID:      m.MachineID,
			Hostname:       "host",
			ProjectID:      "proj",
			Directory:      "/work/proj",
			SessionUpdated: d.updated,
			ExportedAt:     5000,
			Source:         "pull",
		}
		hash, dup, err := repo.Ingest(rec, raw)
		if err != nil || dup {
			idx.Close()
			t.Fatalf("repo.Ingest(%s) = (%q, %v, %v)", d.id, hash, dup, err)
		}
		rec.Hash = hash
		if err := idx.Apply(rec, raw); err != nil {
			idx.Close()
			t.Fatalf("idx.Apply(%s) error = %v", d.id, err)
		}
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("index.Close() error = %v", err)
	}

	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(filepath.Join(dir, "index.db"+suffix))
	}

	code, out, errOut := runCLI(t, "--data-dir", dir, "repo", "rebuild")
	if code != 0 {
		t.Fatalf("repo rebuild exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(out, "2") {
		t.Errorf("repo rebuild output = %q, want replayed count 2", out)
	}

	idx2, err := index.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("index.Open() after rebuild error = %v", err)
	}
	sessions, err := idx2.ListSessions(index.SessionFilter{})
	if err != nil {
		idx2.Close()
		t.Fatalf("ListSessions() error = %v", err)
	}
	if err := idx2.Close(); err != nil {
		t.Fatalf("index.Close() error = %v", err)
	}
	if len(sessions) != 2 {
		t.Errorf("sessions after rebuild = %d, want 2 (%+v)", len(sessions), sessions)
	}

	afterState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.db after rebuild: %v", err)
	}
	if !bytes.Equal(beforeState, afterState) {
		t.Error("state.db bytes changed during repo rebuild")
	}

	st2, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("state.Open() after rebuild error = %v", err)
	}
	machines, err := st2.ListMachines(false)
	if err != nil {
		st2.Close()
		t.Fatalf("ListMachines() error = %v", err)
	}
	st2.Close()
	found := false
	for _, machine := range machines {
		if machine.DisplayName == "保留我" {
			found = true
		}
	}
	if !found {
		t.Errorf("machines = %+v, want machine named 保留我", machines)
	}
}

func TestServerIngestThenRepoRebuild(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	m, err := st.AddMachine("push-box", "push")
	if err != nil {
		st.Close()
		t.Fatalf("AddMachine() error = %v", err)
	}
	token, _, err := st.CreateToken(m.MachineID)
	if err != nil {
		st.Close()
		t.Fatalf("CreateToken() error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("state.Close() error = %v", err)
	}

	srv, err := server.New(server.Config{DataDir: dir, APIToken: "ops-secret"})
	if err != nil {
		t.Fatalf("server.New() error = %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	raw := makeRawDoc(t, "ses_rebuild", "重建会话", 2000, []map[string]any{
		{"id": "msg_1", "type": "user", "text": "hello rebuild", "time": map[string]any{"created": 1900}},
		{"id": "msg_2", "type": "assistant", "time": map[string]any{"created": 1950}, "content": []map[string]any{
			{"type": "text", "text": "world"},
		}},
	})
	payload, err := json.Marshal(map[string]any{
		"hostname":      "push-host",
		"agent_version": "v0.0.1",
		"data":          json.RawMessage(raw),
	})
	if err != nil {
		t.Fatalf("marshal ingest body: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("NewRequest() error = %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/ingest: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ingest status = %d, body = %s", resp.StatusCode, respBody)
	}
	ts.Close()
	if err := srv.Close(); err != nil {
		t.Fatalf("server.Close() error = %v", err)
	}

	code, out, errOut := runCLI(t, "--data-dir", dir, "repo", "rebuild")
	if code != 0 {
		t.Fatalf("repo rebuild after ingest exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(out, "1") {
		t.Errorf("repo rebuild output = %q, want replayed count 1", out)
	}
	idx, err := index.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("index.Open() after rebuild error = %v", err)
	}
	defer idx.Close()
	sessions, err := idx.ListSessions(index.SessionFilter{})
	if err != nil {
		t.Fatalf("ListSessions() error = %v", err)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "ses_rebuild" || sessions[0].Title != "重建会话" {
		t.Errorf("sessions after ingest+rebuild = %+v", sessions)
	}
}

func TestRepoRebuildReplaysDeletion(t *testing.T) {
	dir := t.TempDir()
	repo, err := archive.Open(dir)
	if err != nil {
		t.Fatalf("archive.Open() error = %v", err)
	}
	idx, err := index.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("index.Open() error = %v", err)
	}
	raw := makeRawDoc(t, "ses_rm", "remove me", 2000, []map[string]any{
		{"id": "msg_1", "type": "user", "text": "deleted body", "time": map[string]any{"created": 1900}},
	})
	rec := archive.Record{
		SessionID: "ses_rm", MachineID: "m-del", Hostname: "host", ProjectID: "proj",
		Directory: "/work/proj", SessionUpdated: 2000, ExportedAt: 5000, Source: "pull",
	}
	hash, _, err := repo.Ingest(rec, raw)
	if err != nil {
		t.Fatalf("repo.Ingest() error = %v", err)
	}
	rec.Hash = hash
	if err := idx.Apply(rec, raw); err != nil {
		t.Fatalf("idx.Apply() error = %v", err)
	}
	if _, err := repo.AppendDeletion("m-del", "ses_rm", 9000); err != nil {
		t.Fatalf("repo.AppendDeletion() error = %v", err)
	}
	if err := idx.ApplyDeletion(archive.Record{MachineID: "m-del", SessionID: "ses_rm", SessionUpdated: 9000, Source: "delete"}); err != nil {
		t.Fatalf("idx.ApplyDeletion() error = %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("idx.Close() error = %v", err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(filepath.Join(dir, "index.db"+suffix))
	}

	code, out, errOut := runCLI(t, "--data-dir", dir, "repo", "rebuild")
	if code != 0 {
		t.Fatalf("repo rebuild exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(out, "replayed 2 records") {
		t.Errorf("repo rebuild output = %q, want replayed 2 records", out)
	}
	idx2, err := index.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("index.Open() after rebuild error = %v", err)
	}
	defer idx2.Close()
	if sessions, err := idx2.ListSessions(index.SessionFilter{}); err != nil || len(sessions) != 0 {
		t.Errorf("sessions after rebuild with deletion = %+v, %v; want none", sessions, err)
	}
	if _, _, ok, err := idx2.Latest("m-del", "ses_rm"); err != nil || ok {
		t.Errorf("Latest after rebuild with deletion = (ok=%v, err=%v), want false", ok, err)
	}
	if !repo.Has(hash) {
		t.Error("object should remain after deletion rebuild")
	}
}

func TestRepoRebuildPreservesSourceOwnership(t *testing.T) {
	dir := t.TempDir()
	repo, err := archive.Open(dir)
	if err != nil {
		t.Fatalf("archive.Open() error = %v", err)
	}
	idx, err := index.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("index.Open() error = %v", err)
	}
	apply := func(sessionID string, updated int64, source, sourceID string) {
		t.Helper()
		raw := makeRawDoc(t, sessionID, "title "+sessionID, updated, []map[string]any{
			{"id": "m_" + sessionID, "type": "user", "text": "body " + sessionID, "time": map[string]any{"created": updated - 1}},
		})
		rec := archive.Record{
			SessionID: sessionID, MachineID: "m-owner", Hostname: "host", ProjectID: "proj",
			Directory: "/work/proj", SessionUpdated: updated, ExportedAt: 5000,
			Source: source, SourceID: sourceID,
		}
		hash, _, err := repo.Ingest(rec, raw)
		if err != nil {
			t.Fatalf("repo.Ingest(%s) error = %v", sessionID, err)
		}
		rec.Hash = hash
		if err := idx.Apply(rec, raw); err != nil {
			t.Fatalf("idx.Apply(%s) error = %v", sessionID, err)
		}
	}
	apply("ses_a", 1000, "pull", "target-a")
	apply("ses_b", 2000, "pull", "target-b")
	apply("ses_push", 3000, "push", "")
	if err := idx.Close(); err != nil {
		t.Fatalf("idx.Close() error = %v", err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(filepath.Join(dir, "index.db"+suffix))
	}

	code, out, errOut := runCLI(t, "--data-dir", dir, "repo", "rebuild")
	if code != 0 {
		t.Fatalf("repo rebuild exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(out, "replayed 3 records") {
		t.Errorf("repo rebuild output = %q, want replayed 3 records", out)
	}
	records, err := repo.Records()
	if err != nil {
		t.Fatalf("repo.Records() error = %v", err)
	}
	wantSourceID := map[string]string{"ses_a": "target-a", "ses_b": "target-b", "ses_push": ""}
	for _, rec := range records {
		if want, ok := wantSourceID[rec.SessionID]; ok && rec.SourceID != want {
			t.Errorf("manifest %s source_id = %q, want %q", rec.SessionID, rec.SourceID, want)
		}
	}

	idx2, err := index.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("index.Open() after rebuild error = %v", err)
	}
	defer idx2.Close()
	owners, err := idx2.SessionOwners("m-owner")
	if err != nil {
		t.Fatalf("SessionOwners(m-owner) error = %v", err)
	}
	wantOwners := map[string]string{
		"ses_a":    "pull:target-a",
		"ses_b":    "pull:target-b",
		"ses_push": "push",
	}
	if len(owners) != len(wantOwners) {
		t.Fatalf("owners after rebuild = %+v, want %v", owners, wantOwners)
	}
	for _, owner := range owners {
		if wantOwners[owner.SessionID] != owner.SourceOwner {
			t.Errorf("owner after rebuild [%s] = %q, want %q", owner.SessionID, owner.SourceOwner, wantOwners[owner.SessionID])
		}
	}
}

func TestSessionsListSearchShowAgainstFakeServer(t *testing.T) {
	rawDoc := makeRawDoc(t, "ses_1", "修复登录", 1700000000000, []map[string]any{
		{
			"id":   "msg_1",
			"type": "user",
			"text": "请修复登录问题",
			"time": map[string]any{"created": 1700000000000},
		},
		{
			"id":   "msg_2",
			"type": "assistant",
			"time": map[string]any{"created": 1700000001000},
			"content": []map[string]any{
				{"type": "text", "text": "好的，我来检查"},
				{"type": "tool", "name": "bash", "state": map[string]any{
					"status": "completed",
					"input":  map[string]any{"cmd": "ls"},
				}},
			},
		},
	})
	summary := index.SessionSummary{
		MachineID:     "m1",
		SessionID:     "ses_1",
		Title:         "修复登录",
		Directory:     "/work/proj",
		ModelID:       "claude",
		ModelProvider: "anthropic",
		TimeUpdated:   1700000000000,
		MessageCount:  2,
	}
	summaryJSON, _ := json.Marshal(summary)

	var gotListMachine, gotSearchQ, gotShowMachine string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ops-token" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":"invalid or missing api token"}`)
			return
		}
		switch r.URL.Path {
		case "/api/v1/machines":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"data":[{"machine_id":"m1","display_name":"桌面机","mode":"both"}]}`)
		case "/api/v1/sessions":
			gotListMachine = r.URL.Query().Get("machine")
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"data": []index.SessionSummary{summary}})
		case "/api/v1/search":
			gotSearchQ = r.URL.Query().Get("q")
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"data":[{"machine_id":"m1","session_id":"ses_1","session_title":"修复登录","message_id":"msg_1","type":"user","text":"请修复登录问题 hello 世界","time_created":1700000000000}]}`)
		case "/api/v1/sessions/ses_1/raw":
			gotShowMachine = r.URL.Query().Get("machine")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Archive-Hash", "abc123")
			w.Header().Set("X-Session-Summary", string(summaryJSON))
			w.Write(rawDoc)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// sessions list
	code, out, errOut := runCLI(t, "--server", srv.URL, "--token", "ops-token", "sessions", "list", "--host", "桌面机")
	if code != 0 {
		t.Fatalf("sessions list exit = %d, stderr = %q", code, errOut)
	}
	if gotListMachine != "桌面机" {
		t.Errorf("sessions list machine query = %q, want 桌面机", gotListMachine)
	}
	for _, want := range []string{"MACHINE", "SESSION_ID", "UPDATED", "MESSAGES", "TITLE", "桌面机", "ses_1", "修复登录", "2"} {
		if !strings.Contains(out, want) {
			t.Errorf("sessions list output = %q, want contains %q", out, want)
		}
	}

	// sessions search
	code, out, errOut = runCLI(t, "--server", srv.URL, "--token", "ops-token", "sessions", "search", "登录", "--host", "桌面机")
	if code != 0 {
		t.Fatalf("sessions search exit = %d, stderr = %q", code, errOut)
	}
	if gotSearchQ != "登录" {
		t.Errorf("search q = %q, want 登录", gotSearchQ)
	}
	for _, want := range []string{"MACHINE", "SESSION_ID", "TIME", "TEXT", "桌面机", "ses_1", "hello 世界"} {
		if !strings.Contains(out, want) {
			t.Errorf("sessions search output = %q, want contains %q", out, want)
		}
	}

	// sessions show
	code, out, errOut = runCLI(t, "--server", srv.URL, "--token", "ops-token", "sessions", "show", "ses_1")
	if code != 0 {
		t.Fatalf("sessions show exit = %d, stderr = %q", code, errOut)
	}
	if gotShowMachine != "" {
		t.Errorf("sessions show machine query = %q, want empty", gotShowMachine)
	}
	for _, want := range []string{"ses_1", "修复登录", "/work/proj", "claude", "anthropic", "[user]", "请修复登录问题", "[assistant]", "好的", "bash", "ls"} {
		if !strings.Contains(out, want) {
			t.Errorf("sessions show output = %q, want contains %q", out, want)
		}
	}
	for _, unwanted := range []string{`"messages"`, `"info"`, `"location"`} {
		if strings.Contains(out, unwanted) {
			t.Errorf("sessions show output = %q, should not dump raw JSON %q", out, unwanted)
		}
	}

	// show with --host forwards machine param
	code, _, errOut = runCLI(t, "--server", srv.URL, "--token", "ops-token", "sessions", "show", "ses_1", "--host", "桌面机")
	if code != 0 {
		t.Fatalf("sessions show --host exit = %d, stderr = %q", code, errOut)
	}
	if gotShowMachine != "桌面机" {
		t.Errorf("sessions show machine query = %q, want 桌面机", gotShowMachine)
	}
}

func TestRemoteCommandsRequireServerAndToken(t *testing.T) {
	t.Setenv("OPENCODE_SYNC_SERVER", "")
	t.Setenv("OPENCODE_SYNC_TOKEN", "")

	code, _, errOut := runCLI(t, "sessions", "list")
	if code == 0 {
		t.Error("sessions list without --server exit = 0, want non-zero")
	}
	if !strings.Contains(strings.ToLower(errOut), "server") {
		t.Errorf("stderr = %q, want helpful server message", errOut)
	}

	code, _, errOut = runCLI(t, "--server", "http://127.0.0.1:1", "sessions", "list")
	if code == 0 {
		t.Error("sessions list without --token exit = 0, want non-zero")
	}
	if !strings.Contains(strings.ToLower(errOut), "token") {
		t.Errorf("stderr = %q, want helpful token message", errOut)
	}
}

func TestBuildServerAndAgentCommands(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "server", args: []string{"server", "--help"}},
		{name: "agent", args: []string{"agent", "--help"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := runCLI(t, tc.args...)
			if code != 0 {
				t.Fatalf("%v exit = %d, stderr = %q", tc.args, code, errOut)
			}
			combined := out + errOut
			if !strings.Contains(combined, "--config") {
				t.Errorf("%s --help output = %q, want --config flag", tc.name, combined)
			}
		})
	}

	for _, name := range []string{"server", "agent"} {
		t.Run(name+" requires config", func(t *testing.T) {
			code, _, errOut := runCLI(t, name)
			if code == 0 {
				t.Fatalf("%s without --config exit = 0, want non-zero", name)
			}
			if !strings.Contains(strings.ToLower(errOut), "config") {
				t.Errorf("%s without --config stderr = %q, want config error", name, errOut)
			}
		})
		t.Run(name+" missing config file errors", func(t *testing.T) {
			code, _, errOut := runCLI(t, name, "--config", filepath.Join(t.TempDir(), "missing.yaml"))
			if code == 0 {
				t.Fatalf("%s with missing config exit = 0, want non-zero", name)
			}
			if !strings.Contains(strings.ToLower(errOut), "config") {
				t.Errorf("%s with missing config stderr = %q, want config error", name, errOut)
			}
		})
	}
}

func TestMCPHelpAndRequiredFlags(t *testing.T) {
	t.Setenv("OPENCODE_SYNC_SERVER", "")
	t.Setenv("OPENCODE_SYNC_TOKEN", "")
	code, out, errOut := runCLI(t, "mcp", "--help")
	if code != 0 {
		t.Fatalf("mcp --help exit = %d, stderr = %q", code, errOut)
	}
	for _, want := range []string{"mcp", "stdio", "--server", "--token"} {
		if !strings.Contains(out, want) {
			t.Errorf("mcp --help output missing %q:\n%s", want, out)
		}
	}
	code, _, errOut = runCLI(t, "mcp")
	if code == 0 {
		t.Fatal("mcp without server/token exit = 0, want non-zero")
	}
	if !strings.Contains(errOut, "server URL is required") {
		t.Errorf("mcp missing flags stderr = %q", errOut)
	}
}

func TestRootNoArgsPrintsHelp(t *testing.T) {
	code, out, errOut := runCLI(t)
	if code != 0 {
		t.Errorf("root no args exit = %d, stderr = %q", code, errOut)
	}
	if !strings.Contains(out, "Usage:") || !strings.Contains(out, "opencode-sync") {
		t.Errorf("root help output = %q, want usage", out)
	}
	if errOut != "" {
		t.Errorf("root help stderr = %q, want empty", errOut)
	}

	code, _, errOut = runCLI(t, "no-such-command")
	if code == 0 {
		t.Error("unknown command exit = 0, want non-zero")
	}
	if errOut == "" {
		t.Error("unknown command stderr empty, want error")
	}

	code, _, errOut = runCLI(t, "--no-such-flag")
	if code == 0 {
		t.Error("unknown flag exit = 0, want non-zero")
	}
	if errOut == "" {
		t.Error("unknown flag stderr empty, want error")
	}
}
