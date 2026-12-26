package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpListSessionsInput struct {
	Machine   string `json:"machine,omitempty" jsonschema:"machine display name, hostname, machine_id, or id prefix; empty matches all machines"`
	ProjectID string `json:"project_id,omitempty" jsonschema:"project id filter"`
	From      int64  `json:"from,omitempty" jsonschema:"minimum session update time in epoch milliseconds"`
	To        int64  `json:"to,omitempty" jsonschema:"maximum session update time in epoch milliseconds"`
	Limit     int    `json:"limit,omitempty" jsonschema:"maximum number of sessions to return"`
}

type mcpListSessionsOutput struct {
	Sessions []index.SessionSummary `json:"sessions"`
}

type mcpSearchMessagesInput struct {
	Query   string `json:"query" jsonschema:"text to search for in archived messages"`
	Machine string `json:"machine,omitempty" jsonschema:"machine display name, hostname, machine_id, or id prefix; empty matches all machines"`
	Limit   int    `json:"limit,omitempty" jsonschema:"maximum number of hits to return"`
}

type mcpSearchMessagesOutput struct {
	Hits []index.MessageHit `json:"hits"`
}

type mcpGetSessionInput struct {
	SessionID string `json:"session_id" jsonschema:"archived session id"`
	Machine   string `json:"machine,omitempty" jsonschema:"machine display name, hostname, machine_id, or id prefix; required when the session id exists on multiple machines"`
}

type mcpGetSessionOutput struct {
	MachineID string `json:"machine_id"`
	SessionID string `json:"session_id"`
	Hash      string `json:"hash"`
	Document  any    `json:"document" jsonschema:"raw archived export document"`
}

type mcpSessionStatsInput struct {
	From    int64  `json:"from,omitempty" jsonschema:"minimum session update time in epoch milliseconds"`
	To      int64  `json:"to,omitempty" jsonschema:"maximum session update time in epoch milliseconds"`
	GroupBy string `json:"group_by,omitempty" jsonschema:"grouping key: machine, project, or model; defaults to machine"`
}

type mcpSessionStatsOutput struct {
	Rows []index.StatRow `json:"rows"`
}

func (s *Server) resolveMCPMachine(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", nil
	}
	m, err := s.st.ResolveMachine(ref)
	if err != nil {
		return "", fmt.Errorf("resolve machine %q: %w", ref, err)
	}
	return m.MachineID, nil
}

func (s *Server) mcpListSessions(
	ctx context.Context,
	req *mcp.CallToolRequest,
	in mcpListSessionsInput,
) (*mcp.CallToolResult, mcpListSessionsOutput, error) {
	machineID, err := s.resolveMCPMachine(in.Machine)
	if err != nil {
		return nil, mcpListSessionsOutput{}, err
	}
	sessions, err := s.idx.ListSessions(index.SessionFilter{
		MachineID: machineID,
		ProjectID: strings.TrimSpace(in.ProjectID),
		From:      in.From,
		To:        in.To,
		Limit:     in.Limit,
	})
	if err != nil {
		return nil, mcpListSessionsOutput{}, fmt.Errorf("list sessions: %w", err)
	}
	if sessions == nil {
		sessions = []index.SessionSummary{}
	}
	return nil, mcpListSessionsOutput{Sessions: sessions}, nil
}

func (s *Server) mcpSearchMessages(
	ctx context.Context,
	req *mcp.CallToolRequest,
	in mcpSearchMessagesInput,
) (*mcp.CallToolResult, mcpSearchMessagesOutput, error) {
	if strings.TrimSpace(in.Query) == "" {
		return nil, mcpSearchMessagesOutput{}, fmt.Errorf("query is required")
	}
	machineID, err := s.resolveMCPMachine(in.Machine)
	if err != nil {
		return nil, mcpSearchMessagesOutput{}, err
	}
	hits, err := s.idx.SearchMessages(in.Query, index.SessionFilter{
		MachineID: machineID,
		Limit:     in.Limit,
	})
	if err != nil {
		return nil, mcpSearchMessagesOutput{}, fmt.Errorf("search messages: %w", err)
	}
	if hits == nil {
		hits = []index.MessageHit{}
	}
	return nil, mcpSearchMessagesOutput{Hits: hits}, nil
}

func (s *Server) mcpGetSession(
	ctx context.Context,
	req *mcp.CallToolRequest,
	in mcpGetSessionInput,
) (*mcp.CallToolResult, mcpGetSessionOutput, error) {
	sessionID := strings.TrimSpace(in.SessionID)
	if sessionID == "" {
		return nil, mcpGetSessionOutput{}, fmt.Errorf("session_id is required")
	}
	machineID, err := s.resolveMCPMachine(in.Machine)
	if err != nil {
		return nil, mcpGetSessionOutput{}, err
	}
	summaries, err := s.idx.LookupSession(sessionID, machineID)
	if err != nil {
		return nil, mcpGetSessionOutput{}, fmt.Errorf("lookup session %q: %w", sessionID, err)
	}
	if len(summaries) == 0 {
		return nil, mcpGetSessionOutput{}, fmt.Errorf("session %q not found", sessionID)
	}
	if len(summaries) > 1 {
		candidates := make([]string, 0, len(summaries))
		for _, summary := range summaries {
			name := summary.MachineID
			if m, err := s.st.GetMachine(summary.MachineID); err == nil && m.DisplayName != "" {
				name = m.DisplayName
			}
			candidates = append(candidates, name)
		}
		sort.Strings(candidates)
		return nil, mcpGetSessionOutput{}, fmt.Errorf(
			"ambiguous machine for session %q; specify machine: %s",
			sessionID, strings.Join(candidates, ", "),
		)
	}
	summary := summaries[0]
	raw, err := s.repo.Get(summary.LatestHash)
	if err != nil {
		return nil, mcpGetSessionOutput{}, fmt.Errorf("load archive object %s: %w", summary.LatestHash, err)
	}
	return nil, mcpGetSessionOutput{
		MachineID: summary.MachineID,
		SessionID: summary.SessionID,
		Hash:      summary.LatestHash,
		Document:  json.RawMessage(raw),
	}, nil
}

func (s *Server) mcpSessionStats(
	ctx context.Context,
	req *mcp.CallToolRequest,
	in mcpSessionStatsInput,
) (*mcp.CallToolResult, mcpSessionStatsOutput, error) {
	groupBy := strings.TrimSpace(in.GroupBy)
	if groupBy == "" {
		groupBy = "machine"
	}
	rows, err := s.idx.Stats(in.From, in.To, groupBy)
	if err != nil {
		return nil, mcpSessionStatsOutput{}, fmt.Errorf("session stats: %w", err)
	}
	if rows == nil {
		rows = []index.StatRow{}
	}
	return nil, mcpSessionStatsOutput{Rows: rows}, nil
}

// mcpHandler returns the stateless Streamable HTTP MCP handler exposing the
// read-only archive tools. Callers mount it behind ops-token authentication.
func (s *Server) mcpHandler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "opencode-sync",
		Version: "v0.0.1",
	}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_sessions",
		Description: "List archived sessions, optionally filtered by machine, project, or update time range",
	}, s.mcpListSessions)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "search_messages",
		Description: "Search archived session message text",
	}, s.mcpSearchMessages)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_session",
		Description: "Fetch one archived session's raw export document",
	}, s.mcpGetSession)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "session_stats",
		Description: "Aggregate session statistics grouped by machine, project, or model",
	}, s.mcpSessionStats)

	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true},
	)
}
