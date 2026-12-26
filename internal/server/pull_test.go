package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aj002Th/opencode-session-sync/internal/state"
)

type fakeOpenCodeSession struct {
	ID        string
	ProjectID string
	Title     string
	Updated   int64
	Raw       []byte
}

type fakeOpenCodeServer struct {
	t             *testing.T
	mu            sync.Mutex
	hostname      string
	version       string
	infoStatus    int
	listStatus    int
	listResponses []string
	listCalls     int
	sessions      []fakeOpenCodeSession
	exportCalls   int
}

func newFakeOpenCodeServer(t *testing.T, hostname, version string) *fakeOpenCodeServer {
	t.Helper()
	return &fakeOpenCodeServer{t: t, hostname: hostname, version: version}
}

func newFakeOpenCodeSession(t *testing.T, id string, updated int64, project, title string) fakeOpenCodeSession {
	t.Helper()
	raw := makeRawDoc(t, testDoc{
		SessionID: id,
		ProjectID: project,
		Directory: "/work/" + project,
		Title:     title,
		Updated:   updated,
		Messages:  []map[string]any{userMessage("m_"+id, "body of "+id, updated-1)},
	})
	return fakeOpenCodeSession{ID: id, ProjectID: project, Title: title, Updated: updated, Raw: raw}
}

func (f *fakeOpenCodeServer) addSession(sess fakeOpenCodeSession) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = append(f.sessions, sess)
}

func (f *fakeOpenCodeServer) updateSession(id string, updated int64, title string, raw []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.sessions {
		if f.sessions[i].ID == id {
			f.sessions[i].Updated = updated
			f.sessions[i].Title = title
			f.sessions[i].Raw = raw
			return
		}
	}
	f.t.Fatalf("updateSession: session %q not found", id)
}

func (f *fakeOpenCodeServer) setInfoStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.infoStatus = status
}

func (f *fakeOpenCodeServer) setListStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listStatus = status
}

func (f *fakeOpenCodeServer) setListResponses(responses ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listResponses = append([]string(nil), responses...)
	f.listCalls = 0
}

func (f *fakeOpenCodeServer) removeSession(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.sessions {
		if f.sessions[i].ID == id {
			f.sessions = append(f.sessions[:i], f.sessions[i+1:]...)
			return
		}
	}
	f.t.Fatalf("removeSession: session %q not found", id)
}

func (f *fakeOpenCodeServer) exportCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exportCalls
}

func (f *fakeOpenCodeServer) resetExportCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exportCalls = 0
}

func (f *fakeOpenCodeServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	user, pass, ok := r.BasicAuth()
	if !ok || user != "opencode" || pass != "pw" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
		return
	}

	switch {
	case r.URL.Path == "/api/info" && r.Method == http.MethodGet:
		f.mu.Lock()
		status, hostname, version := f.infoStatus, f.hostname, f.version
		f.mu.Unlock()
		if status != 0 && status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":"boom"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":  version,
			"hostname": hostname,
			"pid":      4242,
			"urls":     []string{},
		})

	case r.URL.Path == "/api/session" && r.Method == http.MethodGet:
		f.mu.Lock()
		listStatus := f.listStatus
		var rawResponse string
		hasRawResponse := false
		if len(f.listResponses) > 0 {
			idx := f.listCalls
			if idx >= len(f.listResponses) {
				idx = len(f.listResponses) - 1
			}
			f.listCalls++
			rawResponse = f.listResponses[idx]
			hasRawResponse = true
		}
		f.mu.Unlock()
		if listStatus != 0 && listStatus != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(listStatus)
			_, _ = io.WriteString(w, `{"error":"list boom"}`)
			return
		}
		if hasRawResponse {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, rawResponse)
			return
		}
		const pageSize = 50
		cursor := r.URL.Query().Get("cursor")
		start := 0
		if cursor != "" {
			var err error
			start, err = strconv.Atoi(cursor)
			if err != nil || start < 0 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"bad cursor"}`)
				return
			}
		}
		f.mu.Lock()
		total := len(f.sessions)
		var page []fakeOpenCodeSession
		if start < total {
			end := start + pageSize
			if end > total {
				end = total
			}
			page = append(page, f.sessions[start:end]...)
		}
		f.mu.Unlock()

		data := make([]map[string]any, 0, len(page))
		for _, sess := range page {
			data = append(data, map[string]any{
				"id":        sess.ID,
				"projectID": sess.ProjectID,
				"title":     sess.Title,
				"time":      map[string]any{"updated": sess.Updated},
			})
		}
		var next any
		if end := start + len(page); end < total {
			next = strconv.Itoa(end)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":   data,
			"cursor": map[string]any{"next": next},
		})

	case strings.HasPrefix(r.URL.Path, "/api/experimental/session/") && strings.HasSuffix(r.URL.Path, "/export"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/experimental/session/"), "/export")
		f.mu.Lock()
		f.exportCalls++
		var raw []byte
		found := false
		for _, sess := range f.sessions {
			if sess.ID == id {
				raw = append([]byte(nil), sess.Raw...)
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
		_, _ = io.WriteString(w, `{"data":`)
		_, _ = w.Write(raw)
		_, _ = io.WriteString(w, `}`)

	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"not found"}`)
	}
}

func newFakePullServer(t *testing.T, fake *fakeOpenCodeServer) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	t.Cleanup(ts.Close)
	return ts
}

func TestPullOnceIngestsThenSkipsUnchanged(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "workstation", "2.6.7")
	for i := 0; i < 60; i++ {
		id := fmt.Sprintf("ses_%02d", i)
		fake.addSession(newFakeOpenCodeSession(t, id, int64(1000+i), fmt.Sprintf("proj_%02d", i), fmt.Sprintf("title %d", i)))
	}
	upstream := newFakePullServer(t, fake)
	s := openTestServer(t, Config{
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "box",
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	})
	target := s.cfg.PullTargets[0]
	ctx := context.Background()

	ingested, err := s.PullOnce(ctx, target)
	if err != nil {
		t.Fatalf("first PullOnce() error = %v", err)
	}
	if ingested != 60 {
		t.Fatalf("first PullOnce() ingested = %d, want 60", ingested)
	}
	if got := fake.exportCallCount(); got != 60 {
		t.Errorf("first pull export calls = %d, want 60", got)
	}

	fake.resetExportCalls()
	ingested, err = s.PullOnce(ctx, target)
	if err != nil {
		t.Fatalf("second PullOnce() error = %v", err)
	}
	if ingested != 0 {
		t.Errorf("second PullOnce() ingested = %d, want 0", ingested)
	}
	if got := fake.exportCallCount(); got != 0 {
		t.Errorf("second pull export calls = %d, want 0", got)
	}

	changedRaw := makeRawDoc(t, testDoc{
		SessionID: "ses_10",
		ProjectID: "proj_10",
		Directory: "/work/proj_10",
		Title:     "changed title",
		Updated:   5000,
		Messages:  []map[string]any{userMessage("m_ses_10", "changed body", 4900)},
	})
	fake.updateSession("ses_10", 5000, "changed title", changedRaw)
	fake.resetExportCalls()
	ingested, err = s.PullOnce(ctx, target)
	if err != nil {
		t.Fatalf("third PullOnce() error = %v", err)
	}
	if ingested != 1 {
		t.Errorf("third PullOnce() ingested = %d, want 1", ingested)
	}
	if got := fake.exportCallCount(); got != 1 {
		t.Errorf("third pull export calls = %d, want 1", got)
	}

	var versions int
	if err := s.idx.Database().QueryRow(`SELECT COUNT(*) FROM session_versions`).Scan(&versions); err != nil {
		t.Fatalf("count session_versions: %v", err)
	}
	if versions != 61 {
		t.Errorf("session_versions rows = %d, want 61", versions)
	}

	machine, err := s.st.ResolveMachine("box")
	if err != nil {
		t.Fatalf("ResolveMachine(box): %v", err)
	}
	if machine.Hostname != "workstation" || machine.OpencodeVersion != "2.6.7" {
		t.Errorf("machine info = hostname %q version %q, want workstation / 2.6.7", machine.Hostname, machine.OpencodeVersion)
	}
	if machine.ConsecutiveFailures != 0 || machine.LastError != "" || machine.LastSeenAt == nil {
		t.Errorf("machine health = %+v, want clean reachable state", machine)
	}
	if machine.Mode != "pull" {
		t.Errorf("machine mode = %q, want pull after pull-only ingest", machine.Mode)
	}
}

func TestPullFailureRecordsMachineState(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "box-host", "2.6.7")
	fake.setInfoStatus(http.StatusInternalServerError)
	upstream := newFakePullServer(t, fake)
	s := openTestServer(t, Config{
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "down-box",
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	})
	target := s.cfg.PullTargets[0]

	ingested, err := s.PullOnce(context.Background(), target)
	if err == nil {
		t.Fatal("PullOnce() with failing info succeeded, want error")
	}
	if ingested != 0 {
		t.Errorf("failed PullOnce() ingested = %d, want 0", ingested)
	}

	machine, err := s.st.ResolveMachine("down-box")
	if err != nil {
		t.Fatalf("ResolveMachine(down-box): %v", err)
	}
	if machine.ConsecutiveFailures != 1 {
		t.Errorf("ConsecutiveFailures = %d, want 1", machine.ConsecutiveFailures)
	}
	if machine.LastError == "" {
		t.Error("LastError is empty, want failure message")
	}
	if machine.LastSeenAt != nil {
		t.Errorf("LastSeenAt = %v, want nil after failure", *machine.LastSeenAt)
	}

	fake.setInfoStatus(http.StatusOK)
	fake.addSession(newFakeOpenCodeSession(t, "ses_after", 2000, "proj", "after failure"))
	ingested, err = s.PullOnce(context.Background(), target)
	if err != nil {
		t.Fatalf("PullOnce() after recovery error = %v", err)
	}
	if ingested != 1 {
		t.Errorf("PullOnce() after recovery ingested = %d, want 1", ingested)
	}

	machine, err = s.st.ResolveMachine("down-box")
	if err != nil {
		t.Fatalf("ResolveMachine(down-box) after recovery: %v", err)
	}
	if machine.ConsecutiveFailures != 0 {
		t.Errorf("ConsecutiveFailures after recovery = %d, want 0", machine.ConsecutiveFailures)
	}
	if machine.LastError != "" {
		t.Errorf("LastError after recovery = %q, want empty", machine.LastError)
	}
	if machine.LastSeenAt == nil || *machine.LastSeenAt <= 0 {
		t.Errorf("LastSeenAt after recovery = %v, want recent timestamp", machine.LastSeenAt)
	}
	if machine.Hostname != "box-host" || machine.OpencodeVersion != "2.6.7" {
		t.Errorf("machine info after recovery = hostname %q version %q", machine.Hostname, machine.OpencodeVersion)
	}
}

func TestPullUsesConfiguredNameForMachine(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "cn-host", "2.6.8")
	fake.addSession(newFakeOpenCodeSession(t, "ses_cn", 2000, "p-cn", "cn title"))
	upstream := newFakePullServer(t, fake)
	const targetName = "Web 服务器"
	s := openTestServer(t, Config{
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             targetName,
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	})

	machines, err := s.st.ListMachines(false)
	if err != nil {
		t.Fatalf("ListMachines(): %v", err)
	}
	if len(machines) != 1 || machines[0].DisplayName != targetName {
		t.Fatalf("machines after New = %+v, want display_name %q", machines, targetName)
	}
	machine := machines[0]

	ingested, err := s.PullOnce(context.Background(), s.cfg.PullTargets[0])
	if err != nil {
		t.Fatalf("PullOnce() error = %v", err)
	}
	if ingested != 1 {
		t.Fatalf("PullOnce() ingested = %d, want 1", ingested)
	}

	machine, err = s.st.ResolveMachine(targetName)
	if err != nil {
		t.Fatalf("ResolveMachine(%q): %v", targetName, err)
	}
	if machine.DisplayName != targetName {
		t.Errorf("machine display_name = %q, want %q", machine.DisplayName, targetName)
	}

	records, err := s.repo.Records()
	if err != nil {
		t.Fatalf("repo.Records(): %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("manifest records = %d, want 1", len(records))
	}
	rec := records[0]
	if rec.MachineID != machine.MachineID {
		t.Errorf("record machine_id = %q, want %q", rec.MachineID, machine.MachineID)
	}
	if rec.Source != "pull" || rec.SessionID != "ses_cn" || rec.Hostname != "cn-host" ||
		rec.ProjectID != "p-cn" || rec.Directory != "/work/p-cn" || rec.SessionUpdated != 2000 {
		t.Errorf("pull manifest record = %+v", rec)
	}
	if _, _, ok, err := s.idx.Latest(machine.MachineID, "ses_cn"); err != nil || !ok {
		t.Errorf("index Latest(machine, ses_cn) ok=%v err=%v, want present", ok, err)
	}
}

func TestPullTargetStableAcrossRenameAndRestart(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "stable-host", "2.6.7")
	fake.addSession(newFakeOpenCodeSession(t, "ses_first", 2000, "p1", "first"))
	upstream := newFakePullServer(t, fake)
	root := t.TempDir()
	cfg := Config{
		DataDir:  root,
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "Web 服务器",
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	machines, err := s.st.ListMachines(false)
	if err != nil {
		s.Close()
		t.Fatalf("ListMachines() error = %v", err)
	}
	if len(machines) != 1 || machines[0].DisplayName != "Web 服务器" {
		s.Close()
		t.Fatalf("machines after New = %+v", machines)
	}
	machineID := machines[0].MachineID
	if err := s.st.RenameMachine(machineID, "Renamed Web"); err != nil {
		s.Close()
		t.Fatalf("RenameMachine() error = %v", err)
	}

	ingested, err := s.PullOnce(context.Background(), s.cfg.PullTargets[0])
	if err != nil {
		s.Close()
		t.Fatalf("PullOnce() after rename error = %v", err)
	}
	if ingested != 1 {
		t.Errorf("PullOnce() after rename ingested = %d, want 1", ingested)
	}
	records, err := s.repo.Records()
	if err != nil || len(records) != 1 || records[0].MachineID != machineID {
		t.Errorf("records after rename pull = %+v, %v; want machine %s", records, err, machineID)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	// Restart with the original YAML target name must keep the same binding.
	s2, err := New(cfg)
	if err != nil {
		t.Fatalf("second New() error = %v", err)
	}
	defer s2.Close()
	machines, err = s2.st.ListMachines(false)
	if err != nil {
		t.Fatalf("ListMachines() after restart error = %v", err)
	}
	if len(machines) != 1 || machines[0].MachineID != machineID || machines[0].DisplayName != "Renamed Web" {
		t.Fatalf("machines after restart = %+v, want id %s named Renamed Web", machines, machineID)
	}
	fake.addSession(newFakeOpenCodeSession(t, "ses_second", 3000, "p1", "second"))
	ingested, err = s2.PullOnce(context.Background(), s2.cfg.PullTargets[0])
	if err != nil {
		t.Fatalf("PullOnce() after restart error = %v", err)
	}
	if ingested != 1 {
		t.Errorf("PullOnce() after restart ingested = %d, want 1", ingested)
	}
	records, err = s2.repo.Records()
	if err != nil || len(records) != 2 {
		t.Fatalf("records after restart pull = %+v, %v; want 2", records, err)
	}
	for _, rec := range records {
		if rec.MachineID != machineID {
			t.Errorf("record machine_id = %q, want %q", rec.MachineID, machineID)
		}
	}
}

func TestPullArchivedTargetFailsClearly(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "archive-host", "2.6.7")
	fake.addSession(newFakeOpenCodeSession(t, "ses_archived", 2000, "p1", "archived target"))
	upstream := newFakePullServer(t, fake)
	s := openTestServer(t, Config{
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "archive-box",
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	})
	machine, err := s.st.ResolveMachine("archive-box")
	if err != nil {
		t.Fatalf("ResolveMachine() error = %v", err)
	}
	if err := s.st.ArchiveMachine(machine.MachineID); err != nil {
		t.Fatalf("ArchiveMachine() error = %v", err)
	}
	ingested, err := s.PullOnce(context.Background(), s.cfg.PullTargets[0])
	if err == nil {
		t.Fatal("PullOnce() for archived machine succeeded, want error")
	}
	if !strings.Contains(err.Error(), "archived") {
		t.Errorf("PullOnce() error = %q, want mention archived", err.Error())
	}
	if ingested != 0 {
		t.Errorf("PullOnce() ingested = %d, want 0", ingested)
	}
	if got := fake.exportCallCount(); got != 0 {
		t.Errorf("export calls = %d, want 0", got)
	}
	records, err := s.repo.Records()
	if err != nil || len(records) != 0 {
		t.Errorf("records = %+v, %v; want none", records, err)
	}
}

func TestPullTargetConfigMachineID(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "prebound-host", "2.6.7")
	fake.addSession(newFakeOpenCodeSession(t, "ses_prebound", 2000, "p1", "prebound"))
	upstream := newFakePullServer(t, fake)

	root := t.TempDir()
	st, err := state.Open(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	pre, err := st.AddMachine("Registered Pull Box", "pull")
	if err != nil {
		st.Close()
		t.Fatalf("AddMachine() error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("state.Close() error = %v", err)
	}

	s := openTestServer(t, Config{
		DataDir:  root,
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "yaml-target-name",
			MachineID:        pre.MachineID,
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	})
	ingested, err := s.PullOnce(context.Background(), s.cfg.PullTargets[0])
	if err != nil {
		t.Fatalf("PullOnce() error = %v", err)
	}
	if ingested != 1 {
		t.Errorf("PullOnce() ingested = %d, want 1", ingested)
	}
	records, err := s.repo.Records()
	if err != nil || len(records) != 1 || records[0].MachineID != pre.MachineID {
		t.Errorf("records = %+v, %v; want machine %s", records, err, pre.MachineID)
	}
	got, err := s.st.GetMachine(pre.MachineID)
	if err != nil || got.DisplayName != "Registered Pull Box" {
		t.Errorf("machine = %+v, %v; want display Registered Pull Box", got, err)
	}
}

func TestMachineModeInferenceBothSources(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "dual-host", "2.6.7")
	fake.addSession(newFakeOpenCodeSession(t, "ses_pull_side", 2000, "p1", "pull side"))
	upstream := newFakePullServer(t, fake)
	s := openTestServer(t, Config{
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "dual-box",
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	})
	if _, err := s.PullOnce(context.Background(), s.cfg.PullTargets[0]); err != nil {
		t.Fatalf("PullOnce() error = %v", err)
	}
	machine, err := s.st.ResolveMachine("dual-box")
	if err != nil || machine.Mode != "pull" {
		t.Fatalf("machine after pull = %+v, %v; want mode pull", machine, err)
	}
	token, _, err := s.st.CreateToken(machine.MachineID)
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	raw := makeRawDoc(t, testDoc{
		SessionID: "ses_push_side", ProjectID: "p1", Title: "push side", Updated: 3000,
		Messages: []map[string]any{userMessage("m1", "hello", 2900)},
	})
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ingest", strings.NewReader(string(ingestBody("dual-host", "v0.0.1", raw))))
	if err != nil {
		t.Fatalf("NewRequest() error = %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/ingest: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("push ingest status = %d, body = %s", resp.StatusCode, body)
	}
	machine, err = s.st.GetMachine(machine.MachineID)
	if err != nil || machine.Mode != "both" {
		t.Errorf("machine after pull+push = %+v, %v; want mode both", machine, err)
	}
}

func TestRunStartsPullImmediately(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "run-host", "2.6.9")
	fake.addSession(newFakeOpenCodeSession(t, "ses_run", 3000, "p-run", "run title"))
	upstream := newFakePullServer(t, fake)
	s := openTestServer(t, Config{
		Addr:     "127.0.0.1:0",
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "run-box",
			URL:              upstream.URL,
			OpencodePassword: "pw",
			Interval:         time.Hour,
		}},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for {
		records, err := s.repo.Records()
		if err != nil {
			t.Fatalf("repo.Records(): %v", err)
		}
		if len(records) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not pull immediately")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestPullCanceledContextDoesNotRecordFailure(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "cancel-host", "2.6.7")
	fake.addSession(newFakeOpenCodeSession(t, "ses_cancel", 2000, "p", "cancel test"))
	upstream := newFakePullServer(t, fake)
	s := openTestServer(t, Config{
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "cancel-box",
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	})
	target := s.cfg.PullTargets[0]
	if _, err := s.PullOnce(context.Background(), target); err != nil {
		t.Fatalf("initial PullOnce() error = %v", err)
	}
	machine, err := s.st.ResolveMachine("cancel-box")
	if err != nil {
		t.Fatalf("ResolveMachine() error = %v", err)
	}
	if machine.LastSeenAt == nil || machine.ConsecutiveFailures != 0 || machine.LastError != "" {
		t.Fatalf("machine before cancel = %+v, want healthy", machine)
	}
	lastSeen := *machine.LastSeenAt

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.PullOnce(ctx, target); err == nil {
		t.Fatal("PullOnce(canceled) error = nil, want error")
	}
	machine, err = s.st.GetMachine(machine.MachineID)
	if err != nil {
		t.Fatalf("GetMachine() error = %v", err)
	}
	if machine.ConsecutiveFailures != 0 {
		t.Errorf("ConsecutiveFailures after canceled pull = %d, want 0", machine.ConsecutiveFailures)
	}
	if machine.LastError != "" {
		t.Errorf("LastError after canceled pull = %q, want empty", machine.LastError)
	}
	if machine.LastSeenAt == nil || *machine.LastSeenAt != lastSeen {
		t.Errorf("LastSeenAt after canceled pull = %v, want unchanged %d", machine.LastSeenAt, lastSeen)
	}
}

func TestPullRejectsExportSessionIDMismatch(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "mismatch-host", "2.6.7")
	wrongRaw := makeRawDoc(t, testDoc{
		SessionID: "ses_other",
		ProjectID: "p",
		Title:     "wrong session",
		Updated:   2000,
		Messages:  []map[string]any{userMessage("m_other", "other body", 1900)},
	})
	fake.addSession(fakeOpenCodeSession{ID: "ses_listed", ProjectID: "p", Title: "listed", Updated: 2000, Raw: wrongRaw})
	upstream := newFakePullServer(t, fake)
	s := openTestServer(t, Config{
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "mismatch-box",
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	})
	target := s.cfg.PullTargets[0]
	ingested, err := s.PullOnce(context.Background(), target)
	if err == nil {
		t.Fatal("PullOnce() with mismatched export info.id succeeded, want error")
	}
	if !strings.Contains(err.Error(), "does not match") {
		t.Errorf("PullOnce() error = %q, want id mismatch error", err)
	}
	if ingested != 0 {
		t.Errorf("PullOnce() ingested = %d, want 0", ingested)
	}
	records, err := s.repo.Records()
	if err != nil {
		t.Fatalf("Records() error = %v", err)
	}
	if len(records) != 0 {
		t.Errorf("manifest records after mismatch = %+v, want none", records)
	}
	if n, err := s.idx.CountSessions(""); err != nil || n != 0 {
		t.Errorf("indexed sessions after mismatch = %d, %v; want 0", n, err)
	}
	machine, err := s.st.ResolveMachine("mismatch-box")
	if err != nil {
		t.Fatalf("ResolveMachine() error = %v", err)
	}
	if machine.ConsecutiveFailures != 1 || !strings.Contains(machine.LastError, "does not match") {
		t.Errorf("machine after mismatch = failures %d last_error %q, want 1 / mismatch", machine.ConsecutiveFailures, machine.LastError)
	}
}

func TestPullPreservesOriginalErrorChain(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/info" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"version":`)
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	s := openTestServer(t, Config{
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "chain-box",
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	})
	_, err := s.PullOnce(context.Background(), s.cfg.PullTargets[0])
	if err == nil {
		t.Fatal("PullOnce() error = nil, want JSON decode error")
	}
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Errorf("PullOnce() error = %v, want wrapped *json.SyntaxError in chain", err)
	}
}

func TestRunIsolatesFailingPullTarget(t *testing.T) {
	failing := newFakeOpenCodeServer(t, "failing-host", "2.6.7")
	failing.setInfoStatus(http.StatusInternalServerError)
	failingUpstream := newFakePullServer(t, failing)

	healthy := newFakeOpenCodeServer(t, "healthy-host", "2.6.8")
	healthy.addSession(newFakeOpenCodeSession(t, "ses_healthy", 3000, "p", "healthy"))
	healthyUpstream := newFakePullServer(t, healthy)

	s := openTestServer(t, Config{
		Addr:     "127.0.0.1:0",
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{
			{Name: "failing-box", URL: failingUpstream.URL, OpencodePassword: "pw", Interval: time.Hour},
			{Name: "healthy-box", URL: healthyUpstream.URL, OpencodePassword: "pw", Interval: time.Hour},
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	waitForRecord(t, s, "ses_healthy", 3*time.Second)
	deadline := time.Now().Add(3 * time.Second)
	for {
		failingMachine, err := s.st.ResolveMachine("failing-box")
		if err == nil && failingMachine.ConsecutiveFailures > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("failing target did not record failure: machine=%+v err=%v", failingMachine, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	healthyMachine, err := s.st.ResolveMachine("healthy-box")
	if err != nil {
		t.Fatalf("ResolveMachine(healthy-box): %v", err)
	}
	if healthyMachine.LastError != "" || healthyMachine.ConsecutiveFailures != 0 {
		t.Errorf("healthy target affected by failing target: %+v", healthyMachine)
	}
	if healthyMachine.LastSeenAt == nil {
		t.Error("healthy target LastSeenAt is nil, want successful pull")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}
