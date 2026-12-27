package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestInfoRequiresBasicAuthAndParses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/info" {
			t.Errorf("path = %q, want /api/info", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Errorf("method = %q, want GET", r.Method)
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != "pw" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"version":"2.6.7","hostname":"workstation","pid":4242,"urls":["http://127.0.0.1:4096"]}`)
	}))
	defer srv.Close()

	client := New(srv.URL, "pw")
	info, err := client.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.Version != "2.6.7" {
		t.Errorf("Version = %q, want 2.6.7", info.Version)
	}
	if info.Hostname == nil || *info.Hostname != "workstation" {
		t.Errorf("Hostname = %v, want workstation", info.Hostname)
	}
	if info.PID != 4242 {
		t.Errorf("PID = %d, want 4242", info.PID)
	}
	if len(info.URLs) != 1 || info.URLs[0] != "http://127.0.0.1:4096" {
		t.Errorf("URLs = %v", info.URLs)
	}

	bad := New(srv.URL, "wrong")
	if _, err := bad.Info(context.Background()); err == nil {
		t.Fatal("Info with wrong password succeeded, want error")
	} else if !strings.Contains(err.Error(), "401") {
		t.Errorf("error = %v, want status 401", err)
	}
}

func TestListSessionsFollowsCursor(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/session" {
			t.Errorf("path = %q, want /api/session", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Errorf("method = %q, want GET", r.Method)
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != "pw" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
			return
		}
		query := r.URL.Query()
		cursor := ""
		if values, ok := query["cursor"]; ok {
			if len(values) != 1 {
				t.Errorf("cursor values = %v, want one", values)
			}
			cursor = values[0]
		} else {
			cursor = "<none>"
		}
		mu.Lock()
		seen = append(seen, cursor)
		mu.Unlock()

		var sessions []SessionInfo
		var next string
		switch cursor {
		case "<none>":
			sessions = makeSessions(0, 50)
			next = "c2"
		case "c2":
			sessions = makeSessions(50, 55)
			next = "c3"
		case "c3":
			sessions = makeSessions(55, 58)
			next = ""
		default:
			t.Errorf("unexpected cursor %q", cursor)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if next == "" {
			_, _ = io.WriteString(w, `{"data":`+mustJSON(t, sessions)+`,"cursor":{"next":null}}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":`+mustJSON(t, sessions)+`,"cursor":{"next":`+mustJSON(t, next)+`}}`)
	}))
	defer srv.Close()

	client := New(srv.URL, "pw")
	sessions, err := client.ListSessions(context.Background())
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 58 {
		t.Fatalf("len(sessions) = %d, want 58", len(sessions))
	}
	for i, s := range sessions {
		wantID := fmt.Sprintf("ses_%d", i)
		if s.ID != wantID {
			t.Errorf("sessions[%d].ID = %q, want %q", i, s.ID, wantID)
		}
		if s.Title != fmt.Sprintf("title %d", i) {
			t.Errorf("sessions[%d].Title = %q", i, s.Title)
		}
		if s.Time.Updated != int64(1000+i) {
			t.Errorf("sessions[%d].Time.Updated = %d, want %d", i, s.Time.Updated, 1000+i)
		}
	}
	if sessions[0].ParentID != "parent_0" || sessions[0].ProjectID != "proj_0" {
		t.Errorf("first session fields = %+v", sessions[0])
	}
	if len(seen) != 3 {
		t.Fatalf("handled %d requests, want 3", len(seen))
	}
	wantSeen := []string{"<none>", "c2", "c3"}
	for i := range wantSeen {
		if seen[i] != wantSeen[i] {
			t.Errorf("request %d cursor = %q, want %q", i, seen[i], wantSeen[i])
		}
	}
}

func TestListSessionsRejectsInvalidDataPages(t *testing.T) {
	cases := []struct {
		name      string
		responses []string
	}{
		{name: "missing data", responses: []string{`{}`}},
		{name: "null data", responses: []string{`{"data":null}`}},
		{name: "object data", responses: []string{`{"data":{"id":"ses_1"}}`}},
		{name: "string data", responses: []string{`{"data":"nope"}`}},
		{name: "number data", responses: []string{`{"data":123}`}},
		{name: "second page null", responses: []string{
			`{"data":[],"cursor":{"next":"c2"}}`,
			`{"data":null,"cursor":{"next":null}}`,
		}},
		{name: "second page missing data", responses: []string{
			`{"data":[],"cursor":{"next":"c2"}}`,
			`{"cursor":{"next":null}}`,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/session" || r.Method != http.MethodGet {
					t.Errorf("%s %s, want GET /api/session", r.Method, r.URL.Path)
				}
				if _, _, ok := r.BasicAuth(); !ok {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				idx := calls
				if idx >= len(tc.responses) {
					idx = len(tc.responses) - 1
				}
				calls++
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.responses[idx])
			}))
			defer srv.Close()

			sessions, err := New(srv.URL, "pw").ListSessions(context.Background())
			if err == nil {
				t.Fatalf("ListSessions() with %s succeeded (%+v), want error", tc.name, sessions)
			}
			if sessions != nil {
				t.Errorf("ListSessions() returned partial sessions on error: %+v", sessions)
			}
		})
	}

	// Empty array is a valid complete listing.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[],"cursor":{"next":null}}`)
	}))
	defer srv.Close()
	sessions, err := New(srv.URL, "pw").ListSessions(context.Background())
	if err != nil {
		t.Fatalf("ListSessions(empty data array) error = %v", err)
	}
	if len(sessions) != 0 {
		t.Errorf("ListSessions(empty data array) = %+v, want empty", sessions)
	}
}

func TestExportPreservesRawBytes(t *testing.T) {
	raw := json.RawMessage(`{ "info" : {"id":"ses_1", "location" : {"directory":"/tmp/x"}} , "messages" : [ {"id":"m1", "parts":[]} ] }`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/experimental/session/ses_1/export" {
			t.Errorf("path = %q", r.URL.Path)
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != "pw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":`)
		_, _ = w.Write(raw)
		_, _ = io.WriteString(w, `}`)
	}))
	defer srv.Close()

	client := New(srv.URL, "pw")
	got, err := client.Export(context.Background(), "ses_1")
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("Export bytes changed:\n got: %s\nwant: %s", got, raw)
	}
}

func TestImportShapeAndLocation(t *testing.T) {
	type captured struct {
		body map[string]json.RawMessage
	}
	var mu sync.Mutex
	var got []captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/experimental/session/import" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != "pw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("Content-Type = %q", ct)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("decode body %q: %v", data, err)
		}
		mu.Lock()
		got = append(got, captured{body: body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"id":"ses_imported"}}`)
	}))
	defer srv.Close()

	raw := json.RawMessage(`{"info":{"id":"ses_imported","projectID":"proj_1","location":{"directory":"/orig"}},"messages":[{"id":"m1"},{"id":"m2"}]}`)
	client := New(srv.URL, "pw")

	out, err := client.Import(context.Background(), raw, "/target/dir")
	if err != nil {
		t.Fatalf("Import with location: %v", err)
	}
	if string(out) != `{"id":"ses_imported"}` {
		t.Errorf("Import returned %s, want data object", out)
	}
	if _, err := client.Import(context.Background(), raw, ""); err != nil {
		t.Fatalf("Import without location: %v", err)
	}

	if len(got) != 2 {
		t.Fatalf("captured %d requests, want 2", len(got))
	}

	first := got[0].body
	if _, ok := first["info"]; !ok {
		t.Error("first body missing info")
	}
	if _, ok := first["messages"]; !ok {
		t.Error("first body missing messages")
	}
	var info struct {
		ID        string `json:"id"`
		ProjectID string `json:"projectID"`
	}
	if err := json.Unmarshal(first["info"], &info); err != nil {
		t.Fatalf("decode info: %v", err)
	}
	if info.ID != "ses_imported" || info.ProjectID != "proj_1" {
		t.Errorf("info = %+v", info)
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(first["messages"], &messages); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	if len(messages) != 2 {
		t.Errorf("len(messages) = %d, want 2", len(messages))
	}
	var loc struct {
		Directory string `json:"directory"`
	}
	if err := json.Unmarshal(first["location"], &loc); err != nil {
		t.Fatalf("decode location: %v", err)
	}
	if loc.Directory != "/target/dir" {
		t.Errorf("location.directory = %q, want /target/dir", loc.Directory)
	}

	second := got[1].body
	if _, ok := second["location"]; ok {
		t.Errorf("second body has location = %s, want absent", second["location"])
	}
	if _, ok := second["info"]; !ok {
		t.Error("second body missing info")
	}
	if _, ok := second["messages"]; !ok {
		t.Error("second body missing messages")
	}
}

func TestImportConflictError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"_tag":"ConflictError","message":"session already exists"}`)
	}))
	defer srv.Close()

	raw := json.RawMessage(`{"info":{"id":"ses_dup"},"messages":[]}`)
	client := New(srv.URL, "pw")
	_, err := client.Import(context.Background(), raw, "")
	if err == nil {
		t.Fatal("Import succeeded, want 409 error")
	}
	if !strings.Contains(err.Error(), "409") {
		t.Errorf("error = %q, want status 409", err)
	}
	if !strings.Contains(err.Error(), "ConflictError") {
		t.Errorf("error = %q, want body snippet", err)
	}
}

func TestNewFromServiceJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != "s3cret" {
			t.Errorf("BasicAuth = %q/%q ok=%v", user, pass, ok)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"version":"2.6.7","hostname":"from-service","pid":1,"urls":[]}`)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse port: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "service.json")
	service := fmt.Sprintf(`{"hostname":%q,"port":%d,"password":"s3cret"}`, u.Hostname(), port)
	if err := os.WriteFile(path, []byte(service), 0o600); err != nil {
		t.Fatalf("write service.json: %v", err)
	}

	client, err := NewFromServiceJSON(path, "")
	if err != nil {
		t.Fatalf("NewFromServiceJSON: %v", err)
	}
	info, err := client.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.Hostname == nil || *info.Hostname != "from-service" {
		t.Errorf("Hostname = %v", info.Hostname)
	}

	// Override points at a different server while reusing the password from
	// service.json.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pass, ok := r.BasicAuth(); !ok || pass != "s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"version":"9.9.9","hostname":"override","pid":2,"urls":[]}`)
	}))
	defer other.Close()
	overrideClient, err := NewFromServiceJSON(path, other.URL)
	if err != nil {
		t.Fatalf("NewFromServiceJSON override: %v", err)
	}
	info, err = overrideClient.Info(context.Background())
	if err != nil {
		t.Fatalf("override Info: %v", err)
	}
	if info.Hostname == nil || *info.Hostname != "override" {
		t.Errorf("override Hostname = %v", info.Hostname)
	}

	// Empty path resolves to $HOME/.config/opencode/service.json.
	home := t.TempDir()
	defaultDir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(defaultDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(defaultDir, "service.json"), []byte(service), 0o600); err != nil {
		t.Fatalf("write default service.json: %v", err)
	}
	t.Setenv("HOME", home)
	defaultClient, err := NewFromServiceJSON("", "")
	if err != nil {
		t.Fatalf("NewFromServiceJSON default path: %v", err)
	}
	if _, err := defaultClient.Info(context.Background()); err != nil {
		t.Fatalf("default path Info: %v", err)
	}
}

func makeSessions(from, to int) []SessionInfo {
	out := make([]SessionInfo, 0, to-from)
	for i := from; i < to; i++ {
		out = append(out, SessionInfo{
			ID:        fmt.Sprintf("ses_%d", i),
			ParentID:  fmt.Sprintf("parent_%d", i),
			ProjectID: fmt.Sprintf("proj_%d", i),
			Title:     fmt.Sprintf("title %d", i),
			Time: struct {
				Updated int64 `json:"updated"`
			}{Updated: int64(1000 + i)},
		})
	}
	return out
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(data)
}

func TestExportRejectsNullData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":null}`)
	}))
	defer srv.Close()
	client := New(srv.URL, "pw")
	if _, err := client.Export(context.Background(), "ses_1"); err == nil {
		t.Fatal("Export(data:null) succeeded, want error")
	} else if !strings.Contains(err.Error(), "missing data") {
		t.Errorf("Export error = %q, want missing data", err)
	}
}

func TestImportRejectsNullInfoAndMessages(t *testing.T) {
	client := New("http://127.0.0.1:1", "pw")
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "null info", raw: `{"info":null,"messages":[]}`, want: "info"},
		{name: "missing info", raw: `{"messages":[]}`, want: "info"},
		{name: "null messages", raw: `{"info":{"id":"s"},"messages":null}`, want: "messages"},
		{name: "missing messages", raw: `{"info":{"id":"s"}}`, want: "messages"},
		{name: "messages not array", raw: `{"info":{"id":"s"},"messages":{}}`, want: "messages"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.Import(context.Background(), json.RawMessage(tc.raw), "")
			if err == nil {
				t.Fatalf("Import(%s) succeeded, want error", tc.raw)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Import error = %q, want mention %q", err, tc.want)
			}
		})
	}
}

func TestImportPreservesRawInfoAndMessagesBytes(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		gotBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"id":"ses_raw"}}`)
	}))
	defer srv.Close()

	rawInfo := `{ "id" : "ses_raw",  "title" : "a < b & c > d", "location" : {"directory":"/orig"} }`
	rawMessages := `[ { "id" : "m1",  "text" : "<tag> & more" } ]`
	raw := json.RawMessage(`{"info": ` + rawInfo + `, "messages": ` + rawMessages + `}`)
	client := New(srv.URL, "pw")
	if _, err := client.Import(context.Background(), raw, "/new<dir>&x"); err != nil {
		t.Fatalf("Import() error = %v", err)
	}
	if !bytes.Contains(gotBody, []byte(rawInfo)) {
		t.Errorf("request body did not preserve raw info bytes:\n got: %s\nwant substring: %s", gotBody, rawInfo)
	}
	if !bytes.Contains(gotBody, []byte(rawMessages)) {
		t.Errorf("request body did not preserve raw messages bytes:\n got: %s\nwant substring: %s", gotBody, rawMessages)
	}
	if bytes.Contains(gotBody, []byte(`\u003c`)) {
		t.Errorf("request body HTML-escaped '<': %s", gotBody)
	}
	var decoded struct {
		Info     json.RawMessage `json:"info"`
		Messages json.RawMessage `json:"messages"`
		Location *struct {
			Directory string `json:"directory"`
		} `json:"location"`
	}
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("request body is not valid JSON: %v\n%s", err, gotBody)
	}
	if decoded.Location == nil || decoded.Location.Directory != "/new<dir>&x" {
		t.Errorf("location = %+v, want /new<dir>&x", decoded.Location)
	}
}

func TestListSessionsEscapesCursorQuery(t *testing.T) {
	const specialCursor = "a/b+c?d&e=f%20"
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values, ok := r.URL.Query()["cursor"]
		if len(values) > 1 {
			t.Errorf("cursor query values = %v, want at most one", values)
		}
		cursor := ""
		if ok && len(values) == 1 {
			cursor = values[0]
		}
		mu.Lock()
		seen = append(seen, cursor)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if cursor == "" {
			_, _ = io.WriteString(w, `{"data":[],"cursor":{"next":`+mustJSON(t, specialCursor)+`}}`)
			return
		}
		if cursor != specialCursor {
			t.Errorf("server decoded cursor = %q, want %q", cursor, specialCursor)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"data":[],"cursor":{"next":null}}`)
	}))
	defer srv.Close()

	client := New(srv.URL, "pw")
	if _, err := client.ListSessions(context.Background()); err != nil {
		t.Fatalf("ListSessions() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "" || seen[1] != specialCursor {
		t.Errorf("seen cursors = %v, want [\"\" %q]", seen, specialCursor)
	}
}

func TestExpandHomeUserAndTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got, err := expandHome("~/sub/file"); err != nil || got != filepath.Join(home, "sub", "file") {
		t.Errorf("expandHome(~/sub/file) = %q, %v; want %q", got, err, filepath.Join(home, "sub", "file"))
	}
	if got, err := expandHome("~"); err != nil || got != home {
		t.Errorf("expandHome(~) = %q, %v; want %q", got, err, home)
	}
	cur, err := user.Current()
	if err != nil {
		t.Skipf("user.Current() unavailable: %v", err)
	}
	if cur.HomeDir == "" || cur.Username == "" {
		t.Skip("current user has no home/username")
	}
	want := filepath.Join(cur.HomeDir, "docs", "notes.txt")
	if got, err := expandHome("~" + cur.Username + "/docs/notes.txt"); err != nil || got != want {
		t.Errorf("expandHome(~%s/docs/notes.txt) = %q, %v; want %q", cur.Username, got, err, want)
	}
	if got, err := expandHome("~" + cur.Username); err != nil || got != cur.HomeDir {
		t.Errorf("expandHome(~%s) = %q, %v; want %q", cur.Username, got, err, cur.HomeDir)
	}
	if _, err := expandHome("~definitely-not-a-real-user-xyz/file"); err == nil {
		t.Error("expandHome(unknown user) succeeded, want clear error")
	} else if !strings.Contains(err.Error(), "expand home") {
		t.Errorf("expandHome(unknown user) error = %q, want clear expand home error", err)
	}
	if got, err := expandHome("/absolute/path"); err != nil || got != "/absolute/path" {
		t.Errorf("expandHome(absolute) = %q, %v; want unchanged", got, err)
	}
}
