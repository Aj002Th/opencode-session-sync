package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Aj002Th/opencode-session-sync/internal/archive"
	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/transfer"
)

const maxIngestBytes = 128 << 20

type errorResponse struct {
	Error string `json:"error"`
}

type ambiguousMachineResponse struct {
	Error      string   `json:"error"`
	Candidates []string `json:"candidates"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorResponse{Error: msg})
}

func writeStateError(w http.ResponseWriter, err error) {
	msg := err.Error()
	status := http.StatusBadRequest
	switch {
	case strings.Contains(msg, "not found"):
		status = http.StatusNotFound
	case strings.Contains(msg, "ambiguous"):
		status = http.StatusConflict
	}
	writeError(w, status, msg)
}

func queryInt(r *http.Request, name string) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q", name, raw)
	}
	return n, nil
}

func queryInt64(r *http.Request, name string) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q", name, raw)
	}
	return n, nil
}

type ingestRequest struct {
	Hostname     string          `json:"hostname"`
	AgentVersion string          `json:"agent_version"`
	Data         json.RawMessage `json:"data"`
}

func (s *Server) handleIngest(w http.ResponseWriter, r *http.Request) {
	machineID, _ := r.Context().Value(machineIDKey).(string)
	if machineID == "" {
		writeError(w, http.StatusUnauthorized, "missing agent identity")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxIngestBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusBadRequest, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "read request body: "+err.Error())
		return
	}

	var req ingestRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if len(bytes.TrimSpace(req.Data)) == 0 {
		writeError(w, http.StatusBadRequest, "missing data")
		return
	}

	doc, err := transfer.Parse(req.Data)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	info := doc.Info
	now := time.Now().UnixMilli()
	rec := archive.Record{
		SessionID:      info.ID,
		MachineID:      machineID,
		Hostname:       req.Hostname,
		ProjectID:      info.ProjectID,
		Directory:      info.Location.Directory,
		SessionUpdated: info.Time.Updated,
		ExportedAt:     now,
		Source:         "push",
		AgentVersion:   req.AgentVersion,
	}

	hash, duplicate, err := s.repo.Ingest(rec, req.Data)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ingest archive: "+err.Error())
		return
	}
	rec.Hash = hash
	if err := s.idx.Apply(rec, req.Data); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("index apply for hash %s: %v", hash, err))
		return
	}
	if err := s.st.RecordMachineCheck(machineID, req.Hostname, "", true, "", now); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("record machine check for hash %s: %v", hash, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hash": hash, "duplicate": duplicate})
}

func (s *Server) handleMachines(w http.ResponseWriter, r *http.Request) {
	machines, err := s.st.ListMachines(false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": machines})
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	filter := index.SessionFilter{}
	if ref := strings.TrimSpace(r.URL.Query().Get("machine")); ref != "" {
		m, err := s.st.ResolveMachine(ref)
		if err != nil {
			writeStateError(w, err)
			return
		}
		filter.MachineID = m.MachineID
	}
	limit, err := queryInt(r, "limit")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	offset, err := queryInt(r, "offset")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	filter.Limit = limit
	filter.Offset = offset

	sessions, err := s.idx.ListSessions(filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": sessions})
}

func (s *Server) resolveSession(w http.ResponseWriter, r *http.Request) (index.SessionSummary, bool) {
	sessionID := strings.TrimSpace(r.PathValue("id"))
	if sessionID == "" {
		writeError(w, http.StatusBadRequest, "session id is required")
		return index.SessionSummary{}, false
	}
	machineID := ""
	if ref := strings.TrimSpace(r.URL.Query().Get("machine")); ref != "" {
		m, err := s.st.ResolveMachine(ref)
		if err != nil {
			writeStateError(w, err)
			return index.SessionSummary{}, false
		}
		machineID = m.MachineID
	}

	summaries, err := s.idx.LookupSession(sessionID, machineID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return index.SessionSummary{}, false
	}
	if len(summaries) == 0 {
		writeError(w, http.StatusNotFound, fmt.Sprintf("session %q not found", sessionID))
		return index.SessionSummary{}, false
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
		writeJSON(w, http.StatusConflict, ambiguousMachineResponse{
			Error:      "ambiguous machine",
			Candidates: candidates,
		})
		return index.SessionSummary{}, false
	}
	return summaries[0], true
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	summary, ok := s.resolveSession(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": summary})
}

func (s *Server) handleSessionRaw(w http.ResponseWriter, r *http.Request) {
	summary, ok := s.resolveSession(w, r)
	if !ok {
		return
	}
	raw, err := s.repo.Get(summary.LatestHash)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "load archive object: "+err.Error())
		return
	}
	summaryJSON, err := json.Marshal(summary)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "encode session summary: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Archive-Hash", summary.LatestHash)
	w.Header().Set("X-Session-Summary", string(summaryJSON))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if q == "" {
		writeError(w, http.StatusBadRequest, "q is required")
		return
	}
	filter := index.SessionFilter{}
	if ref := strings.TrimSpace(r.URL.Query().Get("machine")); ref != "" {
		m, err := s.st.ResolveMachine(ref)
		if err != nil {
			writeStateError(w, err)
			return
		}
		filter.MachineID = m.MachineID
	}
	limit, err := queryInt(r, "limit")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	filter.Limit = limit

	hits, err := s.idx.SearchMessages(q, filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": hits})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	from, err := queryInt64(r, "from")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	to, err := queryInt64(r, "to")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	groupBy := strings.TrimSpace(r.URL.Query().Get("group_by"))
	if groupBy == "" {
		groupBy = "machine"
	}
	rows, err := s.idx.Stats(from, to, groupBy)
	if err != nil {
		if strings.Contains(err.Error(), "invalid group_by") {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": rows})
}

type restoreRequest struct {
	SessionID string `json:"session_id"`
	Machine   string `json:"machine"`
	Hash      string `json:"hash"`
	ToTarget  string `json:"to_target"`
	Result    string `json:"result"`
}

func (s *Server) handleRestores(w http.ResponseWriter, r *http.Request) {
	var req restoreRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if strings.TrimSpace(req.SessionID) == "" {
		writeError(w, http.StatusBadRequest, "session_id is required")
		return
	}
	if strings.TrimSpace(req.ToTarget) == "" {
		writeError(w, http.StatusBadRequest, "to_target is required")
		return
	}
	if strings.TrimSpace(req.Result) == "" {
		writeError(w, http.StatusBadRequest, "result is required")
		return
	}
	fromMachineID := ""
	if ref := strings.TrimSpace(req.Machine); ref != "" {
		m, err := s.st.ResolveMachine(ref)
		if err != nil {
			writeStateError(w, err)
			return
		}
		fromMachineID = m.MachineID
	}
	if err := s.st.RecordRestore(req.SessionID, fromMachineID, req.Hash, req.ToTarget, req.Result); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
		"session_id":      req.SessionID,
		"from_machine_id": fromMachineID,
		"hash":            req.Hash,
		"to_target":       req.ToTarget,
		"result":          req.Result,
	}})
}
