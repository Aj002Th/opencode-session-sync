// Package opencode is a small HTTP client for a running OpenCode server.
package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	apiUsername    = "opencode"
	defaultTimeout = 60 * time.Second
	errorBodyLimit = 4 << 10
)

// Client talks to an OpenCode HTTP server using Basic auth.
type Client struct {
	baseURL  string
	username string
	password string
	hc       *http.Client
}

// ServerInfo is the response from GET /api/info.
type ServerInfo struct {
	Version  string   `json:"version"`
	Hostname *string  `json:"hostname"`
	PID      int      `json:"pid"`
	URLs     []string `json:"urls"`
}

// SessionInfo is the session summary returned by GET /api/session.
type SessionInfo struct {
	ID        string `json:"id"`
	ParentID  string `json:"parentID"`
	ProjectID string `json:"projectID"`
	Title     string `json:"title"`
	Time      struct {
		Updated int64 `json:"updated"`
	} `json:"time"`
}

// New returns a client for baseURL authenticated as opencode with password.
func New(baseURL, password string) *Client {
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		username: apiUsername,
		password: password,
		hc:       &http.Client{Timeout: defaultTimeout},
	}
}

// NewFromServiceJSON builds a client from an OpenCode service.json file
// containing hostname, port and password. An empty serviceJSONPath defaults
// to ~/.config/opencode/service.json. A non-empty baseURLOverride replaces
// the base URL derived from hostname and port.
func NewFromServiceJSON(serviceJSONPath, baseURLOverride string) (*Client, error) {
	if serviceJSONPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("opencode: locate home directory: %w", err)
		}
		serviceJSONPath = filepath.Join(home, ".config", "opencode", "service.json")
	} else {
		expanded, err := expandHome(serviceJSONPath)
		if err != nil {
			return nil, err
		}
		serviceJSONPath = expanded
	}

	data, err := os.ReadFile(serviceJSONPath)
	if err != nil {
		return nil, fmt.Errorf("opencode: read service.json %s: %w", serviceJSONPath, err)
	}
	var service struct {
		Hostname string `json:"hostname"`
		Port     int    `json:"port"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(data, &service); err != nil {
		return nil, fmt.Errorf("opencode: parse service.json %s: %w", serviceJSONPath, err)
	}

	baseURL := strings.TrimRight(strings.TrimSpace(baseURLOverride), "/")
	if baseURL == "" {
		if service.Hostname == "" {
			return nil, fmt.Errorf("opencode: service.json %s: missing hostname", serviceJSONPath)
		}
		if service.Port <= 0 {
			return nil, fmt.Errorf("opencode: service.json %s: invalid port %d", serviceJSONPath, service.Port)
		}
		baseURL = "http://" + net.JoinHostPort(service.Hostname, strconv.Itoa(service.Port))
	}
	return New(baseURL, service.Password), nil
}

func expandHome(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("opencode: locate home directory: %w", err)
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, strings.TrimPrefix(path, "~/")), nil
	}
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}
	// ~user or ~user/rest: resolve that user's home directory via os/user.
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
		return "", fmt.Errorf("opencode: expand home %q: %w", path, err)
	}
	if remainder == "" {
		return home, nil
	}
	return filepath.Join(home, remainder), nil
}

// Info fetches server version and host information.
func (c *Client) Info(ctx context.Context) (ServerInfo, error) {
	body, err := c.do(ctx, http.MethodGet, "/api/info", nil, nil)
	if err != nil {
		return ServerInfo{}, err
	}
	var info ServerInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return ServerInfo{}, fmt.Errorf("opencode: decode /api/info: %w", err)
	}
	return info, nil
}

// ListSessions fetches every session, following cursor.next page by page.
func (c *Client) ListSessions(ctx context.Context) ([]SessionInfo, error) {
	var sessions []SessionInfo
	cursor := ""
	seen := make(map[string]bool)
	for {
		query := url.Values{}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		body, err := c.do(ctx, http.MethodGet, "/api/session", query, nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data   json.RawMessage `json:"data"`
			Cursor struct {
				Next *string `json:"next"`
			} `json:"cursor"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("opencode: decode /api/session: %w", err)
		}
		data := bytes.TrimSpace(page.Data)
		if len(data) == 0 {
			return nil, errors.New("opencode: decode /api/session: missing data")
		}
		if bytes.Equal(data, []byte("null")) {
			return nil, errors.New("opencode: decode /api/session: data must be an array, got null")
		}
		if data[0] != '[' {
			return nil, fmt.Errorf("opencode: decode /api/session: data must be an array, got %q", data[0])
		}
		var pageSessions []SessionInfo
		if err := json.Unmarshal(data, &pageSessions); err != nil {
			return nil, fmt.Errorf("opencode: decode /api/session: %w", err)
		}
		sessions = append(sessions, pageSessions...)
		if page.Cursor.Next == nil || *page.Cursor.Next == "" {
			return sessions, nil
		}
		next := *page.Cursor.Next
		if seen[next] {
			return nil, fmt.Errorf("opencode: list sessions: cursor cycle at %q", next)
		}
		seen[next] = true
		cursor = next
	}
}

// Export fetches the session export document's raw data object without
// re-marshalling it.
func (c *Client) Export(ctx context.Context, sessionID string) (json.RawMessage, error) {
	path := "/api/experimental/session/" + url.PathEscape(sessionID) + "/export"
	body, err := c.do(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("opencode: decode export response: %w", err)
	}
	if len(envelope.Data) == 0 || bytes.Equal(bytes.TrimSpace(envelope.Data), []byte("null")) {
		return nil, errors.New("opencode: export response missing data")
	}
	return envelope.Data, nil
}

// Import posts an export document to the server. When location is non-empty
// the imported session is mounted at that directory. The returned data object
// from the server response is returned untouched.
func (c *Client) Import(ctx context.Context, raw json.RawMessage, location string) (json.RawMessage, error) {
	var doc struct {
		Info     json.RawMessage `json:"info"`
		Messages json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("opencode: decode import document: %w", err)
	}
	infoTrimmed := bytes.TrimSpace(doc.Info)
	if len(infoTrimmed) == 0 {
		return nil, errors.New("opencode: import document missing info")
	}
	if bytes.Equal(infoTrimmed, []byte("null")) {
		return nil, errors.New("opencode: import document info must not be null")
	}
	messagesTrimmed := bytes.TrimSpace(doc.Messages)
	if len(messagesTrimmed) == 0 {
		return nil, errors.New("opencode: import document missing messages")
	}
	if bytes.Equal(messagesTrimmed, []byte("null")) {
		return nil, errors.New("opencode: import document messages must not be null")
	}
	if messagesTrimmed[0] != '[' {
		return nil, errors.New("opencode: import document messages must be an array")
	}
	// Build the request body by concatenating the exact raw info and messages
	// bytes; re-marshalling through encoding/json would reformat them and HTML
	// escape characters such as '<', '>', and '&'.
	var buf bytes.Buffer
	buf.WriteString(`{"info":`)
	buf.Write(doc.Info)
	buf.WriteString(`,"messages":`)
	buf.Write(doc.Messages)
	if location != "" {
		var locationBuf bytes.Buffer
		enc := json.NewEncoder(&locationBuf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(struct {
			Directory string `json:"directory"`
		}{Directory: location}); err != nil {
			return nil, fmt.Errorf("opencode: encode import location: %w", err)
		}
		buf.WriteString(`,"location":`)
		buf.Write(bytes.TrimRight(locationBuf.Bytes(), "\n"))
	}
	buf.WriteByte('}')
	requestBody := buf.Bytes()
	body, err := c.do(ctx, http.MethodPost, "/api/experimental/session/import", nil, requestBody)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err == nil && len(envelope.Data) > 0 {
		return envelope.Data, nil
	}
	return json.RawMessage(trimmed), nil
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body []byte) ([]byte, error) {
	endpoint := c.baseURL + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, fmt.Errorf("opencode: build %s %s: %w", method, path, err)
	}
	req.SetBasicAuth(c.username, c.password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("opencode: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
		msg := strings.TrimSpace(string(snippet))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, fmt.Errorf("opencode: %s %s: HTTP %d: %s", method, path, resp.StatusCode, msg)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("opencode: read %s %s response: %w", method, path, err)
	}
	return data, nil
}
