// Package mcpbridge connects a remote opencode-sync Streamable HTTP MCP
// endpoint to a local stdio MCP server, forwarding tools faithfully.
package mcpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Bridge owns the local MCP server and the remote client session backing it.
type Bridge struct {
	Server *mcp.Server
	remote *mcp.ClientSession
}

type bearerRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (rt bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+rt.token)
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

// New connects to serverURL's /mcp endpoint using token, lists the remote
// tools, and builds a local MCP server exposing the same tools by forwarding
// arguments and results verbatim.
func New(ctx context.Context, serverURL, token string) (*Bridge, error) {
	serverURL = strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if serverURL == "" {
		return nil, fmt.Errorf("server URL is required")
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, fmt.Errorf("API token is required")
	}

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "opencode-sync-mcp-bridge",
		Version: "v0.0.1",
	}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: serverURL + "/mcp",
		HTTPClient: &http.Client{Transport: bearerRoundTripper{
			token: token,
			base:  http.DefaultTransport,
		}},
		DisableStandaloneSSE: true,
	}
	remote, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("connect remote MCP %s/mcp: %w", serverURL, err)
	}

	var remoteTools []*mcp.Tool
	cursor := ""
	seenCursors := map[string]bool{}
	for {
		listed, listErr := remote.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if listErr != nil {
			_ = remote.Close()
			return nil, fmt.Errorf("list remote MCP tools: %w", listErr)
		}
		remoteTools = append(remoteTools, listed.Tools...)
		if listed.NextCursor == "" {
			break
		}
		if seenCursors[listed.NextCursor] {
			_ = remote.Close()
			return nil, fmt.Errorf("list remote MCP tools: cursor cycle at %q", listed.NextCursor)
		}
		seenCursors[listed.NextCursor] = true
		cursor = listed.NextCursor
	}

	local := mcp.NewServer(&mcp.Implementation{
		Name:    "opencode-sync",
		Version: "v0.0.1",
	}, nil)
	for _, remoteTool := range remoteTools {
		if remoteTool == nil || strings.TrimSpace(remoteTool.Name) == "" {
			continue
		}
		tool := *remoteTool
		if tool.InputSchema == nil {
			tool.InputSchema = map[string]any{"type": "object"}
		}
		name := tool.Name
		local.AddTool(&tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args any = map[string]any{}
			if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
				raw := bytes.TrimSpace(req.Params.Arguments)
				if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
					args = json.RawMessage(append([]byte(nil), raw...))
				}
			}
			result, callErr := remote.CallTool(ctx, &mcp.CallToolParams{
				Name:      name,
				Arguments: args,
			})
			if callErr != nil {
				return nil, callErr
			}
			if result == nil {
				return &mcp.CallToolResult{}, nil
			}
			return result, nil
		})
	}

	return &Bridge{Server: local, remote: remote}, nil
}

// Close closes the remote MCP client session.
func (b *Bridge) Close() error {
	if b == nil || b.remote == nil {
		return nil
	}
	return b.remote.Close()
}
