package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/state"
)

const testOpsToken = "ops-secret"

func newTestConfig(t *testing.T) Config {
	t.Helper()
	return Config{DataDir: t.TempDir(), APIToken: testOpsToken}
}

func openTestServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	return s
}

func startTestHTTP(t *testing.T, s *Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func addMachineWithToken(t *testing.T, s *Server, name, mode string) (state.Machine, string) {
	t.Helper()
	m, err := s.st.AddMachine(name, mode)
	if err != nil {
		t.Fatalf("AddMachine(%q) error = %v", name, err)
	}
	token, _, err := s.st.CreateToken(m.MachineID)
	if err != nil {
		t.Fatalf("CreateToken(%q) error = %v", name, err)
	}
	return m, token
}

type testDoc struct {
	SessionID string
	ProjectID string
	Directory string
	Title     string
	Updated   int64
	Messages  []map[string]any
}

func makeRawDoc(t *testing.T, d testDoc) []byte {
	t.Helper()
	if d.ProjectID == "" {
		d.ProjectID = "proj"
	}
	if d.Directory == "" {
		d.Directory = "/work/" + d.ProjectID
	}
	if d.Updated == 0 {
		d.Updated = 1000
	}
	msgs := d.Messages
	if msgs == nil {
		msgs = []map[string]any{}
	}
	info := map[string]any{
		"id":        d.SessionID,
		"projectID": d.ProjectID,
		"title":     d.Title,
		"agent":     "build",
		"outcome":   "succeeded",
		"model":     map[string]any{"id": "claude", "providerID": "anthropic"},
		"cost":      0.5,
		"tokens": map[string]any{
			"input": 10, "output": 20,
			"cache": map[string]any{"read": 1, "write": 2},
		},
		"time":     map[string]any{"created": d.Updated - 10, "updated": d.Updated},
		"location": map[string]any{"directory": d.Directory},
	}
	raw, err := json.Marshal(map[string]any{"info": info, "messages": msgs})
	if err != nil {
		t.Fatalf("marshal doc: %v", err)
	}
	return raw
}

func userMessage(id, text string, created int64) map[string]any {
	return map[string]any{
		"id":   id,
		"type": "user",
		"text": text,
		"time": map[string]any{"created": created},
	}
}

func ingestBody(hostname, version string, raw []byte) []byte {
	h, _ := json.Marshal(hostname)
	v, _ := json.Marshal(version)
	var buf bytes.Buffer
	buf.WriteString(`{"hostname":`)
	buf.Write(h)
	buf.WriteString(`,"agent_version":`)
	buf.Write(v)
	buf.WriteString(`,"data":`)
	buf.Write(raw)
	buf.WriteString(`}`)
	return buf.Bytes()
}

func hashHex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func doRequest(t *testing.T, ts *httptest.Server, method, path, token string, body []byte) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("NewRequest(%s %s): %v", method, path, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp, respBody
}

type ingestResult struct {
	Hash      string `json:"hash"`
	Duplicate bool   `json:"duplicate"`
}

func mustIngest(t *testing.T, ts *httptest.Server, token, hostname string, raw []byte) ingestResult {
	t.Helper()
	resp, body := doRequest(t, ts, http.MethodPost, "/api/v1/ingest", token, ingestBody(hostname, "v0.0.1", raw))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ingest status = %d, body = %s", resp.StatusCode, body)
	}
	var out ingestResult
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode ingest response %q: %v", body, err)
	}
	return out
}

func errorMessage(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("decode error response %q: %v", body, err)
	}
	if e.Error == "" {
		t.Errorf("error response %q has empty error message", body)
	}
	return e.Error
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(name, contents string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return path
	}

	cfg, err := LoadConfig(write("server.yaml", `
addr: 127.0.0.1:9090
data_dir: /tmp/ocs-data
api_token: secret
pull_targets:
  - name: box
    url: http://box:4096
    machine_id: prebound-id
    opencode_password: pw
    interval: 5m
  - name: default-box
    url: http://default:4096
    interval: 90s
  - name: no-interval
    url: http://no-interval:4096
`))
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.Addr != "127.0.0.1:9090" || cfg.DataDir != "/tmp/ocs-data" || cfg.APIToken != "secret" {
		t.Errorf("cfg top-level = %+v", cfg)
	}
	if len(cfg.PullTargets) != 3 {
		t.Fatalf("len(PullTargets) = %d, want 3", len(cfg.PullTargets))
	}
	p0 := cfg.PullTargets[0]
	if p0.Name != "box" || p0.URL != "http://box:4096" || p0.MachineID != "prebound-id" ||
		p0.OpencodePassword != "pw" || p0.Interval != 5*time.Minute {
		t.Errorf("PullTargets[0] = %+v", p0)
	}
	if got := cfg.PullTargets[1].Interval; got != 90*time.Second {
		t.Errorf("PullTargets[1].Interval = %v, want 90s", got)
	}
	if got := cfg.PullTargets[2].Interval; got != 5*time.Minute {
		t.Errorf("PullTargets[2].Interval = %v, want default 5m", got)
	}

	defaults, err := LoadConfig(write("defaults.yaml", "data_dir: /tmp/other\n"))
	if err != nil {
		t.Fatalf("LoadConfig(defaults) error = %v", err)
	}
	if defaults.Addr != "127.0.0.1:8080" {
		t.Errorf("default Addr = %q, want 127.0.0.1:8080", defaults.Addr)
	}

	if _, err := LoadConfig(write("bad.yaml", "pull_targets:\n  - name: x\n    interval: nonsense\n")); err == nil {
		t.Error("LoadConfig(invalid duration) succeeded, want error")
	}
	if _, err := LoadConfig(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Error("LoadConfig(missing file) succeeded, want error")
	}
}

func TestNewOpensStoresAndEnsuresPullTargets(t *testing.T) {
	cfg := Config{
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{
			{Name: "pull-box", URL: "http://127.0.0.1:4096"},
		},
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if s.cfg.Addr != "127.0.0.1:8080" {
		t.Errorf("default cfg.Addr = %q, want 127.0.0.1:8080", s.cfg.Addr)
	}
	if got := s.cfg.PullTargets[0].Interval; got != 5*time.Minute {
		t.Errorf("default pull interval = %v, want 5m", got)
	}
	machines, err := s.st.ListMachines(false)
	if err != nil {
		t.Fatalf("ListMachines() error = %v", err)
	}
	if len(machines) != 1 || machines[0].DisplayName != "pull-box" || machines[0].Mode != "pull" {
		t.Fatalf("machines after New = %+v, want pull-box mode pull", machines)
	}
	firstID := machines[0].MachineID
	if err := s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	again, err := New(cfg)
	if err != nil {
		t.Fatalf("second New() error = %v", err)
	}
	defer again.Close()
	machines, err = again.st.ListMachines(false)
	if err != nil {
		t.Fatalf("ListMachines() second error = %v", err)
	}
	if len(machines) != 1 || machines[0].MachineID != firstID {
		t.Errorf("machines after second New = %+v, want one machine with id %s", machines, firstID)
	}
}

func TestIngestRequiresAgentToken(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m, token := addMachineWithToken(t, s, "laptop", "push")
	raw := makeRawDoc(t, testDoc{
		SessionID: "ses_1",
		Title:     "First",
		Updated:   1000,
		Messages:  []map[string]any{userMessage("msg_1", "hello", 900)},
	})

	resp, body := doRequest(t, ts, http.MethodPost, "/api/v1/ingest", "", ingestBody("laptop-host", "v0.0.1", raw))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("ingest without token status = %d, want 401", resp.StatusCode)
	}
	errorMessage(t, body)

	resp, body = doRequest(t, ts, http.MethodPost, "/api/v1/ingest", "wrong-token", ingestBody("laptop-host", "v0.0.1", raw))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("ingest with bad token status = %d, want 401", resp.StatusCode)
	}
	errorMessage(t, body)

	res := mustIngest(t, ts, token, "laptop-host", raw)
	if res.Hash != hashHex(raw) || res.Duplicate {
		t.Errorf("first ingest = %+v, want hash %s duplicate false", res, hashHex(raw))
	}

	dup := mustIngest(t, ts, token, "laptop-host", raw)
	if dup.Hash != res.Hash || !dup.Duplicate {
		t.Errorf("duplicate ingest = %+v, want hash %s duplicate true", dup, res.Hash)
	}

	records, err := s.repo.Records()
	if err != nil {
		t.Fatalf("Records() error = %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("manifest records = %d, want 1", len(records))
	}
	rec := records[0]
	if rec.Hash != res.Hash || rec.MachineID != m.MachineID || rec.SessionID != "ses_1" ||
		rec.Hostname != "laptop-host" || rec.ProjectID != "proj" || rec.Directory != "/work/proj" ||
		rec.SessionUpdated != 1000 || rec.Source != "push" || rec.AgentVersion != "v0.0.1" || rec.ExportedAt <= 0 {
		t.Errorf("manifest record = %+v", rec)
	}

	got, err := s.repo.Get(res.Hash)
	if err != nil {
		t.Fatalf("repo.Get() error = %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Errorf("archived raw bytes differ from ingested raw")
	}

	machine, err := s.st.GetMachine(m.MachineID)
	if err != nil {
		t.Fatalf("GetMachine() error = %v", err)
	}
	if machine.Hostname != "laptop-host" {
		t.Errorf("machine.Hostname = %q, want laptop-host", machine.Hostname)
	}
	if machine.LastSeenAt == nil || *machine.LastSeenAt <= 0 {
		t.Errorf("machine.LastSeenAt = %v, want recent timestamp", machine.LastSeenAt)
	}
	if machine.ConsecutiveFailures != 0 || machine.LastError != "" {
		t.Errorf("machine health = failures %d error %q, want ok", machine.ConsecutiveFailures, machine.LastError)
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sessions status = %d, body = %s", resp.StatusCode, body)
	}
	var list struct {
		Data []index.SessionSummary `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	if len(list.Data) != 1 || list.Data[0].SessionID != "ses_1" || list.Data[0].Title != "First" {
		t.Errorf("sessions after ingest = %+v", list.Data)
	}
}

func TestOpsRoutesRequireAPIToken(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/machines"},
		{http.MethodPost, "/api/v1/machines/some-id/rename"},
		{http.MethodGet, "/api/v1/agent/state"},
		{http.MethodGet, "/api/v1/sessions"},
		{http.MethodGet, "/api/v1/sessions/ses_x"},
		{http.MethodGet, "/api/v1/sessions/ses_x/raw"},
		{http.MethodGet, "/api/v1/search?q=hello"},
		{http.MethodGet, "/api/v1/stats?group_by=machine"},
		{http.MethodPost, "/api/v1/restores"},
	}
	for _, rt := range routes {
		for _, tok := range []string{"", "wrong-token"} {
			name := rt.method + " " + rt.path
			if tok == "" {
				name += " (no token)"
			} else {
				name += " (wrong token)"
			}
			t.Run(name, func(t *testing.T) {
				resp, body := doRequest(t, ts, rt.method, rt.path, tok, []byte(`{}`))
				if resp.StatusCode != http.StatusUnauthorized {
					t.Errorf("status = %d, want 401", resp.StatusCode)
				}
				errorMessage(t, body)
			})
		}
	}
}

func TestReadAPIsAfterIngest(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	mA, tokA := addMachineWithToken(t, s, "Machine-A", "push")
	mB, tokB := addMachineWithToken(t, s, "machine-b", "push")

	rawA := makeRawDoc(t, testDoc{
		SessionID: "ses_a", ProjectID: "proj-a", Title: "Alpha", Updated: 3000,
		Messages: []map[string]any{
			userMessage("m1", "登录失败排查", 2900),
			userMessage("m2", "second message", 2950),
		},
	})
	rawAmbA := makeRawDoc(t, testDoc{
		SessionID: "ses_amb", ProjectID: "proj-a", Title: "Amb A", Updated: 1000,
		Messages: []map[string]any{userMessage("m1", "shared from a", 900)},
	})
	rawB := makeRawDoc(t, testDoc{
		SessionID: "ses_b", ProjectID: "proj-b", Title: "Beta", Updated: 2000,
		Messages: []map[string]any{userMessage("m1", "beta body", 1900)},
	})
	rawAmbB := makeRawDoc(t, testDoc{
		SessionID: "ses_amb", ProjectID: "proj-b", Title: "Amb B", Updated: 1500,
		Messages: []map[string]any{userMessage("m1", "shared from b", 1400)},
	})

	resA := mustIngest(t, ts, tokA, "host-a", rawA)
	mustIngest(t, ts, tokA, "host-a", rawAmbA)
	mustIngest(t, ts, tokB, "host-b", rawB)
	resAmbB := mustIngest(t, ts, tokB, "host-b", rawAmbB)

	// Machines list includes both machines with refreshed hostnames.
	resp, body := doRequest(t, ts, http.MethodGet, "/api/v1/machines", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("machines status = %d body = %s", resp.StatusCode, body)
	}
	var machinesResp struct {
		Data []state.Machine `json:"data"`
	}
	if err := json.Unmarshal(body, &machinesResp); err != nil {
		t.Fatalf("decode machines: %v", err)
	}
	if len(machinesResp.Data) != 2 {
		t.Fatalf("machines len = %d, want 2", len(machinesResp.Data))
	}
	hosts := map[string]string{}
	for _, m := range machinesResp.Data {
		hosts[m.DisplayName] = m.Hostname
	}
	if hosts["Machine-A"] != "host-a" || hosts["machine-b"] != "host-b" {
		t.Errorf("machine hostnames = %v", hosts)
	}

	// Session list filtering by display_name.
	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions?machine="+url.QueryEscape("Machine-A"), testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sessions?machine status = %d body = %s", resp.StatusCode, body)
	}
	var listResp struct {
		Data []index.SessionSummary `json:"data"`
	}
	if err := json.Unmarshal(body, &listResp); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	if len(listResp.Data) != 2 {
		t.Fatalf("sessions for Machine-A len = %d, want 2", len(listResp.Data))
	}
	for _, sm := range listResp.Data {
		if sm.MachineID != mA.MachineID {
			t.Errorf("session %s machine_id = %s, want %s", sm.SessionID, sm.MachineID, mA.MachineID)
		}
	}
	if listResp.Data[0].SessionID != "ses_a" || listResp.Data[1].SessionID != "ses_amb" {
		t.Errorf("sessions order = %s, %s; want ses_a, ses_amb", listResp.Data[0].SessionID, listResp.Data[1].SessionID)
	}

	// List pagination.
	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions?limit=1&offset=1", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sessions pagination status = %d body = %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &listResp); err != nil {
		t.Fatalf("decode paginated sessions: %v", err)
	}
	if len(listResp.Data) != 1 || listResp.Data[0].SessionID != "ses_b" {
		t.Errorf("sessions limit=1 offset=1 = %+v, want ses_b", listResp.Data)
	}

	// Single session lookup by machine and across machines.
	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions/ses_a?machine=Machine-A", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("single session status = %d body = %s", resp.StatusCode, body)
	}
	var oneResp struct {
		Data index.SessionSummary `json:"data"`
	}
	if err := json.Unmarshal(body, &oneResp); err != nil {
		t.Fatalf("decode single session: %v", err)
	}
	if oneResp.Data.SessionID != "ses_a" || oneResp.Data.Title != "Alpha" || oneResp.Data.LatestHash != resA.Hash {
		t.Errorf("single session = %+v", oneResp.Data)
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions/ses_a", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unique session without machine status = %d body = %s", resp.StatusCode, body)
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions/ses_amb", testOpsToken, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("ambiguous session status = %d, want 409; body = %s", resp.StatusCode, body)
	}
	var ambResp struct {
		Error      string   `json:"error"`
		Candidates []string `json:"candidates"`
	}
	if err := json.Unmarshal(body, &ambResp); err != nil {
		t.Fatalf("decode ambiguous response: %v", err)
	}
	if ambResp.Error != "ambiguous machine" {
		t.Errorf("ambiguous error = %q, want ambiguous machine", ambResp.Error)
	}
	if len(ambResp.Candidates) != 2 {
		t.Fatalf("candidates = %v, want 2", ambResp.Candidates)
	}
	hasA, hasB := false, false
	for _, c := range ambResp.Candidates {
		if c == "Machine-A" {
			hasA = true
		}
		if c == "machine-b" {
			hasB = true
		}
	}
	if !hasA || !hasB {
		t.Errorf("candidates = %v, want Machine-A and machine-b", ambResp.Candidates)
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions/ses_amb?machine=machine-b", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disambiguated session status = %d body = %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &oneResp); err != nil {
		t.Fatalf("decode disambiguated session: %v", err)
	}
	if oneResp.Data.Title != "Amb B" || oneResp.Data.MachineID != mB.MachineID || oneResp.Data.LatestHash != resAmbB.Hash {
		t.Errorf("disambiguated session = %+v", oneResp.Data)
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions/missing?machine=Machine-A", testOpsToken, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing session status = %d, want 404", resp.StatusCode)
	}
	errorMessage(t, body)

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions/ses_a?machine=unknown-box", testOpsToken, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown machine status = %d, want 404; body = %s", resp.StatusCode, body)
	}
	errorMessage(t, body)

	// Raw bytes and headers.
	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions/ses_a/raw?machine=Machine-A", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("raw status = %d, want 200; body = %s", resp.StatusCode, body)
	}
	if !bytes.Equal(body, rawA) {
		t.Errorf("raw body differs from ingested raw (len %d vs %d)", len(body), len(rawA))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("raw Content-Type = %q, want application/json", ct)
	}
	if h := resp.Header.Get("X-Archive-Hash"); h != resA.Hash {
		t.Errorf("X-Archive-Hash = %q, want %q", h, resA.Hash)
	}
	summaryHeader := resp.Header.Get("X-Session-Summary")
	var headerSummary index.SessionSummary
	if err := json.Unmarshal([]byte(summaryHeader), &headerSummary); err != nil {
		t.Fatalf("decode X-Session-Summary %q: %v", summaryHeader, err)
	}
	if headerSummary.SessionID != "ses_a" || headerSummary.LatestHash != resA.Hash || headerSummary.Title != "Alpha" {
		t.Errorf("X-Session-Summary = %+v", headerSummary)
	}
	if strings.Contains(summaryHeader, "\n") {
		t.Errorf("X-Session-Summary is not compact JSON: %q", summaryHeader)
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions/ses_b/raw", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, rawB) {
		t.Errorf("unique raw status = %d bytes equal = %v", resp.StatusCode, bytes.Equal(body, rawB))
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions/ses_amb/raw", testOpsToken, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("ambiguous raw status = %d, want 409", resp.StatusCode)
	}
	errorMessage(t, body)

	// Search hits Chinese text (short query uses LIKE fallback).
	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/search?q="+url.QueryEscape("登录"), testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("search status = %d body = %s", resp.StatusCode, body)
	}
	var searchResp struct {
		Data []index.MessageHit `json:"data"`
	}
	if err := json.Unmarshal(body, &searchResp); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if len(searchResp.Data) != 1 {
		t.Fatalf("search hits = %+v, want 1", searchResp.Data)
	}
	hit := searchResp.Data[0]
	if hit.SessionID != "ses_a" || hit.MessageID != "m1" || hit.SessionTitle != "Alpha" || !strings.Contains(hit.Text, "登录") {
		t.Errorf("search hit = %+v", hit)
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/search?q="+url.QueryEscape("登录")+"&machine=machine-b", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("filtered search status = %d body = %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &searchResp); err != nil {
		t.Fatalf("decode filtered search: %v", err)
	}
	if len(searchResp.Data) != 0 {
		t.Errorf("filtered search hits = %+v, want none", searchResp.Data)
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/search", testOpsToken, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("search without q status = %d, want 400", resp.StatusCode)
	}
	errorMessage(t, body)

	// Stats grouped by machine and project.
	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/stats?group_by=machine", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stats status = %d body = %s", resp.StatusCode, body)
	}
	var statsResp struct {
		Data []index.StatRow `json:"data"`
	}
	if err := json.Unmarshal(body, &statsResp); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if len(statsResp.Data) != 2 {
		t.Fatalf("stats rows = %+v, want 2", statsResp.Data)
	}
	byMachine := map[string]index.StatRow{}
	for _, row := range statsResp.Data {
		byMachine[row.Key] = row
	}
	if row := byMachine[mA.MachineID]; row.Sessions != 2 || row.Messages != 3 {
		t.Errorf("machine A stats = %+v, want 2 sessions / 3 messages", row)
	}
	if row := byMachine[mB.MachineID]; row.Sessions != 2 || row.Messages != 2 {
		t.Errorf("machine B stats = %+v, want 2 sessions / 2 messages", row)
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/stats?group_by=project", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("project stats status = %d body = %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &statsResp); err != nil {
		t.Fatalf("decode project stats: %v", err)
	}
	if len(statsResp.Data) != 2 {
		t.Errorf("project stats rows = %+v, want 2", statsResp.Data)
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/stats?from=2500&to=4000&group_by=machine", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("time-filtered stats status = %d body = %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &statsResp); err != nil {
		t.Fatalf("decode time-filtered stats: %v", err)
	}
	if len(statsResp.Data) != 1 || statsResp.Data[0].Key != mA.MachineID || statsResp.Data[0].Sessions != 1 {
		t.Errorf("time-filtered stats = %+v", statsResp.Data)
	}

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/stats?group_by=bogus", testOpsToken, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("invalid group_by status = %d, want 400", resp.StatusCode)
	}
	errorMessage(t, body)
}

func TestRestoreAuditRecord(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m, _ := addMachineWithToken(t, s, "restore-box", "both")

	body := []byte(`{"session_id":"ses_r","machine":"restore-box","hash":"abc123","to_target":"local","result":"ok"}`)
	resp, respBody := doRequest(t, ts, http.MethodPost, "/api/v1/restores", testOpsToken, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("restore audit status = %d, want 200; body = %s", resp.StatusCode, respBody)
	}

	dbPath := filepath.Join(s.cfg.DataDir, "state.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open state db: %v", err)
	}
	defer db.Close()

	var sessionID, fromMachineID, hash, toTarget, result string
	var rowTime int64
	err = db.QueryRow(
		`SELECT session_id, COALESCE(from_machine_id, ''), COALESCE(hash, ''), to_target, time, result
		   FROM restores ORDER BY id DESC LIMIT 1`,
	).Scan(&sessionID, &fromMachineID, &hash, &toTarget, &rowTime, &result)
	if err != nil {
		t.Fatalf("query restores: %v", err)
	}
	if sessionID != "ses_r" || fromMachineID != m.MachineID || hash != "abc123" ||
		toTarget != "local" || result != "ok" || rowTime <= 0 {
		t.Errorf("restore row = %q %q %q %q %d %q", sessionID, fromMachineID, hash, toTarget, rowTime, result)
	}

	// Without machine, from_machine_id stays empty.
	resp, respBody = doRequest(t, ts, http.MethodPost, "/api/v1/restores", testOpsToken,
		[]byte(`{"session_id":"ses_r2","hash":"","to_target":"http://oc:4096","result":"failed"}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("restore audit without machine status = %d, want 200; body = %s", resp.StatusCode, respBody)
	}
	err = db.QueryRow(
		`SELECT session_id, COALESCE(from_machine_id, ''), to_target, result
		   FROM restores ORDER BY id DESC LIMIT 1`,
	).Scan(&sessionID, &fromMachineID, &toTarget, &result)
	if err != nil {
		t.Fatalf("query second restore: %v", err)
	}
	if sessionID != "ses_r2" || fromMachineID != "" || toTarget != "http://oc:4096" || result != "failed" {
		t.Errorf("second restore row = %q %q %q %q", sessionID, fromMachineID, toTarget, result)
	}

	resp, bodyResp := doRequest(t, ts, http.MethodPost, "/api/v1/restores", testOpsToken, []byte(`{"session_id":"","to_target":"local","result":"ok"}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("restore missing session_id status = %d, want 400", resp.StatusCode)
	}
	errorMessage(t, bodyResp)

	resp, bodyResp = doRequest(t, ts, http.MethodPost, "/api/v1/restores", testOpsToken, []byte(`{not json`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("restore malformed JSON status = %d, want 400", resp.StatusCode)
	}
	errorMessage(t, bodyResp)
}

func TestIngestRejectsMalformedData(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	_, token := addMachineWithToken(t, s, "bad-box", "push")

	badRaw := []byte(`{"info":{"id":"ses_bad","projectID":"p1","time":{"updated":100}},"messages":[]}`)
	resp, body := doRequest(t, ts, http.MethodPost, "/api/v1/ingest", token, ingestBody("bad-host", "v0.0.1", badRaw))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("malformed data status = %d, want 400; body = %s", resp.StatusCode, body)
	}
	errorMessage(t, body)

	records, err := s.repo.Records()
	if err != nil {
		t.Fatalf("Records() error = %v", err)
	}
	if len(records) != 0 {
		t.Errorf("manifest records after malformed ingest = %d, want 0", len(records))
	}
	objectsDir := filepath.Join(s.cfg.DataDir, "objects")
	entries, err := os.ReadDir(objectsDir)
	if err != nil {
		t.Fatalf("ReadDir(objects): %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("objects dir after malformed ingest has %d entries, want 0", len(entries))
	}

	resp, body = doRequest(t, ts, http.MethodPost, "/api/v1/ingest", token, []byte(`{not json`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("malformed envelope status = %d, want 400; body = %s", resp.StatusCode, body)
	}
	errorMessage(t, body)

	records, err = s.repo.Records()
	if err != nil {
		t.Fatalf("Records() second error = %v", err)
	}
	if len(records) != 0 {
		t.Errorf("manifest records after malformed envelope = %d, want 0", len(records))
	}
}

func TestIngestRejectsMalformedMessageIDs(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	_, token := addMachineWithToken(t, s, "badmsg-box", "push")

	validInfo := `{"id":"ses_badmsg","projectID":"p1","location":{"directory":"/tmp/p"},"time":{"updated":100}}`
	cases := []struct {
		name string
		raw  []byte
		want string
	}{
		{
			name: "non-object message",
			raw:  []byte(`{"info":` + validInfo + `,"messages":["oops"]}`),
			want: "must be a JSON object",
		},
		{
			name: "missing message id",
			raw:  []byte(`{"info":` + validInfo + `,"messages":[{"type":"user","text":"hi"}]}`),
			want: "missing id",
		},
		{
			name: "duplicate message id",
			raw:  []byte(`{"info":` + validInfo + `,"messages":[{"id":"m1","type":"user"},{"id":"m1","type":"assistant"}]}`),
			want: "duplicate id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := doRequest(t, ts, http.MethodPost, "/api/v1/ingest", token, ingestBody("badmsg-host", "v0.0.1", tc.raw))
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status = %d, want 400; body = %s", resp.StatusCode, body)
			}
			msg := errorMessage(t, body)
			if !strings.Contains(msg, tc.want) {
				t.Errorf("error = %q, want contains %q", msg, tc.want)
			}
			records, err := s.repo.Records()
			if err != nil {
				t.Fatalf("Records() error = %v", err)
			}
			if len(records) != 0 {
				t.Errorf("manifest records after malformed messages = %d, want 0", len(records))
			}
			entries, err := os.ReadDir(filepath.Join(s.cfg.DataDir, "objects"))
			if err != nil {
				t.Fatalf("ReadDir(objects) error = %v", err)
			}
			if len(entries) != 0 {
				t.Errorf("objects dir after malformed messages has %d entries, want 0", len(entries))
			}
		})
	}
}

func TestSessionSearchFiltersAndCursorPagination(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	_, token := addMachineWithToken(t, s, "api-filter-box", "push")

	mustIngest(t, ts, token, "api-filter-host", makeRawDoc(t, testDoc{
		SessionID: "ses_a", ProjectID: "p1", Title: "Alpha login", Updated: 1000,
		Messages: []map[string]any{userMessage("m1", "登录 alpha", 900)},
	}))
	mustIngest(t, ts, token, "api-filter-host", makeRawDoc(t, testDoc{
		SessionID: "ses_b", ProjectID: "p1", Title: "Beta other", Updated: 2000,
		Messages: []map[string]any{userMessage("m1", "登录 beta", 1900)},
	}))
	mustIngest(t, ts, token, "api-filter-host", makeRawDoc(t, testDoc{
		SessionID: "ses_c", ProjectID: "p2", Title: "Gamma login", Updated: 3000,
		Messages: []map[string]any{userMessage("m1", "登录 gamma", 2900)},
	}))

	type listResp struct {
		Data       []index.SessionSummary `json:"data"`
		NextCursor string                 `json:"next_cursor"`
	}
	getList := func(query string) listResp {
		t.Helper()
		resp, body := doRequest(t, ts, http.MethodGet, "/api/v1/sessions"+query, testOpsToken, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/v1/sessions%s status = %d body = %s", query, resp.StatusCode, body)
		}
		var out listResp
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode sessions response: %v", err)
		}
		return out
	}

	if out := getList("?project_id=p1"); len(out.Data) != 2 || out.Data[0].SessionID != "ses_b" || out.Data[1].SessionID != "ses_a" {
		t.Errorf("project filter = %+v", out.Data)
	}
	if out := getList("?q=Alpha"); len(out.Data) != 1 || out.Data[0].SessionID != "ses_a" {
		t.Errorf("keyword filter = %+v", out.Data)
	}
	if out := getList("?from=1500&to=2500"); len(out.Data) != 1 || out.Data[0].SessionID != "ses_b" {
		t.Errorf("time filter = %+v", out.Data)
	}

	page1 := getList("?limit=2")
	if len(page1.Data) != 2 || page1.Data[0].SessionID != "ses_c" || page1.Data[1].SessionID != "ses_b" {
		t.Fatalf("page1 = %+v", page1.Data)
	}
	if page1.NextCursor == "" {
		t.Fatal("page1 next_cursor is empty, want cursor")
	}
	page2 := getList("?limit=2&cursor=" + url.QueryEscape(page1.NextCursor))
	if len(page2.Data) != 1 || page2.Data[0].SessionID != "ses_a" {
		t.Errorf("page2 = %+v", page2.Data)
	}
	if page2.NextCursor != "" {
		t.Errorf("page2 next_cursor = %q, want empty", page2.NextCursor)
	}

	for _, query := range []string{"?limit=-1", "?offset=-1", "?from=-1", "?to=-1", "?cursor=bad!!", "?limit=abc"} {
		resp, body := doRequest(t, ts, http.MethodGet, "/api/v1/sessions"+query, testOpsToken, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET /api/v1/sessions%s status = %d, want 400; body = %s", query, resp.StatusCode, body)
		}
		errorMessage(t, body)
	}

	// Search filters and trimmed query.
	type searchResp struct {
		Data []index.MessageHit `json:"data"`
	}
	getSearch := func(query string) searchResp {
		t.Helper()
		resp, body := doRequest(t, ts, http.MethodGet, "/api/v1/search"+query, testOpsToken, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/v1/search%s status = %d body = %s", query, resp.StatusCode, body)
		}
		var out searchResp
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode search response: %v", err)
		}
		return out
	}
	if out := getSearch("?q=" + url.QueryEscape(" 登录 ") + "&project_id=p2"); len(out.Data) != 1 || out.Data[0].SessionID != "ses_c" {
		t.Errorf("search project filter = %+v", out.Data)
	}
	if out := getSearch("?q=" + url.QueryEscape("登录") + "&from=1500&to=2500"); len(out.Data) != 1 || out.Data[0].SessionID != "ses_b" {
		t.Errorf("search time filter = %+v", out.Data)
	}
	for _, query := range []string{"?q=x&limit=-1", "?q=x&from=-1", "?q=x&to=-1", "?q=+"} {
		resp, body := doRequest(t, ts, http.MethodGet, "/api/v1/search"+query, testOpsToken, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET /api/v1/search%s status = %d, want 400; body = %s", query, resp.StatusCode, body)
		}
		errorMessage(t, body)
	}
}

func TestRenameMachineEndpoint(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m, _ := addMachineWithToken(t, s, "rename-box", "push")
	other, _ := addMachineWithToken(t, s, "other-box", "push")

	resp, body := doRequest(t, ts, http.MethodPost, "/api/v1/machines/"+m.MachineID+"/rename", testOpsToken,
		[]byte(`{"display_name":"新名字"}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rename status = %d, want 200; body = %s", resp.StatusCode, body)
	}
	var renamed struct {
		Data state.Machine `json:"data"`
	}
	if err := json.Unmarshal(body, &renamed); err != nil {
		t.Fatalf("decode rename response: %v", err)
	}
	if renamed.Data.MachineID != m.MachineID || renamed.Data.DisplayName != "新名字" {
		t.Errorf("rename response = %+v, want id %s name 新名字", renamed.Data, m.MachineID)
	}
	got, err := s.st.ResolveMachine("新名字")
	if err != nil || got.MachineID != m.MachineID {
		t.Errorf("ResolveMachine(新名字) = %+v, %v; want %s", got, err, m.MachineID)
	}

	// Renaming by display-name reference works too.
	resp, body = doRequest(t, ts, http.MethodPost, "/api/v1/machines/other-box/rename", testOpsToken,
		[]byte(`{"display_name":"another-box"}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rename by display name status = %d body = %s", resp.StatusCode, body)
	}
	got, err = s.st.GetMachine(other.MachineID)
	if err != nil || got.DisplayName != "another-box" {
		t.Errorf("renamed other machine = %+v, %v", got, err)
	}

	// Duplicate active name, empty name, unknown machine are rejected.
	resp, body = doRequest(t, ts, http.MethodPost, "/api/v1/machines/"+m.MachineID+"/rename", testOpsToken,
		[]byte(`{"display_name":"another-box"}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("duplicate rename status = %d, want 400; body = %s", resp.StatusCode, body)
	}
	errorMessage(t, body)
	resp, body = doRequest(t, ts, http.MethodPost, "/api/v1/machines/"+m.MachineID+"/rename", testOpsToken,
		[]byte(`{"display_name":"  "}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("empty rename status = %d, want 400; body = %s", resp.StatusCode, body)
	}
	errorMessage(t, body)
	resp, body = doRequest(t, ts, http.MethodPost, "/api/v1/machines/no-such-machine/rename", testOpsToken,
		[]byte(`{"display_name":"whatever"}`))
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown machine rename status = %d, want 404; body = %s", resp.StatusCode, body)
	}
	errorMessage(t, body)
}

func TestAgentStateEndpointAndAuth(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m, token := addMachineWithToken(t, s, "agent-state-box", "push")

	raw1 := makeRawDoc(t, testDoc{
		SessionID: "ses_agent_1", ProjectID: "p1", Title: "One", Updated: 111,
		Messages: []map[string]any{userMessage("m1", "one", 100)},
	})
	raw2 := makeRawDoc(t, testDoc{
		SessionID: "ses_agent_2", ProjectID: "p1", Title: "Two", Updated: 222,
		Messages: []map[string]any{userMessage("m1", "two", 200)},
	})
	mustIngest(t, ts, token, "agent-state-host", raw1)
	mustIngest(t, ts, token, "agent-state-host", raw2)

	resp, body := doRequest(t, ts, http.MethodGet, "/api/v1/agent/state", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("agent state status = %d, want 200; body = %s", resp.StatusCode, body)
	}
	var payload struct {
		Data []index.SessionUpdate `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode agent state: %v", err)
	}
	if len(payload.Data) != 2 ||
		payload.Data[0] != (index.SessionUpdate{SessionID: "ses_agent_1", SessionUpdated: 111}) ||
		payload.Data[1] != (index.SessionUpdate{SessionID: "ses_agent_2", SessionUpdated: 222}) {
		t.Errorf("agent state data = %+v", payload.Data)
	}

	// Unauthenticated and ops-token requests are rejected on the agent route.
	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "no token"},
		{name: "ops token", token: testOpsToken},
	} {
		resp, body := doRequest(t, ts, http.MethodGet, "/api/v1/agent/state", tc.token, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s status = %d, want 401; body = %s", tc.name, resp.StatusCode, body)
		}
		errorMessage(t, body)
	}

	// Agent token is rejected on ops routes; ops token works on ops routes.
	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions", token, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("agent token on ops route status = %d, want 401; body = %s", resp.StatusCode, body)
	}
	errorMessage(t, body)
	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("ops token on ops route status = %d, want 200; body = %s", resp.StatusCode, body)
	}

	// Machine mode reflects observed push ingest.
	got, err := s.st.GetMachine(m.MachineID)
	if err != nil || got.Mode != "push" {
		t.Errorf("machine mode = %q, err = %v; want push after push ingest", got.Mode, err)
	}
}

func TestTokenRevocationRejectsIngest(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m, err := s.st.AddMachine("revoke-box", "push")
	if err != nil {
		t.Fatalf("AddMachine() error = %v", err)
	}
	token, tokenID, err := s.st.CreateToken(m.MachineID)
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	raw := makeRawDoc(t, testDoc{
		SessionID: "ses_revoke", ProjectID: "p1", Title: "Revoke", Updated: 1000,
		Messages: []map[string]any{userMessage("m1", "hello", 900)},
	})
	mustIngest(t, ts, token, "revoke-host", raw)

	if err := s.st.RevokeToken(tokenID); err != nil {
		t.Fatalf("RevokeToken() error = %v", err)
	}
	resp, body := doRequest(t, ts, http.MethodPost, "/api/v1/ingest", token, ingestBody("revoke-host", "v0.0.1", raw))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("revoked token ingest status = %d, want 401; body = %s", resp.StatusCode, body)
	}
	errorMessage(t, body)

	resp, body = doRequest(t, ts, http.MethodPost, "/api/v1/ingest", testOpsToken, ingestBody("revoke-host", "v0.0.1", raw))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("ops token on ingest status = %d, want 401; body = %s", resp.StatusCode, body)
	}
	errorMessage(t, body)

	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("ops token on ops route status = %d, want 200; body = %s", resp.StatusCode, body)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	cases := []struct {
		name      string
		cfg       Config
		wantError string
	}{
		{
			name:      "empty api_token",
			cfg:       Config{DataDir: t.TempDir()},
			wantError: "api_token",
		},
		{
			name: "empty pull target url",
			cfg: Config{
				DataDir:  t.TempDir(),
				APIToken: testOpsToken,
				PullTargets: []PullTarget{{
					Name: "box",
					URL:  "  ",
				}},
			},
			wantError: "url",
		},
		{
			name: "empty pull target name",
			cfg: Config{
				DataDir:  t.TempDir(),
				APIToken: testOpsToken,
				PullTargets: []PullTarget{{
					Name: " ",
					URL:  "http://box:4096",
				}},
			},
			wantError: "name",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg)
			if err == nil {
				t.Fatal("New() error = nil, want validation error")
			}
			if !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("New() error = %q, want contains %q", err.Error(), tc.wantError)
			}
		})
	}
}

func TestLargeIngestPreservesRawBytes(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	_, token := addMachineWithToken(t, s, "big-box", "push")

	largeText := strings.Repeat("abcdefghij", 300000) // ~3 MB
	raw := makeRawDoc(t, testDoc{
		SessionID: "ses_big",
		Title:     "Big",
		Updated:   5000,
		Messages: []map[string]any{
			userMessage("m1", largeText, 4900),
			userMessage("m2", "after the large message", 4950),
		},
	})
	if len(raw) < 2<<20 {
		t.Fatalf("test raw doc only %d bytes, want >2MB", len(raw))
	}

	res := mustIngest(t, ts, token, "big-host", raw)
	got, err := s.repo.Get(res.Hash)
	if err != nil {
		t.Fatalf("repo.Get() error = %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Errorf("archived large raw bytes differ (got %d bytes, want %d)", len(got), len(raw))
	}

	resp, body := doRequest(t, ts, http.MethodGet, "/api/v1/sessions/ses_big/raw", testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("raw large session status = %d body = %s", resp.StatusCode, body)
	}
	if !bytes.Equal(body, raw) {
		t.Errorf("raw endpoint large bytes differ (got %d bytes, want %d)", len(body), len(raw))
	}
}

func TestUIRootServed(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)

	resp, body := doRequest(t, ts, http.MethodGet, "/", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / without auth status = %d, want 200; body = %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET / Content-Type = %q, want text/html", ct)
	}
	html := string(body)
	for _, want := range []string{
		"opencode-sync", "api/v1/sessions", "api/v1/stats", "statsGroupBy",
		"sessionKeyword", "sessionProject", "sessionFrom", "sessionTo",
		"rename-machine-btn", "/rename", "data-tab=\"stats\"",
		"loadMoreSessionsBtn", "加载更多 / Load more", "next_cursor", "sessionsCount",
		"params.set('limit', '50')", "params.set('cursor'",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("GET / body does not contain %q", want)
		}
	}

	if strings.Contains(html, "params.set('limit', '100')") {
		t.Error("GET / body still uses the old fixed limit=100 session list")
	}

	// The API itself still requires authentication.
	resp, body = doRequest(t, ts, http.MethodGet, "/api/v1/sessions", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /api/v1/sessions without auth status = %d, want 401; body = %s", resp.StatusCode, body)
	}
}

func TestServerRunStopsOnCancel(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Serve(ctx, ln)
	}()

	client := &http.Client{Timeout: 200 * time.Millisecond}
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := client.Get("http://" + ln.Addr().String() + "/")
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("Serve did not start serving UI")
		}
		time.Sleep(10 * time.Millisecond)
	}

	start := time.Now()
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve() error = %v, want nil after cancel", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("Serve() shutdown took %v, want under 1s", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("Serve did not return within 1s after context cancel")
	}

	if conn, err := net.DialTimeout("tcp", ln.Addr().String(), 200*time.Millisecond); err == nil {
		conn.Close()
		t.Errorf("listener %s still accepting connections after Serve returned", ln.Addr())
	}
}

func TestServeStopsOnCancel(t *testing.T) {
	s := openTestServer(t, Config{DataDir: t.TempDir(), APIToken: testOpsToken})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Serve(ctx, ln)
	}()

	client := &http.Client{Timeout: 200 * time.Millisecond}
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := client.Get("http://" + ln.Addr().String() + "/api/v1/machines")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start serving")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve() error = %v, want nil after cancel", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after context cancel")
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	s := openTestServer(t, Config{Addr: "127.0.0.1:0", DataDir: t.TempDir(), APIToken: testOpsToken})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- s.Run(ctx)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after context cancel")
	}
}
