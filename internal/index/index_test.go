package index

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aj002Th/opencode-session-sync/internal/archive"
)

type docOptions struct {
	SessionID  string
	ProjectID  string
	Directory  string
	Title      string
	ParentID   string
	Agent      string
	Outcome    string
	ModelID    string
	ProviderID string
	Subpath    string
	Cost       float64
	TokensIn   int64
	TokensOut  int64
	TokReason  int64
	TokCacheR  int64
	TokCacheW  int64
	Created    int64
	Updated    int64
	Messages   []map[string]any
}

func docRaw(t *testing.T, o docOptions) []byte {
	t.Helper()
	if o.Agent == "" {
		o.Agent = "build"
	}
	if o.Outcome == "" {
		o.Outcome = "succeeded"
	}
	if o.Directory == "" {
		o.Directory = "/tmp/" + o.ProjectID
	}
	if o.ModelID == "" {
		o.ModelID = "claude-sonnet"
	}
	if o.ProviderID == "" {
		o.ProviderID = "anthropic"
	}
	if o.Created == 0 {
		o.Created = o.Updated - 100
	}
	if o.Messages == nil {
		o.Messages = []map[string]any{}
	}
	info := map[string]any{
		"id":        o.SessionID,
		"parentID":  o.ParentID,
		"projectID": o.ProjectID,
		"agent":     o.Agent,
		"outcome":   o.Outcome,
		"title":     o.Title,
		"subpath":   o.Subpath,
		"model":     map[string]any{"id": o.ModelID, "providerID": o.ProviderID},
		"cost":      o.Cost,
		"tokens": map[string]any{
			"input":     o.TokensIn,
			"output":    o.TokensOut,
			"reasoning": o.TokReason,
			"cache":     map[string]any{"read": o.TokCacheR, "write": o.TokCacheW},
		},
		"time":     map[string]any{"created": o.Created, "updated": o.Updated},
		"location": map[string]any{"directory": o.Directory},
	}
	raw, err := json.Marshal(map[string]any{"info": info, "messages": o.Messages})
	if err != nil {
		t.Fatalf("marshal doc: %v", err)
	}
	return raw
}

func userMsg(id, text string, created int64) map[string]any {
	return map[string]any{"id": id, "type": "user", "text": text, "time": map[string]any{"created": created}}
}

func assistantMsg(id string, created int64, content ...map[string]any) map[string]any {
	items := make([]any, len(content))
	for i, c := range content {
		items[i] = c
	}
	return map[string]any{
		"id":      id,
		"type":    "assistant",
		"time":    map[string]any{"created": created},
		"agent":   "build",
		"modelID": "claude-sonnet",
		"cost":    0.1,
		"tokens":  map[string]any{"input": 1, "output": 2},
		"content": items,
	}
}

func textPart(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

func toolPart(name, status string, input map[string]any, truncated bool) map[string]any {
	state := map[string]any{"status": status, "input": input}
	if truncated {
		state["metadata"] = map[string]any{"truncated": true}
	}
	return map[string]any{"type": "tool", "name": name, "state": state}
}

func hashOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func makeRecord(o docOptions, raw []byte) archive.Record {
	return archive.Record{
		Hash:           hashOf(raw),
		SessionID:      o.SessionID,
		MachineID:      "m1",
		Hostname:       "host1",
		ProjectID:      o.ProjectID,
		Directory:      o.Directory,
		SessionUpdated: o.Updated,
		ExportedAt:     o.Updated + 1000,
		Source:         "pull",
		AgentVersion:   "v0.0.1",
	}
}

func openTestIndex(t *testing.T) *Index {
	t.Helper()
	ix, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { ix.Close() })
	return ix
}

func applyDoc(t *testing.T, ix *Index, machineID string, o docOptions) (archive.Record, []byte) {
	t.Helper()
	raw := docRaw(t, o)
	rec := makeRecord(o, raw)
	rec.MachineID = machineID
	if err := ix.Apply(rec, raw); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	return rec, raw
}

func countRows(t *testing.T, ix *Index, table string) int {
	t.Helper()
	var n int
	if err := ix.Database().QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func TestApplyAndList(t *testing.T) {
	ix := openTestIndex(t)

	alpha := docOptions{
		SessionID: "ses_a", ProjectID: "p1", Directory: "/work/p1", Title: "Alpha",
		Subpath: "web", ParentID: "ses_parent", Agent: "build", Outcome: "succeeded",
		ModelID: "claude-sonnet", ProviderID: "anthropic",
		Cost: 1.5, TokensIn: 10, TokensOut: 20, TokReason: 3, TokCacheR: 4, TokCacheW: 5,
		Created: 100, Updated: 200,
		Messages: []map[string]any{
			userMsg("msg_1", "hello world", 110),
			assistantMsg("msg_2", 120, textPart("answer text"), toolPart("websearch", "completed", map[string]any{"query": "q"}, true)),
		},
	}
	alphaRec, _ := applyDoc(t, ix, "m1", alpha)

	beta := docOptions{
		SessionID: "ses_b", ProjectID: "p2", Directory: "/work/p2", Title: "Beta",
		Cost: 0.25, TokensIn: 1, TokensOut: 2, Created: 150, Updated: 300,
		Messages: []map[string]any{userMsg("msg_1", "beta question", 160)},
	}
	betaRec, _ := applyDoc(t, ix, "m2", beta)

	all, err := ix.ListSessions(SessionFilter{})
	if err != nil {
		t.Fatalf("ListSessions() error = %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("len(ListSessions) = %d, want 2", len(all))
	}
	if all[0].SessionID != "ses_b" || all[1].SessionID != "ses_a" {
		t.Errorf("order = %s, %s; want ses_b, ses_a (newest first)", all[0].SessionID, all[1].SessionID)
	}

	byMachine, err := ix.ListSessions(SessionFilter{MachineID: "m1"})
	if err != nil {
		t.Fatalf("ListSessions(machine) error = %v", err)
	}
	if len(byMachine) != 1 || byMachine[0].SessionID != "ses_a" {
		t.Fatalf("ListSessions(machine) = %+v, want ses_a only", byMachine)
	}
	s := byMachine[0]
	if s.MachineID != "m1" || s.SessionID != "ses_a" || s.ProjectID != "p1" ||
		s.Directory != "/work/p1" || s.Subpath != "web" || s.Title != "Alpha" ||
		s.ParentID != "ses_parent" || s.Agent != "build" || s.ModelID != "claude-sonnet" ||
		s.ModelProvider != "anthropic" || s.Outcome != "succeeded" || s.LatestHash != alphaRec.Hash {
		t.Errorf("summary fields = %+v", s)
	}
	if s.Cost != 1.5 || s.TokensInput != 10 || s.TokensOutput != 20 || s.TokensReasoning != 3 ||
		s.TokensCacheRead != 4 || s.TokensCacheWrite != 5 {
		t.Errorf("summary cost/tokens = %+v", s)
	}
	if s.TimeCreated != 100 || s.TimeUpdated != 200 {
		t.Errorf("summary times = %d/%d, want 100/200", s.TimeCreated, s.TimeUpdated)
	}
	if s.MessageCount != 2 || s.PartCount != 3 {
		t.Errorf("summary counts = %d messages / %d parts, want 2/3", s.MessageCount, s.PartCount)
	}

	byProject, err := ix.ListSessions(SessionFilter{ProjectID: "p2"})
	if err != nil {
		t.Fatalf("ListSessions(project) error = %v", err)
	}
	if len(byProject) != 1 || byProject[0].SessionID != "ses_b" || byProject[0].MachineID != "m2" {
		t.Fatalf("ListSessions(project) = %+v, want ses_b from m2", byProject)
	}

	limited, err := ix.ListSessions(SessionFilter{Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("ListSessions(limit) error = %v", err)
	}
	if len(limited) != 1 || limited[0].SessionID != "ses_a" {
		t.Errorf("ListSessions(limit=1, offset=1) = %+v, want ses_a", limited)
	}

	updated, hash, ok, err := ix.Latest("m1", "ses_a")
	if err != nil {
		t.Fatalf("Latest() error = %v", err)
	}
	if !ok || updated != 200 || hash != alphaRec.Hash {
		t.Errorf("Latest() = %d, %s, %v; want 200, %s, true", updated, hash, ok, alphaRec.Hash)
	}
	if _, _, ok, err := ix.Latest("m1", "missing"); err != nil || ok {
		t.Errorf("Latest(missing) = %v, %v; want false, nil", ok, err)
	}

	rawHash, ok, err := ix.SessionRawMeta("m2", "ses_b")
	if err != nil {
		t.Fatalf("SessionRawMeta() error = %v", err)
	}
	if !ok || rawHash != betaRec.Hash {
		t.Errorf("SessionRawMeta() = %s, %v; want %s, true", rawHash, ok, betaRec.Hash)
	}
	if _, ok, err := ix.SessionRawMeta("m2", "missing"); err != nil || ok {
		t.Errorf("SessionRawMeta(missing) = %v, %v; want false, nil", ok, err)
	}

	// JSON tags are snake_case for API/MCP consumers.
	blob, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	for _, key := range []string{`"machine_id"`, `"session_id"`, `"latest_hash"`, `"tokens_input"`, `"time_updated"`, `"message_count"`} {
		if !strings.Contains(string(blob), key) {
			t.Errorf("summary JSON %s missing key %s", blob, key)
		}
	}
}

func TestLookupSessionAcrossMachines(t *testing.T) {
	ix := openTestIndex(t)
	applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_shared", ProjectID: "p1", Title: "On m1", Updated: 200,
		Messages: []map[string]any{userMsg("msg_1", "m1 body", 201)},
	})
	applyDoc(t, ix, "m2", docOptions{
		SessionID: "ses_shared", ProjectID: "p2", Title: "On m2", Updated: 300,
		Messages: []map[string]any{userMsg("msg_1", "m2 body", 301)},
	})
	applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_unique", ProjectID: "p1", Title: "Unique", Updated: 400,
		Messages: []map[string]any{userMsg("msg_1", "unique body", 401)},
	})

	all, err := ix.LookupSession("ses_shared", "")
	if err != nil {
		t.Fatalf("LookupSession(shared, all) error = %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("LookupSession(shared, all) len = %d, want 2", len(all))
	}
	if all[0].MachineID != "m1" || all[0].Title != "On m1" || all[1].MachineID != "m2" || all[1].Title != "On m2" {
		t.Errorf("LookupSession(shared, all) = %+v", all)
	}

	one, err := ix.LookupSession("ses_shared", "m2")
	if err != nil {
		t.Fatalf("LookupSession(shared, m2) error = %v", err)
	}
	if len(one) != 1 || one[0].MachineID != "m2" || one[0].SessionID != "ses_shared" || one[0].Title != "On m2" {
		t.Errorf("LookupSession(shared, m2) = %+v", one)
	}

	unique, err := ix.LookupSession("ses_unique", "m1")
	if err != nil {
		t.Fatalf("LookupSession(unique, m1) error = %v", err)
	}
	if len(unique) != 1 || unique[0].SessionID != "ses_unique" {
		t.Errorf("LookupSession(unique, m1) = %+v", unique)
	}

	none, err := ix.LookupSession("ses_missing", "")
	if err != nil {
		t.Fatalf("LookupSession(missing) error = %v", err)
	}
	if len(none) != 0 {
		t.Errorf("LookupSession(missing) = %+v, want none", none)
	}
	none, err = ix.LookupSession("ses_shared", "m3")
	if err != nil {
		t.Fatalf("LookupSession(shared, m3) error = %v", err)
	}
	if len(none) != 0 {
		t.Errorf("LookupSession(shared, m3) = %+v, want none", none)
	}
}

func TestApplyNewerVersionReplacesAndOlderIgnored(t *testing.T) {
	ix := openTestIndex(t)

	v2 := docOptions{
		SessionID: "ses_1", ProjectID: "p1", Title: "Version two", Updated: 200,
		Messages: []map[string]any{userMsg("msg_1", "new beta text", 210)},
	}
	rec2, _ := applyDoc(t, ix, "m1", v2)

	v1 := docOptions{
		SessionID: "ses_1", ProjectID: "p1", Title: "Version one", Updated: 100,
		Messages: []map[string]any{userMsg("msg_old", "alpha stale text", 110)},
	}
	applyDoc(t, ix, "m1", v1)

	updated, hash, ok, err := ix.Latest("m1", "ses_1")
	if err != nil {
		t.Fatalf("Latest() error = %v", err)
	}
	if !ok || updated != 200 || hash != rec2.Hash {
		t.Fatalf("Latest() = %d, %s, %v; want 200, %s, true", updated, hash, ok, rec2.Hash)
	}

	if n := countRows(t, ix, "session_versions"); n != 2 {
		t.Errorf("session_versions rows = %d, want 2", n)
	}

	rows, err := ix.Database().Query(`SELECT text FROM messages WHERE machine_id = ? AND session_id = ?`, "m1", "ses_1")
	if err != nil {
		t.Fatalf("query messages: %v", err)
	}
	defer rows.Close()
	var texts []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatalf("scan message: %v", err)
		}
		texts = append(texts, text)
	}
	if len(texts) != 1 || texts[0] != "new beta text" {
		t.Errorf("messages = %v, want only [new beta text]", texts)
	}

	hits, err := ix.SearchMessages("beta", SessionFilter{})
	if err != nil {
		t.Fatalf("SearchMessages(beta) error = %v", err)
	}
	if len(hits) != 1 || hits[0].MessageID != "msg_1" {
		t.Errorf("SearchMessages(beta) = %+v, want msg_1", hits)
	}
	hits, err = ix.SearchMessages("alpha", SessionFilter{})
	if err != nil {
		t.Fatalf("SearchMessages(alpha) error = %v", err)
	}
	if len(hits) != 0 {
		t.Errorf("SearchMessages(alpha) = %+v, want no stale hits", hits)
	}

	// The newer version also appears in session_versions and objects.
	if n := countRows(t, ix, "objects"); n != 2 {
		t.Errorf("objects rows = %d, want 2", n)
	}
}

func TestSearchChineseShortAndLong(t *testing.T) {
	ix := openTestIndex(t)
	o := docOptions{
		SessionID: "ses_cn", ProjectID: "p1", Title: "登录会话", Updated: 200,
		Messages: []map[string]any{
			userMsg("msg_1", "登录失败排查", 110),
			userMsg("msg_2", `say "hello" world`, 120),
		},
	}
	applyDoc(t, ix, "m1", o)

	short, err := ix.SearchMessages("登录", SessionFilter{})
	if err != nil {
		t.Fatalf("SearchMessages(short) error = %v", err)
	}
	if len(short) != 1 || short[0].MessageID != "msg_1" || short[0].SessionTitle != "登录会话" ||
		short[0].MachineID != "m1" || short[0].SessionID != "ses_cn" || short[0].Type != "user" ||
		short[0].Text != "登录失败排查" || short[0].TimeCreated != 110 {
		t.Fatalf("short search = %+v, want msg_1 hit with joined title", short)
	}

	long, err := ix.SearchMessages("登录失败", SessionFilter{})
	if err != nil {
		t.Fatalf("SearchMessages(long) error = %v", err)
	}
	if len(long) != 1 || long[0].MessageID != "msg_1" {
		t.Fatalf("long search = %+v, want msg_1 hit", long)
	}

	none, err := ix.SearchMessages("不存在的词", SessionFilter{})
	if err != nil {
		t.Fatalf("SearchMessages(none) error = %v", err)
	}
	if len(none) != 0 {
		t.Errorf("missing search = %+v, want no hits", none)
	}

	quoted, err := ix.SearchMessages(`"hello"`, SessionFilter{})
	if err != nil {
		t.Fatalf("SearchMessages(quoted) error = %v", err)
	}
	if len(quoted) != 1 || quoted[0].MessageID != "msg_2" {
		t.Errorf("quoted search = %+v, want msg_2 hit", quoted)
	}

	filtered, err := ix.SearchMessages("登录", SessionFilter{MachineID: "other"})
	if err != nil {
		t.Fatalf("SearchMessages(filtered) error = %v", err)
	}
	if len(filtered) != 0 {
		t.Errorf("filtered short search = %+v, want no hits", filtered)
	}
	filtered, err = ix.SearchMessages("登录失败", SessionFilter{MachineID: "other"})
	if err != nil {
		t.Fatalf("SearchMessages(filtered long) error = %v", err)
	}
	if len(filtered) != 0 {
		t.Errorf("filtered long search = %+v, want no hits", filtered)
	}
}

func TestUnknownMessageTypeNoPanic(t *testing.T) {
	ix := openTestIndex(t)
	o := docOptions{
		SessionID: "ses_u", ProjectID: "p1", Updated: 200,
		Messages: []map[string]any{
			{"id": "msg_m", "type": "mystery", "time": map[string]any{"created": 500}},
		},
	}
	applyDoc(t, ix, "m1", o)

	var msgType, text string
	err := ix.Database().QueryRow(`SELECT type, text FROM messages WHERE machine_id = ? AND session_id = ? AND message_id = ?`,
		"m1", "ses_u", "msg_m").Scan(&msgType, &text)
	if err != nil {
		t.Fatalf("query mystery message: %v", err)
	}
	if msgType != "mystery" || text != "" {
		t.Errorf("mystery message = %q / %q, want mystery / empty", msgType, text)
	}
}

func TestStatsGroupBy(t *testing.T) {
	ix := openTestIndex(t)
	applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_a", ProjectID: "p1", ModelID: "claude", Updated: 100,
		Cost: 1.5, TokensIn: 10, TokensOut: 20, TokReason: 3, TokCacheR: 4, TokCacheW: 5,
		Messages: []map[string]any{userMsg("msg_1", "a", 101), userMsg("msg_2", "b", 102)},
	})
	applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_b", ProjectID: "p1", ModelID: "gpt", Updated: 200,
		Cost: 2.5, TokensIn: 10, TokensOut: 10,
		Messages: []map[string]any{userMsg("msg_1", "c", 201)},
	})
	applyDoc(t, ix, "m2", docOptions{
		SessionID: "ses_c", ProjectID: "p2", ModelID: "claude", Updated: 300,
		Cost: 4, TokensIn: 100, TokensOut: 200, TokReason: 30, TokCacheR: 40, TokCacheW: 50,
		Messages: []map[string]any{userMsg("msg_1", "d", 201), userMsg("msg_2", "e", 202), userMsg("msg_3", "f", 203)},
	})

	byMachine, err := ix.Stats(0, 0, "machine")
	if err != nil {
		t.Fatalf("Stats(machine) error = %v", err)
	}
	if len(byMachine) != 2 {
		t.Fatalf("Stats(machine) = %+v, want 2 rows", byMachine)
	}
	m1 := byMachine[0]
	if m1.Key != "m1" || m1.Sessions != 2 || m1.Messages != 3 || m1.Cost != 4.0 ||
		m1.TokensInput != 20 || m1.TokensOutput != 30 || m1.TokensReasoning != 3 ||
		m1.TokensCacheRead != 4 || m1.TokensCacheWrite != 5 {
		t.Errorf("machine m1 stats = %+v", m1)
	}
	m2 := byMachine[1]
	if m2.Key != "m2" || m2.Sessions != 1 || m2.Messages != 3 || m2.Cost != 4.0 ||
		m2.TokensInput != 100 || m2.TokensOutput != 200 || m2.TokensReasoning != 30 ||
		m2.TokensCacheRead != 40 || m2.TokensCacheWrite != 50 {
		t.Errorf("machine m2 stats = %+v", m2)
	}

	byProject, err := ix.Stats(0, 0, "project")
	if err != nil {
		t.Fatalf("Stats(project) error = %v", err)
	}
	if len(byProject) != 2 || byProject[0].Key != "p1" || byProject[0].Sessions != 2 ||
		byProject[0].Cost != 4.0 || byProject[0].Messages != 3 {
		t.Errorf("project stats = %+v", byProject)
	}

	byModel, err := ix.Stats(0, 0, "model")
	if err != nil {
		t.Fatalf("Stats(model) error = %v", err)
	}
	if len(byModel) != 2 {
		t.Fatalf("Stats(model) = %+v, want 2 rows", byModel)
	}
	if byModel[0].Key != "claude" || byModel[0].Sessions != 2 || byModel[0].Cost != 5.5 ||
		byModel[0].TokensInput != 110 || byModel[0].TokensOutput != 220 ||
		byModel[0].TokensReasoning != 33 || byModel[0].Messages != 5 {
		t.Errorf("model claude stats = %+v", byModel[0])
	}
	if byModel[1].Key != "gpt" || byModel[1].Sessions != 1 || byModel[1].Cost != 2.5 {
		t.Errorf("model gpt stats = %+v", byModel[1])
	}

	filtered, err := ix.Stats(150, 250, "machine")
	if err != nil {
		t.Fatalf("Stats(from,to) error = %v", err)
	}
	if len(filtered) != 1 || filtered[0].Key != "m1" || filtered[0].Sessions != 1 {
		t.Errorf("Stats(from=150,to=250) = %+v, want only m1/ses_b", filtered)
	}

	if _, err := ix.Stats(0, 0, "directory"); err == nil {
		t.Error("Stats(invalid groupBy) succeeded, want error")
	}
}

func TestResetAndReapply(t *testing.T) {
	ix := openTestIndex(t)

	applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_r", ProjectID: "p1", Updated: 200,
		Messages: []map[string]any{
			userMsg("msg_1", "before reset text", 110),
			assistantMsg("msg_2", 120, toolPart("shell", "completed", map[string]any{"cmd": "ls"}, false)),
		},
	})

	if err := ix.Reset(); err != nil {
		t.Fatalf("Reset() error = %v", err)
	}
	for _, table := range []string{"objects", "session_versions", "sessions", "messages", "messages_fts", "tool_calls"} {
		if n := countRows(t, ix, table); n != 0 {
			t.Errorf("%s rows after Reset = %d, want 0", table, n)
		}
	}
	if hits, err := ix.SearchMessages("reset", SessionFilter{}); err != nil || len(hits) != 0 {
		t.Errorf("SearchMessages after Reset = %+v, %v; want no hits", hits, err)
	}

	rec, _ := applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_r", ProjectID: "p1", Updated: 200,
		Messages: []map[string]any{userMsg("msg_1", "after reset text", 110)},
	})
	updated, hash, ok, err := ix.Latest("m1", "ses_r")
	if err != nil || !ok || updated != 200 || hash != rec.Hash {
		t.Errorf("Latest() after reapply = %d, %s, %v, %v", updated, hash, ok, err)
	}
	hits, err := ix.SearchMessages("after reset", SessionFilter{})
	if err != nil || len(hits) != 1 {
		t.Errorf("SearchMessages after reapply = %+v, %v; want 1 hit", hits, err)
	}

	// Reset on an already empty index is a no-op.
	if err := ix.Reset(); err != nil {
		t.Fatalf("second Reset() error = %v", err)
	}
}

func TestApplyInvalidRawLeavesIndexUnchanged(t *testing.T) {
	ix := openTestIndex(t)
	raw := []byte(`{"info":{"id":"ses_bad"}}`)
	rec := archive.Record{
		Hash: hashOf(raw), SessionID: "ses_bad", MachineID: "m1",
		SessionUpdated: 100, ExportedAt: 200, Source: "pull",
	}
	if err := ix.Apply(rec, raw); err == nil {
		t.Fatal("Apply(invalid raw) succeeded, want error")
	}
	for _, table := range []string{"objects", "session_versions", "sessions", "messages", "tool_calls"} {
		if n := countRows(t, ix, table); n != 0 {
			t.Errorf("%s rows after failed Apply = %d, want 0", table, n)
		}
	}
}

func TestSearchSnippetBoundedAndTrimsQuery(t *testing.T) {
	ix := openTestIndex(t)
	longPrefix := strings.Repeat("prefix-", 100)
	longSuffix := strings.Repeat("suffix-", 100)
	needle := "needle登录失败"
	largeText := longPrefix + needle + longSuffix
	applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_large", ProjectID: "p1", Title: "large", Updated: 200,
		Messages: []map[string]any{
			userMsg("msg_long", largeText, 110),
			userMsg("msg_short", "登录失败排查", 120),
		},
	})

	// Trimmed two-rune Chinese query uses LIKE and returns a short matching hit.
	short, err := ix.SearchMessages("  登录  ", SessionFilter{})
	if err != nil {
		t.Fatalf("SearchMessages(trimmed short) error = %v", err)
	}
	foundShort := false
	for _, h := range short {
		if h.MessageID == "msg_short" && h.Text == "登录失败排查" {
			foundShort = true
		}
		if h.MessageID == "msg_long" && len([]rune(h.Text)) > snippetRunes+6 {
			t.Errorf("long hit on short query snippet not bounded: %d runes", len([]rune(h.Text)))
		}
	}
	if !foundShort {
		t.Fatalf("trimmed short search = %+v, want msg_short with unchanged short text", short)
	}

	// Long query uses FTS and the returned text is bounded around the match.
	long, err := ix.SearchMessages(strings.TrimSpace(needle), SessionFilter{})
	if err != nil {
		t.Fatalf("SearchMessages(long snippet) error = %v", err)
	}
	if len(long) != 1 || long[0].MessageID != "msg_long" {
		t.Fatalf("long search = %+v, want msg_long", long)
	}
	snippet := long[0].Text
	if got := len([]rune(snippet)); got > snippetRunes+6 {
		t.Errorf("snippet length = %d runes, want <= %d", got, snippetRunes+6)
	}
	if !strings.Contains(snippet, needle) {
		t.Errorf("snippet = %q, want it to contain %q", snippet, needle)
	}
	if !strings.HasPrefix(snippet, "...") || !strings.HasSuffix(snippet, "...") {
		t.Errorf("snippet = %q, want ellipses on both sides", snippet)
	}
	if len([]rune(largeText)) == len([]rune(snippet)) {
		t.Error("snippet was not shortened")
	}
}

func TestSearchAndListEscapeLikeWildcards(t *testing.T) {
	ix := openTestIndex(t)
	applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_wild", ProjectID: "p1", Title: "100% done_now", Updated: 200,
		Messages: []map[string]any{
			userMsg("msg_pct", "value is 50% off", 110),
			userMsg("msg_plain", "value is 50 off", 120),
			userMsg("msg_us", "snake_case_name", 130),
			userMsg("msg_dash", "snakeXcaseXname", 140),
		},
	})

	hits, err := ix.SearchMessages("%", SessionFilter{})
	if err != nil {
		t.Fatalf("SearchMessages(%%): %v", err)
	}
	if len(hits) != 1 || hits[0].MessageID != "msg_pct" {
		t.Errorf("SearchMessages(%%) = %+v, want literal percent hit only", hits)
	}

	hits, err = ix.SearchMessages("_", SessionFilter{})
	if err != nil {
		t.Fatalf("SearchMessages(_): %v", err)
	}
	foundUS := false
	for _, h := range hits {
		if h.MessageID == "msg_dash" {
			t.Errorf("SearchMessages(_) matched msg_dash; underscore was treated as wildcard")
		}
		if h.MessageID == "msg_us" {
			foundUS = true
		}
	}
	if !foundUS {
		t.Errorf("SearchMessages(_) = %+v, want msg_us", hits)
	}

	sessions, err := ix.ListSessions(SessionFilter{Query: "100%"})
	if err != nil {
		t.Fatalf("ListSessions(100%%): %v", err)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "ses_wild" {
		t.Errorf("ListSessions(100%%) = %+v, want ses_wild", sessions)
	}
	sessions, err = ix.ListSessions(SessionFilter{Query: "100x"})
	if err != nil {
		t.Fatalf("ListSessions(100x): %v", err)
	}
	if len(sessions) != 0 {
		t.Errorf("ListSessions(100x) = %+v, want none (no wildcard match)", sessions)
	}
}

func TestSessionUpdates(t *testing.T) {
	ix := openTestIndex(t)
	applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_a", ProjectID: "p1", Updated: 111,
		Messages: []map[string]any{userMsg("msg_1", "a", 1)},
	})
	applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_b", ProjectID: "p1", Updated: 222,
		Messages: []map[string]any{userMsg("msg_1", "b", 2)},
	})
	applyDoc(t, ix, "m2", docOptions{
		SessionID: "ses_c", ProjectID: "p1", Updated: 333,
		Messages: []map[string]any{userMsg("msg_1", "c", 3)},
	})

	updates, err := ix.SessionUpdates("m1")
	if err != nil {
		t.Fatalf("SessionUpdates(m1) error = %v", err)
	}
	if len(updates) != 2 || updates[0] != (SessionUpdate{SessionID: "ses_a", SessionUpdated: 111}) ||
		updates[1] != (SessionUpdate{SessionID: "ses_b", SessionUpdated: 222}) {
		t.Errorf("SessionUpdates(m1) = %+v", updates)
	}
	empty, err := ix.SessionUpdates("missing")
	if err != nil || len(empty) != 0 {
		t.Errorf("SessionUpdates(missing) = %+v, %v; want empty", empty, err)
	}
}

func TestApplyDeletionAndReingest(t *testing.T) {
	ix := openTestIndex(t)
	o := docOptions{
		SessionID: "ses_del", ProjectID: "p1", Title: "Delete Me", Updated: 2000,
		Messages: []map[string]any{
			userMsg("m1", "unique deletion search body", 1900),
			assistantMsg("m2", 1950, toolPart("shell", "completed", map[string]any{"cmd": "ls"}, false)),
		},
	}
	rec, raw := applyDoc(t, ix, "m1", o)

	if hits, err := ix.SearchMessages("unique deletion search", SessionFilter{}); err != nil || len(hits) != 1 {
		t.Fatalf("SearchMessages before deletion = %+v, %v; want 1 hit", hits, err)
	}
	if _, _, ok, err := ix.Latest("m1", "ses_del"); err != nil || !ok {
		t.Fatalf("Latest before deletion = (ok=%v, err=%v), want true", ok, err)
	}

	deleteRec := archive.Record{MachineID: "m1", SessionID: "ses_del", SessionUpdated: 9000, Source: "delete"}
	if err := ix.ApplyDeletion(deleteRec); err != nil {
		t.Fatalf("ApplyDeletion() error = %v", err)
	}
	if _, _, ok, err := ix.Latest("m1", "ses_del"); err != nil || ok {
		t.Errorf("Latest after deletion = (ok=%v, err=%v), want false", ok, err)
	}
	if sessions, err := ix.ListSessions(SessionFilter{}); err != nil || len(sessions) != 0 {
		t.Errorf("ListSessions after deletion = %+v, %v; want none", sessions, err)
	}
	if hits, err := ix.SearchMessages("unique deletion search", SessionFilter{}); err != nil || len(hits) != 0 {
		t.Errorf("SearchMessages after deletion = %+v, %v; want none", hits, err)
	}
	// Short-query LIKE path also sees no deleted rows.
	if hits, err := ix.SearchMessages("ls", SessionFilter{}); err != nil || len(hits) != 0 {
		t.Errorf("short SearchMessages after deletion = %+v, %v; want none", hits, err)
	}
	if stats, err := ix.Stats(0, 0, "machine"); err != nil || len(stats) != 0 {
		t.Errorf("Stats after deletion = %+v, %v; want none", stats, err)
	}
	if got := countRows(t, ix, "sessions"); got != 0 {
		t.Errorf("sessions rows after deletion = %d, want 0", got)
	}
	if got := countRows(t, ix, "messages"); got != 0 {
		t.Errorf("messages rows after deletion = %d, want 0", got)
	}
	if got := countRows(t, ix, "tool_calls"); got != 0 {
		t.Errorf("tool_calls rows after deletion = %d, want 0", got)
	}
	if got := countRows(t, ix, "session_versions"); got != 1 {
		t.Errorf("session_versions rows after deletion = %d, want history retained", got)
	}
	if got := countRows(t, ix, "objects"); got != 1 {
		t.Errorf("objects rows after deletion = %d, want retained", got)
	}
	if got := countRows(t, ix, "deletions"); got != 1 {
		t.Errorf("deletions rows = %d, want 1", got)
	}
	// Repeated deletion is harmless.
	if err := ix.ApplyDeletion(deleteRec); err != nil {
		t.Fatalf("second ApplyDeletion() error = %v", err)
	}

	// Re-ingesting restores the live row and clears the tombstone.
	if err := ix.Apply(rec, raw); err != nil {
		t.Fatalf("Apply() after deletion error = %v", err)
	}
	if _, _, ok, err := ix.Latest("m1", "ses_del"); err != nil || !ok {
		t.Errorf("Latest after re-ingest = (ok=%v, err=%v), want true", ok, err)
	}
	if sessions, err := ix.ListSessions(SessionFilter{}); err != nil || len(sessions) != 1 || sessions[0].SessionID != "ses_del" {
		t.Errorf("ListSessions after re-ingest = %+v, %v; want ses_del", sessions, err)
	}
	if hits, err := ix.SearchMessages("unique deletion search", SessionFilter{}); err != nil || len(hits) != 1 {
		t.Errorf("SearchMessages after re-ingest = %+v, %v; want 1 hit", hits, err)
	}
	if got := countRows(t, ix, "deletions"); got != 0 {
		t.Errorf("deletions rows after re-ingest = %d, want 0", got)
	}
}

func TestApplyManifestRecordDispatchesDeletion(t *testing.T) {
	ix := openTestIndex(t)
	applyDoc(t, ix, "m1", docOptions{SessionID: "ses_dispatch", ProjectID: "p", Title: "dispatch", Updated: 1000})
	if err := ix.ApplyManifestRecord(archive.Record{MachineID: "m1", SessionID: "ses_dispatch", SessionUpdated: 2000, Source: "delete"}, nil); err != nil {
		t.Fatalf("ApplyManifestRecord(delete) error = %v", err)
	}
	if _, _, ok, err := ix.Latest("m1", "ses_dispatch"); err != nil || ok {
		t.Errorf("Latest after manifest delete = (ok=%v, err=%v), want false", ok, err)
	}
}

func TestSessionIDsAndCountSessions(t *testing.T) {
	ix := openTestIndex(t)
	applyDoc(t, ix, "m1", docOptions{SessionID: "ses_b", ProjectID: "p", Title: "b", Updated: 2000})
	applyDoc(t, ix, "m1", docOptions{SessionID: "ses_a", ProjectID: "p", Title: "a", Updated: 1000})
	applyDoc(t, ix, "m2", docOptions{SessionID: "ses_c", ProjectID: "p", Title: "c", Updated: 3000})
	ids, err := ix.SessionIDs("m1")
	if err != nil {
		t.Fatalf("SessionIDs() error = %v", err)
	}
	if len(ids) != 2 || ids[0] != "ses_a" || ids[1] != "ses_b" {
		t.Errorf("SessionIDs(m1) = %v, want [ses_a ses_b]", ids)
	}
	if n, err := ix.CountSessions(""); err != nil || n != 3 {
		t.Errorf("CountSessions() = (%d, %v), want 3", n, err)
	}
	if n, err := ix.CountSessions("m1"); err != nil || n != 2 {
		t.Errorf("CountSessions(m1) = (%d, %v), want 2", n, err)
	}
}

func TestApplyMergeMovesDedupesAndKeepsFTS(t *testing.T) {
	ix := openTestIndex(t)

	// Distinct live data across machines.
	applyDoc(t, ix, "target", docOptions{
		SessionID: "ses_target_only", ProjectID: "p", Title: "target only", Updated: 1000,
		Messages: []map[string]any{userMsg("m1", "target only body", 900)},
	})
	applyDoc(t, ix, "source", docOptions{
		SessionID: "ses_move", ProjectID: "p", Title: "moved session", Updated: 2000,
		Messages: []map[string]any{
			userMsg("m1", "moved search needle", 1900),
			assistantMsg("m2", 1950, toolPart("shell", "completed", map[string]any{"cmd": "pwd"}, false)),
		},
	})
	// Duplicate session: target newer.
	applyDoc(t, ix, "target", docOptions{
		SessionID: "ses_dup_target_newer", ProjectID: "p", Title: "target newer", Updated: 5000,
		Messages: []map[string]any{userMsg("m1", "target newer body", 4900)},
	})
	applyDoc(t, ix, "source", docOptions{
		SessionID: "ses_dup_target_newer", ProjectID: "p", Title: "source older", Updated: 3000,
		Messages: []map[string]any{userMsg("m1", "source older body", 2900)},
	})
	// Duplicate session: source newer.
	applyDoc(t, ix, "target", docOptions{
		SessionID: "ses_dup_source_newer", ProjectID: "p", Title: "target older", Updated: 3000,
		Messages: []map[string]any{userMsg("m1", "target older body", 2900)},
	})
	applyDoc(t, ix, "source", docOptions{
		SessionID: "ses_dup_source_newer", ProjectID: "p", Title: "source newer", Updated: 6000,
		Messages: []map[string]any{userMsg("m1", "source newer needle", 5900)},
	})
	// Duplicate session: tie keeps target.
	applyDoc(t, ix, "target", docOptions{
		SessionID: "ses_dup_tie", ProjectID: "p", Title: "target tie", Updated: 4000,
		Messages: []map[string]any{userMsg("m1", "target tie body", 3900)},
	})
	applyDoc(t, ix, "source", docOptions{
		SessionID: "ses_dup_tie", ProjectID: "p", Title: "source tie", Updated: 4000,
		Messages: []map[string]any{userMsg("m1", "source tie body", 3900)},
	})
	// Same content hash ingested on both machines: session_versions must dedupe.
	sharedOpts := docOptions{SessionID: "ses_shared", ProjectID: "p", Title: "shared", Updated: 2500}
	sharedRaw := docRaw(t, sharedOpts)
	sharedRec := makeRecord(sharedOpts, sharedRaw)
	sharedRec.MachineID = "source"
	if err := ix.Apply(sharedRec, sharedRaw); err != nil {
		t.Fatalf("Apply(shared source): %v", err)
	}
	sharedTargetRec := sharedRec
	sharedTargetRec.MachineID = "target"
	if err := ix.Apply(sharedTargetRec, sharedRaw); err != nil {
		t.Fatalf("Apply(shared target): %v", err)
	}

	objectsBefore := countRows(t, ix, "objects")
	if err := ix.ApplyMerge("source", "target"); err != nil {
		t.Fatalf("ApplyMerge() error = %v", err)
	}
	if objectsBefore != countRows(t, ix, "objects") {
		t.Error("objects rows changed during machine merge")
	}

	if got := countRows(t, ix, "sessions"); got != 6 {
		t.Errorf("sessions after merge = %d, want 6", got)
	}
	sourceSessions, err := ix.ListSessions(SessionFilter{MachineID: "source"})
	if err != nil || len(sourceSessions) != 0 {
		t.Errorf("source sessions after merge = %+v, %v; want none", sourceSessions, err)
	}
	targetSessions, err := ix.ListSessions(SessionFilter{MachineID: "target"})
	if err != nil || len(targetSessions) != 6 {
		t.Fatalf("target sessions after merge = %d, %v; want 6", len(targetSessions), err)
	}

	assertTitle := func(sessionID, wantTitle string) {
		t.Helper()
		matches, err := ix.LookupSession(sessionID, "")
		if err != nil {
			t.Fatalf("LookupSession(%s) error = %v", sessionID, err)
		}
		if len(matches) != 1 || matches[0].MachineID != "target" || matches[0].Title != wantTitle {
			t.Errorf("LookupSession(%s) = %+v, want single target session titled %q", sessionID, matches, wantTitle)
		}
	}
	assertTitle("ses_move", "moved session")
	assertTitle("ses_dup_target_newer", "target newer")
	assertTitle("ses_dup_source_newer", "source newer")
	assertTitle("ses_dup_tie", "target tie")
	assertTitle("ses_shared", "shared")

	if hits, err := ix.SearchMessages("moved search needle", SessionFilter{}); err != nil || len(hits) != 1 || hits[0].MachineID != "target" || hits[0].SessionID != "ses_move" {
		t.Errorf("search moved message = %+v, %v; want target ses_move", hits, err)
	}
	for _, query := range []string{"source older body", "target older body", "source tie body"} {
		if hits, err := ix.SearchMessages(query, SessionFilter{}); err != nil || len(hits) != 0 {
			t.Errorf("search %q after merge = %+v, %v; want none", query, hits, err)
		}
	}
	for _, query := range []string{"target newer body", "source newer needle", "target tie body"} {
		if hits, err := ix.SearchMessages(query, SessionFilter{}); err != nil || len(hits) != 1 {
			t.Errorf("search %q after merge = %+v, %v; want 1 hit", query, hits, err)
		}
	}

	var sourceMessages, sourceTools, sourceVersions, sourceVersionShared, targetVersionShared int
	check := func(query string, dest *int) {
		t.Helper()
		if err := ix.Database().QueryRow(query).Scan(dest); err != nil {
			t.Fatalf("query %q: %v", query, err)
		}
	}
	check(`SELECT COUNT(*) FROM messages WHERE machine_id = 'source'`, &sourceMessages)
	check(`SELECT COUNT(*) FROM tool_calls WHERE machine_id = 'source'`, &sourceTools)
	check(`SELECT COUNT(*) FROM session_versions WHERE machine_id = 'source'`, &sourceVersions)
	check(`SELECT COUNT(*) FROM session_versions WHERE machine_id = 'target' AND hash = '`+sharedRec.Hash+`'`, &targetVersionShared)
	check(`SELECT COUNT(*) FROM session_versions WHERE machine_id = 'source' AND hash = '`+sharedRec.Hash+`'`, &sourceVersionShared)
	if sourceMessages != 0 || sourceTools != 0 || sourceVersions != 0 || sourceVersionShared != 0 {
		t.Errorf("source rows remain after merge: messages=%d tools=%d versions=%d sharedVersions=%d",
			sourceMessages, sourceTools, sourceVersions, sourceVersionShared)
	}
	if targetVersionShared != 1 {
		t.Errorf("target shared version rows = %d, want 1", targetVersionShared)
	}
	var movedTools int
	check(`SELECT COUNT(*) FROM tool_calls WHERE machine_id = 'target' AND session_id = 'ses_move' AND tool_name = 'shell'`, &movedTools)
	if movedTools != 1 {
		t.Errorf("moved tool calls = %d, want 1", movedTools)
	}

	stats, err := ix.Stats(0, 0, "machine")
	if err != nil {
		t.Fatalf("Stats() error = %v", err)
	}
	if len(stats) != 1 || stats[0].Key != "target" || stats[0].Sessions != 6 {
		t.Errorf("Stats(machine) after merge = %+v, want target with 6 sessions", stats)
	}
	if err := ix.ApplyMerge("target", "target"); err == nil {
		t.Error("ApplyMerge(same) error = nil, want error")
	}
	if err := ix.ApplyMerge("", "target"); err == nil {
		t.Error("ApplyMerge(empty) error = nil, want error")
	}
}

func TestOpenRejectsEmptyPath(t *testing.T) {
	if _, err := Open("  "); err == nil {
		t.Error("Open(blank) succeeded, want error")
	}
}

func TestOpenPathWithSpecialCharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dir with space ? # and %percent")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir special dir: %v", err)
	}
	path := filepath.Join(dir, "index ?#.db")
	ix, err := Open(path)
	if err != nil {
		t.Fatalf("Open(path with ?/#/space) error = %v", err)
	}
	applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_special", ProjectID: "p", Updated: 200,
		Messages: []map[string]any{userMsg("m1", "special path body", 100)},
	})
	if n, err := ix.CountSessions(""); err != nil || n != 1 {
		t.Fatalf("CountSessions() = %d, %v; want 1", n, err)
	}
	if err := ix.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("index file not created at exact special path %s: %v", path, err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen special-path index error = %v", err)
	}
	defer reopened.Close()
	if n, err := reopened.CountSessions(""); err != nil || n != 1 {
		t.Errorf("CountSessions() after reopen = %d, %v; want 1", n, err)
	}
}

func TestApplyPartCountsFromFlatMessages(t *testing.T) {
	ix := openTestIndex(t)
	rec, _ := applyDoc(t, ix, "m1", docOptions{
		SessionID: "ses_parts", ProjectID: "p", Updated: 200,
		Messages: []map[string]any{
			userMsg("msg_u", "hello", 100),
			assistantMsg("msg_a", 110, textPart("one"), toolPart("shell", "completed", map[string]any{"cmd": "ls"}, false), textPart("two")),
			{"id": "msg_c", "type": "compaction", "summary": "compacted", "time": map[string]any{"created": 120}},
		},
	})
	_ = rec
	var partCount, messageCount int
	if err := ix.Database().QueryRow(`SELECT part_count, message_count FROM sessions WHERE machine_id = 'm1' AND session_id = 'ses_parts'`).Scan(&partCount, &messageCount); err != nil {
		t.Fatalf("query session counts: %v", err)
	}
	if messageCount != 3 || partCount != 5 {
		t.Errorf("message_count=%d part_count=%d, want 3 messages / 5 parts (1 + 3 + 1)", messageCount, partCount)
	}
	if err := ix.ApplyParsed(rec, []byte(`{}`), nil); err == nil {
		t.Error("ApplyParsed(nil doc) succeeded, want error")
	}
}

func TestSessionSourceOwnerProvenance(t *testing.T) {
	ix := openTestIndex(t)
	apply := func(sessionID string, updated int64, source, sourceID string) {
		t.Helper()
		raw := docRaw(t, docOptions{SessionID: sessionID, ProjectID: "p", Updated: updated})
		rec := makeRecord(docOptions{SessionID: sessionID, ProjectID: "p", Updated: updated}, raw)
		rec.MachineID = "m1"
		rec.Source = source
		rec.SourceID = sourceID
		if err := ix.Apply(rec, raw); err != nil {
			t.Fatalf("Apply(%s): %v", sessionID, err)
		}
	}
	apply("ses_pull_a", 1000, "pull", "target-a")
	apply("ses_pull_b", 2000, "pull", "target-b")
	apply("ses_push", 3000, "push", "")
	apply("ses_pull_no_id", 4000, "pull", "")

	owners, err := ix.SessionOwners("m1")
	if err != nil {
		t.Fatalf("SessionOwners(m1) error = %v", err)
	}
	want := map[string]string{
		"ses_pull_a":     "pull:target-a",
		"ses_pull_b":     "pull:target-b",
		"ses_push":       "push",
		"ses_pull_no_id": "push",
	}
	if len(owners) != len(want) {
		t.Fatalf("SessionOwners(m1) = %+v, want %d entries", owners, len(want))
	}
	for _, owner := range owners {
		if want[owner.SessionID] != owner.SourceOwner {
			t.Errorf("owner[%s] = %q, want %q", owner.SessionID, owner.SourceOwner, want[owner.SessionID])
		}
	}
}

func TestApplyMergePreservesKeptSessionOwner(t *testing.T) {
	ix := openTestIndex(t)
	apply := func(machineID, sessionID string, updated int64, source, sourceID string) {
		t.Helper()
		raw := docRaw(t, docOptions{SessionID: sessionID, ProjectID: "p", Updated: updated})
		rec := makeRecord(docOptions{SessionID: sessionID, ProjectID: "p", Updated: updated}, raw)
		rec.MachineID = machineID
		rec.Source = source
		rec.SourceID = sourceID
		if err := ix.Apply(rec, raw); err != nil {
			t.Fatalf("Apply(%s/%s): %v", machineID, sessionID, err)
		}
	}
	// Source is strictly newer: source owner survives on target.
	apply("target", "ses_source_wins", 1000, "push", "")
	apply("source", "ses_source_wins", 2000, "pull", "target-b")
	// Target is newer: target owner survives.
	apply("target", "ses_target_wins", 3000, "pull", "target-a")
	apply("source", "ses_target_wins", 2000, "pull", "target-b")
	// Distinct source session moves with its owner.
	apply("source", "ses_moved", 2500, "pull", "target-b")

	if err := ix.ApplyMerge("source", "target"); err != nil {
		t.Fatalf("ApplyMerge() error = %v", err)
	}
	owners, err := ix.SessionOwners("target")
	if err != nil {
		t.Fatalf("SessionOwners(target) error = %v", err)
	}
	want := map[string]string{
		"ses_source_wins": "pull:target-b",
		"ses_target_wins": "pull:target-a",
		"ses_moved":       "pull:target-b",
	}
	if len(owners) != len(want) {
		t.Fatalf("SessionOwners(target) = %+v, want %d entries", owners, len(want))
	}
	for _, owner := range owners {
		if want[owner.SessionID] != owner.SourceOwner {
			t.Errorf("owner[%s] = %q, want %q", owner.SessionID, owner.SourceOwner, want[owner.SessionID])
		}
	}
}

func TestStatsInvalidGroupBySentinel(t *testing.T) {
	ix := openTestIndex(t)
	_, err := ix.Stats(0, 0, "directory")
	if !errors.Is(err, ErrInvalidGroupBy) {
		t.Errorf("Stats(invalid) error = %v, want ErrInvalidGroupBy", err)
	}
}
