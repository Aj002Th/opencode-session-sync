package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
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
	if got.MachineDisplayName != "我的台式机" || got.MachineHostname != "desktop-host" {
		t.Errorf("list_sessions machine display = %q / %q, want 我的台式机 / desktop-host", got.MachineDisplayName, got.MachineHostname)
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
	if hit.MachineDisplayName != "我的台式机" || hit.MachineHostname != "desktop-host" {
		t.Errorf("search_messages machine display = %q / %q, want 我的台式机 / desktop-host", hit.MachineDisplayName, hit.MachineHostname)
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
	if row.Key != "我的台式机" || row.MachineID != m.MachineID || row.MachineDisplayName != "我的台式机" ||
		row.Sessions != 1 || row.Messages != 2 {
		t.Errorf("session_stats row = %+v, want display name 我的台式机 / machine_id %s / 1 session / 2 messages", row, m.MachineID)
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
		MachineID          string          `json:"machine_id"`
		MachineDisplayName string          `json:"machine_display_name"`
		MachineHostname    string          `json:"machine_hostname"`
		SessionID          string          `json:"session_id"`
		Hash               string          `json:"hash"`
		Document           json.RawMessage `json:"document"`
	}
	structured := mcpStructuredJSON(t, res)
	if err := json.Unmarshal(structured, &out); err != nil {
		t.Fatalf("decode get_session output: %v", err)
	}
	if out.MachineID != m.MachineID || out.SessionID != "ses_mcp_raw" || out.Hash != ingested.Hash {
		t.Errorf("get_session envelope = machine %q session %q hash %q", out.MachineID, out.SessionID, out.Hash)
	}
	if out.MachineDisplayName != "我的台式机" || out.MachineHostname != "desktop-host" {
		t.Errorf("get_session machine display = %q / %q, want 我的台式机 / desktop-host", out.MachineDisplayName, out.MachineHostname)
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
	// The whole returned document must equal the ingested raw document, not
	// merely have the same message count.
	var compactGot, compactWant bytes.Buffer
	if err := json.Compact(&compactGot, out.Document); err != nil {
		t.Fatalf("compact returned document: %v", err)
	}
	if err := json.Compact(&compactWant, raw); err != nil {
		t.Fatalf("compact ingested document: %v", err)
	}
	if !bytes.Equal(compactGot.Bytes(), compactWant.Bytes()) {
		t.Errorf("get_session document mismatch:\n got: %s\nwant: %s", compactGot.Bytes(), compactWant.Bytes())
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(out.Document, &gotValue); err != nil {
		t.Fatalf("decode returned generic document: %v", err)
	}
	if err := json.Unmarshal(raw, &wantValue); err != nil {
		t.Fatalf("decode ingested generic document: %v", err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Errorf("get_session generic document mismatch:\n got: %#v\nwant: %#v", gotValue, wantValue)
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

func TestMCPFiltersAndCursorPagination(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	_, token := addMachineWithToken(t, s, "filter-box", "push")

	mustIngest(t, ts, token, "filter-host", makeRawDoc(t, testDoc{
		SessionID: "ses_1", ProjectID: "p1", Title: "Alpha login", Updated: 1000,
		Messages: []map[string]any{userMessage("m1", "find alpha", 900)},
	}))
	mustIngest(t, ts, token, "filter-host", makeRawDoc(t, testDoc{
		SessionID: "ses_2", ProjectID: "p1", Title: "Beta login", Updated: 2000,
		Messages: []map[string]any{userMessage("m1", "find beta", 1900)},
	}))
	mustIngest(t, ts, token, "filter-host", makeRawDoc(t, testDoc{
		SessionID: "ses_3", ProjectID: "p2", Title: "Gamma other", Updated: 3000,
		Messages: []map[string]any{userMessage("m1", "find gamma", 2900)},
	}))

	cs := connectMCP(t, ts.URL+"/mcp", testOpsToken)
	type listOut struct {
		Sessions   []index.SessionSummary `json:"sessions"`
		NextCursor string                 `json:"next_cursor"`
	}
	decodeList := func(args map[string]any) listOut {
		t.Helper()
		res := callMCPTool(t, cs, "list_sessions", args)
		var out listOut
		if err := json.Unmarshal(mcpStructuredJSON(t, res), &out); err != nil {
			t.Fatalf("decode list_sessions output: %v", err)
		}
		return out
	}

	out := decodeList(map[string]any{"project_id": "p1"})
	if len(out.Sessions) != 2 || out.Sessions[0].SessionID != "ses_2" || out.Sessions[1].SessionID != "ses_1" {
		t.Errorf("list_sessions project filter = %+v", out.Sessions)
	}
	out = decodeList(map[string]any{"query": "Alpha"})
	if len(out.Sessions) != 1 || out.Sessions[0].SessionID != "ses_1" {
		t.Errorf("list_sessions query filter = %+v", out.Sessions)
	}
	out = decodeList(map[string]any{"from": 1500, "to": 2500})
	if len(out.Sessions) != 1 || out.Sessions[0].SessionID != "ses_2" {
		t.Errorf("list_sessions time filter = %+v", out.Sessions)
	}

	page1 := decodeList(map[string]any{"limit": 2})
	if len(page1.Sessions) != 2 || page1.Sessions[0].SessionID != "ses_3" || page1.Sessions[1].SessionID != "ses_2" {
		t.Fatalf("list_sessions page1 = %+v", page1.Sessions)
	}
	if page1.NextCursor == "" {
		t.Fatal("list_sessions page1 next_cursor is empty, want cursor")
	}
	page2 := decodeList(map[string]any{"limit": 2, "cursor": page1.NextCursor})
	if len(page2.Sessions) != 1 || page2.Sessions[0].SessionID != "ses_1" {
		t.Errorf("list_sessions page2 = %+v", page2.Sessions)
	}
	if page2.NextCursor != "" {
		t.Errorf("list_sessions page2 next_cursor = %q, want empty", page2.NextCursor)
	}

	type searchOut struct {
		Hits []index.MessageHit `json:"hits"`
	}
	decodeSearch := func(args map[string]any) searchOut {
		t.Helper()
		res := callMCPTool(t, cs, "search_messages", args)
		var out searchOut
		if err := json.Unmarshal(mcpStructuredJSON(t, res), &out); err != nil {
			t.Fatalf("decode search_messages output: %v", err)
		}
		return out
	}
	hits := decodeSearch(map[string]any{"query": "find", "project_id": "p2"})
	if len(hits.Hits) != 1 || hits.Hits[0].SessionID != "ses_3" || hits.Hits[0].MachineDisplayName != "filter-box" {
		t.Errorf("search project filter = %+v", hits.Hits)
	}
	hits = decodeSearch(map[string]any{"query": "find", "from": 1500, "to": 2500})
	if len(hits.Hits) != 1 || hits.Hits[0].SessionID != "ses_2" {
		t.Errorf("search time filter = %+v", hits.Hits)
	}
	hits = decodeSearch(map[string]any{"query": "  find  "})
	if len(hits.Hits) != 3 {
		t.Errorf("search trimmed query hits = %d, want 3", len(hits.Hits))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, tc := range []struct {
		name string
		args map[string]any
		tool string
	}{
		{name: "negative limit", tool: "list_sessions", args: map[string]any{"limit": -1}},
		{name: "negative from", tool: "list_sessions", args: map[string]any{"from": -1}},
		{name: "bad cursor", tool: "list_sessions", args: map[string]any{"cursor": "not-a-cursor"}},
		{name: "negative search to", tool: "search_messages", args: map[string]any{"query": "find", "to": -1}},
	} {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
		if err != nil {
			t.Fatalf("%s protocol error = %v", tc.name, err)
		}
		if !res.IsError {
			t.Errorf("%s result IsError = false, want tool error", tc.name)
		}
	}
}

func TestMCPSearchSnippetBounded(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	_, token := addMachineWithToken(t, s, "snippet-box", "push")

	longText := strings.Repeat("wrapper-", 100) + "needle登录" + strings.Repeat("tail-", 100)
	mustIngest(t, ts, token, "snippet-host", makeRawDoc(t, testDoc{
		SessionID: "ses_snippet", ProjectID: "p1", Title: "Snippet", Updated: 4000,
		Messages: []map[string]any{userMessage("m1", longText, 3900)},
	}))

	cs := connectMCP(t, ts.URL+"/mcp", testOpsToken)
	res := callMCPTool(t, cs, "search_messages", map[string]any{"query": "  needle登录  "})
	var out struct {
		Hits []index.MessageHit `json:"hits"`
	}
	if err := json.Unmarshal(mcpStructuredJSON(t, res), &out); err != nil {
		t.Fatalf("decode search_messages output: %v", err)
	}
	if len(out.Hits) != 1 {
		t.Fatalf("hits = %+v, want 1", out.Hits)
	}
	snippet := out.Hits[0].Text
	if got := len([]rune(snippet)); got > 246 {
		t.Errorf("MCP snippet length = %d runes, want bounded <= 246", got)
	}
	if !strings.Contains(snippet, "needle登录") {
		t.Errorf("MCP snippet = %q, want query context", snippet)
	}
	if snippet == longText {
		t.Error("MCP search_messages returned full message text instead of a snippet")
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

func TestMCPAmbiguousGetSessionListsCandidates(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	_, tokA := addMachineWithToken(t, s, "box-a", "push")
	_, tokB := addMachineWithToken(t, s, "box-b", "push")
	rawA := makeRawDoc(t, testDoc{
		SessionID: "ses_shared_mcp", ProjectID: "p1", Title: "from a", Updated: 2000,
		Messages: []map[string]any{userMessage("m1", "from a", 1900)},
	})
	rawB := makeRawDoc(t, testDoc{
		SessionID: "ses_shared_mcp", ProjectID: "p2", Title: "from b", Updated: 2500,
		Messages: []map[string]any{userMessage("m1", "from b", 2400)},
	})
	mustIngest(t, ts, tokA, "host-a", rawA)
	mustIngest(t, ts, tokB, "host-b", rawB)

	cs := connectMCP(t, ts.URL+"/mcp", testOpsToken)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_session",
		Arguments: map[string]any{"session_id": "ses_shared_mcp"},
	})
	if err != nil {
		t.Fatalf("CallTool(get_session ambiguous) protocol error = %v", err)
	}
	if !res.IsError {
		t.Fatalf("get_session ambiguous IsError = false, want true; result = %s", mcpResultText(res))
	}
	text := mcpResultText(res)
	for _, want := range []string{"ambiguous", "box-a", "box-b", "machine"} {
		if !strings.Contains(text, want) {
			t.Errorf("get_session ambiguous error = %q, want contain %q", text, want)
		}
	}
}

func TestMCPInvalidGroupByReturnsToolError(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	cs := connectMCP(t, ts.URL+"/mcp", testOpsToken)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "session_stats",
		Arguments: map[string]any{"group_by": "directory"},
	})
	if err != nil {
		t.Fatalf("CallTool(session_stats invalid) protocol error = %v", err)
	}
	if !res.IsError {
		t.Fatalf("session_stats invalid group_by IsError = false, want true; result = %s", mcpResultText(res))
	}
	if text := mcpResultText(res); !strings.Contains(text, "invalid group_by") {
		t.Errorf("session_stats invalid group_by error = %q, want mention invalid group_by", text)
	}
}

func TestMCPEmptyResultsSerializeAsArrays(t *testing.T) {
	s := openTestServer(t, newTestConfig(t))
	ts := startTestHTTP(t, s)
	cs := connectMCP(t, ts.URL+"/mcp", testOpsToken)

	fieldRaw := func(res *mcp.CallToolResult, field string) string {
		t.Helper()
		structured := mcpStructuredJSON(t, res)
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(structured, &payload); err != nil {
			t.Fatalf("decode structured result %s: %v", structured, err)
		}
		raw, ok := payload[field]
		if !ok {
			t.Fatalf("structured result missing field %q: %s", field, structured)
		}
		return string(bytes.TrimSpace(raw))
	}

	listRes := callMCPTool(t, cs, "list_sessions", map[string]any{})
	if got := fieldRaw(listRes, "sessions"); got != "[]" {
		t.Errorf("empty list_sessions sessions = %s, want []", got)
	}
	searchRes := callMCPTool(t, cs, "search_messages", map[string]any{"query": "no-such-text-anywhere"})
	if got := fieldRaw(searchRes, "hits"); got != "[]" {
		t.Errorf("empty search_messages hits = %s, want []", got)
	}
	statsRes := callMCPTool(t, cs, "session_stats", map[string]any{"group_by": "machine"})
	if got := fieldRaw(statsRes, "rows"); got != "[]" {
		t.Errorf("empty session_stats rows = %s, want []", got)
	}
}
