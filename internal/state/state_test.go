package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestState(t *testing.T) *State {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	return st
}

func TestAddMachineAndDuplicateNames(t *testing.T) {
	st := newTestState(t)

	m, err := st.AddMachine("Laptop", "push")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	if len(m.MachineID) != 36 || m.MachineID[14] != '4' || !strings.ContainsRune("89ab", rune(m.MachineID[19])) {
		t.Errorf("MachineID = %q, want UUID v4", m.MachineID)
	}
	if m.DisplayName != "Laptop" || m.Mode != "push" {
		t.Errorf("machine = %+v, want name Laptop mode push", m)
	}
	if m.CreatedAt <= 0 {
		t.Errorf("CreatedAt = %d, want > 0", m.CreatedAt)
	}
	if m.LastSeenAt != nil || m.ArchivedAt != nil {
		t.Errorf("LastSeenAt/ArchivedAt = %v/%v, want nil/nil", m.LastSeenAt, m.ArchivedAt)
	}
	if m.LastError != "" || m.ConsecutiveFailures != 0 {
		t.Errorf("LastError/ConsecutiveFailures = %q/%d, want empty/0", m.LastError, m.ConsecutiveFailures)
	}

	for _, name := range []string{"", "   "} {
		if _, err := st.AddMachine(name, "pull"); err == nil {
			t.Errorf("AddMachine(%q) error = nil, want error", name)
		}
	}

	if _, err := st.AddMachine("Laptop", "pull"); err == nil {
		t.Error("AddMachine() duplicate exact name error = nil, want error")
	}
	if _, err := st.AddMachine("laptop", "pull"); err == nil {
		t.Error("AddMachine() duplicate different-case name error = nil, want error")
	} else if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("AddMachine() duplicate error = %q, want mention of already exists", err)
	}

	list, err := st.ListMachines(true)
	if err != nil {
		t.Fatalf("ListMachines() error = %v", err)
	}
	if len(list) != 1 {
		t.Errorf("len(ListMachines(true)) = %d, want 1", len(list))
	}
}

func TestMachineJSONTags(t *testing.T) {
	m := Machine{
		MachineID:       "id",
		DisplayName:     "name",
		Hostname:        "host",
		OpencodeVersion: "1.0",
		Mode:            "pull",
		CreatedAt:       10,
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	for _, key := range []string{
		"machine_id", "display_name", "hostname", "opencode_version", "mode",
		"created_at", "last_seen_at", "last_error", "consecutive_failures", "archived_at",
	} {
		if _, ok := obj[key]; !ok {
			t.Errorf("marshaled machine missing key %q: %s", key, data)
		}
	}
	if obj["machine_id"] != "id" || obj["display_name"] != "name" {
		t.Errorf("marshaled machine = %s", data)
	}
}

func TestEnsureMachineIdempotent(t *testing.T) {
	st := newTestState(t)

	first, err := st.EnsureMachine("pull-box", "pull")
	if err != nil {
		t.Fatalf("EnsureMachine() first error = %v", err)
	}
	second, err := st.EnsureMachine("PULL-BOX", "pull")
	if err != nil {
		t.Fatalf("EnsureMachine() second error = %v", err)
	}
	if second.MachineID != first.MachineID {
		t.Errorf("EnsureMachine() second id = %q, want %q", second.MachineID, first.MachineID)
	}
	list, err := st.ListMachines(true)
	if err != nil {
		t.Fatalf("ListMachines() error = %v", err)
	}
	if len(list) != 1 {
		t.Errorf("len(ListMachines(true)) = %d, want 1", len(list))
	}

	if err := st.ArchiveMachine(first.MachineID); err != nil {
		t.Fatalf("ArchiveMachine() error = %v", err)
	}
	third, err := st.EnsureMachine("pull-box", "pull")
	if err != nil {
		t.Fatalf("EnsureMachine() after archive error = %v", err)
	}
	if third.MachineID == first.MachineID {
		t.Error("EnsureMachine() after archive reused archived machine id, want new active machine")
	}
}

func TestRenameMachineKeepsID(t *testing.T) {
	st := newTestState(t)
	m, err := st.AddMachine("old-name", "pull")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	other, err := st.AddMachine("Other", "push")
	if err != nil {
		t.Fatalf("AddMachine() other error = %v", err)
	}

	if err := st.RenameMachine("old-name", "New Name"); err != nil {
		t.Fatalf("RenameMachine() error = %v", err)
	}
	got, err := st.GetMachine(m.MachineID)
	if err != nil {
		t.Fatalf("GetMachine() error = %v", err)
	}
	if got.MachineID != m.MachineID || got.DisplayName != "New Name" {
		t.Errorf("renamed machine = %+v, want id %q name New Name", got, m.MachineID)
	}
	resolved, err := st.ResolveMachine("new name")
	if err != nil {
		t.Fatalf("ResolveMachine(new name) error = %v", err)
	}
	if resolved.MachineID != m.MachineID {
		t.Errorf("ResolveMachine(new name) = %q, want %q", resolved.MachineID, m.MachineID)
	}
	if _, err := st.ResolveMachine("old-name"); err == nil {
		t.Error("ResolveMachine(old-name) error = nil, want error")
	}

	if err := st.RenameMachine("New Name", strings.ToUpper(other.DisplayName)); err == nil {
		t.Error("RenameMachine() to existing name error = nil, want error")
	}
	if err := st.RenameMachine("New Name", "  "); err == nil {
		t.Error("RenameMachine() to empty name error = nil, want error")
	}
	// A failed rename must not change the machine.
	got, err = st.GetMachine(m.MachineID)
	if err != nil {
		t.Fatalf("GetMachine() after failed rename error = %v", err)
	}
	if got.DisplayName != "New Name" {
		t.Errorf("DisplayName after failed rename = %q, want New Name", got.DisplayName)
	}
}

func TestArchiveMachineFreesName(t *testing.T) {
	st := newTestState(t)
	m, err := st.AddMachine("Laptop", "push")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	if err := st.ArchiveMachine("Laptop"); err != nil {
		t.Fatalf("ArchiveMachine() error = %v", err)
	}
	archived, err := st.GetMachine(m.MachineID)
	if err != nil {
		t.Fatalf("GetMachine() error = %v", err)
	}
	if archived.ArchivedAt == nil || *archived.ArchivedAt <= 0 {
		t.Errorf("ArchivedAt = %v, want non-nil positive", archived.ArchivedAt)
	}
	active, err := st.ListMachines(false)
	if err != nil {
		t.Fatalf("ListMachines(false) error = %v", err)
	}
	if len(active) != 0 {
		t.Errorf("len(ListMachines(false)) = %d, want 0", len(active))
	}
	all, err := st.ListMachines(true)
	if err != nil {
		t.Fatalf("ListMachines(true) error = %v", err)
	}
	if len(all) != 1 || all[0].MachineID != m.MachineID {
		t.Errorf("ListMachines(true) = %+v, want archived machine", all)
	}
	if err := st.ArchiveMachine(m.MachineID); err == nil {
		t.Error("ArchiveMachine() twice error = nil, want error")
	}

	reused, err := st.AddMachine("laptop", "pull")
	if err != nil {
		t.Fatalf("AddMachine() reusing archived name error = %v", err)
	}
	if reused.MachineID == m.MachineID {
		t.Error("reused name got same machine id as archived machine")
	}
	resolved, err := st.ResolveMachine("laptop")
	if err != nil {
		t.Fatalf("ResolveMachine(laptop) error = %v", err)
	}
	if resolved.MachineID != reused.MachineID {
		t.Errorf("ResolveMachine(laptop) = %q, want active machine %q", resolved.MachineID, reused.MachineID)
	}
	all, err = st.ListMachines(true)
	if err != nil {
		t.Fatalf("ListMachines(true) error = %v", err)
	}
	if len(all) != 2 {
		t.Errorf("len(ListMachines(true)) = %d, want 2", len(all))
	}
}

func TestTokens(t *testing.T) {
	st := newTestState(t)
	m, err := st.AddMachine("push-box", "push")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}

	token, tokenID, err := st.CreateToken("push-box")
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	if !strings.HasPrefix(token, "ocs_") || len(token) != 4+64 {
		t.Fatalf("token = %q, want ocs_ + 64 hex chars", token)
	}
	if _, err := hex.DecodeString(strings.TrimPrefix(token, "ocs_")); err != nil {
		t.Errorf("token hex decode error = %v", err)
	}
	if tokenID == "" {
		t.Fatal("tokenID is empty")
	}

	var storedHash, storedMachine string
	if err := st.db.QueryRow(`SELECT token_hash, machine_id FROM agent_tokens WHERE token_id = ?`, tokenID).Scan(&storedHash, &storedMachine); err != nil {
		t.Fatalf("query agent_tokens error = %v", err)
	}
	sum := sha256.Sum256([]byte(token))
	wantHash := hex.EncodeToString(sum[:])
	if storedHash != wantHash {
		t.Errorf("stored token_hash = %q, want %q", storedHash, wantHash)
	}
	if storedHash == token || strings.Contains(storedHash, "ocs_") {
		t.Error("token_hash contains plaintext token")
	}
	if storedMachine != m.MachineID {
		t.Errorf("token machine_id = %q, want %q", storedMachine, m.MachineID)
	}

	gotMachine, ok, err := st.VerifyAgentToken(token)
	if err != nil {
		t.Fatalf("VerifyAgentToken() error = %v", err)
	}
	if !ok || gotMachine != m.MachineID {
		t.Errorf("VerifyAgentToken() = (%q, %v), want (%q, true)", gotMachine, ok, m.MachineID)
	}

	if _, ok, err := st.VerifyAgentToken("ocs_" + strings.Repeat("0", 64)); err != nil || ok {
		t.Errorf("VerifyAgentToken(bad) = (_, %v, %v), want (_, false, nil)", ok, err)
	}
	if _, ok, err := st.VerifyAgentToken(""); err != nil || ok {
		t.Errorf("VerifyAgentToken(empty) = (_, %v, %v), want (_, false, nil)", ok, err)
	}
	if _, _, err := st.CreateToken("no-such-machine"); err == nil {
		t.Error("CreateToken(unknown) error = nil, want error")
	}

	token2, tokenID2, err := st.CreateToken(m.MachineID)
	if err != nil {
		t.Fatalf("CreateToken() second error = %v", err)
	}
	if token2 == token || tokenID2 == tokenID {
		t.Error("second CreateToken() returned duplicate token or id")
	}
	if mid, ok, err := st.VerifyAgentToken(token2); err != nil || !ok || mid != m.MachineID {
		t.Errorf("VerifyAgentToken(token2) = (%q, %v, %v)", mid, ok, err)
	}

	if err := st.RevokeToken(tokenID); err != nil {
		t.Fatalf("RevokeToken() error = %v", err)
	}
	if _, ok, err := st.VerifyAgentToken(token); err != nil || ok {
		t.Errorf("VerifyAgentToken(revoked) = (_, %v, %v), want (_, false, nil)", ok, err)
	}
	if _, ok, err := st.VerifyAgentToken(token2); err != nil || !ok {
		t.Errorf("VerifyAgentToken(other token) = (_, %v, %v), want (_, true, nil)", ok, err)
	}
	if err := st.RevokeToken("no-such-token"); err == nil {
		t.Error("RevokeToken(unknown) error = nil, want error")
	}

	if err := st.ArchiveMachine(m.MachineID); err != nil {
		t.Fatalf("ArchiveMachine() error = %v", err)
	}
	if _, ok, err := st.VerifyAgentToken(token2); err != nil || ok {
		t.Errorf("VerifyAgentToken(archived machine) = (_, %v, %v), want (_, false, nil)", ok, err)
	}
	if _, _, err := st.CreateToken(m.MachineID); err == nil {
		t.Error("CreateToken(archived) error = nil, want error")
	}
}

func insertMachineRow(t *testing.T, st *State, id, name, hostname, mode string, createdAt int64, archivedAt *int64) {
	t.Helper()
	if _, err := st.db.Exec(`INSERT INTO machines(machine_id, display_name, hostname, mode, created_at, archived_at) VALUES (?, ?, ?, ?, ?, ?)`, id, name, hostname, mode, createdAt, archivedAt); err != nil {
		t.Fatalf("insert machine %s error = %v", id, err)
	}
}

func TestResolveMachineOrderAndPrefix(t *testing.T) {
	st := newTestState(t)
	insertMachineRow(t, st, "aaaa1111-1111-4111-8111-111111111111", "alpha", "shared", "pull", 1, nil)
	insertMachineRow(t, st, "aaaabbbb-2222-4222-8222-222222222222", "beta", "shared", "push", 2, nil)
	insertMachineRow(t, st, "beta0000-3333-4333-8333-333333333333", "gamma", "host-gamma", "pull", 3, nil)
	insertMachineRow(t, st, "ccccdddd-4444-4444-8444-444444444444", "delta", "alpha", "pull", 4, nil)

	cases := []struct {
		ref  string
		want string
	}{
		{"aaaa1111-1111-4111-8111-111111111111", "alpha"},
		{"ALPHA", "alpha"},
		{"host-gamma", "gamma"},
		{"aaaa1", "alpha"},
		// exact display name beats a machine_id prefix match
		{"beta", "beta"},
		// exact display name beats another machine's hostname
		{"alpha", "alpha"},
		{"cccc", "delta"},
	}
	for _, tc := range cases {
		got, err := st.ResolveMachine(tc.ref)
		if err != nil {
			t.Errorf("ResolveMachine(%q) error = %v", tc.ref, err)
			continue
		}
		if got.DisplayName != tc.want {
			t.Errorf("ResolveMachine(%q) = %q, want %q", tc.ref, got.DisplayName, tc.want)
		}
	}

	for _, ref := range []string{"aaaa", "shared"} {
		_, err := st.ResolveMachine(ref)
		if err == nil {
			t.Errorf("ResolveMachine(%q) error = nil, want ambiguous error", ref)
			continue
		}
		if !strings.Contains(strings.ToLower(err.Error()), "ambiguous") {
			t.Errorf("ResolveMachine(%q) error = %q, want mention of ambiguous", ref, err)
		}
		if !strings.Contains(err.Error(), "aaaa1111-1111-4111-8111-111111111111") || !strings.Contains(err.Error(), "aaaabbbb-2222-4222-8222-222222222222") {
			t.Errorf("ResolveMachine(%q) error = %q, want both candidate ids", ref, err)
		}
	}

	for _, ref := range []string{"", "  ", "zzzz"} {
		if _, err := st.ResolveMachine(ref); err == nil {
			t.Errorf("ResolveMachine(%q) error = nil, want error", ref)
		}
	}
}

func TestListTokensExposesNoHash(t *testing.T) {
	st := newTestState(t)
	m1, err := st.AddMachine("box-one", "push")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	m2, err := st.AddMachine("box-two", "pull")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	plain1, id1, err := st.CreateToken("box-one")
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	_, id2, err := st.CreateToken("box-two")
	if err != nil {
		t.Fatalf("CreateToken() second error = %v", err)
	}
	if err := st.RevokeToken(id1); err != nil {
		t.Fatalf("RevokeToken() error = %v", err)
	}

	tokens, err := st.ListTokens("")
	if err != nil {
		t.Fatalf("ListTokens() error = %v", err)
	}
	if len(tokens) != 2 {
		t.Fatalf("ListTokens() = %+v, want 2", tokens)
	}
	byID := map[string]TokenInfo{}
	for _, tok := range tokens {
		byID[tok.TokenID] = tok
	}
	if t1 := byID[id1]; t1.MachineID != m1.MachineID || t1.DisplayName != "box-one" || t1.CreatedAt <= 0 || t1.RevokedAt == nil {
		t.Errorf("token 1 = %+v, want revoked token for box-one", t1)
	}
	if t2 := byID[id2]; t2.MachineID != m2.MachineID || t2.DisplayName != "box-two" || t2.RevokedAt != nil {
		t.Errorf("token 2 = %+v, want active token for box-two", t2)
	}
	raw, err := json.Marshal(tokens)
	if err != nil {
		t.Fatalf("json.Marshal(tokens) error = %v", err)
	}
	if strings.Contains(string(raw), plain1) || strings.Contains(string(raw), "token_hash") {
		t.Errorf("ListTokens JSON exposes token secret or hash: %s", raw)
	}

	filtered, err := st.ListTokens("box-two")
	if err != nil {
		t.Fatalf("ListTokens(box-two) error = %v", err)
	}
	if len(filtered) != 1 || filtered[0].TokenID != id2 {
		t.Errorf("ListTokens(box-two) = %+v, want only %s", filtered, id2)
	}
	if _, err := st.ListTokens("missing-box"); err == nil {
		t.Error("ListTokens(missing-box) error = nil, want error")
	}
}

func TestPullTargetBindingStableAcrossRenameAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	m, err := st.BindPullTarget("Web 服务器", "")
	if err != nil {
		t.Fatalf("BindPullTarget() error = %v", err)
	}
	if m.DisplayName != "Web 服务器" || m.Mode != "pull" {
		t.Fatalf("bound machine = %+v", m)
	}
	again, err := st.BindPullTarget("Web 服务器", "")
	if err != nil || again.MachineID != m.MachineID {
		t.Fatalf("second BindPullTarget() = %+v, %v; want id %s", again, err, m.MachineID)
	}
	if err := st.RenameMachine(m.MachineID, "Renamed Web"); err != nil {
		t.Fatalf("RenameMachine() error = %v", err)
	}
	resolved, err := st.PullTargetMachine("Web 服务器")
	if err != nil {
		t.Fatalf("PullTargetMachine() after rename error = %v", err)
	}
	if resolved.MachineID != m.MachineID || resolved.DisplayName != "Renamed Web" {
		t.Errorf("PullTargetMachine() = %+v, want same id %s with new display name", resolved, m.MachineID)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	st2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen Open() error = %v", err)
	}
	defer st2.Close()
	reopened, err := st2.BindPullTarget("Web 服务器", "")
	if err != nil {
		t.Fatalf("BindPullTarget() after reopen error = %v", err)
	}
	if reopened.MachineID != m.MachineID || reopened.DisplayName != "Renamed Web" {
		t.Errorf("reopened binding = %+v, want same id %s / Renamed Web", reopened, m.MachineID)
	}
	if _, err := st2.PullTargetMachine("unknown-target"); err == nil {
		t.Error("PullTargetMachine(unknown) error = nil, want error")
	}
}

func TestPullTargetBindingConfigMachineIDAndArchived(t *testing.T) {
	st := newTestState(t)
	// Bind by configured machine_id.
	pre, err := st.AddMachine("pre-registered", "pull")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	bound, err := st.BindPullTarget("target-a", pre.MachineID)
	if err != nil {
		t.Fatalf("BindPullTarget(target-a, config id) error = %v", err)
	}
	if bound.MachineID != pre.MachineID {
		t.Errorf("BindPullTarget() id = %q, want %q", bound.MachineID, pre.MachineID)
	}
	if _, err := st.BindPullTarget("target-missing", "no-such-id"); err == nil {
		t.Error("BindPullTarget() unknown config machine id error = nil, want error")
	}

	// Archived bound target stays bound but reports archived.
	if err := st.ArchiveMachine(pre.MachineID); err != nil {
		t.Fatalf("ArchiveMachine() error = %v", err)
	}
	archived, err := st.PullTargetMachine("target-a")
	if err != nil {
		t.Fatalf("PullTargetMachine(archived) error = %v", err)
	}
	if archived.ArchivedAt == nil {
		t.Errorf("PullTargetMachine(archived) = %+v, want archived_at set", archived)
	}
	// Cannot bind a fresh target to an archived machine explicitly.
	if _, err := st.BindPullTarget("target-b", pre.MachineID); err == nil {
		t.Error("BindPullTarget() to archived machine error = nil, want error")
	}
}

func TestRecordMachineSourceInfersMode(t *testing.T) {
	st := newTestState(t)

	pushOnly, err := st.AddMachine("push-only", "both")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	if err := st.RecordMachineSource(pushOnly.MachineID, "push"); err != nil {
		t.Fatalf("RecordMachineSource(push) error = %v", err)
	}
	got, _ := st.GetMachine(pushOnly.MachineID)
	if got.Mode != "push" {
		t.Errorf("push-only mode = %q, want push", got.Mode)
	}

	pullOnly, err := st.AddMachine("pull-only", "both")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	if err := st.RecordMachineSource(pullOnly.MachineID, "pull"); err != nil {
		t.Fatalf("RecordMachineSource(pull) error = %v", err)
	}
	got, _ = st.GetMachine(pullOnly.MachineID)
	if got.Mode != "pull" {
		t.Errorf("pull-only mode = %q, want pull", got.Mode)
	}

	both, err := st.AddMachine("both-box", "pull")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	if err := st.RecordMachineSource(both.MachineID, "pull"); err != nil {
		t.Fatalf("RecordMachineSource(pull both) error = %v", err)
	}
	got, _ = st.GetMachine(both.MachineID)
	if got.Mode != "pull" {
		t.Errorf("both after pull mode = %q, want pull", got.Mode)
	}
	if err := st.RecordMachineSource(both.MachineID, "push"); err != nil {
		t.Fatalf("RecordMachineSource(push both) error = %v", err)
	}
	got, _ = st.GetMachine(both.MachineID)
	if got.Mode != "both" {
		t.Errorf("both after push mode = %q, want both", got.Mode)
	}
	// Repeating an observed source is idempotent.
	if err := st.RecordMachineSource(both.MachineID, "pull"); err != nil {
		t.Fatalf("RecordMachineSource(repeat) error = %v", err)
	}
	got, _ = st.GetMachine(both.MachineID)
	if got.Mode != "both" {
		t.Errorf("both after repeat mode = %q, want both", got.Mode)
	}

	if err := st.RecordMachineSource(both.MachineID, "bogus"); err == nil {
		t.Error("RecordMachineSource(bogus) error = nil, want error")
	}
	if err := st.RecordMachineSource("missing-machine", "push"); err == nil {
		t.Error("RecordMachineSource(unknown machine) error = nil, want error")
	}
}

func TestRecordMachineCheckFailureCounterResets(t *testing.T) {
	st := newTestState(t)
	m, err := st.AddMachine("check-box", "pull")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}

	if err := st.RecordMachineCheck(m.MachineID, "host-1", "1.2.3", false, "dial tcp: refused", 1000); err != nil {
		t.Fatalf("RecordMachineCheck(fail 1) error = %v", err)
	}
	got, err := st.GetMachine(m.MachineID)
	if err != nil {
		t.Fatalf("GetMachine() error = %v", err)
	}
	if got.ConsecutiveFailures != 1 || got.LastError != "dial tcp: refused" {
		t.Errorf("after first failure: failures=%d last_error=%q", got.ConsecutiveFailures, got.LastError)
	}
	if got.LastSeenAt != nil {
		t.Errorf("LastSeenAt after failure = %d, want nil", *got.LastSeenAt)
	}
	if got.Hostname != "host-1" || got.OpencodeVersion != "1.2.3" {
		t.Errorf("hostname/version after check = %q/%q", got.Hostname, got.OpencodeVersion)
	}

	if err := st.RecordMachineCheck(m.MachineID, "", "", false, "second failure", 2000); err != nil {
		t.Fatalf("RecordMachineCheck(fail 2) error = %v", err)
	}
	got, err = st.GetMachine(m.MachineID)
	if err != nil {
		t.Fatalf("GetMachine() error = %v", err)
	}
	if got.ConsecutiveFailures != 2 || got.LastError != "second failure" {
		t.Errorf("after second failure: failures=%d last_error=%q", got.ConsecutiveFailures, got.LastError)
	}
	if got.Hostname != "host-1" || got.OpencodeVersion != "1.2.3" {
		t.Errorf("empty failure check overwrote hostname/version: %q/%q", got.Hostname, got.OpencodeVersion)
	}

	if err := st.RecordMachineCheck(m.MachineID, "host-2", "2.0.0", true, "ignored on success", 3000); err != nil {
		t.Fatalf("RecordMachineCheck(success) error = %v", err)
	}
	got, err = st.GetMachine(m.MachineID)
	if err != nil {
		t.Fatalf("GetMachine() error = %v", err)
	}
	if got.ConsecutiveFailures != 0 || got.LastError != "" {
		t.Errorf("after success: failures=%d last_error=%q, want 0/empty", got.ConsecutiveFailures, got.LastError)
	}
	if got.LastSeenAt == nil || *got.LastSeenAt != 3000 {
		t.Errorf("LastSeenAt after success = %v, want 3000", got.LastSeenAt)
	}
	if got.Hostname != "host-2" || got.OpencodeVersion != "2.0.0" {
		t.Errorf("hostname/version after success = %q/%q", got.Hostname, got.OpencodeVersion)
	}

	if err := st.RecordMachineCheck("missing-machine", "", "", true, "", 4000); err == nil {
		t.Error("RecordMachineCheck(unknown machine) error = nil, want error")
	}
}

func TestRecordRestore(t *testing.T) {
	st := newTestState(t)

	if err := st.RecordRestore("ses_1", "machine-a", "hash-1", "local", "ok"); err != nil {
		t.Fatalf("RecordRestore() first error = %v", err)
	}
	if err := st.RecordRestore("ses_2", "", "", "http://127.0.0.1:4096", "import failed: 409"); err != nil {
		t.Fatalf("RecordRestore() second error = %v", err)
	}

	rows, err := st.db.Query(`SELECT id, session_id, from_machine_id, hash, to_target, time, result FROM restores ORDER BY id`)
	if err != nil {
		t.Fatalf("query restores error = %v", err)
	}
	defer rows.Close()

	type restoreRow struct {
		id                           int64
		sessionID, from, hash, to, r string
		time                         int64
	}
	var got []restoreRow
	for rows.Next() {
		var r restoreRow
		if err := rows.Scan(&r.id, &r.sessionID, &r.from, &r.hash, &r.to, &r.time, &r.r); err != nil {
			t.Fatalf("scan restore row error = %v", err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("restores rows error = %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(restores) = %d, want 2", len(got))
	}
	if got[0].id != 1 || got[0].sessionID != "ses_1" || got[0].from != "machine-a" || got[0].hash != "hash-1" || got[0].to != "local" || got[0].r != "ok" || got[0].time <= 0 {
		t.Errorf("restore row 1 = %+v", got[0])
	}
	if got[1].id != 2 || got[1].sessionID != "ses_2" || got[1].to != "http://127.0.0.1:4096" || got[1].r != "import failed: 409" || got[1].time <= 0 {
		t.Errorf("restore row 2 = %+v", got[1])
	}
}

func TestOpenPathWithSpecialCharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dir with space ? # and %percent")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir special dir: %v", err)
	}
	path := filepath.Join(dir, "state ?#.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(path with ?/#/space/%%) error = %v", err)
	}
	m, err := st.AddMachine("special-box", "push")
	if err != nil {
		st.Close()
		t.Fatalf("AddMachine() error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("state file not created at exact special path %s: %v", path, err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen special-path state error = %v", err)
	}
	defer reopened.Close()
	got, err := reopened.GetMachine(m.MachineID)
	if err != nil || got.DisplayName != "special-box" {
		t.Errorf("GetMachine() after reopen = (%+v, %v), want special-box", got, err)
	}
}

func TestOpenSchemaPragmasAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "state.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}

	var journalMode string
	if err := st.db.QueryRow(`PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode error = %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Errorf("journal_mode = %q, want wal", journalMode)
	}
	var foreignKeys int
	if err := st.db.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		t.Fatalf("PRAGMA foreign_keys error = %v", err)
	}
	if foreignKeys != 1 {
		t.Errorf("foreign_keys = %d, want 1", foreignKeys)
	}
	if _, err := st.db.Exec(`INSERT INTO agent_tokens(token_id, machine_id, token_hash, created_at) VALUES ('t', 'missing-machine', 'h', 1)`); err == nil {
		t.Error("foreign key violation insert error = nil, want error")
	}

	m, err := st.AddMachine("persisted", "pull")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	token, tokenID, err := st.CreateToken(m.MachineID)
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	_ = tokenID
	if err := st.RecordRestore("ses_1", m.MachineID, "hash", "local", "ok"); err != nil {
		t.Fatalf("RecordRestore() error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	st2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen Open() error = %v", err)
	}
	defer st2.Close()
	got, err := st2.GetMachine(m.MachineID)
	if err != nil {
		t.Fatalf("GetMachine() after reopen error = %v", err)
	}
	if got.DisplayName != "persisted" {
		t.Errorf("reopened machine = %+v", got)
	}
	if mid, ok, err := st2.VerifyAgentToken(token); err != nil || !ok || mid != m.MachineID {
		t.Errorf("VerifyAgentToken() after reopen = (%q, %v, %v)", mid, ok, err)
	}
	var count int
	if err := st2.db.QueryRow(`SELECT COUNT(*) FROM restores`).Scan(&count); err != nil {
		t.Fatalf("count restores after reopen error = %v", err)
	}
	if count != 1 {
		t.Errorf("restores count after reopen = %d, want 1", count)
	}
}

func TestSentinelErrorsForDuplicateNotFoundAmbiguous(t *testing.T) {
	st := newTestState(t)
	m1, err := st.AddMachine("dup-box", "push")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	if _, err := st.AddMachine("DUP-BOX", "push"); !errors.Is(err, ErrDuplicate) {
		t.Errorf("AddMachine(duplicate) error = %v, want ErrDuplicate", err)
	}
	if _, err := st.GetMachine("missing-id"); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetMachine(missing) error = %v, want ErrNotFound", err)
	}
	if _, err := st.ResolveMachine("missing-ref"); !errors.Is(err, ErrNotFound) {
		t.Errorf("ResolveMachine(missing) error = %v, want ErrNotFound", err)
	}
	insertMachineRow(t, st, "ambig-1111", "ambig-a", "shared-host", "pull", 10, nil)
	insertMachineRow(t, st, "ambig-2222", "ambig-b", "shared-host", "pull", 11, nil)
	if _, err := st.ResolveMachine("shared-host"); !errors.Is(err, ErrAmbiguous) {
		t.Errorf("ResolveMachine(ambiguous hostname) error = %v, want ErrAmbiguous", err)
	}
	m2, err := st.AddMachine("other-box", "push")
	if err != nil {
		t.Fatalf("AddMachine(other) error = %v", err)
	}
	if err := st.RenameMachine(m2.MachineID, "dup-box"); !errors.Is(err, ErrDuplicate) {
		t.Errorf("RenameMachine(duplicate) error = %v, want ErrDuplicate", err)
	}
	if err := st.RenameMachine(m1.MachineID, "dup-box"); err != nil {
		t.Errorf("RenameMachine(same name) error = %v, want nil", err)
	}
	if _, err := st.PullTargetMachine("no-binding"); !errors.Is(err, ErrNotFound) {
		t.Errorf("PullTargetMachine(unbound) error = %v, want ErrNotFound", err)
	}
}

func TestResolveMachineActiveShadowsArchivedAndArchivedOnlyResolves(t *testing.T) {
	st := newTestState(t)
	old, err := st.AddMachine("reused-name", "push")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	if err := st.ArchiveMachine(old.MachineID); err != nil {
		t.Fatalf("ArchiveMachine() error = %v", err)
	}
	// With only the archived match, a name/prefix still resolves it.
	got, err := st.ResolveMachine("reused-name")
	if err != nil {
		t.Fatalf("ResolveMachine(archived-only) error = %v", err)
	}
	if got.MachineID != old.MachineID || got.ArchivedAt == nil {
		t.Errorf("ResolveMachine(archived-only) = %+v, want archived %s", got, old.MachineID)
	}
	got, err = st.ResolveMachine(old.MachineID[:8])
	if err != nil || got.MachineID != old.MachineID {
		t.Errorf("ResolveMachine(archived id prefix) = %+v, %v; want archived %s", got, err, old.MachineID)
	}

	// Once the name is reused by an active machine, active intentionally wins.
	active, err := st.AddMachine("reused-name", "push")
	if err != nil {
		t.Fatalf("AddMachine(reused name) error = %v", err)
	}
	got, err = st.ResolveMachine("reused-name")
	if err != nil {
		t.Fatalf("ResolveMachine(active shadow) error = %v", err)
	}
	if got.MachineID != active.MachineID || got.ArchivedAt != nil {
		t.Errorf("ResolveMachine(active shadow) = %+v, want active %s", got, active.MachineID)
	}
	// Exact machine_id still reaches the archived row.
	got, err = st.ResolveMachine(old.MachineID)
	if err != nil || got.MachineID != old.MachineID || got.ArchivedAt == nil {
		t.Errorf("ResolveMachine(archived exact id) = %+v, %v; want archived %s", got, err, old.MachineID)
	}
}

func TestRevokeTokenAtomicPreservesTimestampAndRecordCheckMissing(t *testing.T) {
	st := newTestState(t)
	m, err := st.AddMachine("atomic-box", "push")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	if err := st.RecordMachineCheck("missing-machine", "", "", true, "", 100); !errors.Is(err, ErrNotFound) {
		t.Errorf("RecordMachineCheck(unknown success) error = %v, want ErrNotFound", err)
	}
	if err := st.RecordMachineCheck("missing-machine", "", "", false, "x", 100); !errors.Is(err, ErrNotFound) {
		t.Errorf("RecordMachineCheck(unknown failure) error = %v, want ErrNotFound", err)
	}

	_, tokenID, err := st.CreateToken(m.MachineID)
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	if err := st.RevokeToken(tokenID); err != nil {
		t.Fatalf("RevokeToken() error = %v", err)
	}
	var firstRevoked int64
	if err := st.db.QueryRow(`SELECT revoked_at FROM agent_tokens WHERE token_id = ?`, tokenID).Scan(&firstRevoked); err != nil {
		t.Fatalf("query revoked_at: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := st.RevokeToken(tokenID); err != nil {
		t.Fatalf("RevokeToken(second) error = %v", err)
	}
	var secondRevoked int64
	if err := st.db.QueryRow(`SELECT revoked_at FROM agent_tokens WHERE token_id = ?`, tokenID).Scan(&secondRevoked); err != nil {
		t.Fatalf("query revoked_at second: %v", err)
	}
	if secondRevoked != firstRevoked {
		t.Errorf("second RevokeToken changed revoked_at %d -> %d, want preserved", firstRevoked, secondRevoked)
	}
	if err := st.RevokeToken("missing-token"); !errors.Is(err, ErrNotFound) {
		t.Errorf("RevokeToken(unknown) error = %v, want ErrNotFound", err)
	}
}
