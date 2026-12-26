package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Aj002Th/opencode-session-sync/internal/index"
)

func TestPullPropagatesDeletionOnceAndRetainsObjects(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "del-host", "2.6.7")
	fake.addSession(newFakeOpenCodeSession(t, "ses_keep", 2000, "p", "keep"))
	fake.addSession(newFakeOpenCodeSession(t, "ses_gone", 3000, "p", "gone"))
	upstream := newFakePullServer(t, fake)
	s := openTestServer(t, Config{
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "del-box",
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	})
	target := s.cfg.PullTargets[0]
	ctx := context.Background()
	if ingested, err := s.PullOnce(ctx, target); err != nil || ingested != 2 {
		t.Fatalf("initial PullOnce() = (%d, %v), want (2, nil)", ingested, err)
	}
	machine, err := s.st.ResolveMachine("del-box")
	if err != nil {
		t.Fatalf("ResolveMachine(del-box): %v", err)
	}
	records, err := s.repo.Records()
	if err != nil {
		t.Fatalf("repo.Records(): %v", err)
	}
	goneHash := ""
	for _, rec := range records {
		if rec.SessionID == "ses_gone" {
			goneHash = rec.Hash
		}
	}
	if goneHash == "" {
		t.Fatal("missing ingested hash for ses_gone")
	}

	fake.removeSession("ses_gone")
	if ingested, err := s.PullOnce(ctx, target); err != nil || ingested != 0 {
		t.Fatalf("PullOnce() after removal = (%d, %v), want (0, nil)", ingested, err)
	}
	records, err = s.repo.Records()
	if err != nil {
		t.Fatalf("repo.Records() after deletion: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("manifest records = %d, want 3 (2 ingests + 1 deletion): %+v", len(records), records)
	}
	last := records[len(records)-1]
	if last.Source != "delete" || last.Hash != "" || last.MachineID != machine.MachineID ||
		last.SessionID != "ses_gone" || last.SessionUpdated <= 0 {
		t.Errorf("deletion record = %+v", last)
	}
	if _, _, ok, err := s.idx.Latest(machine.MachineID, "ses_gone"); err != nil || ok {
		t.Errorf("Latest(ses_gone) = (ok=%v, err=%v), want ok=false", ok, err)
	}
	if _, _, ok, err := s.idx.Latest(machine.MachineID, "ses_keep"); err != nil || !ok {
		t.Errorf("Latest(ses_keep) = (ok=%v, err=%v), want ok=true", ok, err)
	}
	sessions, err := s.idx.ListSessions(index.SessionFilter{})
	if err != nil {
		t.Fatalf("ListSessions(): %v", err)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "ses_keep" {
		t.Errorf("sessions after pull deletion = %+v, want only ses_keep", sessions)
	}
	hits, err := s.idx.SearchMessages("body of ses_gone", index.SessionFilter{})
	if err != nil {
		t.Fatalf("SearchMessages(): %v", err)
	}
	if len(hits) != 0 {
		t.Errorf("search for deleted session = %+v, want none", hits)
	}
	if !s.repo.Has(goneHash) {
		t.Error("archived object for deleted session was removed")
	}
	if err := s.repo.Verify(); err != nil {
		t.Errorf("repo.Verify() after deletion = %v", err)
	}

	// Subsequent polls must not append duplicate tombstones.
	if _, err := s.PullOnce(ctx, target); err != nil {
		t.Fatalf("second PullOnce() after deletion error = %v", err)
	}
	records, err = s.repo.Records()
	if err != nil {
		t.Fatalf("repo.Records() after repeat poll: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("manifest records after repeat poll = %d, want 3 (no duplicate tombstone)", len(records))
	}
}

func TestPullListFailureDoesNotDelete(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "listfail-host", "2.6.7")
	fake.addSession(newFakeOpenCodeSession(t, "ses_keep", 2000, "p", "keep"))
	upstream := newFakePullServer(t, fake)
	s := openTestServer(t, Config{
		DataDir:  t.TempDir(),
		APIToken: testOpsToken,
		PullTargets: []PullTarget{{
			Name:             "listfail-box",
			URL:              upstream.URL,
			OpencodePassword: "pw",
		}},
	})
	target := s.cfg.PullTargets[0]
	if _, err := s.PullOnce(context.Background(), target); err != nil {
		t.Fatalf("initial PullOnce() error = %v", err)
	}
	fake.setListStatus(http.StatusInternalServerError)
	if _, err := s.PullOnce(context.Background(), target); err == nil {
		t.Fatal("PullOnce() with list failure succeeded, want error")
	}
	sessions, err := s.idx.ListSessions(index.SessionFilter{})
	if err != nil {
		t.Fatalf("ListSessions(): %v", err)
	}
	if len(sessions) != 1 {
		t.Errorf("sessions after list failure = %+v, want ses_keep preserved", sessions)
	}
	records, err := s.repo.Records()
	if err != nil {
		t.Fatalf("repo.Records(): %v", err)
	}
	for _, rec := range records {
		if rec.Source == "delete" {
			t.Errorf("list failure appended deletion: %+v", rec)
		}
	}
}

func TestDeletionEndpointAuthValidationAndIdempotency(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m, token := addMachineWithToken(t, s, "agent-del-box", "push")
	raw := makeRawDoc(t, testDoc{
		SessionID: "ses_del", ProjectID: "p", Title: "to delete", Updated: 2000,
		Messages: []map[string]any{userMessage("m1", "unique deleted body", 1900)},
	})
	ingested := mustIngest(t, ts, token, "host", raw)
	hash := ingested.Hash

	// Auth: agent token required; ops token is not an agent token.
	resp, body := doRequest(t, ts, http.MethodPost, "/api/v1/deletions", "", []byte(`{"session_id":"ses_del"}`))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no-token deletion status = %d, want 401; body = %s", resp.StatusCode, body)
	}
	resp, body = doRequest(t, ts, http.MethodPost, "/api/v1/deletions", testOpsToken, []byte(`{"session_id":"ses_del"}`))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("ops-token deletion status = %d, want 401; body = %s", resp.StatusCode, body)
	}
	// Validation.
	for _, payload := range []string{`{"session_id":""}`, `{"session_id":"  "}`, `{not json`, `{"session_id":"ses_del","deleted_at":-1}`} {
		resp, body = doRequest(t, ts, http.MethodPost, "/api/v1/deletions", token, []byte(payload))
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("deletion payload %s status = %d, want 400; body = %s", payload, resp.StatusCode, body)
		}
		errorMessage(t, body)
	}

	resp, body = doRequest(t, ts, http.MethodPost, "/api/v1/deletions", token, []byte(`{"session_id":"ses_del","deleted_at":123456}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deletion status = %d, want 200; body = %s", resp.StatusCode, body)
	}
	var out struct {
		SessionID string `json:"session_id"`
		Deleted   bool   `json:"deleted"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.SessionID != "ses_del" || !out.Deleted {
		t.Fatalf("deletion response = %s (err %v)", body, err)
	}
	if _, _, ok, err := s.idx.Latest(m.MachineID, "ses_del"); err != nil || ok {
		t.Errorf("Latest after deletion = (ok=%v, err=%v), want false", ok, err)
	}
	if sessions, err := s.idx.ListSessions(index.SessionFilter{}); err != nil || len(sessions) != 0 {
		t.Errorf("sessions after deletion = %+v, %v; want none", sessions, err)
	}
	if hits, err := s.idx.SearchMessages("unique deleted body", index.SessionFilter{}); err != nil || len(hits) != 0 {
		t.Errorf("search after deletion = %+v, %v; want none", hits, err)
	}
	if stats, err := s.idx.Stats(0, 0, "machine"); err != nil || len(stats) != 0 {
		t.Errorf("stats after deletion = %+v, %v; want none", stats, err)
	}
	records, err := s.repo.Records()
	if err != nil {
		t.Fatalf("repo.Records(): %v", err)
	}
	if len(records) != 2 || records[1].Source != "delete" || records[1].MachineID != m.MachineID ||
		records[1].SessionID != "ses_del" || records[1].SessionUpdated != 123456 || records[1].Hash != "" {
		t.Fatalf("manifest records after deletion = %+v", records)
	}
	if !s.repo.Has(hash) {
		t.Error("archived object removed by deletion")
	}
	if err := s.repo.Verify(); err != nil {
		t.Errorf("Verify() after deletion = %v", err)
	}

	// Deleting an already-deleted session is still 200.
	resp, body = doRequest(t, ts, http.MethodPost, "/api/v1/deletions", token, []byte(`{"session_id":"ses_del"}`))
	if resp.StatusCode != http.StatusOK {
		t.Errorf("repeat deletion status = %d, want 200; body = %s", resp.StatusCode, body)
	}
	if msg := errorMessageIfAny(body); msg != "" {
		t.Errorf("repeat deletion body has error %q", msg)
	}

	// Re-ingesting the same session restores the live index row.
	mustIngest(t, ts, token, "host", raw)
	if sessions, err := s.idx.ListSessions(index.SessionFilter{}); err != nil || len(sessions) != 1 || sessions[0].SessionID != "ses_del" {
		t.Errorf("sessions after re-ingest = %+v, %v; want ses_del restored", sessions, err)
	}
}

func errorMessageIfAny(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil {
		return e.Error
	}
	return ""
}

func TestDeletionEndpointMachineScoped(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m1, token1 := addMachineWithToken(t, s, "box-one", "push")
	m2, token2 := addMachineWithToken(t, s, "box-two", "push")
	raw := makeRawDoc(t, testDoc{SessionID: "ses_one", ProjectID: "p", Title: "one", Updated: 2000})
	mustIngest(t, ts, token1, "h1", raw)

	// Deleting from another machine identity must not remove box-one's session.
	resp, body := doRequest(t, ts, http.MethodPost, "/api/v1/deletions", token2, []byte(`{"session_id":"ses_one"}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deletion by other machine status = %d, body = %s", resp.StatusCode, body)
	}
	if _, _, ok, err := s.idx.Latest(m1.MachineID, "ses_one"); err != nil || !ok {
		t.Errorf("box-one session after other machine deletion = (ok=%v, err=%v), want still live", ok, err)
	}
	records, err := s.repo.Records()
	if err != nil {
		t.Fatalf("repo.Records(): %v", err)
	}
	if len(records) != 2 || records[1].Source != "delete" || records[1].MachineID != m2.MachineID || records[1].SessionID != "ses_one" {
		t.Errorf("deletion record should target token2's machine %s: %+v", m2.MachineID, records)
	}
}
