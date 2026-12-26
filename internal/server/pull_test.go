package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeOpenCodeSession struct {
	ID        string
	ProjectID string
	Title     string
	Updated   int64
	Raw       []byte
}

type fakeOpenCodeServer struct {
	t           *testing.T
	mu          sync.Mutex
	hostname    string
	version     string
	infoStatus  int
	sessions    []fakeOpenCodeSession
	exportCalls int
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
