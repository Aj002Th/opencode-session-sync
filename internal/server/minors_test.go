package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Aj002Th/opencode-session-sync/internal/index"
)

func TestAPIUnknownRoutesAndMethodsReturnJSON(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)

	cases := []struct {
		name   string
		method string
		path   string
		token  string
		want   int
	}{
		{name: "unknown route no auth", method: http.MethodGet, path: "/api/v1/does-not-exist", want: http.StatusNotFound},
		{name: "unknown route ops auth", method: http.MethodGet, path: "/api/v1/nope", token: testOpsToken, want: http.StatusNotFound},
		{name: "unknown post route", method: http.MethodPost, path: "/api/v1/does-not-exist", token: testOpsToken, want: http.StatusNotFound},
		{name: "wrong method sessions", method: http.MethodPost, path: "/api/v1/sessions", token: testOpsToken, want: http.StatusMethodNotAllowed},
		{name: "wrong method machines", method: http.MethodDelete, path: "/api/v1/machines", token: testOpsToken, want: http.StatusMethodNotAllowed},
		{name: "wrong method ingest", method: http.MethodGet, path: "/api/v1/ingest", token: testOpsToken, want: http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := doRequest(t, ts, tc.method, tc.path, tc.token, nil)
			if resp.StatusCode != tc.want {
				t.Fatalf("%s %s status = %d, want %d; body = %s", tc.method, tc.path, resp.StatusCode, tc.want, body)
			}
			if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("%s %s Content-Type = %q, want application/json", tc.method, tc.path, ct)
			}
			msg := errorMessage(t, body)
			if tc.want == http.StatusMethodNotAllowed && !strings.Contains(msg, "method not allowed") {
				t.Errorf("405 error = %q, want mention method not allowed", msg)
			}
			if tc.want == http.StatusNotFound && !strings.Contains(msg, "not found") {
				t.Errorf("404 error = %q, want mention not found", msg)
			}
		})
	}
}

func TestNegativeQueryIntegersRejected(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	paths := []string{
		"/api/v1/sessions?limit=-1",
		"/api/v1/sessions?offset=-1",
		"/api/v1/sessions?from=-1",
		"/api/v1/sessions?to=-1",
		"/api/v1/sessions?limit=abc",
		"/api/v1/search?q=x&limit=-1",
		"/api/v1/search?q=x&offset=-1",
		"/api/v1/search?q=x&from=-1",
		"/api/v1/search?q=x&to=-1",
		"/api/v1/stats?from=-1",
		"/api/v1/stats?to=-1",
		"/api/v1/stats?limit=-1",
		"/api/v1/stats?from=abc",
	}
	for _, path := range paths {
		resp, body := doRequest(t, ts, http.MethodGet, path, testOpsToken, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400; body = %s", path, resp.StatusCode, body)
			continue
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("GET %s Content-Type = %q, want application/json", path, ct)
		}
		errorMessage(t, body)
	}
}

func TestRestoreStrictDecodeRejectsUnknownAndTrailingJSON(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)

	bad := []string{
		`{"session_id":"s","to_target":"local","result":"ok","extra":true}`,
		`{"session_id":"s","to_target":"local","result":"ok"}{"session_id":"s2","to_target":"local","result":"ok"}`,
		`{"session_id":"s","to_target":"local","result":"ok"} garbage`,
		`{"session_id":"s","to_target":"local","result":"ok"}]`,
	}
	for _, body := range bad {
		resp, respBody := doRequest(t, ts, http.MethodPost, "/api/v1/restores", testOpsToken, []byte(body))
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("POST restores %s status = %d, want 400; body = %s", body, resp.StatusCode, respBody)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("POST restores %s Content-Type = %q, want application/json", body, ct)
		}
		errorMessage(t, respBody)
	}

	// Trailing whitespace/newline is still valid JSON.
	resp, respBody := doRequest(t, ts, http.MethodPost, "/api/v1/restores", testOpsToken,
		[]byte("{\"session_id\":\"s\",\"to_target\":\"local\",\"result\":\"ok\"}\n"))
	if resp.StatusCode != http.StatusOK {
		t.Errorf("POST restores with trailing newline status = %d, want 200; body = %s", resp.StatusCode, respBody)
	}
}

func TestRawSessionSummaryHeaderBounded(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m, token := addMachineWithToken(t, s, "long-title-box", "push")

	longTitle := strings.Repeat("超长标题", 4000)
	raw := makeRawDoc(t, testDoc{
		SessionID: "ses_long_title",
		ProjectID: "p1",
		Title:     longTitle,
		Updated:   9000,
		Messages:  []map[string]any{userMessage("m1", "body", 8900)},
	})
	ingested := mustIngest(t, ts, token, "long-host", raw)

	resp, body := doRequest(t, ts, http.MethodGet, "/api/v1/sessions/ses_long_title/raw?machine="+m.MachineID, testOpsToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("raw status = %d, want 200; body = %s", resp.StatusCode, body)
	}
	if !bytes.Equal(body, raw) {
		t.Errorf("raw body changed for long title (len %d vs %d)", len(body), len(raw))
	}
	header := resp.Header.Get("X-Session-Summary")
	if header == "" {
		t.Fatal("X-Session-Summary is empty")
	}
	if len(header) > maxSessionSummaryHeader {
		t.Errorf("X-Session-Summary length = %d, want <= %d", len(header), maxSessionSummaryHeader)
	}
	if strings.Contains(header, "\n") {
		t.Errorf("X-Session-Summary contains raw newline: %q", header)
	}
	var summary index.SessionSummary
	if err := json.Unmarshal([]byte(header), &summary); err != nil {
		t.Fatalf("decode bounded X-Session-Summary: %v; header = %q", err, header)
	}
	if summary.MachineID != m.MachineID || summary.SessionID != "ses_long_title" || summary.LatestHash != ingested.Hash {
		t.Errorf("bounded summary identifiers = machine %q session %q hash %q; want %q / ses_long_title / %q",
			summary.MachineID, summary.SessionID, summary.LatestHash, m.MachineID, ingested.Hash)
	}
	if len([]rune(summary.Title)) > 200 {
		t.Errorf("bounded summary title length = %d runes, want <= 200", len([]rune(summary.Title)))
	}
	if summary.Title == "" {
		t.Error("bounded summary title is empty, want a truncated title")
	}
	if h := resp.Header.Get("X-Archive-Hash"); h != ingested.Hash {
		t.Errorf("X-Archive-Hash = %q, want %q", h, ingested.Hash)
	}
}

func TestAmbiguousMachineFilterReturnsConflictJSON(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m1, _ := addMachineWithToken(t, s, "box-a", "push")
	m2, _ := addMachineWithToken(t, s, "box-b", "push")
	if err := s.st.RecordMachineCheck(m1.MachineID, "shared-host", "1.0", true, "", 100); err != nil {
		t.Fatalf("RecordMachineCheck(m1): %v", err)
	}
	if err := s.st.RecordMachineCheck(m2.MachineID, "shared-host", "1.0", true, "", 100); err != nil {
		t.Fatalf("RecordMachineCheck(m2): %v", err)
	}

	resp, body := doRequest(t, ts, http.MethodGet, "/api/v1/sessions?machine=shared-host", testOpsToken, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("ambiguous machine filter status = %d, want 409; body = %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("ambiguous filter Content-Type = %q, want application/json", ct)
	}
	if msg := errorMessage(t, body); !strings.Contains(strings.ToLower(msg), "ambiguous") {
		t.Errorf("ambiguous filter error = %q, want ambiguous", msg)
	}
}

func TestServeConcurrentSafe(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	listeners := make([]net.Listener, 2)
	for i := range listeners {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen(%d) error = %v", i, err)
		}
		listeners[i] = ln
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, len(listeners))
	for _, ln := range listeners {
		ln := ln
		go func() { errCh <- s.Serve(ctx, ln) }()
	}

	client := &http.Client{Timeout: 200 * time.Millisecond}
	for i, ln := range listeners {
		deadline := time.Now().Add(2 * time.Second)
		for {
			resp, err := client.Get("http://" + ln.Addr().String() + "/api/v1/machines")
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusUnauthorized {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("listener %d did not start serving", i)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	cancel()
	for i := range listeners {
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("Serve(%d) error = %v, want nil", i, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Serve(%d) did not return after cancel", i)
		}
	}
}
