package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeServerConfigFile(t *testing.T, path, dataDir string, targets ...PullTarget) {
	t.Helper()
	var b strings.Builder
	b.WriteString("addr: 127.0.0.1:0\n")
	b.WriteString("data_dir: " + dataDir + "\n")
	b.WriteString("api_token: " + testOpsToken + "\n")
	b.WriteString("pull_targets:\n")
	for _, target := range targets {
		b.WriteString("  - name: " + target.Name + "\n")
		b.WriteString("    url: " + target.URL + "\n")
		if target.OpencodePassword != "" {
			b.WriteString("    opencode_password: " + target.OpencodePassword + "\n")
		}
		interval := target.Interval
		if interval <= 0 {
			interval = 20 * time.Millisecond
		}
		b.WriteString("    interval: " + interval.String() + "\n")
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write server config: %v", err)
	}
}

func waitForRecord(t *testing.T, s *Server, sessionID string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		records, err := s.repo.Records()
		if err != nil {
			t.Fatalf("repo.Records() error = %v", err)
		}
		for _, rec := range records {
			if rec.SessionID == sessionID && rec.Source != "delete" && rec.Source != "merge" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %q was not ingested within %v; records = %+v", sessionID, timeout, records)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func hasRecordSession(s *Server, sessionID string) bool {
	records, err := s.repo.Records()
	if err != nil {
		return false
	}
	for _, rec := range records {
		if rec.SessionID == sessionID && rec.Source != "delete" && rec.Source != "merge" {
			return true
		}
	}
	return false
}

func TestReloadFromFileSwitchesPullTargets(t *testing.T) {
	fakeA := newFakeOpenCodeServer(t, "host-a", "2.6.7")
	fakeA.addSession(newFakeOpenCodeSession(t, "ses_a", 2000, "pa", "session A"))
	fakeB := newFakeOpenCodeServer(t, "host-b", "2.6.8")
	fakeB.addSession(newFakeOpenCodeSession(t, "ses_b", 3000, "pb", "session B"))
	upstreamA := newFakePullServer(t, fakeA)
	upstreamB := newFakePullServer(t, fakeB)

	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	cfgPath := filepath.Join(root, "server.yaml")
	targetA := PullTarget{Name: "target-a", URL: upstreamA.URL, OpencodePassword: "pw", Interval: 20 * time.Millisecond}
	targetB := PullTarget{Name: "target-b", URL: upstreamB.URL, OpencodePassword: "pw", Interval: 20 * time.Millisecond}
	writeServerConfigFile(t, cfgPath, dataDir, targetA)

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run() error = %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Run() did not stop after cancel")
		}
	}()

	waitForRecord(t, s, "ses_a", 3*time.Second)

	// Exercise API auth concurrently with config reload (race detector coverage).
	api := httptest.NewServer(s.Handler())
	defer api.Close()
	apiStop := make(chan struct{})
	apiErr := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: time.Second}
		for {
			select {
			case <-apiStop:
				apiErr <- nil
				return
			default:
			}
			req, err := http.NewRequest(http.MethodGet, api.URL+"/api/v1/machines", nil)
			if err != nil {
				apiErr <- err
				return
			}
			req.Header.Set("Authorization", "Bearer "+testOpsToken)
			resp, err := client.Do(req)
			if err != nil {
				apiErr <- err
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				apiErr <- fmt.Errorf("GET machines status = %d", resp.StatusCode)
				return
			}
		}
	}()
	defer func() {
		close(apiStop)
		if err := <-apiErr; err != nil {
			t.Errorf("concurrent API request error = %v", err)
		}
	}()

	writeServerConfigFile(t, cfgPath, dataDir, targetB)
	if err := s.ReloadFromFile(cfgPath); err != nil {
		t.Fatalf("ReloadFromFile() error = %v", err)
	}
	waitForRecord(t, s, "ses_b", 3*time.Second)

	// Old target A must no longer be polled.
	fakeA.addSession(newFakeOpenCodeSession(t, "ses_a_after_reload", 4000, "pa", "session A after reload"))
	time.Sleep(150 * time.Millisecond)
	if hasRecordSession(s, "ses_a_after_reload") {
		t.Fatal("old pull target A was still polled after reload")
	}
	if !hasRecordSession(s, "ses_b") {
		t.Fatal("new pull target B was not ingested")
	}
	if got := s.Config().PullTargets; len(got) != 1 || got[0].Name != "target-b" {
		t.Errorf("Config().PullTargets = %+v, want target-b only", got)
	}
}

func TestReloadFromFileRejectsInvalidAndImmutableConfig(t *testing.T) {
	fake := newFakeOpenCodeServer(t, "host-old", "2.6.7")
	fake.addSession(newFakeOpenCodeSession(t, "ses_old", 2000, "p", "old session"))
	upstream := newFakePullServer(t, fake)

	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	cfgPath := filepath.Join(root, "server.yaml")
	target := PullTarget{Name: "old-target", URL: upstream.URL, OpencodePassword: "pw", Interval: 20 * time.Millisecond}
	writeServerConfigFile(t, cfgPath, dataDir, target)

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run() error = %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Run() did not stop after cancel")
		}
	}()

	waitForRecord(t, s, "ses_old", 3*time.Second)

	validBase := "addr: 127.0.0.1:0\ndata_dir: " + dataDir + "\napi_token: " + testOpsToken + "\npull_targets:\n" +
		"  - name: old-target\n    url: " + upstream.URL + "\n    opencode_password: pw\n    interval: 20ms\n"

	cases := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "invalid yaml",
			content: "pull_targets: [\n",
			want:    "parse config",
		},
		{
			name:    "invalid target",
			content: strings.Replace(validBase, "url: "+upstream.URL, "url: \"\"", 1),
			want:    "url must not be empty",
		},
		{
			name:    "changed api token",
			content: strings.Replace(validBase, "api_token: "+testOpsToken, "api_token: other-secret", 1),
			want:    "api_token is immutable",
		},
		{
			name:    "changed addr",
			content: strings.Replace(validBase, "addr: 127.0.0.1:0", "addr: 127.0.0.1:9999", 1),
			want:    "addr is immutable",
		},
		{
			name:    "changed data dir",
			content: strings.Replace(validBase, "data_dir: "+dataDir, "data_dir: "+filepath.Join(root, "other"), 1),
			want:    "data_dir is immutable",
		},
	}
	for i, tc := range cases {
		if err := os.WriteFile(cfgPath, []byte(tc.content), 0o600); err != nil {
			t.Fatalf("write invalid config %d: %v", i, err)
		}
		if err := s.ReloadFromFile(cfgPath); err == nil {
			t.Fatalf("%s: ReloadFromFile() error = nil, want error", tc.name)
		} else if !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: ReloadFromFile() error = %q, want contains %q", tc.name, err.Error(), tc.want)
		}
		if got := s.Config().PullTargets; len(got) != 1 || got[0].Name != "old-target" {
			t.Fatalf("%s: config changed after failed reload: %+v", tc.name, got)
		}
	}

	// Old target keeps polling after all failed reloads.
	fake.addSession(newFakeOpenCodeSession(t, "ses_after_failed_reloads", 3000, "p", "still polling"))
	waitForRecord(t, s, "ses_after_failed_reloads", 3*time.Second)
}
