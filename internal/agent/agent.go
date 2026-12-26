// Package agent implements the push agent that archives local OpenCode
// sessions into a sync server.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Aj002Th/opencode-session-sync/internal/opencode"
)

const (
	defaultInterval    = 5 * time.Minute
	defaultHTTPTimeout = 2 * time.Minute
	agentVersion       = "v0.0.1"
	errorBodyLimit     = 4 << 10
)

// Config is the agent YAML configuration.
type Config struct {
	ServerURL           string        `yaml:"server_url"`
	Token               string        `yaml:"token"`
	MachineID           string        `yaml:"machine_id"`
	OpenCodeURL         string        `yaml:"opencode_url"`
	OpenCodePassword    string        `yaml:"opencode_password"`
	OpenCodeServiceJSON string        `yaml:"opencode_service_json"`
	Interval            time.Duration `yaml:"interval"`
	StateFile           string        `yaml:"state_file"`
	Hostname            string        `yaml:"hostname"`
}

type durationValue time.Duration

func (d *durationValue) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("interval must be a scalar string, got %s", value.Tag)
	}
	s := strings.TrimSpace(value.Value)
	if s == "" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid interval %q: %w", value.Value, err)
	}
	if parsed < 0 {
		return fmt.Errorf("interval %q must not be negative", value.Value)
	}
	*d = durationValue(parsed)
	return nil
}

// UnmarshalYAML decodes the agent configuration directly into Config fields so
// there is no second mirror struct to drift out of sync.
func (c *Config) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("agent config must be a YAML mapping, got %s", value.Tag)
	}
	for i := 0; i+1 < len(value.Content); i += 2 {
		key := value.Content[i].Value
		node := value.Content[i+1]
		var err error
		switch key {
		case "server_url":
			err = node.Decode(&c.ServerURL)
		case "token":
			err = node.Decode(&c.Token)
		case "machine_id":
			err = node.Decode(&c.MachineID)
		case "opencode_url":
			err = node.Decode(&c.OpenCodeURL)
		case "opencode_password":
			err = node.Decode(&c.OpenCodePassword)
		case "opencode_service_json":
			err = node.Decode(&c.OpenCodeServiceJSON)
		case "interval":
			var d durationValue
			if err = node.Decode(&d); err == nil {
				c.Interval = time.Duration(d)
			}
		case "state_file":
			err = node.Decode(&c.StateFile)
		case "hostname":
			err = node.Decode(&c.Hostname)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func defaultStateFile() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate home directory: %w", err)
	}
	return filepath.Join(home, ".local", "share", "opencode-sync", "agent-state.json"), nil
}

// LoadConfig reads and parses the agent YAML configuration, applying defaults.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.OpenCodeServiceJSON = strings.TrimSpace(cfg.OpenCodeServiceJSON)
	cfg.StateFile = strings.TrimSpace(cfg.StateFile)
	if cfg.Interval <= 0 {
		cfg.Interval = defaultInterval
	}
	if cfg.OpenCodeServiceJSON == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Config{}, fmt.Errorf("locate home directory: %w", err)
		}
		cfg.OpenCodeServiceJSON = filepath.Join(home, ".config", "opencode", "service.json")
	} else {
		expanded, err := expandHome(cfg.OpenCodeServiceJSON)
		if err != nil {
			return Config{}, err
		}
		cfg.OpenCodeServiceJSON = expanded
	}
	if cfg.StateFile == "" {
		stateFile, err := defaultStateFile()
		if err != nil {
			return Config{}, err
		}
		cfg.StateFile = stateFile
	} else {
		expanded, err := expandHome(cfg.StateFile)
		if err != nil {
			return Config{}, err
		}
		cfg.StateFile = expanded
	}
	return cfg, nil
}

func expandHome(path string) (string, error) {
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

// Agent pushes changed OpenCode sessions to the sync server.
type Agent struct {
	cfg   Config
	cl    *opencode.Client
	hc    *http.Client
	state map[string]int64
}

// New builds an Agent from cfg. It loads any previously persisted state file
// and constructs the OpenCode client from OpenCodeURL or the service JSON.
func New(cfg Config) (*Agent, error) {
	if cfg.OpenCodeServiceJSON != "" {
		expanded, err := expandHome(cfg.OpenCodeServiceJSON)
		if err != nil {
			return nil, err
		}
		cfg.OpenCodeServiceJSON = expanded
	}
	var cl *opencode.Client
	if cfg.OpenCodeURL != "" {
		cl = opencode.New(cfg.OpenCodeURL, cfg.OpenCodePassword)
	} else {
		var err error
		cl, err = opencode.NewFromServiceJSON(cfg.OpenCodeServiceJSON, "")
		if err != nil {
			return nil, fmt.Errorf("create opencode client: %w", err)
		}
	}
	state := make(map[string]int64)
	if strings.TrimSpace(cfg.StateFile) == "" {
		defaultPath, err := defaultStateFile()
		if err != nil {
			return nil, err
		}
		cfg.StateFile = defaultPath
	}
	expanded, err := expandHome(cfg.StateFile)
	if err != nil {
		return nil, err
	}
	cfg.StateFile = expanded
	if err := loadStateFile(cfg.StateFile, state); err != nil {
		return nil, err
	}
	return &Agent{
		cfg:   cfg,
		cl:    cl,
		hc:    &http.Client{Timeout: defaultHTTPTimeout},
		state: state,
	}, nil
}

func loadStateFile(path string, state map[string]int64) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read agent state %s: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	var loaded map[string]int64
	if err := json.Unmarshal(data, &loaded); err != nil {
		return fmt.Errorf("parse agent state %s: %w", path, err)
	}
	for id, updated := range loaded {
		state[id] = updated
	}
	return nil
}

func cloneState(src map[string]int64) map[string]int64 {
	dst := make(map[string]int64, len(src)+1)
	for id, updated := range src {
		dst[id] = updated
	}
	return dst
}

func (a *Agent) saveState() error {
	return a.saveStateMap(a.state)
}

func (a *Agent) saveStateMap(state map[string]int64) error {
	if a.cfg.StateFile == "" {
		return nil
	}
	dir := filepath.Dir(a.cfg.StateFile)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create agent state directory: %w", err)
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode agent state: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".agent-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp agent state: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write temp agent state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync temp agent state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close temp agent state: %w", err)
	}
	if err := os.Rename(tmpName, a.cfg.StateFile); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename temp agent state into place: %w", err)
	}
	dirFile, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open agent state directory: %w", err)
	}
	defer dirFile.Close()
	if err := dirFile.Sync(); err != nil {
		return fmt.Errorf("sync agent state directory: %w", err)
	}
	return nil
}

type serverSessionUpdate struct {
	SessionID      string `json:"session_id"`
	SessionUpdated int64  `json:"session_updated"`
}

// reconcileServerState fetches the server's latest per-session update times for
// this agent's machine and merges them with local state using max(server,
// local). The server index is authoritative for dedupe; callers fall back to
// local state when this query fails.
func (a *Agent) reconcileServerState(ctx context.Context) error {
	endpoint := strings.TrimRight(a.cfg.ServerURL, "/") + "/api/v1/agent/state"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("build agent state request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	req.Header.Set("Accept", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
		msg := strings.TrimSpace(string(snippet))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return fmt.Errorf("GET %s: HTTP %d: %s", endpoint, resp.StatusCode, msg)
	}
	var payload struct {
		Data []serverSessionUpdate `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&payload); err != nil {
		return fmt.Errorf("decode %s response: %w", endpoint, err)
	}
	var next map[string]int64
	for _, update := range payload.Data {
		if update.SessionID == "" {
			continue
		}
		if update.SessionUpdated > a.state[update.SessionID] {
			if next == nil {
				next = cloneState(a.state)
			}
			if update.SessionUpdated > next[update.SessionID] {
				next[update.SessionID] = update.SessionUpdated
			}
		}
	}
	if next != nil {
		if err := a.saveStateMap(next); err != nil {
			return fmt.Errorf("save reconciled agent state: %w", err)
		}
		a.state = next
	}
	return nil
}

// RunOnce pushes every session that is new or has a newer update timestamp
// than the persisted state. It first reconciles with the server index
// (max(server, local)) and falls back to local state if that query fails.
func (a *Agent) RunOnce(ctx context.Context) (pushed int, err error) {
	if err := a.reconcileServerState(ctx); err != nil {
		log.Printf("agent: reconcile server state failed (using local state): %v", err)
	}
	info, err := a.cl.Info(ctx)
	if err != nil {
		return 0, fmt.Errorf("get opencode info: %w", err)
	}
	hostname := ""
	if info.Hostname != nil && strings.TrimSpace(*info.Hostname) != "" {
		hostname = strings.TrimSpace(*info.Hostname)
	} else if strings.TrimSpace(a.cfg.Hostname) != "" {
		hostname = strings.TrimSpace(a.cfg.Hostname)
	} else if h, hostErr := os.Hostname(); hostErr == nil {
		hostname = strings.TrimSpace(h)
	}

	sessions, err := a.cl.ListSessions(ctx)
	if err != nil {
		return 0, fmt.Errorf("list sessions: %w", err)
	}
	current := make(map[string]bool, len(sessions))
	for _, sess := range sessions {
		current[sess.ID] = true
	}

	for _, sess := range sessions {
		if updated, ok := a.state[sess.ID]; ok && sess.Time.Updated <= updated {
			continue
		}
		raw, err := a.cl.Export(ctx, sess.ID)
		if err != nil {
			return pushed, fmt.Errorf("export session %s: %w", sess.ID, err)
		}
		if err := a.push(ctx, hostname, raw); err != nil {
			return pushed, fmt.Errorf("push session %s: %w", sess.ID, err)
		}
		pushed++
		next := cloneState(a.state)
		next[sess.ID] = sess.Time.Updated
		if err := a.saveStateMap(next); err != nil {
			return pushed, fmt.Errorf("save state after session %s: %w", sess.ID, err)
		}
		a.state = next
	}

	// Sessions remembered in local state but absent from a successful complete
	// local listing were deleted locally; propagate tombstones. Failed deletes
	// keep their state entry so the next run retries.
	missing := make([]string, 0)
	for id := range a.state {
		if !current[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	failedDeletes := 0
	var firstDeleteErr error
	for _, id := range missing {
		if err := a.deleteSession(ctx, id); err != nil {
			failedDeletes++
			if firstDeleteErr == nil {
				firstDeleteErr = fmt.Errorf("delete session %s: %w", id, err)
			}
			continue
		}
		next := cloneState(a.state)
		delete(next, id)
		if err := a.saveStateMap(next); err != nil {
			return pushed, fmt.Errorf("save state after deleting session %s: %w", id, err)
		}
		a.state = next
	}
	if failedDeletes > 0 {
		return pushed, fmt.Errorf("%d session deletion(s) failed: %w", failedDeletes, firstDeleteErr)
	}
	return pushed, nil
}

func (a *Agent) deleteSession(ctx context.Context, sessionID string) error {
	endpoint := strings.TrimRight(a.cfg.ServerURL, "/") + "/api/v1/deletions"
	body, err := json.Marshal(map[string]any{"session_id": sessionID})
	if err != nil {
		return fmt.Errorf("encode deletion request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build deletion request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.hc.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
		msg := strings.TrimSpace(string(snippet))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return fmt.Errorf("POST %s: HTTP %d: %s", endpoint, resp.StatusCode, msg)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return nil
}

func (a *Agent) push(ctx context.Context, hostname string, raw json.RawMessage) error {
	endpoint := strings.TrimRight(a.cfg.ServerURL, "/") + "/api/v1/ingest"
	hostJSON, err := json.Marshal(strings.TrimSpace(hostname))
	if err != nil {
		return fmt.Errorf("encode hostname: %w", err)
	}
	body := make([]byte, 0, len(raw)+len(hostJSON)+64)
	body = append(body, `{"hostname":`...)
	body = append(body, hostJSON...)
	body = append(body, `,"agent_version":"`+agentVersion+`","data":`...)
	body = append(body, raw...)
	body = append(body, '}')

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build ingest request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.hc.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
		msg := strings.TrimSpace(string(snippet))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return fmt.Errorf("POST %s: HTTP %d: %s", endpoint, resp.StatusCode, msg)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return nil
}

// Run calls RunOnce immediately and then on the configured interval until ctx
// is canceled, logging errors.
func (a *Agent) Run(ctx context.Context) {
	interval := a.cfg.Interval
	if interval <= 0 {
		interval = defaultInterval
	}
	run := func() {
		if _, err := a.RunOnce(ctx); err != nil {
			log.Printf("agent: %v", err)
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
