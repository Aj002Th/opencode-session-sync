package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Aj002Th/opencode-session-sync/internal/archive"
	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/opencode"
	"github.com/Aj002Th/opencode-session-sync/internal/server"
	"github.com/Aj002Th/opencode-session-sync/internal/state"
)

type doctorReport struct {
	out    io.Writer
	errors int
}

func (d *doctorReport) ok(format string, args ...any) {
	fmt.Fprintf(d.out, "ok: "+format+"\n", args...)
}

func (d *doctorReport) warn(format string, args ...any) {
	fmt.Fprintf(d.out, "warn: "+format+"\n", args...)
}

func (d *doctorReport) fail(format string, args ...any) {
	d.errors++
	fmt.Fprintf(d.out, "error: "+format+"\n", args...)
}

func (d *doctorReport) finish() error {
	if d.errors > 0 {
		return fmt.Errorf("doctor found %d error(s)", d.errors)
	}
	return nil
}

func defaultServiceJSONPath() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "opencode", "service.json")
	}
	return "~/.config/opencode/service.json"
}

func expandDoctorHome(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate home directory: %w", err)
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, strings.TrimPrefix(path, "~/")), nil
	}
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}
	rest := strings.TrimPrefix(path, "~")
	username := rest
	remainder := ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		username = rest[:i]
		remainder = rest[i+1:]
	}
	var home string
	if u, err := user.Lookup(username); err == nil && u.HomeDir != "" {
		home = u.HomeDir
	} else if cur, curErr := user.Current(); curErr == nil && cur.HomeDir != "" && cur.Username == username {
		home = cur.HomeDir
	} else {
		if err == nil {
			err = fmt.Errorf("user %q has no home directory", username)
		}
		return "", fmt.Errorf("expand home %q: %w", path, err)
	}
	if remainder == "" {
		return home, nil
	}
	return filepath.Join(home, remainder), nil
}

func flagChanged(cmd *cobra.Command, name string) bool {
	if cmd.Flags().Changed(name) {
		return true
	}
	if cmd.InheritedFlags().Changed(name) {
		return true
	}
	if root := cmd.Root(); root != nil && root.PersistentFlags().Changed(name) {
		return true
	}
	return false
}

func newDoctorCmd(opts *options, stdout io.Writer) *cobra.Command {
	var configPath string
	var serviceJSON string
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Run non-destructive diagnostics for the archive, databases, server, and local OpenCode",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			report := &doctorReport{out: stdout}
			dataDir := strings.TrimSpace(opts.dataDir)
			serverURL := strings.TrimSpace(opts.server)
			token := strings.TrimSpace(opts.token)

			configPath = strings.TrimSpace(configPath)
			if configPath != "" {
				cfg, err := server.LoadConfig(configPath)
				if err != nil {
					report.fail("config: %v", err)
					return report.finish()
				}
				if !flagChanged(cmd, "data-dir") && strings.TrimSpace(cfg.DataDir) != "" {
					dataDir = strings.TrimSpace(cfg.DataDir)
				}
				if token == "" && serverURL != "" {
					token = strings.TrimSpace(cfg.APIToken)
				}
				report.ok("config loaded (%s)", configPath)
			}
			if dataDir == "" {
				dataDir = strings.TrimSpace(opts.dataDir)
			}

			doctorCheckDataDir(report, dataDir)

			ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
			defer cancel()

			doctorCheckServer(report, ctx, serverURL, token)
			doctorCheckOpenCode(report, ctx, serviceJSON)
			return report.finish()
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "optional server.yaml to read data_dir and api_token from")
	cmd.Flags().StringVar(&serviceJSON, "service-json", defaultServiceJSONPath(), "path to local OpenCode service.json")
	return cmd
}

func doctorCheckDataDir(report *doctorReport, dataDir string) {
	if dataDir == "" {
		report.fail("data dir is empty")
		return
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			report.fail("data dir %s does not exist", dataDir)
		} else {
			report.fail("data dir %s: %v", dataDir, err)
		}
		return
	}
	if !info.IsDir() {
		report.fail("data dir %s is not a directory", dataDir)
		return
	}
	report.ok("data dir present (%s)", dataDir)

	manifestPath := filepath.Join(dataDir, "manifest.jsonl")
	objectsDir := filepath.Join(dataDir, "objects")
	manifestInfo, manifestErr := os.Stat(manifestPath)
	objectsInfo, objectsErr := os.Stat(objectsDir)
	archiveReady := true
	if manifestErr != nil {
		if os.IsNotExist(manifestErr) {
			report.fail("archive manifest %s is missing", manifestPath)
		} else {
			report.fail("archive manifest %s: %v", manifestPath, manifestErr)
		}
		archiveReady = false
	} else if manifestInfo.IsDir() {
		report.fail("archive manifest %s is a directory", manifestPath)
		archiveReady = false
	}
	if objectsErr != nil {
		if os.IsNotExist(objectsErr) {
			report.fail("archive objects directory %s is missing", objectsDir)
		} else {
			report.fail("archive objects directory %s: %v", objectsDir, objectsErr)
		}
		archiveReady = false
	} else if !objectsInfo.IsDir() {
		report.fail("archive objects path %s is not a directory", objectsDir)
		archiveReady = false
	}

	var liveSessions int
	manifestReadable := false
	if archiveReady {
		repo, err := archive.Open(dataDir)
		if err != nil {
			report.fail("archive open: %v", err)
		} else {
			records, recordsErr := repo.Records()
			if recordsErr != nil {
				report.fail("manifest unreadable: %v", recordsErr)
			} else {
				manifestReadable = true
				report.ok("manifest readable (%d records)", len(records))
				liveSessions = len(manifestLiveSessions(records))
			}
			if verifyErr := repo.Verify(); verifyErr != nil {
				report.fail("archive verify: %v", verifyErr)
			} else {
				report.ok("archive objects verified (hashes match manifest)")
			}
		}
	} else if reportErrCount(report) == 0 {
		// Unreachable today, kept as an explicit safety net: if archive files
		// are absent we already reported why.
		report.warn("archive checks skipped")
	}

	idxPath := filepath.Join(dataDir, "index.db")
	if _, err := os.Stat(idxPath); err != nil {
		if os.IsNotExist(err) {
			report.warn("index.db missing; run `opencode-sync --data-dir %s repo rebuild`", dataDir)
		} else {
			report.fail("index.db %s: %v", idxPath, err)
		}
	} else {
		ix, err := index.Open(idxPath)
		if err != nil {
			report.fail("index.db open: %v", err)
		} else {
			count, countErr := ix.CountSessions("")
			if countErr != nil {
				report.fail("index.db query: %v", countErr)
			} else {
				report.ok("index.db openable (%d sessions)", count)
				if manifestReadable {
					if count != liveSessions {
						report.warn("index has %d sessions but manifest implies %d live sessions; run `opencode-sync --data-dir %s repo rebuild`", count, liveSessions, dataDir)
					} else {
						report.ok("index matches manifest live sessions (%d)", liveSessions)
					}
				}
			}
			if closeErr := ix.Close(); closeErr != nil {
				report.warn("index.db close: %v", closeErr)
			}
		}
	}

	statePath := filepath.Join(dataDir, "state.db")
	if _, err := os.Stat(statePath); err != nil {
		if os.IsNotExist(err) {
			report.warn("state.db missing; runtime state has not been initialized yet")
		} else {
			report.fail("state.db %s: %v", statePath, err)
		}
	} else {
		st, err := state.Open(statePath)
		if err != nil {
			report.fail("state.db open: %v", err)
		} else {
			machines, machinesErr := st.ListMachines(true)
			if machinesErr != nil {
				report.fail("state.db machines: %v", machinesErr)
			} else {
				tokens, tokensErr := st.ListTokens("")
				if tokensErr != nil {
					report.fail("state.db tokens: %v", tokensErr)
				} else {
					active := 0
					for _, m := range machines {
						if m.ArchivedAt == nil {
							active++
						}
					}
					report.ok("state.db openable (%d active / %d total machines, %d tokens)", active, len(machines), len(tokens))
				}
			}
			if closeErr := st.Close(); closeErr != nil {
				report.warn("state.db close: %v", closeErr)
			}
		}
	}
}

// reportErrCount is a small helper so callers can distinguish "skipped
// because previous errors" without exposing the counter separately.
func reportErrCount(report *doctorReport) int { return report.errors }

func manifestLiveSessions(records []archive.Record) map[string]bool {
	live := make(map[string]bool)
	key := func(machineID, sessionID string) string {
		return machineID + "\x00" + sessionID
	}
	for _, rec := range records {
		switch rec.Source {
		case "delete":
			delete(live, key(rec.MachineID, rec.SessionID))
		case "merge":
			if rec.FromMachineID == "" || rec.IntoMachineID == "" || rec.FromMachineID == rec.IntoMachineID {
				continue
			}
			prefix := rec.FromMachineID + "\x00"
			for k := range live {
				if strings.HasPrefix(k, prefix) {
					sessionID := strings.TrimPrefix(k, prefix)
					delete(live, k)
					live[key(rec.IntoMachineID, sessionID)] = true
				}
			}
		default:
			if rec.MachineID != "" && rec.SessionID != "" {
				live[key(rec.MachineID, rec.SessionID)] = true
			}
		}
	}
	return live
}

func doctorCheckServer(report *doctorReport, ctx context.Context, serverURL, token string) {
	serverURL = strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if serverURL == "" || token == "" {
		report.warn("server check skipped (set --server and --token or env vars)")
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serverURL+"/api/v1/machines", nil)
	if err != nil {
		report.fail("server check: build request: %v", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		report.fail("server %s unreachable: %v", serverURL, err)
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		report.fail("server %s read response: %v", serverURL, err)
		return
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		msg := strings.TrimSpace(string(body))
		if json.Unmarshal(body, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		report.fail("server %s returned HTTP %d: %s", serverURL, resp.StatusCode, msg)
		return
	}
	var payload struct {
		Data    []state.Machine `json:"data"`
		Version string          `json:"version"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		report.fail("server %s decode /api/v1/machines: %v", serverURL, err)
		return
	}
	version := payload.Version
	if version == "" {
		version = "unknown"
	}
	report.ok("server %s reachable (version: %s, machines: %d)", serverURL, version, len(payload.Data))
}

func doctorCheckOpenCode(report *doctorReport, ctx context.Context, serviceJSON string) {
	expanded, err := expandDoctorHome(serviceJSON)
	if err != nil {
		report.fail("local OpenCode service.json path: %v", err)
		return
	}
	if expanded == "" {
		report.warn("local OpenCode check skipped (no service.json path configured)")
		return
	}
	if _, err := os.Stat(expanded); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			report.warn("local OpenCode service.json not found at %s; skipping", expanded)
		} else {
			report.fail("local OpenCode service.json %s: %v", expanded, err)
		}
		return
	}
	cl, err := opencode.NewFromServiceJSON(expanded, "")
	if err != nil {
		report.fail("local OpenCode service.json: %v", err)
		return
	}
	info, err := cl.Info(ctx)
	if err != nil {
		report.fail("local OpenCode /api/info: %v", err)
		return
	}
	hostname := "unknown"
	if info.Hostname != nil && strings.TrimSpace(*info.Hostname) != "" {
		hostname = strings.TrimSpace(*info.Hostname)
	}
	version := info.Version
	if version == "" {
		version = "unknown"
	}
	report.ok("local OpenCode reachable (hostname: %s, version: %s)", hostname, version)
}
