package mcpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func startRemoteMCP(t *testing.T, requiredToken string) *httptest.Server {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "remote-opencode-sync", Version: "v0.0.1"}, nil)

	srv.AddTool(&mcp.Tool{
		Name:        "list_sessions",
		Description: "List archived sessions",
		InputSchema: map[string]any{
			"type":     "object",
			"x-marker": "preserve-me",
			"properties": map[string]any{
				"machine": map[string]any{"type": "string"},
				"limit":   map[string]any{"type": "integer"},
			},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args map[string]any
		if len(req.Params.Arguments) > 0 {
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return nil, err
			}
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: `{"sessions":[{"session_id":"ses_1"}]}`},
				&mcp.ImageContent{Data: []byte{1, 2, 3}, MIMEType: "image/png"},
			},
			StructuredContent: map[string]any{
				"sessions": []any{map[string]any{"session_id": "ses_1"}},
				"limit":    args["limit"],
			},
		}, nil
	})
	srv.AddTool(&mcp.Tool{
		Name:        "search_messages",
		Description: "Search archived session message text",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
	}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"hits":[]}`}}, StructuredContent: map[string]any{"hits": []any{}}}, nil
	})
	srv.AddTool(&mcp.Tool{
		Name:        "get_session",
		Description: "Fetch one archived session's raw export document",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"session_id": map[string]any{"type": "string"}}},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args struct {
			SessionID string `json:"session_id"`
		}
		if len(req.Params.Arguments) > 0 {
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return nil, err
			}
		}
		if args.SessionID != "ses_1" {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: `session "` + args.SessionID + `" not found`}},
			}, nil
		}
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: `{"session_id":"ses_1"}`}},
			StructuredContent: map[string]any{"session_id": "ses_1"},
		}, nil
	})
	srv.AddTool(&mcp.Tool{
		Name:        "session_stats",
		Description: "Aggregate session statistics",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"group_by": map[string]any{"type": "string"}}},
	}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"rows":[]}`}}, StructuredContent: map[string]any{"rows": []any{}}}, nil
	})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+requiredToken {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestBridgeForwardsToolsSchemaResultsAndErrors(t *testing.T) {
	remote := startRemoteMCP(t, "ops-token")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bridge, err := New(ctx, remote.URL, "ops-token")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer bridge.Close()

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := bridge.Server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("local server Connect() error = %v", err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "bridge-client", Version: "v0.0.1"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("local client Connect() error = %v", err)
	}
	defer clientSession.Close()

	listed, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	names := map[string]*mcp.Tool{}
	for _, tool := range listed.Tools {
		names[tool.Name] = tool
	}
	for _, want := range []string{"list_sessions", "search_messages", "get_session", "session_stats"} {
		if names[want] == nil {
			t.Fatalf("ListTools() missing %q; got %v", want, names)
		}
	}
	schema, err := json.Marshal(names["list_sessions"].InputSchema)
	if err != nil {
		t.Fatalf("marshal InputSchema: %v", err)
	}
	if !bytes.Contains(schema, []byte("preserve-me")) || !bytes.Contains(schema, []byte(`"machine"`)) {
		t.Errorf("InputSchema not preserved: %s", schema)
	}
	if names["list_sessions"].Description != "List archived sessions" {
		t.Errorf("Description = %q", names["list_sessions"].Description)
	}

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_sessions",
		Arguments: map[string]any{"limit": 7},
	})
	if err != nil {
		t.Fatalf("CallTool(list_sessions) error = %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool(list_sessions) returned tool error")
	}
	if len(res.Content) != 2 {
		t.Fatalf("Content len = %d, want 2", len(res.Content))
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); !ok || tc.Text != `{"sessions":[{"session_id":"ses_1"}]}` {
		t.Errorf("Content[0] = %#v", res.Content[0])
	}
	if ic, ok := res.Content[1].(*mcp.ImageContent); !ok || ic.MIMEType != "image/png" || !bytes.Equal(ic.Data, []byte{1, 2, 3}) {
		t.Errorf("Content[1] = %#v", res.Content[1])
	}
	structured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal StructuredContent: %v", err)
	}
	if !strings.Contains(string(structured), `"session_id":"ses_1"`) || !strings.Contains(string(structured), `"limit":7`) {
		t.Errorf("StructuredContent = %s", structured)
	}

	errRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_session",
		Arguments: map[string]any{"session_id": "missing"},
	})
	if err != nil {
		t.Fatalf("CallTool(get_session missing) protocol error = %v", err)
	}
	if !errRes.IsError {
		t.Fatalf("CallTool(get_session missing) IsError = false, want true")
	}
	var text string
	for _, c := range errRes.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	if !strings.Contains(text, "missing") || !strings.Contains(text, "not found") {
		t.Errorf("error result text = %q", text)
	}
}

func TestBridgeRejectsMissingArgs(t *testing.T) {
	if _, err := New(context.Background(), "", "tok"); err == nil {
		t.Error("New(empty server) error = nil, want error")
	}
	if _, err := New(context.Background(), "http://127.0.0.1:1", ""); err == nil {
		t.Error("New(empty token) error = nil, want error")
	}
}
