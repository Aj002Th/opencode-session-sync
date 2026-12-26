package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Aj002Th/opencode-session-sync/internal/index"
)

func TestListSessionsEnvelopeTrailingSlashAndAuth(t *testing.T) {
	var gotPath, gotMachine, gotLimit, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMachine = r.URL.Query().Get("machine")
		gotLimit = r.URL.Query().Get("limit")
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"data":[{"machine_id":"m1","session_id":"s1","title":"hello","time_updated":1234,"message_count":4}]}`)
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL + "///", Token: "tok"}
	sessions, err := c.ListSessions(context.Background(), "desk", 5)
	if err != nil {
		t.Fatalf("ListSessions() error = %v", err)
	}
	if gotPath != "/api/v1/sessions" {
		t.Errorf("path = %q, want /api/v1/sessions", gotPath)
	}
	if gotMachine != "desk" {
		t.Errorf("machine query = %q, want desk", gotMachine)
	}
	if gotLimit != "5" {
		t.Errorf("limit query = %q, want 5", gotLimit)
	}
	if gotAuth != "Bearer tok" {
		t.Errorf("Authorization = %q, want Bearer tok", gotAuth)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "s1" || sessions[0].Title != "hello" || sessions[0].MessageCount != 4 {
		t.Errorf("sessions = %+v", sessions)
	}
}

func TestRawSessionHeaders(t *testing.T) {
	raw := []byte(`{"info":{"id":"s1"},"messages":[]}`)
	summary := index.SessionSummary{MachineID: "m1", SessionID: "s1", Title: "T", LatestHash: "hash1"}
	var gotPath, gotMachine string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMachine = r.URL.Query().Get("machine")
		b, _ := json.Marshal(summary)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Archive-Hash", "hash1")
		w.Header().Set("X-Session-Summary", string(b))
		w.Write(raw)
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Token: "tok"}
	gotRaw, hash, gotSummary, err := c.RawSession(context.Background(), "s1", "desk")
	if err != nil {
		t.Fatalf("RawSession() error = %v", err)
	}
	if gotPath != "/api/v1/sessions/s1/raw" {
		t.Errorf("path = %q", gotPath)
	}
	if gotMachine != "desk" {
		t.Errorf("machine = %q, want desk", gotMachine)
	}
	if string(gotRaw) != string(raw) {
		t.Errorf("raw = %q, want %q", gotRaw, raw)
	}
	if hash != "hash1" {
		t.Errorf("hash = %q, want hash1", hash)
	}
	if gotSummary.SessionID != "s1" || gotSummary.Title != "T" || gotSummary.MachineID != "m1" {
		t.Errorf("summary = %+v", gotSummary)
	}
}

func TestSearchMachinesEnvelopes(t *testing.T) {
	var gotSearchQ, gotSearchMachine string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/search":
			gotSearchQ = r.URL.Query().Get("q")
			gotSearchMachine = r.URL.Query().Get("machine")
			io.WriteString(w, `{"data":[{"machine_id":"m1","session_id":"s1","session_title":"T","message_id":"msg","type":"user","text":"find me","time_created":99}]}`)
		case "/api/v1/machines":
			io.WriteString(w, `{"data":[{"machine_id":"m1","display_name":"Desk","mode":"both","hostname":"h1"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Token: "tok"}
	hits, err := c.Search(context.Background(), "find me", "desk")
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if gotSearchQ != "find me" || gotSearchMachine != "desk" {
		t.Errorf("search query = q=%q machine=%q", gotSearchQ, gotSearchMachine)
	}
	if len(hits) != 1 || hits[0].Text != "find me" || hits[0].SessionID != "s1" || hits[0].TimeCreated != 99 {
		t.Errorf("hits = %+v", hits)
	}

	machines, err := c.Machines(context.Background())
	if err != nil {
		t.Fatalf("Machines() error = %v", err)
	}
	if len(machines) != 1 || machines[0].MachineID != "m1" || machines[0].DisplayName != "Desk" || machines[0].Hostname != "h1" {
		t.Errorf("machines = %+v", machines)
	}
}

func TestRecordRestore(t *testing.T) {
	var gotMethod, gotPath, gotContentType string
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"data":{}}`)
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Token: "tok"}
	err := c.RecordRestore(context.Background(), RestoreRequest{
		SessionID: "s1",
		Machine:   "desk",
		Hash:      "h1",
		ToTarget:  "target",
		Result:    "ok",
	})
	if err != nil {
		t.Fatalf("RecordRestore() error = %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/restores" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if !strings.HasPrefix(gotContentType, "application/json") {
		t.Errorf("Content-Type = %q", gotContentType)
	}
	want := map[string]string{
		"session_id": "s1",
		"machine":    "desk",
		"hash":       "h1",
		"to_target":  "target",
		"result":     "ok",
	}
	for k, v := range want {
		if gotBody[k] != v {
			t.Errorf("body[%q] = %q, want %q", k, gotBody[k], v)
		}
	}
}

func TestErrorDecodeIncludesCandidates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"error":"ambiguous machine","candidates":["laptop","desktop"]}`)
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Token: "tok"}
	_, err := c.Search(context.Background(), "q", "")
	if err == nil {
		t.Fatal("Search() error = nil, want error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error type = %T, want *APIError: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusConflict {
		t.Errorf("StatusCode = %d, want 409", apiErr.StatusCode)
	}
	if apiErr.Message != "ambiguous machine" {
		t.Errorf("Message = %q", apiErr.Message)
	}
	if len(apiErr.Candidates) != 2 || apiErr.Candidates[0] != "laptop" || apiErr.Candidates[1] != "desktop" {
		t.Errorf("Candidates = %v", apiErr.Candidates)
	}
	for _, want := range []string{"ambiguous machine", "laptop", "desktop"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err.Error() = %q, want contains %q", err.Error(), want)
		}
	}
}

func TestErrorDecodeNonJSONBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "boom happened")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL}
	_, err := c.Machines(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v (%T), want *APIError", err, err)
	}
	if apiErr.StatusCode != http.StatusInternalServerError {
		t.Errorf("StatusCode = %d", apiErr.StatusCode)
	}
	if !strings.Contains(apiErr.Message, "boom happened") {
		t.Errorf("Message = %q, want contains boom happened", apiErr.Message)
	}
}

func TestDefaultHTTPClientTimeout(t *testing.T) {
	c := &Client{BaseURL: "http://example.invalid"}
	if got := c.httpClient().Timeout; got != 60*time.Second {
		t.Errorf("default timeout = %v, want 60s", got)
	}
	// Explicit HC is respected.
	custom := &http.Client{Timeout: 3 * time.Second}
	c.HC = custom
	if got := c.httpClient(); got != custom {
		t.Errorf("httpClient() = %p, want custom %p", got, custom)
	}
}

func TestDecodeDataRejectsMissingAndNullData(t *testing.T) {
	bodies := []struct {
		name string
		body string
		want string
	}{
		{name: "missing", body: `{}`, want: "missing data"},
		{name: "null", body: `{"data":null}`, want: "null"},
		{name: "wrong type", body: `{"data":{}}`, want: "decode"},
	}
	for _, tc := range bodies {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, Token: "tok"}
			if _, err := c.ListSessions(context.Background(), "", 0); err == nil {
				t.Fatalf("ListSessions(%s) succeeded, want error", tc.body)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ListSessions error = %q, want mention %q", err, tc.want)
			}
			if _, err := c.Search(context.Background(), "q", ""); err == nil {
				t.Errorf("Search(%s) succeeded, want error", tc.body)
			}
			if _, err := c.Machines(context.Background()); err == nil {
				t.Errorf("Machines(%s) succeeded, want error", tc.body)
			}
		})
	}

	// Explicit empty array still decodes as an empty slice.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"data":[]}`)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "tok"}
	items, err := c.ListSessions(context.Background(), "", 0)
	if err != nil || len(items) != 0 {
		t.Errorf("ListSessions(data:[]) = %+v, %v; want empty non-error", items, err)
	}
}
