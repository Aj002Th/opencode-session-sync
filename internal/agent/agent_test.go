package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeSession struct {
	id      string
	updated int64
	raw     []byte
}

type fakeOpenCode struct {
	mu            sync.Mutex
	hostname      *string
	sessions      []fakeSession
	exportCalls   int
	listResponses []string
	listCalls     int
	server        *httptest.Server
}

func newFakeOpenCode(t *testing.T, hostname *string) *fakeOpenCode {
	t.Helper()
	f := &fakeOpenCode{hostname: hostname}
	f.server = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(f.server.Close)
	return f
}

func makeSessionRaw(t *testing.T, id string, updated int64) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"info": map[string]any{
			"id":        id,
			"projectID": "proj",
			"title":     "title " + id,
			"time":      map[string]any{"created": updated - 5, "updated": updated},
			"location":  map[string]any{"directory": "/work/proj"},
		},
		"messages": []map[string]any{
			{"id": "m_" + id, "type": "user", "text": "hello " + id, "time": map[string]any{"created": updated - 1}},
		},
	})
	if err != nil {
		t.Fatalf("marshal session raw: %v", err)
	}
	return raw
}

func (f *fakeOpenCode) addSession(t *testing.T, id string, updated int64) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = append(f.sessions, fakeSession{id: id, updated: updated, raw: makeSessionRaw(t, id, updated)})
}

func (f *fakeOpenCode) exportCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exportCalls
}

func (f *fakeOpenCode) setListResponses(responses ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listResponses = append([]string(nil), responses...)
	f.listCalls = 0
}

func (f *fakeOpenCode) updateSession(t *testing.T, id string, updated int64) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.sessions {
		if f.sessions[i].id == id {
			f.sessions[i].updated = updated
			f.sessions[i].raw = makeSessionRaw(t, id, updated)
			return
		}
	}
	t.Fatalf("updateSession: session %q not found", id)
}

func (f *fakeOpenCode) serveHTTP(w http.ResponseWriter, r *http.Request) {
	user, pass, ok := r.BasicAuth()
	if !ok || user != "opencode" || pass != "pw" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
		return
	}

	switch {
	case r.URL.Path == "/api/info" && r.Method == http.MethodGet:
		f.mu.Lock()
		hostname := f.hostname
		f.mu.Unlock()
		info := map[string]any{
			"version": "0.1.0",
			"pid":     1234,
			"urls":    []string{},
		}
		if hostname != nil {
			info["hostname"] = *hostname
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(info)

	case r.URL.Path == "/api/session" && r.Method == http.MethodGet:
		f.mu.Lock()
		if len(f.listResponses) > 0 {
			idx := f.listCalls
			if idx >= len(f.listResponses) {
				idx = len(f.listResponses) - 1
			}
			f.listCalls++
			body := f.listResponses[idx]
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
			return
		}
		data := make([]map[string]any, 0, len(f.sessions))
		for _, sess := range f.sessions {
			data = append(data, map[string]any{
				"id":        sess.id,
				"projectID": "proj",
				"title":     "title " + sess.id,
				"time":      map[string]any{"updated": sess.updated},
			})
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":   data,
			"cursor": map[string]any{"next": nil},
		})

	case len(r.URL.Path) > len("/api/experimental/session/") &&
		r.URL.Path[:len("/api/experimental/session/")] == "/api/experimental/session/" &&
		len(r.URL.Path) > len("/export") &&
		r.URL.Path[len(r.URL.Path)-len("/export"):] == "/export" &&
		r.Method == http.MethodGet:
		id := r.URL.Path[len("/api/experimental/session/") : len(r.URL.Path)-len("/export")]
		f.mu.Lock()
		f.exportCalls++
		var raw []byte
		found := false
		for _, sess := range f.sessions {
			if sess.id == id {
				raw = append([]byte(nil), sess.raw...)
				found = true
				break
			}
		}
		f.mu.Unlock()
		if !found {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"session not found"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(append(append([]byte(`{"data":`), raw...), '}'))

	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"not found"}`)
	}
}

type ingestCall struct {
	Authorization string
	Hostname      string
	AgentVersion  string
	Data          []byte
	Body          []byte
}

type fakeSync struct {
	mu            sync.Mutex
	calls         []ingestCall
	failStatus    int
	failOnCall    int // 0 means fail every call when failStatus is set
	serverUpdates map[string]int64
	stateStatus   int
	deletions     []string
	deleteStatus  int
	server        *httptest.Server
}

func newFakeSync(t *testing.T) *fakeSync {
	t.Helper()
	f := &fakeSync{}
	f.server = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeSync) setFail(status int, onCall int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failStatus = status
	f.failOnCall = onCall
}

func (f *fakeSync) setServerState(updates map[string]int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.serverUpdates = updates
}

func (f *fakeSync) setStateStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stateStatus = status
}

func (f *fakeSync) snapshot() []ingestCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ingestCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeSync) setDeleteStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteStatus = status
}

func (f *fakeSync) snapshotDeletions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.deletions))
	copy(out, f.deletions)
	return out
}

func (f *fakeSync) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v1/deletions" && r.Method == http.MethodPost {
		if r.Header.Get("Authorization") != "Bearer secret-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"read body"}`)
			return
		}
		var req struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(body, &req); err != nil || req.SessionID == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid deletion body"}`)
			return
		}
		f.mu.Lock()
		f.deletions = append(f.deletions, req.SessionID)
		status := f.deleteStatus
		f.mu.Unlock()
		if status != 0 && status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":"injected deletion failure"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"session_id":%q,"deleted":true}`, req.SessionID)
		return
	}
	if r.URL.Path == "/api/v1/agent/state" && r.Method == http.MethodGet {
		if r.Header.Get("Authorization") != "Bearer secret-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
			return
		}
		f.mu.Lock()
		status := f.stateStatus
		updates := make(map[string]int64, len(f.serverUpdates))
		for id, updated := range f.serverUpdates {
			updates[id] = updated
		}
		f.mu.Unlock()
		if status != 0 && status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":"injected state failure"}`)
			return
		}
		data := make([]map[string]any, 0, len(updates))
		for id, updated := range updates {
			data = append(data, map[string]any{"session_id": id, "session_updated": updated})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		return
	}
	if r.URL.Path != "/api/v1/ingest" || r.Method != http.MethodPost {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"not found"}`)
		return
	}
	if r.Header.Get("Authorization") != "Bearer secret-token" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"read body"}`)
		return
	}
	var req struct {
		Hostname     string          `json:"hostname"`
		AgentVersion string          `json:"agent_version"`
		Data         json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":%q}`, err.Error())
		return
	}
	call := ingestCall{
		Authorization: r.Header.Get("Authorization"),
		Hostname:      req.Hostname,
		AgentVersion:  req.AgentVersion,
		Data:          append([]byte(nil), req.Data...),
		Body:          body,
	}

	f.mu.Lock()
	f.calls = append(f.calls, call)
	callNum := len(f.calls)
	failStatus, failOnCall := f.failStatus, f.failOnCall
	f.mu.Unlock()

	if failStatus != 0 && (failOnCall == 0 || callNum == failOnCall) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(failStatus)
		_, _ = io.WriteString(w, `{"error":"injected failure"}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"hash":"0000000000000000000000000000000000000000000000000000000000000000","duplicate":false}`)
}

func testConfig(t *testing.T, ocURL, syncURL string) Config {
	t.Helper()
	return Config{
		ServerURL:           syncURL,
		Token:               "secret-token",
		MachineID:           "machine-1",
		OpenCodeURL:         ocURL,
		OpenCodePassword:    "pw",
		StateFile:           filepath.Join(t.TempDir(), "nested", "state.json"),
		Hostname:            "config-host",
		Interval:            time.Hour,
		OpenCodeServiceJSON: filepath.Join(t.TempDir(), "unused-service.json"),
	}
}

func readStateFile(t *testing.T, path string) map[string]int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state file %s: %v", path, err)
	}
	var state map[string]int64
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("parse state file %s: %v", path, err)
	}
	return state
}

func readStateFileAllowMissing(t *testing.T, path string) map[string]int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]int64{}
	}
	if err != nil {
		t.Fatalf("read state file %s: %v", path, err)
	}
	var state map[string]int64
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("parse state file %s: %v", path, err)
	}
	return state
}

func sessionIDFromData(t *testing.T, data []byte) string {
	t.Helper()
	var doc struct {
		Info struct {
			ID string `json:"id"`
		} `json:"info"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("decode ingest data: %v", err)
	}
	return doc.Info.ID
}

func TestRunOncePushesOnlyChanged(t *testing.T) {
	host := "oc-host"
	oc := newFakeOpenCode(t, &host)
	oc.addSession(t, "ses_1", 1000)
	oc.addSession(t, "ses_2", 2000)
	sync := newFakeSync(t)
	cfg := testConfig(t, oc.server.URL, sync.server.URL)

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	pushed, err := a.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if pushed != 2 {
		t.Fatalf("RunOnce() pushed = %d, want 2", pushed)
	}
	calls := sync.snapshot()
	if len(calls) != 2 {
		t.Fatalf("ingest calls = %d, want 2", len(calls))
	}
	if !bytes.Equal(calls[0].Data, makeSessionRaw(t, "ses_1", 1000)) {
		t.Fatalf("ingested data bytes were modified:\n got %s\nwant %s", calls[0].Data, makeSessionRaw(t, "ses_1", 1000))
	}

	wantState := map[string]int64{"ses_1": 1000, "ses_2": 2000}
	state := readStateFile(t, cfg.StateFile)
	if len(state) != len(wantState) || state["ses_1"] != 1000 || state["ses_2"] != 2000 {
		t.Fatalf("state = %v, want %v", state, wantState)
	}

	// A fresh agent loads the persisted state and does not re-push unchanged sessions.
	a2, err := New(cfg)
	if err != nil {
		t.Fatalf("New() reload error = %v", err)
	}
	pushed, err = a2.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("second RunOnce() error = %v", err)
	}
	if pushed != 0 {
		t.Fatalf("second RunOnce() pushed = %d, want 0", pushed)
	}
	if got := len(sync.snapshot()); got != 2 {
		t.Fatalf("ingest calls after unchanged run = %d, want 2", got)
	}

	// Bumping one session pushes only that one.
	oc.updateSession(t, "ses_1", 3000)
	pushed, err = a2.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("third RunOnce() error = %v", err)
	}
	if pushed != 1 {
		t.Fatalf("third RunOnce() pushed = %d, want 1", pushed)
	}
	calls = sync.snapshot()
	if len(calls) != 3 {
		t.Fatalf("ingest calls after bump = %d, want 3", len(calls))
	}
	if got := sessionIDFromData(t, calls[2].Data); got != "ses_1" {
		t.Fatalf("third ingest session = %q, want ses_1", got)
	}
	state = readStateFile(t, cfg.StateFile)
	if state["ses_1"] != 3000 || state["ses_2"] != 2000 {
		t.Fatalf("state after bump = %v, want ses_1=3000 ses_2=2000", state)
	}
}

func TestRunOnceReconcilesServerState(t *testing.T) {
	t.Run("same server state suppresses push and persists merged state", func(t *testing.T) {
		oc := newFakeOpenCode(t, nil)
		oc.addSession(t, "ses_1", 1000)
		oc.addSession(t, "ses_2", 2000)
		sync := newFakeSync(t)
		sync.setServerState(map[string]int64{"ses_1": 1000, "ses_2": 2000})
		cfg := testConfig(t, oc.server.URL, sync.server.URL)
		a, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		pushed, err := a.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if pushed != 0 {
			t.Fatalf("RunOnce() pushed = %d, want 0 with fresh local state and same server updates", pushed)
		}
		if got := len(sync.snapshot()); got != 0 {
			t.Fatalf("ingest calls = %d, want 0", got)
		}
		if got := oc.exportCallCount(); got != 0 {
			t.Fatalf("export calls = %d, want 0", got)
		}
		state := readStateFile(t, cfg.StateFile)
		if state["ses_1"] != 1000 || state["ses_2"] != 2000 {
			t.Fatalf("reconciled state file = %v, want ses_1=1000 ses_2=2000", state)
		}

		// Only the session newer than both server and local state is pushed.
		oc.updateSession(t, "ses_2", 3000)
		pushed, err = a.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("second RunOnce() error = %v", err)
		}
		if pushed != 1 {
			t.Fatalf("second RunOnce() pushed = %d, want 1", pushed)
		}
		calls := sync.snapshot()
		if len(calls) != 1 || sessionIDFromData(t, calls[0].Data) != "ses_2" {
			t.Fatalf("ingest calls = %d, want only ses_2", len(calls))
		}
	})

	t.Run("server state keeps max with newer local state", func(t *testing.T) {
		oc := newFakeOpenCode(t, nil)
		oc.addSession(t, "ses_1", 1000)
		oc.addSession(t, "ses_2", 2000)
		sync := newFakeSync(t)
		sync.setServerState(map[string]int64{"ses_1": 500, "ses_2": 2500})
		cfg := testConfig(t, oc.server.URL, sync.server.URL)
		// Newer local state for ses_1 must win over older server state.
		if err := os.MkdirAll(filepath.Dir(cfg.StateFile), 0o755); err != nil {
			t.Fatalf("mkdir state dir: %v", err)
		}
		if err := os.WriteFile(cfg.StateFile, []byte(`{"ses_1":1500}`), 0o600); err != nil {
			t.Fatalf("write local state: %v", err)
		}
		a, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		pushed, err := a.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		// ses_1 local 1500 > oc 1000 and server 500 -> no push; ses_2 server
		// 2500 > oc 2000 -> no push.
		if pushed != 0 {
			t.Fatalf("RunOnce() pushed = %d, want 0", pushed)
		}
		if got := oc.exportCallCount(); got != 0 {
			t.Fatalf("export calls = %d, want 0", got)
		}
		// Persisted state records only local observations (ses_2 local 2000),
		// while the server's newer 2500 remains in memory for skip decisions.
		state := readStateFile(t, cfg.StateFile)
		if state["ses_1"] != 1500 || state["ses_2"] != 2000 {
			t.Fatalf("local observed state = %v, want ses_1=1500 ses_2=2000", state)
		}
		if a.serverState["ses_2"] != 2500 {
			t.Fatalf("in-memory serverState = %v, want ses_2=2500", a.serverState)
		}
	})

	t.Run("server state failure falls back to local state", func(t *testing.T) {
		oc := newFakeOpenCode(t, nil)
		oc.addSession(t, "ses_fallback", 1000)
		sync := newFakeSync(t)
		sync.setStateStatus(http.StatusInternalServerError)
		cfg := testConfig(t, oc.server.URL, sync.server.URL)
		a, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		pushed, err := a.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if pushed != 1 {
			t.Fatalf("RunOnce() pushed = %d, want 1 despite state endpoint failure", pushed)
		}
	})
}

func TestPushFailureDoesNotAdvanceState(t *testing.T) {
	oc := newFakeOpenCode(t, nil)
	oc.addSession(t, "ses_fail", 1000)
	sync := newFakeSync(t)
	sync.setFail(http.StatusInternalServerError, 0)
	cfg := testConfig(t, oc.server.URL, sync.server.URL)

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	pushed, err := a.RunOnce(context.Background())
	if err == nil {
		t.Fatal("RunOnce() error = nil, want failure")
	}
	if pushed != 0 {
		t.Fatalf("RunOnce() pushed = %d, want 0", pushed)
	}
	state := readStateFileAllowMissing(t, cfg.StateFile)
	if _, ok := state["ses_fail"]; ok {
		t.Fatalf("state contains failed session: %v", state)
	}

	sync.setFail(0, 0)
	pushed, err = a.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("retry RunOnce() error = %v", err)
	}
	if pushed != 1 {
		t.Fatalf("retry RunOnce() pushed = %d, want 1", pushed)
	}
	state = readStateFile(t, cfg.StateFile)
	if state["ses_fail"] != 1000 {
		t.Fatalf("state after retry = %v, want ses_fail=1000", state)
	}
	if got := len(sync.snapshot()); got != 2 {
		t.Fatalf("ingest calls = %d, want 2", got)
	}
}

func TestPushFailureKeepsEarlierSuccess(t *testing.T) {
	oc := newFakeOpenCode(t, nil)
	oc.addSession(t, "ses_1", 1000)
	oc.addSession(t, "ses_2", 2000)
	sync := newFakeSync(t)
	sync.setFail(http.StatusInternalServerError, 2)
	cfg := testConfig(t, oc.server.URL, sync.server.URL)

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	pushed, err := a.RunOnce(context.Background())
	if err == nil {
		t.Fatal("RunOnce() error = nil, want failure on second session")
	}
	if pushed != 1 {
		t.Fatalf("RunOnce() pushed = %d, want 1", pushed)
	}
	state := readStateFile(t, cfg.StateFile)
	if state["ses_1"] != 1000 {
		t.Fatalf("state missing earlier success: %v", state)
	}
	if _, ok := state["ses_2"]; ok {
		t.Fatalf("state advanced for failed session: %v", state)
	}

	sync.setFail(0, 0)
	pushed, err = a.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("retry RunOnce() error = %v", err)
	}
	if pushed != 1 {
		t.Fatalf("retry RunOnce() pushed = %d, want 1", pushed)
	}
	state = readStateFile(t, cfg.StateFile)
	if state["ses_1"] != 1000 || state["ses_2"] != 2000 {
		t.Fatalf("state after retry = %v, want ses_1=1000 ses_2=2000", state)
	}
	calls := sync.snapshot()
	if len(calls) != 3 {
		t.Fatalf("ingest calls = %d, want 3", len(calls))
	}
	if got := sessionIDFromData(t, calls[2].Data); got != "ses_2" {
		t.Fatalf("retried session = %q, want ses_2", got)
	}
}

func TestRunOncePropagatesLocalDeletion(t *testing.T) {
	oc := newFakeOpenCode(t, nil)
	oc.addSession(t, "ses_keep", 2000)
	oc.addSession(t, "ses_new", 3000)
	sync := newFakeSync(t)
	cfg := testConfig(t, oc.server.URL, sync.server.URL)
	if err := os.MkdirAll(filepath.Dir(cfg.StateFile), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	if err := os.WriteFile(cfg.StateFile, []byte(`{"ses_gone":1000,"ses_keep":2000}`), 0o600); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	pushed, err := a.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if pushed != 1 {
		t.Fatalf("RunOnce() pushed = %d, want 1 (new session still pushed)", pushed)
	}
	calls := sync.snapshot()
	if len(calls) != 1 || sessionIDFromData(t, calls[0].Data) != "ses_new" {
		t.Fatalf("ingest calls = %d, want only ses_new", len(calls))
	}
	deletions := sync.snapshotDeletions()
	if len(deletions) != 1 || deletions[0] != "ses_gone" {
		t.Fatalf("deletion calls = %v, want [ses_gone]", deletions)
	}
	state := readStateFile(t, cfg.StateFile)
	if _, ok := state["ses_gone"]; ok {
		t.Fatalf("state still contains deleted session: %v", state)
	}
	if state["ses_keep"] != 2000 || state["ses_new"] != 3000 {
		t.Fatalf("state after deletion = %v, want ses_keep=2000 ses_new=3000", state)
	}

	// Second run has no missing local session, so no duplicate deletion call.
	if _, err := a.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce() error = %v", err)
	}
	if got := sync.snapshotDeletions(); len(got) != 1 {
		t.Fatalf("deletion calls after stable run = %v, want 1", got)
	}
}

func TestRunOnceDeletionFailureRetriesAndKeepsState(t *testing.T) {
	oc := newFakeOpenCode(t, nil)
	oc.addSession(t, "ses_keep", 2000)
	oc.addSession(t, "ses_new", 3000)
	sync := newFakeSync(t)
	sync.setDeleteStatus(http.StatusInternalServerError)
	cfg := testConfig(t, oc.server.URL, sync.server.URL)
	if err := os.MkdirAll(filepath.Dir(cfg.StateFile), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	if err := os.WriteFile(cfg.StateFile, []byte(`{"ses_gone":1000,"ses_keep":2000}`), 0o600); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	pushed, err := a.RunOnce(context.Background())
	if err == nil {
		t.Fatal("RunOnce() error = nil, want deletion failure")
	}
	if pushed != 1 {
		t.Fatalf("RunOnce() pushed = %d, want 1", pushed)
	}
	if !strings.Contains(err.Error(), "1 session deletion(s) failed") {
		t.Fatalf("RunOnce() error = %q, want failure count", err.Error())
	}
	state := readStateFile(t, cfg.StateFile)
	if state["ses_gone"] != 1000 {
		t.Fatalf("failed deletion was removed from state: %v", state)
	}
	if state["ses_new"] != 3000 {
		t.Fatalf("new session not saved: %v", state)
	}
	if got := sync.snapshotDeletions(); len(got) != 1 || got[0] != "ses_gone" {
		t.Fatalf("deletion calls = %v, want [ses_gone]", got)
	}

	sync.setDeleteStatus(0)
	pushed, err = a.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("retry RunOnce() error = %v", err)
	}
	if pushed != 0 {
		t.Fatalf("retry RunOnce() pushed = %d, want 0", pushed)
	}
	if got := sync.snapshotDeletions(); len(got) != 2 || got[1] != "ses_gone" {
		t.Fatalf("deletion retry calls = %v, want two ses_gone calls", got)
	}
	state = readStateFile(t, cfg.StateFile)
	if _, ok := state["ses_gone"]; ok {
		t.Fatalf("state still contains deleted session after retry: %v", state)
	}
}

func TestHostnameFromOpenCodeInfo(t *testing.T) {
	host := "from-opencode-info"
	oc := newFakeOpenCode(t, &host)
	oc.addSession(t, "ses_host", 1000)
	sync := newFakeSync(t)
	cfg := testConfig(t, oc.server.URL, sync.server.URL)
	cfg.Hostname = "from-config"

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := a.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	calls := sync.snapshot()
	if len(calls) != 1 {
		t.Fatalf("ingest calls = %d, want 1", len(calls))
	}
	if calls[0].Hostname != host {
		t.Fatalf("ingest hostname = %q, want %q", calls[0].Hostname, host)
	}
	if calls[0].AgentVersion != "v0.0.1" {
		t.Fatalf("ingest agent_version = %q, want v0.0.1", calls[0].AgentVersion)
	}
}

func TestHostnameFallbacks(t *testing.T) {
	t.Run("config hostname when info hostname nil", func(t *testing.T) {
		oc := newFakeOpenCode(t, nil)
		oc.addSession(t, "ses_cfg", 1000)
		sync := newFakeSync(t)
		cfg := testConfig(t, oc.server.URL, sync.server.URL)
		cfg.Hostname = "from-config"
		a, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if _, err := a.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		calls := sync.snapshot()
		if len(calls) != 1 || calls[0].Hostname != "from-config" {
			t.Fatalf("ingest hostname = %v, want from-config", calls)
		}
	})

	t.Run("os hostname fallback", func(t *testing.T) {
		oc := newFakeOpenCode(t, nil)
		oc.addSession(t, "ses_os", 1000)
		sync := newFakeSync(t)
		cfg := testConfig(t, oc.server.URL, sync.server.URL)
		cfg.Hostname = ""
		want, err := os.Hostname()
		if err != nil {
			t.Fatalf("os.Hostname() error = %v", err)
		}
		a, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if _, err := a.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		calls := sync.snapshot()
		if len(calls) != 1 || calls[0].Hostname != want {
			t.Fatalf("ingest hostname = %v, want %q", calls, want)
		}
	})
}

func TestLoadConfigDefaultsAndServiceJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	host := "service-host"
	oc := newFakeOpenCode(t, &host)
	oc.addSession(t, "ses_service", 1500)
	sync := newFakeSync(t)

	addr := oc.server.Listener.Addr().(*net.TCPAddr)
	serviceDir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(serviceDir, 0o755); err != nil {
		t.Fatalf("mkdir service dir: %v", err)
	}
	serviceJSON := fmt.Sprintf(`{"hostname":"127.0.0.1","port":%d,"password":"pw"}`, addr.Port)
	if err := os.WriteFile(filepath.Join(serviceDir, "service.json"), []byte(serviceJSON), 0o600); err != nil {
		t.Fatalf("write service.json: %v", err)
	}

	configPath := filepath.Join(t.TempDir(), "agent.yaml")
	configYAML := fmt.Sprintf("server_url: %s\ntoken: secret-token\nmachine_id: machine-1\n", sync.server.URL)
	if err := os.WriteFile(configPath, []byte(configYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.ServerURL != sync.server.URL {
		t.Errorf("ServerURL = %q, want %q", cfg.ServerURL, sync.server.URL)
	}
	if cfg.Token != "secret-token" {
		t.Errorf("Token = %q, want secret-token", cfg.Token)
	}
	if cfg.MachineID != "machine-1" {
		t.Errorf("MachineID = %q, want machine-1", cfg.MachineID)
	}
	if cfg.OpenCodeURL != "" {
		t.Errorf("OpenCodeURL = %q, want empty", cfg.OpenCodeURL)
	}
	if cfg.Interval != 5*time.Minute {
		t.Errorf("Interval = %v, want 5m", cfg.Interval)
	}
	wantService := filepath.Join(home, ".config", "opencode", "service.json")
	if cfg.OpenCodeServiceJSON != wantService {
		t.Errorf("OpenCodeServiceJSON = %q, want %q", cfg.OpenCodeServiceJSON, wantService)
	}
	wantState := filepath.Join(home, ".local", "share", "opencode-sync", "agent-state.json")
	if cfg.StateFile != wantState {
		t.Errorf("StateFile = %q, want %q", cfg.StateFile, wantState)
	}

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	pushed, err := a.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if pushed != 1 {
		t.Fatalf("RunOnce() pushed = %d, want 1", pushed)
	}
	if _, err := os.Stat(wantState); err != nil {
		t.Fatalf("default state file not created at %s: %v", wantState, err)
	}
}

func TestLoadConfigExplicitIntervalAndPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	configPath := filepath.Join(t.TempDir(), "agent.yaml")
	configYAML := `server_url: http://sync.example:8080
token: tok
machine_id: m1
opencode_url: http://127.0.0.1:9999
opencode_password: secret
opencode_service_json: ~/custom/service.json
state_file: ~/custom/state.json
hostname: my-host
interval: 30s
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.OpenCodeURL != "http://127.0.0.1:9999" || cfg.OpenCodePassword != "secret" {
		t.Errorf("opencode url/password = %q/%q", cfg.OpenCodeURL, cfg.OpenCodePassword)
	}
	if cfg.Interval != 30*time.Second {
		t.Errorf("Interval = %v, want 30s", cfg.Interval)
	}
	if cfg.Hostname != "my-host" {
		t.Errorf("Hostname = %q, want my-host", cfg.Hostname)
	}
	if cfg.OpenCodeServiceJSON != filepath.Join(home, "custom", "service.json") {
		t.Errorf("OpenCodeServiceJSON = %q, want expanded path", cfg.OpenCodeServiceJSON)
	}
	if cfg.StateFile != filepath.Join(home, "custom", "state.json") {
		t.Errorf("StateFile = %q, want expanded path", cfg.StateFile)
	}

	badPath := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(badPath, []byte("interval: not-a-duration\n"), 0o600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	if _, err := LoadConfig(badPath); err == nil {
		t.Fatal("LoadConfig() with invalid interval error = nil, want error")
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func TestRunImmediatelyAndOnIntervalUntilCanceled(t *testing.T) {
	oc := newFakeOpenCode(t, nil)
	oc.addSession(t, "ses_run", 1000)
	sync := newFakeSync(t)
	cfg := testConfig(t, oc.server.URL, sync.server.URL)
	cfg.Interval = 20 * time.Millisecond

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.Run(ctx)
	}()

	waitFor(t, 2*time.Second, func() bool { return len(sync.snapshot()) >= 1 })

	oc.updateSession(t, "ses_run", 2000)
	waitFor(t, 2*time.Second, func() bool { return len(sync.snapshot()) >= 2 })

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}

	state := readStateFile(t, cfg.StateFile)
	if state["ses_run"] != 2000 {
		t.Fatalf("state = %v, want ses_run=2000", state)
	}
}

func blockedStateFile(t *testing.T) string {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("write blocker file: %v", err)
	}
	return filepath.Join(blocker, "state.json")
}

func TestNewDefaultStateFileWhenEmpty(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	oc := newFakeOpenCode(t, nil)
	oc.addSession(t, "ses_default_state", 1000)
	sync := newFakeSync(t)
	cfg := testConfig(t, oc.server.URL, sync.server.URL)
	cfg.StateFile = ""

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New() with empty StateFile error = %v", err)
	}
	want := filepath.Join(home, ".local", "share", "opencode-sync", "agent-state.json")
	if a.cfg.StateFile != want {
		t.Fatalf("StateFile = %q, want default %q", a.cfg.StateFile, want)
	}
	if _, err := a.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	state := readStateFile(t, want)
	if state["ses_default_state"] != 1000 {
		t.Errorf("default state file = %v, want ses_default_state=1000", state)
	}
}

func TestSaveStateFailureDoesNotAdvanceInMemoryState(t *testing.T) {
	t.Run("push", func(t *testing.T) {
		oc := newFakeOpenCode(t, nil)
		oc.addSession(t, "ses_save_fail", 1000)
		sync := newFakeSync(t)
		cfg := testConfig(t, oc.server.URL, sync.server.URL)
		a, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		a.cfg.StateFile = blockedStateFile(t)
		pushed, err := a.RunOnce(context.Background())
		if err == nil {
			t.Fatal("RunOnce() error = nil, want save state error")
		}
		if !strings.Contains(err.Error(), "save state after session ses_save_fail") {
			t.Errorf("RunOnce() error = %q, want save state error", err)
		}
		if pushed != 1 {
			t.Errorf("RunOnce() pushed = %d, want 1 (ingest succeeded)", pushed)
		}
		if _, ok := a.state["ses_save_fail"]; ok {
			t.Errorf("in-memory state advanced before successful save: %v", a.state)
		}
		if got := len(sync.snapshot()); got != 1 {
			t.Fatalf("ingest calls = %d, want 1", got)
		}

		// Once persistence works again the session is retried and then recorded.
		a.cfg.StateFile = cfg.StateFile
		pushed, err = a.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("retry RunOnce() error = %v", err)
		}
		if pushed != 1 {
			t.Errorf("retry RunOnce() pushed = %d, want 1", pushed)
		}
		if a.state["ses_save_fail"] != 1000 {
			t.Errorf("in-memory state after retry = %v, want ses_save_fail=1000", a.state)
		}
	})

	t.Run("deletion", func(t *testing.T) {
		oc := newFakeOpenCode(t, nil)
		sync := newFakeSync(t)
		cfg := testConfig(t, oc.server.URL, sync.server.URL)
		a, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		a.state = map[string]int64{"ses_deleted_save_fail": 1000}
		a.cfg.StateFile = blockedStateFile(t)
		_, err = a.RunOnce(context.Background())
		if err == nil {
			t.Fatal("RunOnce() error = nil, want save state error after deletion")
		}
		if !strings.Contains(err.Error(), "save state after deleting session ses_deleted_save_fail") {
			t.Errorf("RunOnce() error = %q, want save state deletion error", err)
		}
		if a.state["ses_deleted_save_fail"] != 1000 {
			t.Errorf("in-memory state removed before successful save: %v", a.state)
		}
		a.cfg.StateFile = cfg.StateFile
		if _, err := a.RunOnce(context.Background()); err != nil {
			t.Fatalf("retry RunOnce() error = %v", err)
		}
		if _, ok := a.state["ses_deleted_save_fail"]; ok {
			t.Errorf("in-memory state still contains deleted session after successful save: %v", a.state)
		}
		if got := sync.snapshotDeletions(); len(got) != 2 {
			t.Errorf("deletion calls = %v, want 2 retries", got)
		}
	})

}

func TestRunOnceServerOnlySessionsNeverDeletedOrPersisted(t *testing.T) {
	t.Run("fresh state server-only absent locally", func(t *testing.T) {
		oc := newFakeOpenCode(t, nil)
		sync := newFakeSync(t)
		sync.setServerState(map[string]int64{"ses_server_only": 500})
		cfg := testConfig(t, oc.server.URL, sync.server.URL)
		a, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		pushed, err := a.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if pushed != 0 {
			t.Fatalf("RunOnce() pushed = %d, want 0", pushed)
		}
		if got := sync.snapshotDeletions(); len(got) != 0 {
			t.Fatalf("deletion calls = %v, want none", got)
		}
		state := readStateFileAllowMissing(t, cfg.StateFile)
		if _, ok := state["ses_server_only"]; ok {
			t.Fatalf("server-only session persisted into local state: %v", state)
		}
		if len(state) != 0 {
			t.Fatalf("fresh state = %v, want empty", state)
		}
	})

	t.Run("merged token with server target sessions does not delete them", func(t *testing.T) {
		oc := newFakeOpenCode(t, nil)
		oc.addSession(t, "ses_source", 1000)
		sync := newFakeSync(t)
		// Server state from a merged/target machine contains sessions that are
		// not present in this agent's local OpenCode.
		sync.setServerState(map[string]int64{
			"ses_target_1": 2000,
			"ses_target_2": 3000,
		})
		cfg := testConfig(t, oc.server.URL, sync.server.URL)
		a, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		pushed, err := a.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if pushed != 1 {
			t.Fatalf("RunOnce() pushed = %d, want 1 local source session", pushed)
		}
		if got := sync.snapshotDeletions(); len(got) != 0 {
			t.Fatalf("deletion calls = %v, want none for server-reconciled IDs", got)
		}
		state := readStateFile(t, cfg.StateFile)
		if len(state) != 1 || state["ses_source"] != 1000 {
			t.Fatalf("state = %v, want only ses_source=1000", state)
		}
		if _, ok := state["ses_target_1"]; ok {
			t.Fatalf("server target session persisted locally: %v", state)
		}
	})
}

func TestReconcileServerStateOnlyUpdatesMemory(t *testing.T) {
	oc := newFakeOpenCode(t, nil)
	sync := newFakeSync(t)
	sync.setServerState(map[string]int64{"ses_server_only": 500})
	cfg := testConfig(t, oc.server.URL, sync.server.URL)
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if err := a.reconcileServerState(context.Background()); err != nil {
		t.Fatalf("reconcileServerState() error = %v", err)
	}
	if a.serverState["ses_server_only"] != 500 {
		t.Fatalf("serverState = %v, want ses_server_only=500", a.serverState)
	}
	if _, ok := a.state["ses_server_only"]; ok {
		t.Fatalf("local state contains server-only session: %v", a.state)
	}
	if _, err := os.Stat(cfg.StateFile); !os.IsNotExist(err) {
		t.Fatalf("reconcile wrote local state file (stat err = %v)", err)
	}
}

func TestRunOnceFreshSessionWithZeroUpdatedIsPushed(t *testing.T) {
	oc := newFakeOpenCode(t, nil)
	oc.addSession(t, "ses_zero", 0)
	sync := newFakeSync(t)
	cfg := testConfig(t, oc.server.URL, sync.server.URL)

	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	pushed, err := a.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if pushed != 1 {
		t.Fatalf("RunOnce() pushed = %d, want 1 for fresh epoch-0 session", pushed)
	}
	if got := oc.exportCallCount(); got != 1 {
		t.Fatalf("export calls = %d, want 1", got)
	}
	calls := sync.snapshot()
	if len(calls) != 1 || sessionIDFromData(t, calls[0].Data) != "ses_zero" {
		t.Fatalf("ingest calls = %d, want only ses_zero", len(calls))
	}
	state := readStateFile(t, cfg.StateFile)
	updated, ok := state["ses_zero"]
	if !ok || updated != 0 {
		t.Fatalf("state = %v, want ses_zero persisted as 0", state)
	}
}

func TestRunOnceInvalidLocalListDoesNotDelete(t *testing.T) {
	cases := []struct {
		name      string
		responses []string
	}{
		{name: "missing data", responses: []string{`{}`}},
		{name: "null data", responses: []string{`{"data":null}`}},
		{name: "non-array data", responses: []string{`{"data":"not-an-array"}`}},
		{name: "second page null", responses: []string{
			`{"data":[],"cursor":{"next":"c2"}}`,
			`{"data":null,"cursor":{"next":null}}`,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oc := newFakeOpenCode(t, nil)
			oc.setListResponses(tc.responses...)
			sync := newFakeSync(t)
			cfg := testConfig(t, oc.server.URL, sync.server.URL)
			if err := os.MkdirAll(filepath.Dir(cfg.StateFile), 0o755); err != nil {
				t.Fatalf("mkdir state dir: %v", err)
			}
			if err := os.WriteFile(cfg.StateFile, []byte(`{"ses_gone":1000}`), 0o600); err != nil {
				t.Fatalf("seed state: %v", err)
			}
			a, err := New(cfg)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			pushed, err := a.RunOnce(context.Background())
			if err == nil {
				t.Fatal("RunOnce() error = nil, want invalid list data error")
			}
			if !strings.Contains(err.Error(), "list sessions") {
				t.Fatalf("RunOnce() error = %q, want list sessions failure", err.Error())
			}
			if pushed != 0 {
				t.Fatalf("RunOnce() pushed = %d, want 0", pushed)
			}
			if got := sync.snapshotDeletions(); len(got) != 0 {
				t.Fatalf("deletion calls = %v, want none on list failure", got)
			}
			state := readStateFile(t, cfg.StateFile)
			if len(state) != 1 || state["ses_gone"] != 1000 {
				t.Fatalf("state after list failure = %v, want ses_gone=1000 preserved", state)
			}
		})
	}
}

func TestLoadConfigAnchorsMergeKeysAndDuplicateRejection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()

	anchorPath := filepath.Join(dir, "anchors.yaml")
	anchorYAML := `_defaults: &defaults
  server_url: http://sync.example:8080
  token: anchored-token
  machine_id: anchored-machine
  opencode_url: http://127.0.0.1:9999
  opencode_password: anchored-secret
  opencode_service_json: ~/custom/service.json
  state_file: ~/custom/state.json
  hostname: anchored-host
  interval: 45s
<<: *defaults
token: override-token
`
	if err := os.WriteFile(anchorPath, []byte(anchorYAML), 0o600); err != nil {
		t.Fatalf("write anchors config: %v", err)
	}
	cfg, err := LoadConfig(anchorPath)
	if err != nil {
		t.Fatalf("LoadConfig(anchors) error = %v", err)
	}
	if cfg.ServerURL != "http://sync.example:8080" || cfg.Token != "override-token" ||
		cfg.MachineID != "anchored-machine" || cfg.OpenCodeURL != "http://127.0.0.1:9999" ||
		cfg.OpenCodePassword != "anchored-secret" || cfg.Hostname != "anchored-host" {
		t.Errorf("merged config fields = %+v", cfg)
	}
	if cfg.Interval != 45*time.Second {
		t.Errorf("Interval = %v, want 45s from merge anchor", cfg.Interval)
	}
	if cfg.OpenCodeServiceJSON != filepath.Join(home, "custom", "service.json") {
		t.Errorf("OpenCodeServiceJSON = %q", cfg.OpenCodeServiceJSON)
	}
	if cfg.StateFile != filepath.Join(home, "custom", "state.json") {
		t.Errorf("StateFile = %q", cfg.StateFile)
	}

	duplicatePath := filepath.Join(dir, "duplicate.yaml")
	duplicateYAML := "server_url: http://a\ntoken: one\ntoken: two\n"
	if err := os.WriteFile(duplicatePath, []byte(duplicateYAML), 0o600); err != nil {
		t.Fatalf("write duplicate config: %v", err)
	}
	if _, err := LoadConfig(duplicatePath); err == nil {
		t.Fatal("LoadConfig(duplicate key) error = nil, want duplicate key rejection")
	} else if !strings.Contains(err.Error(), "already defined") && !strings.Contains(strings.ToLower(err.Error()), "duplicate") {
		t.Errorf("LoadConfig(duplicate key) error = %v, want duplicate key error", err)
	}
}

func TestHostnameTrimmedBeforeSend(t *testing.T) {
	t.Run("info hostname", func(t *testing.T) {
		host := "  padded-info-host  "
		oc := newFakeOpenCode(t, &host)
		oc.addSession(t, "ses_trim", 1000)
		sync := newFakeSync(t)
		cfg := testConfig(t, oc.server.URL, sync.server.URL)
		a, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if _, err := a.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		calls := sync.snapshot()
		if len(calls) != 1 || calls[0].Hostname != "padded-info-host" {
			t.Fatalf("ingest hostname = %v, want trimmed padded-info-host", calls)
		}
	})
	t.Run("config hostname fallback", func(t *testing.T) {
		oc := newFakeOpenCode(t, nil)
		oc.addSession(t, "ses_trim_cfg", 1000)
		sync := newFakeSync(t)
		cfg := testConfig(t, oc.server.URL, sync.server.URL)
		cfg.Hostname = "  padded-cfg-host  "
		a, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if _, err := a.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		calls := sync.snapshot()
		if len(calls) != 1 || calls[0].Hostname != "padded-cfg-host" {
			t.Fatalf("ingest hostname = %v, want trimmed padded-cfg-host", calls)
		}
	})
}
