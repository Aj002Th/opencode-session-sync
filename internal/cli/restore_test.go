package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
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

func newAuditFailureSyncServer(t *testing.T, rawDoc []byte, summary map[string]any, gotMachineQuery *string) *httptest.Server {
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
			if gotMachineQuery != nil {
				*gotMachineQuery = r.URL.Query().Get("machine")
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Archive-Hash", "abc123")
			w.Header().Set("X-Session-Summary", string(summaryJSON))
			w.Write(rawDoc)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/restores":
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":"audit boom"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRestoreImportErrorAuditFailureWarnsStderr(t *testing.T) {
	rawDoc := makeRawDoc(t, "ses_1", "冲突", 1700000000000, nil)
	summary := map[string]any{"machine_id": "m1", "session_id": "ses_1", "directory": "/work/proj"}
	syncSrv := newAuditFailureSyncServer(t, rawDoc, summary, nil)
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
		"restore", "ses_1", "--to", ocSrv.URL, "--password", "pw",
	)
	if code == 0 {
		t.Fatalf("restore conflict exit = 0, want non-zero; stdout = %q", out)
	}
	for _, want := range []string{"warning: record restore audit failed", "audit boom"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr = %q, want contains %q", errOut, want)
		}
	}
	for _, want := range []string{"409", "ConflictError"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr = %q, want contains import error %q", errOut, want)
		}
	}
}

func TestRestoreAuditMachineCanonicalAndFallback(t *testing.T) {
	rawDoc := makeRawDoc(t, "ses_1", "恢复", 1700000000000, nil)
	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/experimental/session/import" {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"data":{"id":"ses_1"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer ocSrv.Close()

	t.Run("canonical summary machine wins over from", func(t *testing.T) {
		audit := &restoreAuditRecorder{}
		syncSrv := newFakeSyncServer(t, rawDoc, map[string]any{
			"machine_id": "canonical-machine", "session_id": "ses_1", "directory": "/work/proj",
		}, audit)
		code, _, errOut := runCLI(t,
			"--data-dir", t.TempDir(),
			"--server", syncSrv.URL, "--token", "ops-token",
			"restore", "ses_1", "--from", "alias-name", "--to", ocSrv.URL, "--password", "pw",
		)
		if code != 0 {
			t.Fatalf("restore exit = %d, stderr = %q", code, errOut)
		}
		reqs := audit.requests()
		if len(reqs) != 1 || reqs[0].Machine != "canonical-machine" {
			t.Errorf("audit requests = %+v, want machine canonical-machine", reqs)
		}
	})

	t.Run("fallback to trimmed from when summary lacks machine id", func(t *testing.T) {
		audit := &restoreAuditRecorder{}
		syncSrv := newFakeSyncServer(t, rawDoc, map[string]any{
			"session_id": "ses_1", "directory": "/work/proj",
		}, audit)
		code, _, errOut := runCLI(t,
			"--data-dir", t.TempDir(),
			"--server", syncSrv.URL, "--token", "ops-token",
			"restore", "ses_1", "--from", "  fallback-name  ", "--to", ocSrv.URL, "--password", "pw",
		)
		if code != 0 {
			t.Fatalf("restore exit = %d, stderr = %q", code, errOut)
		}
		reqs := audit.requests()
		if len(reqs) != 1 || reqs[0].Machine != "fallback-name" {
			t.Errorf("audit requests = %+v, want machine fallback-name", reqs)
		}
	})
}

func TestRestoreTrimsFromAndWhitespaceLocation(t *testing.T) {
	rawDoc := makeRawDoc(t, "ses_1", "恢复", 1700000000000, nil)
	summary := map[string]any{"machine_id": "m1", "session_id": "ses_1", "directory": "/work/proj"}
	audit := &restoreAuditRecorder{}

	var gotMachineQuery string
	syncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ops-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sessions/ses_1/raw":
			gotMachineQuery = r.URL.Query().Get("machine")
			b, _ := json.Marshal(summary)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Archive-Hash", "abc123")
			w.Header().Set("X-Session-Summary", string(b))
			w.Write(rawDoc)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/restores":
			body, _ := io.ReadAll(r.Body)
			audit.add(body)
			io.WriteString(w, `{"data":{}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer syncSrv.Close()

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
				t.Errorf("decode body: %v", err)
			}
			if payload.Location != nil {
				gotDir = payload.Location.Directory
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"data":{"id":"ses_1"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer ocSrv.Close()

	// Whitespace-only --location means "use archived directory"; --from is trimmed.
	code, out, errOut := runCLI(t,
		"--data-dir", t.TempDir(),
		"--server", syncSrv.URL, "--token", "ops-token",
		"restore", "ses_1", "--from", "  my-box  ", "--to", ocSrv.URL, "--password", "pw",
		"--location", "   ",
	)
	if code != 0 {
		t.Fatalf("restore exit = %d, stderr = %q, stdout = %q", code, errOut, out)
	}
	if gotMachineQuery != "my-box" {
		t.Errorf("raw machine query = %q, want trimmed my-box", gotMachineQuery)
	}
	if gotDir != "/work/proj" {
		t.Errorf("import location = %q, want archived /work/proj for whitespace --location", gotDir)
	}
	if !strings.Contains(out, "location: /work/proj") {
		t.Errorf("stdout = %q, want archived location line", out)
	}

	// Non-whitespace --location is trimmed before use.
	gotDir = ""
	code, out, errOut = runCLI(t,
		"--data-dir", t.TempDir(),
		"--server", syncSrv.URL, "--token", "ops-token",
		"restore", "ses_1", "--to", ocSrv.URL, "--password", "pw",
		"--location", "  /override/dir  ",
	)
	if code != 0 {
		t.Fatalf("restore with trimmed location exit = %d, stderr = %q", code, errOut)
	}
	if gotDir != "/override/dir" {
		t.Errorf("import location = %q, want trimmed /override/dir", gotDir)
	}
	if !strings.Contains(out, "location: /override/dir") {
		t.Errorf("stdout = %q, want trimmed override location", out)
	}
}

func TestRestoreLocalServiceJSON(t *testing.T) {
	rawDoc := makeRawDoc(t, "ses_1", "本地恢复", 1700000000000, nil)
	summary := map[string]any{"machine_id": "m1", "session_id": "ses_1", "directory": "/work/proj"}
	audit := &restoreAuditRecorder{}
	syncSrv := newFakeSyncServer(t, rawDoc, summary, audit)

	var gotUser, gotPass, gotDir string
	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/experimental/session/import" {
			gotUser, gotPass, _ = r.BasicAuth()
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
			io.WriteString(w, `{"data":{"id":"ses_1"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer ocSrv.Close()

	u, err := url.Parse(ocSrv.URL)
	if err != nil {
		t.Fatalf("parse ocSrv URL: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse ocSrv port: %v", err)
	}
	servicePath := filepath.Join(t.TempDir(), "service.json")
	service := fmt.Sprintf(`{"hostname":%q,"port":%d,"password":"localpw"}`, u.Hostname(), port)
	if err := os.WriteFile(servicePath, []byte(service), 0o600); err != nil {
		t.Fatalf("write service.json: %v", err)
	}

	code, out, errOut := runCLI(t,
		"--data-dir", t.TempDir(),
		"--server", syncSrv.URL, "--token", "ops-token",
		"restore", "ses_1", "--to", "local", "--service-json", servicePath,
	)
	if code != 0 {
		t.Fatalf("local restore exit = %d, stderr = %q, stdout = %q", code, errOut, out)
	}
	if gotUser != "opencode" || gotPass != "localpw" {
		t.Errorf("local OpenCode basic auth = %q/%q, want opencode/localpw", gotUser, gotPass)
	}
	if gotDir != "/work/proj" {
		t.Errorf("local import location = %q, want /work/proj", gotDir)
	}
	if !strings.Contains(out, "restored ses_1") {
		t.Errorf("stdout = %q, want restored line", out)
	}
	if reqs := audit.requests(); len(reqs) != 1 || reqs[0].Result != "ok" {
		t.Errorf("audit requests = %+v, want one ok record", reqs)
	}
}

func TestRestoreSuccessWithAuditFailureWarnsAndExitsZero(t *testing.T) {
	rawDoc := makeRawDoc(t, "ses_1", "审计失败", 1700000000000, nil)
	summary := map[string]any{"machine_id": "m1", "session_id": "ses_1", "directory": "/work/proj"}
	syncSrv := newAuditFailureSyncServer(t, rawDoc, summary, nil)
	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/experimental/session/import" {
			io.Copy(io.Discard, r.Body)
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
		"restore", "ses_1", "--to", ocSrv.URL, "--password", "pw",
	)
	if code != 0 {
		t.Fatalf("restore with audit failure exit = %d, want 0; stderr = %q", code, errOut)
	}
	if !strings.Contains(out, "restored ses_1") || !strings.Contains(out, "location: /work/proj") {
		t.Errorf("stdout = %q, want restored output", out)
	}
	for _, want := range []string{"warning: record restore audit failed", "audit boom"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr = %q, want contains %q", errOut, want)
		}
	}
}
