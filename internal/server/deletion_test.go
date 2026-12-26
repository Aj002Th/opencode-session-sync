package server

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/state"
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
	for _, payload := range []string{
		`{"session_id":""}`,
		`{"session_id":"  "}`,
		`{not json`,
		`{"session_id":"ses_del","deleted_at":-1}`,
		`{"session_id":"ses_del","extra":true}`,
		`{"session_id":"ses_del"}{"session_id":"ses_again"}`,
		`{"session_id":"ses_del"} trailing`,
	} {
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

func TestPullInvalidListDataDoesNotDelete(t *testing.T) {
	cases := []struct {
		name      string
		responses []string
	}{
		{name: "missing data", responses: []string{`{}`}},
		{name: "null data", responses: []string{`{"data":null}`}},
		{name: "non-array data", responses: []string{`{"data":{"id":"ses_keep"}}`}},
		{name: "second page null", responses: []string{
			`{"data":[{"id":"ses_keep","projectID":"p","title":"keep","time":{"updated":2000}}],"cursor":{"next":"c2"}}`,
			`{"data":null,"cursor":{"next":null}}`,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeOpenCodeServer(t, "invalid-list-host", "2.6.7")
			fake.addSession(newFakeOpenCodeSession(t, "ses_keep", 2000, "p", "keep"))
			upstream := newFakePullServer(t, fake)
			s := openTestServer(t, Config{
				DataDir:  t.TempDir(),
				APIToken: testOpsToken,
				PullTargets: []PullTarget{{
					Name:             "invalid-list-box",
					URL:              upstream.URL,
					OpencodePassword: "pw",
				}},
			})
			target := s.cfg.PullTargets[0]
			ctx := context.Background()
			if ingested, err := s.PullOnce(ctx, target); err != nil || ingested != 1 {
				t.Fatalf("initial PullOnce() = (%d, %v), want (1, nil)", ingested, err)
			}
			fake.setListResponses(tc.responses...)
			ingested, err := s.PullOnce(ctx, target)
			if err == nil {
				t.Fatal("PullOnce() with invalid list data succeeded, want error")
			}
			if ingested != 0 {
				t.Errorf("PullOnce() ingested = %d, want 0", ingested)
			}
			machine, err := s.st.ResolveMachine("invalid-list-box")
			if err != nil {
				t.Fatalf("ResolveMachine(): %v", err)
			}
			if _, _, ok, err := s.idx.Latest(machine.MachineID, "ses_keep"); err != nil || !ok {
				t.Errorf("ses_keep after invalid list = (ok=%v, err=%v), want live", ok, err)
			}
			records, err := s.repo.Records()
			if err != nil {
				t.Fatalf("repo.Records(): %v", err)
			}
			if len(records) != 1 {
				t.Fatalf("manifest records = %d, want 1 (no deletion tombstone): %+v", len(records), records)
			}
			for _, rec := range records {
				if rec.Source == "delete" {
					t.Errorf("invalid list appended deletion: %+v", rec)
				}
			}
		})
	}
}

func TestPullDeletionScopedBySourceOwnerAndRebuildPreservesIt(t *testing.T) {
	fakeA := newFakeOpenCodeServer(t, "a-host", "2.6.7")
	fakeA.addSession(newFakeOpenCodeSession(t, "ses_a", 1000, "p", "a"))
	fakeB := newFakeOpenCodeServer(t, "b-host", "2.6.7")
	fakeB.addSession(newFakeOpenCodeSession(t, "ses_b", 2000, "p", "b"))
	upstreamA := newFakePullServer(t, fakeA)
	upstreamB := newFakePullServer(t, fakeB)

	root := t.TempDir()
	st, err := state.Open(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatalf("state.Open(): %v", err)
	}
	shared, err := st.AddMachine("shared-box", "both")
	if err != nil {
		st.Close()
		t.Fatalf("AddMachine(): %v", err)
	}
	token, _, err := st.CreateToken(shared.MachineID)
	if err != nil {
		st.Close()
		t.Fatalf("CreateToken(): %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("state.Close(): %v", err)
	}

	s := openTestServer(t, Config{
		DataDir:  root,
		APIToken: testOpsToken,
		PullTargets: []PullTarget{
			{Name: "target-a", MachineID: shared.MachineID, URL: upstreamA.URL, OpencodePassword: "pw"},
			{Name: "target-b", MachineID: shared.MachineID, URL: upstreamB.URL, OpencodePassword: "pw"},
		},
	})
	targetA, targetB := s.cfg.PullTargets[0], s.cfg.PullTargets[1]
	ctx := context.Background()
	if ingested, err := s.PullOnce(ctx, targetA); err != nil || ingested != 1 {
		t.Fatalf("PullOnce(A) = (%d, %v), want (1, nil)", ingested, err)
	}
	if ingested, err := s.PullOnce(ctx, targetB); err != nil || ingested != 1 {
		t.Fatalf("PullOnce(B) = (%d, %v), want (1, nil)", ingested, err)
	}

	ts := startTestHTTP(t, s)
	pushRaw := makeRawDoc(t, testDoc{
		SessionID: "ses_push", ProjectID: "p", Title: "push", Updated: 3000,
		Messages: []map[string]any{userMessage("m_push", "push body", 2900)},
	})
	mustIngest(t, ts, token, "shared-host", pushRaw)

	checkOwners := func(stage string) {
		t.Helper()
		owners, err := s.idx.SessionOwners(shared.MachineID)
		if err != nil {
			t.Fatalf("%s: SessionOwners() error = %v", stage, err)
		}
		want := map[string]string{
			"ses_a":    "pull:target-a",
			"ses_b":    "pull:target-b",
			"ses_push": "push",
		}
		if len(owners) != len(want) {
			t.Fatalf("%s: owners = %+v, want %v", stage, owners, want)
		}
		for _, owner := range owners {
			if want[owner.SessionID] != owner.SourceOwner {
				t.Errorf("%s: owner[%s] = %q, want %q", stage, owner.SessionID, owner.SourceOwner, want[owner.SessionID])
			}
		}
	}
	checkOwners("initial")

	records, err := s.repo.Records()
	if err != nil {
		t.Fatalf("repo.Records(): %v", err)
	}
	wantSourceID := map[string]string{"ses_a": "target-a", "ses_b": "target-b", "ses_push": ""}
	for _, rec := range records {
		if rec.Source == "delete" || rec.Source == "merge" {
			continue
		}
		if want, ok := wantSourceID[rec.SessionID]; ok && rec.SourceID != want {
			t.Errorf("manifest record %s source_id = %q, want %q", rec.SessionID, rec.SourceID, want)
		}
	}

	// Simulate index rebuild from the manifest: ownership must be restored.
	if err := s.idx.Reset(); err != nil {
		t.Fatalf("idx.Reset(): %v", err)
	}
	for _, rec := range records {
		var raw []byte
		if rec.Source != "delete" && rec.Source != "merge" {
			raw, err = s.repo.Get(rec.Hash)
			if err != nil {
				t.Fatalf("repo.Get(%s): %v", rec.Hash, err)
			}
		}
		if err := s.idx.ApplyManifestRecord(rec, raw); err != nil {
			t.Fatalf("ApplyManifestRecord(%s): %v", rec.SessionID, err)
		}
	}
	checkOwners("after rebuild")

	// Target B no longer lists ses_b: only B-owned ses_b is deleted; A-owned
	// ses_a and push-owned ses_push must survive.
	fakeB.removeSession("ses_b")
	if ingested, err := s.PullOnce(ctx, targetB); err != nil || ingested != 0 {
		t.Fatalf("PullOnce(B) after removal = (%d, %v), want (0, nil)", ingested, err)
	}
	for _, id := range []string{"ses_a", "ses_push"} {
		if _, _, ok, err := s.idx.Latest(shared.MachineID, id); err != nil || !ok {
			t.Errorf("%s after B deletion = (ok=%v, err=%v), want live", id, ok, err)
		}
	}
	if _, _, ok, err := s.idx.Latest(shared.MachineID, "ses_b"); err != nil || ok {
		t.Errorf("ses_b after B deletion = (ok=%v, err=%v), want deleted", ok, err)
	}

	// Target A no longer lists ses_a: A-owned ses_a is deleted; push-owned
	// ses_push is still never deleted by a pull target.
	fakeA.removeSession("ses_a")
	if ingested, err := s.PullOnce(ctx, targetA); err != nil || ingested != 0 {
		t.Fatalf("PullOnce(A) after removal = (%d, %v), want (0, nil)", ingested, err)
	}
	if _, _, ok, err := s.idx.Latest(shared.MachineID, "ses_a"); err != nil || ok {
		t.Errorf("ses_a after A deletion = (ok=%v, err=%v), want deleted", ok, err)
	}
	if _, _, ok, err := s.idx.Latest(shared.MachineID, "ses_push"); err != nil || !ok {
		t.Errorf("ses_push after pull deletions = (ok=%v, err=%v), want live", ok, err)
	}

	records, err = s.repo.Records()
	if err != nil {
		t.Fatalf("repo.Records() after deletions: %v", err)
	}
	deleted := make(map[string]bool)
	for _, rec := range records {
		if rec.Source == "delete" {
			deleted[rec.SessionID] = true
			if rec.MachineID != shared.MachineID {
				t.Errorf("deletion record machine = %q, want %q", rec.MachineID, shared.MachineID)
			}
			if rec.SessionID == "ses_push" {
				t.Errorf("pull appended deletion for push-owned session: %+v", rec)
			}
		}
	}
	if !deleted["ses_a"] || !deleted["ses_b"] || len(deleted) != 2 {
		t.Errorf("deletion sessions = %v, want exactly ses_a and ses_b", deleted)
	}
	if err := s.repo.Verify(); err != nil {
		t.Errorf("repo.Verify() after pull deletions = %v", err)
	}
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
