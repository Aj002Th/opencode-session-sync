package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/transfer"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func connectMCP(t *testing.T, endpoint, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "opencode-sync-test", Version: "v0.0.1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: endpoint,
		HTTPClient: &http.Client{Transport: bearerTransport{
			token: token,
			base:  http.DefaultTransport,
		}},
		DisableStandaloneSSE: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	t.Cleanup(func() {
		_ = cs.Close()
	})
	return cs
}

func callMCPTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%q) error = %v", name, err)
	}
	if res.IsError {
		t.Fatalf("CallTool(%q) returned tool error: %s", name, mcpResultText(res))
	}
	return res
}

func mcpResultText(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func mcpStructuredJSON(t *testing.T, res *mcp.CallToolResult) []byte {
	t.Helper()
	if res.StructuredContent != nil {
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("marshal StructuredContent: %v", err)
		}
		return b
	}
	if text := mcpResultText(res); text != "" {
		return []byte(text)
	}
	t.Fatal("tool result has neither structured content nor text content")
	return nil
}

func TestMCPToolsListedAndListSessions(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m, token := addMachineWithToken(t, s, "我的台式机", "push")

	raw := makeRawDoc(t, testDoc{
		SessionID: "ses_mcp_list",
		ProjectID: "proj-mcp",
		Title:     "MCP 会话标题",
		Updated:   4000,
		Messages: []map[string]any{
			userMessage("m1", "第一消息", 3900),
			userMessage("m2", "second message", 3950),
		},
	})
	mustIngest(t, ts, token, "desktop-host", raw)

	cs := connectMCP(t, ts.URL+"/mcp", testOpsToken)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"list_sessions", "search_messages", "get_session", "session_stats"} {
		if !names[want] {
			t.Errorf("ListTools() missing %q; got %v", want, names)
		}
	}

	res := callMCPTool(t, cs, "list_sessions", map[string]any{"machine": "我的台式机"})
	var out struct {
		Sessions []index.SessionSummary `json:"sessions"`
	}
	if err := json.Unmarshal(mcpStructuredJSON(t, res), &out); err != nil {
		t.Fatalf("decode list_sessions output: %v", err)
	}
	if len(out.Sessions) != 1 {
		t.Fatalf("list_sessions returned %d sessions, want 1: %+v", len(out.Sessions), out.Sessions)
	}
	got := out.Sessions[0]
	if got.SessionID != "ses_mcp_list" || got.MachineID != m.MachineID || got.Title != "MCP 会话标题" {
		t.Errorf("list_sessions session = %+v", got)
	}
}

func TestMCPSearchAndStats(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m, token := addMachineWithToken(t, s, "我的台式机", "push")

	raw := makeRawDoc(t, testDoc{
		SessionID: "ses_mcp_search",
		ProjectID: "proj-mcp",
		Title:     "搜索测试",
		Updated:   5000,
		Messages: []map[string]any{
			userMessage("m1", "登录失败排查记录", 4900),
			userMessage("m2", "unrelated body", 4950),
		},
	})
	mustIngest(t, ts, token, "desktop-host", raw)

	cs := connectMCP(t, ts.URL+"/mcp", testOpsToken)

	// Two-rune Chinese query exercises the LIKE fallback.
	res := callMCPTool(t, cs, "search_messages", map[string]any{
		"query":   "登录",
		"machine": "我的台式机",
	})
	var searchOut struct {
		Hits []index.MessageHit `json:"hits"`
	}
	if err := json.Unmarshal(mcpStructuredJSON(t, res), &searchOut); err != nil {
		t.Fatalf("decode search_messages output: %v", err)
	}
	if len(searchOut.Hits) != 1 {
		t.Fatalf("search_messages hits = %+v, want 1", searchOut.Hits)
	}
	hit := searchOut.Hits[0]
	if hit.SessionID != "ses_mcp_search" || hit.MessageID != "m1" || !strings.Contains(hit.Text, "登录") {
		t.Errorf("search_messages hit = %+v", hit)
	}

	res = callMCPTool(t, cs, "session_stats", map[string]any{"group_by": "machine"})
	var statsOut struct {
		Rows []index.StatRow `json:"rows"`
	}
	if err := json.Unmarshal(mcpStructuredJSON(t, res), &statsOut); err != nil {
		t.Fatalf("decode session_stats output: %v", err)
	}
	if len(statsOut.Rows) != 1 {
		t.Fatalf("session_stats rows = %+v, want 1", statsOut.Rows)
	}
	row := statsOut.Rows[0]
	if row.Key != m.MachineID || row.Sessions != 1 || row.Messages != 2 {
		t.Errorf("session_stats row = %+v, want machine %s / 1 session / 2 messages", row, m.MachineID)
	}
}

func TestMCPGetSessionRawRoundTrip(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	m, token := addMachineWithToken(t, s, "我的台式机", "push")

	raw := makeRawDoc(t, testDoc{
		SessionID: "ses_mcp_raw",
		ProjectID: "proj-mcp",
		Title:     "Raw 回环",
		Updated:   6000,
		Messages: []map[string]any{
			userMessage("m1", "第一条", 5900),
			userMessage("m2", "第二条", 5950),
		},
	})
	ingested := mustIngest(t, ts, token, "desktop-host", raw)

	cs := connectMCP(t, ts.URL+"/mcp", testOpsToken)
	res := callMCPTool(t, cs, "get_session", map[string]any{
		"session_id": "ses_mcp_raw",
		"machine":    "我的台式机",
	})

	var out struct {
		MachineID string          `json:"machine_id"`
		SessionID string          `json:"session_id"`
		Hash      string          `json:"hash"`
		Document  json.RawMessage `json:"document"`
	}
	structured := mcpStructuredJSON(t, res)
	if err := json.Unmarshal(structured, &out); err != nil {
		t.Fatalf("decode get_session output: %v", err)
	}
	if out.MachineID != m.MachineID || out.SessionID != "ses_mcp_raw" || out.Hash != ingested.Hash {
		t.Errorf("get_session envelope = machine %q session %q hash %q", out.MachineID, out.SessionID, out.Hash)
	}
	if len(out.Document) == 0 || string(out.Document) == "null" {
		t.Fatalf("get_session document is empty: %s", structured)
	}
	doc, err := transfer.Parse(out.Document)
	if err != nil {
		t.Fatalf("transfer.Parse(get_session document) error = %v; document = %s", err, out.Document)
	}
	if doc.Info.ID != "ses_mcp_raw" || len(doc.Messages) != 2 {
		t.Errorf("parsed document info.id = %q, messages = %d; want ses_mcp_raw / 2", doc.Info.ID, len(doc.Messages))
	}

	// Missing session is reported as a tool error with clear text.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	errRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_session",
		Arguments: map[string]any{"session_id": "ses_missing", "machine": "我的台式机"},
	})
	if err != nil {
		t.Fatalf("CallTool(get_session missing) protocol error = %v", err)
	}
	if !errRes.IsError || !strings.Contains(mcpResultText(errRes), "not found") {
		t.Errorf("get_session missing result = IsError %v, text %q; want tool error mentioning not found",
			errRes.IsError, mcpResultText(errRes))
	}
}

func TestMCPRequiresToken(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)

	initBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"v0.0.1"}}}`)
	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "missing"},
		{name: "wrong", token: "wrong-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(string(initBody)))
			if err != nil {
				t.Fatalf("NewRequest() error = %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("POST /mcp: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("POST /mcp status = %d, want 401", resp.StatusCode)
			}
		})
	}
}
