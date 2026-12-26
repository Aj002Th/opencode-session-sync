package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Aj002Th/opencode-session-sync/internal/apiclient"
)

type restoreAuditRecorder struct {
	mu   sync.Mutex
	reqs []apiclient.RestoreRequest
	raw  [][]byte
}

func (r *restoreAuditRecorder) add(body []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var req apiclient.RestoreRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return
	}
	r.reqs = append(r.reqs, req)
	r.raw = append(r.raw, append([]byte(nil), body...))
}

func (r *restoreAuditRecorder) requests() []apiclient.RestoreRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]apiclient.RestoreRequest(nil), r.reqs...)
}

func newFakeSyncServer(t *testing.T, rawDoc []byte, summary map[string]any, audit *restoreAuditRecorder) *httptest.Server {
	t.Helper()
	summaryJSON, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ops-token" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":"invalid or missing api token"}`)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sessions/ses_1/raw":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Archive-Hash", "abc123")
			w.Header().Set("X-Session-Summary", string(summaryJSON))
			w.Write(rawDoc)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/restores":
			body, _ := io.ReadAll(r.Body)
			if audit != nil {
				audit.add(body)
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"data":{}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRestoreUsesOverrideLocation(t *testing.T) {
	rawDoc := makeRawDoc(t, "ses_1", "恢复会话", 1700000000000, nil)
	summary := map[string]any{
		"machine_id": "m1",
		"session_id": "ses_1",
		"title":      "恢复会话",
		"directory":  "/work/proj",
	}
	audit := &restoreAuditRecorder{}
	syncSrv := newFakeSyncServer(t, rawDoc, summary, audit)

	var gotAuthUser, gotAuthPass, gotPath, gotDir string
	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/experimental/session/import" {
			user, pass, _ := r.BasicAuth()
			gotAuthUser, gotAuthPass = user, pass
			gotPath = r.URL.Path
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				Info     json.RawMessage `json:"info"`
				Messages json.RawMessage `json:"messages"`
				Location *struct {
					Directory string `json:"directory"`
				} `json:"location"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Errorf("decode import body: %v", err)
			}
			if payload.Location != nil {
				gotDir = payload.Location.Directory
			}
			if len(payload.Info) == 0 || len(payload.Messages) == 0 {
				t.Errorf("import body missing info/messages: %s", body)
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"data":{"id":"ses_1"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer ocSrv.Close()

	code, out, errOut := runCLI(t,
		"--data-dir", t.TempDir(),
		"--server", syncSrv.URL, "--token", "ops-token",
		"restore", "ses_1",
		"--from", "桌面机",
		"--to", ocSrv.URL,
		"--password", "pw",
		"--location", "/tmp/x",
	)
	if code != 0 {
		t.Fatalf("restore exit = %d, stderr = %q", code, errOut)
	}
	if gotPath != "/api/experimental/session/import" {
		t.Errorf("import path = %q", gotPath)
	}
	if gotAuthUser != "opencode" || gotAuthPass != "pw" {
		t.Errorf("import basic auth = %q:%q, want opencode:pw", gotAuthUser, gotAuthPass)
	}
	if gotDir != "/tmp/x" {
		t.Errorf("import location.directory = %q, want /tmp/x", gotDir)
	}
	if !strings.Contains(out, "restored ses_1") || !strings.Contains(out, "location: /tmp/x") {
		t.Errorf("stdout = %q, want restored line with location", out)
	}
	reqs := audit.requests()
	if len(reqs) != 1 {
		t.Fatalf("audit requests = %d, want 1", len(reqs))
	}
	if reqs[0].SessionID != "ses_1" || reqs[0].Result != "ok" || reqs[0].ToTarget != ocSrv.URL || reqs[0].Hash != "abc123" {
		t.Errorf("audit request = %+v", reqs[0])
	}
}

func TestRestoreDefaultsToOriginalDirectory(t *testing.T) {
	rawDoc := makeRawDoc(t, "ses_1", "恢复会话", 1700000000000, nil)
	summary := map[string]any{"machine_id": "m1", "session_id": "ses_1", "directory": "/work/proj"}
	audit := &restoreAuditRecorder{}
	syncSrv := newFakeSyncServer(t, rawDoc, summary, audit)

	var gotDir string
	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/experimental/session/import" {
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				Location *struct {
					Directory string `json:"directory"`
				} `json:"location"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Errorf("decode import body: %v", err)
			}
			if payload.Location != nil {
				gotDir = payload.Location.Directory
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"data":{}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer ocSrv.Close()

	code, out, errOut := runCLI(t,
		"--data-dir", t.TempDir(),
		"--server", syncSrv.URL, "--token", "ops-token",
		"restore", "ses_1",
		"--to", ocSrv.URL,
		"--password", "pw",
	)
	if code != 0 {
		t.Fatalf("restore exit = %d, stderr = %q", code, errOut)
	}
	if gotDir != "/work/proj" {
		t.Errorf("import location.directory = %q, want /work/proj", gotDir)
	}
	if !strings.Contains(out, "restored ses_1") || !strings.Contains(out, "location: /work/proj") {
		t.Errorf("stdout = %q, want restored line with original location", out)
	}
	reqs := audit.requests()
	if len(reqs) != 1 || reqs[0].Machine != "m1" || reqs[0].Result != "ok" {
		t.Errorf("audit requests = %+v", reqs)
	}
}

func TestRestoreConflictExitsNonZero(t *testing.T) {
	rawDoc := makeRawDoc(t, "ses_1", "冲突", 1700000000000, nil)
	summary := map[string]any{"machine_id": "m1", "session_id": "ses_1", "directory": "/work/proj"}
	audit := &restoreAuditRecorder{}
	syncSrv := newFakeSyncServer(t, rawDoc, summary, audit)

	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/experimental/session/import" {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"_tag":"ConflictError","message":"session already exists"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer ocSrv.Close()

	code, out, errOut := runCLI(t,
		"--data-dir", t.TempDir(),
		"--server", syncSrv.URL, "--token", "ops-token",
		"restore", "ses_1",
		"--to", ocSrv.URL,
		"--password", "pw",
	)
	if code == 0 {
		t.Fatalf("restore conflict exit = 0, want non-zero; stdout = %q", out)
	}
	for _, want := range []string{"409", "ConflictError", "session already exists"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr = %q, want contains %q", errOut, want)
		}
	}
	reqs := audit.requests()
	if len(reqs) != 1 {
		t.Fatalf("audit requests = %d, want 1", len(reqs))
	}
	if reqs[0].Result == "" || reqs[0].Result == "ok" {
		t.Errorf("audit result = %q, want error result", reqs[0].Result)
	}
	for _, want := range []string{"409", "ConflictError"} {
		if !strings.Contains(reqs[0].Result, want) {
			t.Errorf("audit result = %q, want contains %q", reqs[0].Result, want)
		}
	}
}

func makeRawDocWithParent(t *testing.T, sessionID, parentID, title string, updated int64) []byte {
	t.Helper()
	info := map[string]any{
		"id":        sessionID,
		"parentID":  parentID,
		"projectID": "proj",
		"title":     title,
		"model":     map[string]any{"id": "claude", "providerID": "anthropic"},
		"time":      map[string]any{"created": updated - 10, "updated": updated},
		"location":  map[string]any{"directory": "/work/proj"},
	}
	raw, err := json.Marshal(map[string]any{"info": info, "messages": []map[string]any{}})
	if err != nil {
		t.Fatalf("marshal doc: %v", err)
	}
	return raw
}

func TestRestorePrintsTargetReturnedSummary(t *testing.T) {
	rawDoc := makeRawDocWithParent(t, "ses_1", "ses_parent", "恢复会话", 1700000000000)
	summary := map[string]any{"machine_id": "m1", "session_id": "ses_1", "title": "恢复会话", "directory": "/work/proj"}
	audit := &restoreAuditRecorder{}
	syncSrv := newFakeSyncServer(t, rawDoc, summary, audit)

	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/experimental/session/import" {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"data":{"id":"ses_1","title":"恢复后的标题","parentID":"ses_parent"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer ocSrv.Close()

	code, out, errOut := runCLI(t,
		"--data-dir", t.TempDir(),
		"--server", syncSrv.URL, "--token", "ops-token",
		"restore", "ses_1", "--to", ocSrv.URL, "--password", "pw",
	)
	if code != 0 {
		t.Fatalf("restore exit = %d, stderr = %q", code, errOut)
	}
	for _, want := range []string{
		"restored ses_1",
		"target_id: ses_1",
		"target_title: 恢复后的标题",
		"target_parent_id: ses_parent",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("restore stdout = %q, want contains %q", out, want)
		}
	}
}

func TestRestoreParentMissingHint(t *testing.T) {
	rawDoc := makeRawDocWithParent(t, "ses_child", "ses_parent_missing", "子会话", 1700000000000)
	summary := map[string]any{"machine_id": "m1", "session_id": "ses_1", "directory": "/work/proj"}
	audit := &restoreAuditRecorder{}
	syncSrv := newFakeSyncServer(t, rawDoc, summary, audit)

	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/experimental/session/import" {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"_tag":"BadRequest","message":"parent session not found"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer ocSrv.Close()

	code, out, errOut := runCLI(t,
		"--data-dir", t.TempDir(),
		"--server", syncSrv.URL, "--token", "ops-token",
		"restore", "ses_1", "--to", ocSrv.URL, "--password", "pw",
	)
	if code == 0 {
		t.Fatalf("restore with missing parent exit = 0, want non-zero; stdout = %q", out)
	}
	for _, want := range []string{"ses_parent_missing", "parent session", "must be restored first"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("restore stderr = %q, want contains %q", errOut, want)
		}
	}
	reqs := audit.requests()
	if len(reqs) != 1 || reqs[0].Result == "ok" || !strings.Contains(reqs[0].Result, "parent") {
		t.Errorf("audit requests = %+v, want error record for parent failure", reqs)
	}
}

func TestRestoreAmbiguousMachineFromServer(t *testing.T) {
	audit := &restoreAuditRecorder{}
	syncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sessions/ses_1/raw" {
			if got := r.URL.Query().Get("machine"); got != "" {
				t.Errorf("machine query = %q, want empty", got)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"ambiguous machine","candidates":["A","B"]}`)
			return
		}
		if r.URL.Path == "/api/v1/restores" {
			body, _ := io.ReadAll(r.Body)
			audit.add(body)
			io.WriteString(w, `{"data":{}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer syncSrv.Close()

	code, out, errOut := runCLI(t,
		"--data-dir", t.TempDir(),
		"--server", syncSrv.URL, "--token", "ops-token",
		"restore", "ses_1",
		"--to", "http://127.0.0.1:1", "--password", "pw",
	)
	if code == 0 {
		t.Fatalf("restore ambiguous exit = 0, want non-zero; stdout = %q", out)
	}
	if !strings.Contains(errOut, "ambiguous machine") || !strings.Contains(errOut, "A") || !strings.Contains(errOut, "B") {
		t.Errorf("stderr = %q, want ambiguous machine with candidates A and B", errOut)
	}
	if len(audit.requests()) != 0 {
		t.Errorf("audit requests = %d, want 0 when fetch fails", len(audit.requests()))
	}
}
