// Package apiclient is a small HTTP client for the opencode-sync server ops API.
package apiclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/state"
)

const defaultTimeout = 60 * time.Second

// Client talks to the opencode-sync HTTP API. BaseURL may have a trailing
// slash; HC defaults to an http.Client with a 60 second timeout.
type Client struct {
	BaseURL string
	Token   string
	HC      *http.Client
}

// RestoreRequest is the body of POST /api/v1/restores.
type RestoreRequest struct {
	SessionID string `json:"session_id"`
	Machine   string `json:"machine"`
	Hash      string `json:"hash"`
	ToTarget  string `json:"to_target"`
	Result    string `json:"result"`
}

// APIError is returned when the server responds with a non-2xx status. It
// carries the status, decoded {"error":...} message, and 409 candidates.
type APIError struct {
	StatusCode int
	Message    string
	Candidates []string
	Body       []byte
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	if len(e.Candidates) > 0 {
		return fmt.Sprintf("%s (candidates: %s)", msg, strings.Join(e.Candidates, ", "))
	}
	return msg
}

func (c *Client) baseURL() string {
	return strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
}

func (c *Client) httpClient() *http.Client {
	if c.HC != nil {
		return c.HC
	}
	return &http.Client{Timeout: defaultTimeout}
}

func parseAPIError(status int, body []byte) *APIError {
	e := &APIError{StatusCode: status, Body: body}
	var payload struct {
		Error      string   `json:"error"`
		Candidates []string `json:"candidates"`
	}
	if err := json.Unmarshal(body, &payload); err == nil && strings.TrimSpace(payload.Error) != "" {
		e.Message = payload.Error
		e.Candidates = payload.Candidates
		return e
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	e.Message = fmt.Sprintf("server returned %d: %s", status, msg)
	return e
}

func (c *Client) doRequest(ctx context.Context, method, path string, query url.Values, body any) ([]byte, http.Header, error) {
	base := c.baseURL()
	if base == "" {
		return nil, nil, fmt.Errorf("server URL is required")
	}
	u := base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}

	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, nil, fmt.Errorf("encode request: %w", err)
		}
		reader = bytes.NewReader(payload)
	}

	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return nil, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.Header, parseAPIError(resp.StatusCode, data)
	}
	return data, resp.Header, nil
}

func decodeData[T any](data []byte, what string) ([]T, error) {
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("decode %s response: %w", what, err)
	}
	raw := bytes.TrimSpace(env.Data)
	if len(raw) == 0 {
		return nil, fmt.Errorf("decode %s response: missing data field", what)
	}
	if bytes.Equal(raw, []byte("null")) {
		return nil, fmt.Errorf("decode %s response: data field is null", what)
	}
	var items []T
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("decode %s response data: %w", what, err)
	}
	if items == nil {
		items = []T{}
	}
	return items, nil
}

// ListSessions calls GET /api/v1/sessions.
func (c *Client) ListSessions(ctx context.Context, machine string, limit int) ([]index.SessionSummary, error) {
	q := url.Values{}
	if strings.TrimSpace(machine) != "" {
		q.Set("machine", machine)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	data, _, err := c.doRequest(ctx, http.MethodGet, "/api/v1/sessions", q, nil)
	if err != nil {
		return nil, err
	}
	return decodeData[index.SessionSummary](data, "sessions")
}

// RawSession calls GET /api/v1/sessions/{id}/raw and parses the archive hash
// and session summary response headers.
func (c *Client) RawSession(ctx context.Context, sessionID, machine string) (raw []byte, hash string, summary index.SessionSummary, err error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, "", summary, fmt.Errorf("session id is required")
	}
	q := url.Values{}
	if strings.TrimSpace(machine) != "" {
		q.Set("machine", machine)
	}
	data, headers, err := c.doRequest(ctx, http.MethodGet, "/api/v1/sessions/"+url.PathEscape(sessionID)+"/raw", q, nil)
	if err != nil {
		return nil, "", summary, err
	}
	hash = headers.Get("X-Archive-Hash")
	if rawSummary := headers.Get("X-Session-Summary"); rawSummary != "" {
		if err := json.Unmarshal([]byte(rawSummary), &summary); err != nil {
			return nil, "", summary, fmt.Errorf("decode X-Session-Summary header: %w", err)
		}
	}
	return data, hash, summary, nil
}

// Search calls GET /api/v1/search.
func (c *Client) Search(ctx context.Context, q, machine string) ([]index.MessageHit, error) {
	params := url.Values{}
	params.Set("q", q)
	if strings.TrimSpace(machine) != "" {
		params.Set("machine", machine)
	}
	data, _, err := c.doRequest(ctx, http.MethodGet, "/api/v1/search", params, nil)
	if err != nil {
		return nil, err
	}
	return decodeData[index.MessageHit](data, "search")
}

// Machines calls GET /api/v1/machines.
func (c *Client) Machines(ctx context.Context) ([]state.Machine, error) {
	data, _, err := c.doRequest(ctx, http.MethodGet, "/api/v1/machines", nil, nil)
	if err != nil {
		return nil, err
	}
	return decodeData[state.Machine](data, "machines")
}

// RecordRestore calls POST /api/v1/restores.
func (c *Client) RecordRestore(ctx context.Context, body RestoreRequest) error {
	_, _, err := c.doRequest(ctx, http.MethodPost, "/api/v1/restores", nil, body)
	return err
}
