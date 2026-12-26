package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aj002Th/opencode-session-sync/internal/archive"
	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/state"
)

func setupHealthyDoctorDir(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()

	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	m, err := st.AddMachine("doctor-box", "push")
	if err != nil {
		st.Close()
		t.Fatalf("AddMachine() error = %v", err)
	}
	if _, _, err := st.CreateToken(m.MachineID); err != nil {
		st.Close()
		t.Fatalf("CreateToken() error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("state.Close() error = %v", err)
	}

	repo, err := archive.Open(dir)
	if err != nil {
		t.Fatalf("archive.Open() error = %v", err)
	}
	idx, err := index.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("index.Open() error = %v", err)
	}
	defer idx.Close()

	raw := makeRawDoc(t, "ses_doctor", "doctor session", 2000, []map[string]any{
		{"id": "msg_1", "type": "user", "text": "healthy body", "time": map[string]any{"created": 1900}},
	})
	rec := archive.Record{
		SessionID:      "ses_doctor",
		MachineID:      m.MachineID,
		Hostname:       "doctor-host",
		ProjectID:      "proj",
		Directory:      "/work/proj",
		SessionUpdated: 2000,
		ExportedAt:     5000,
		Source:         "push",
	}
	hash, dup, err := repo.Ingest(rec, raw)
	if err != nil || dup {
		t.Fatalf("repo.Ingest() = (%q, %v, %v)", hash, dup, err)
	}
	rec.Hash = hash
	if err := idx.Apply(rec, raw); err != nil {
		t.Fatalf("idx.Apply() error = %v", err)
	}
	return dir, hash
}

func TestDoctorHealthyDataDirAndConfig(t *testing.T) {
	t.Setenv("OPENCODE_SYNC_SERVER", "")
	t.Setenv("OPENCODE_SYNC_TOKEN", "")
	dir, _ := setupHealthyDoctorDir(t)
	missingService := filepath.Join(t.TempDir(), "absent-service.json")

	// Healthy local archive with no server configured: exit 0 and only warning
	// for the absent local OpenCode service.json / skipped server check.
	code, out, errOut := runCLI(t, "--data-dir", dir, "doctor", "--service-json", missingService)
	if code != 0 {
		t.Fatalf("doctor exit = %d, stderr = %q, stdout = %s", code, errOut, out)
	}
	for _, want := range []string{
		"ok: data dir present",
		"ok: manifest readable (1 records)",
		"ok: archive objects verified",
		"ok: index.db openable (1 sessions)",
		"ok: index matches manifest live sessions (1)",
		"ok: state.db openable (1 active / 1 total machines, 1 tokens)",
		"warn: local OpenCode service.json not found",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor stdout missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "error:") {
		t.Errorf("doctor stdout has unexpected error line:\n%s", out)
	}

	// --config supplies data_dir and api_token; fake server reports version.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/machines" || r.Header.Get("Authorization") != "Bearer ops-from-config" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":    []map[string]any{{"machine_id": "m1", "display_name": "box"}},
			"version": "v9.9.9",
		})
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "server.yaml")
	cfgYAML := "addr: 127.0.0.1:0\ndata_dir: " + dir + "\napi_token: ops-from-config\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	code, out, errOut = runCLI(t, "doctor", "--config", cfgPath, "--server", srv.URL,
		"--token", "ops-from-config", "--service-json", missingService)
	if code != 0 {
		t.Fatalf("doctor with config exit = %d, stderr = %q, stdout = %s", code, errOut, out)
	}
	if !strings.Contains(out, "ok: server "+srv.URL+" reachable (version: v9.9.9, machines: 1)") {
		t.Errorf("doctor stdout missing server check:\n%s", out)
	}
}

func TestDoctorCorruptObjectFails(t *testing.T) {
	t.Setenv("OPENCODE_SYNC_SERVER", "")
	t.Setenv("OPENCODE_SYNC_TOKEN", "")
	dir, hash := setupHealthyDoctorDir(t)
	objPath := filepath.Join(dir, "objects", hash[:2], hash+".json")
	if err := os.WriteFile(objPath, []byte(`{"tampered":true}`), 0o644); err != nil {
		t.Fatalf("corrupt object: %v", err)
	}
	code, out, errOut := runCLI(t, "--data-dir", dir, "doctor",
		"--service-json", filepath.Join(t.TempDir(), "absent.json"))
	if code == 0 {
		t.Fatalf("doctor exit = 0, want non-zero; stdout = %s", out)
	}
	if !strings.Contains(out, "error: archive verify:") {
		t.Errorf("doctor stdout missing archive verify error:\n%s", out)
	}
	if !strings.Contains(errOut, "doctor found") {
		t.Errorf("doctor stderr = %q, want summary error", errOut)
	}
}

func TestDoctorUnreachableServerFails(t *testing.T) {
	t.Setenv("OPENCODE_SYNC_SERVER", "")
	t.Setenv("OPENCODE_SYNC_TOKEN", "")
	dir, _ := setupHealthyDoctorDir(t)
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := closed.URL
	closed.Close()

	code, out, errOut := runCLI(t, "--data-dir", dir, "--server", url, "--token", "tok", "doctor",
		"--service-json", filepath.Join(t.TempDir(), "absent.json"))
	if code == 0 {
		t.Fatalf("doctor exit = 0, want non-zero; stdout = %s", out)
	}
	if !strings.Contains(out, "error: server "+url+" unreachable") {
		t.Errorf("doctor stdout missing unreachable server error:\n%s", out)
	}
	if !strings.Contains(errOut, "doctor found") {
		t.Errorf("doctor stderr = %q, want summary error", errOut)
	}
}

func TestDoctorAbsentOpenCodeWarnsOnly(t *testing.T) {
	t.Setenv("OPENCODE_SYNC_SERVER", "")
	t.Setenv("OPENCODE_SYNC_TOKEN", "")
	dir, _ := setupHealthyDoctorDir(t)
	code, out, _ := runCLI(t, "--data-dir", dir, "doctor",
		"--service-json", filepath.Join(t.TempDir(), "nowhere", "service.json"))
	if code != 0 {
		t.Fatalf("doctor exit = %d, want 0; stdout = %s", code, out)
	}
	if !strings.Contains(out, "warn: local OpenCode service.json not found") {
		t.Errorf("doctor stdout missing absent service.json warning:\n%s", out)
	}
	if strings.Contains(out, "error:") {
		t.Errorf("doctor stdout has unexpected error line:\n%s", out)
	}
}

func TestDoctorMissingIndexWarnsAndCorruptStateFails(t *testing.T) {
	t.Setenv("OPENCODE_SYNC_SERVER", "")
	t.Setenv("OPENCODE_SYNC_TOKEN", "")
	dir, _ := setupHealthyDoctorDir(t)
	if err := os.Remove(filepath.Join(dir, "index.db")); err != nil {
		t.Fatalf("remove index: %v", err)
	}
	code, out, _ := runCLI(t, "--data-dir", dir, "doctor",
		"--service-json", filepath.Join(t.TempDir(), "absent.json"))
	if code != 0 {
		t.Fatalf("doctor with missing index exit = %d, want 0; stdout = %s", code, out)
	}
	if !strings.Contains(out, "warn: index.db missing; run `opencode-sync --data-dir "+dir+" repo rebuild`") {
		t.Errorf("doctor stdout missing missing-index warning:\n%s", out)
	}

	if err := os.WriteFile(filepath.Join(dir, "state.db"), []byte("not a sqlite database"), 0o644); err != nil {
		t.Fatalf("corrupt state: %v", err)
	}
	code, out, _ = runCLI(t, "--data-dir", dir, "doctor",
		"--service-json", filepath.Join(t.TempDir(), "absent.json"))
	if code == 0 {
		t.Fatalf("doctor with corrupt state exit = 0, want non-zero; stdout = %s", out)
	}
	if !strings.Contains(out, "error: state.db open:") {
		t.Errorf("doctor stdout missing state.db error:\n%s", out)
	}
}
