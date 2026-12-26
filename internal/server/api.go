package server

import (
	"bytes"
	"encoding/base64"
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
	"github.com/Aj002Th/opencode-session-sync/internal/state"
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
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, state.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, state.ErrAmbiguous):
		status = http.StatusConflict
	}
	writeError(w, status, err.Error())
}

func encodeCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodeCursor(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid cursor")
	}
	offset, err := strconv.Atoi(string(decoded))
	if err != nil || offset < 0 {
		return 0, fmt.Errorf("invalid cursor %q", raw)
	}
	return offset, nil
}

func machineMap(machines []state.Machine) map[string]state.Machine {
	out := make(map[string]state.Machine, len(machines))
	for _, m := range machines {
		out[m.MachineID] = m
	}
	return out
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

	hash, duplicate, err := s.repo.IngestParsed(rec, req.Data, doc)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ingest archive: "+err.Error())
		return
	}
	rec.Hash = hash
	if err := s.idx.ApplyParsed(rec, req.Data, doc); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("index apply for hash %s: %v", hash, err))
		return
	}
	if err := s.st.RecordMachineCheck(machineID, req.Hostname, "", true, "", now); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("record machine check for hash %s: %v", hash, err))
		return
	}
	if err := s.st.RecordMachineSource(machineID, "push"); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("record machine source for hash %s: %v", hash, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hash": hash, "duplicate": duplicate})
}

type deletionRequest struct {
	SessionID string `json:"session_id"`
	DeletedAt *int64 `json:"deleted_at,omitempty"`
}

func (s *Server) handleDeletion(w http.ResponseWriter, r *http.Request) {
	machineID, _ := r.Context().Value(machineIDKey).(string)
	if machineID == "" {
		writeError(w, http.StatusUnauthorized, "missing agent identity")
		return
	}
	var req deletionRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		writeError(w, http.StatusBadRequest, "session_id is required")
		return
	}
	at := time.Now().UnixMilli()
	if req.DeletedAt != nil {
		if *req.DeletedAt < 0 {
			writeError(w, http.StatusBadRequest, "deleted_at must not be negative")
			return
		}
		if *req.DeletedAt > 0 {
			at = *req.DeletedAt
		}
	}
	if err := s.ingestDeletion(machineID, sessionID, at); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": sessionID, "deleted": true})
}

func (s *Server) handleMachines(w http.ResponseWriter, r *http.Request) {
	machines, err := s.st.ListMachines(false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": machines, "version": Version})
}

type renameMachineRequest struct {
	DisplayName string `json:"display_name"`
}

func (s *Server) handleRenameMachine(w http.ResponseWriter, r *http.Request) {
	ref := strings.TrimSpace(r.PathValue("ref"))
	if ref == "" {
		writeError(w, http.StatusBadRequest, "machine reference is required")
		return
	}
	var req renameMachineRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if strings.TrimSpace(req.DisplayName) == "" {
		writeError(w, http.StatusBadRequest, "display_name is required")
		return
	}
	m, err := s.st.ResolveMachine(ref)
	if err != nil {
		writeStateError(w, err)
		return
	}
	if err := s.st.RenameMachine(m.MachineID, req.DisplayName); err != nil {
		writeStateError(w, err)
		return
	}
	updated, err := s.st.GetMachine(m.MachineID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": updated})
}

func (s *Server) handleAgentState(w http.ResponseWriter, r *http.Request) {
	machineID, _ := r.Context().Value(machineIDKey).(string)
	if machineID == "" {
		writeError(w, http.StatusUnauthorized, "missing agent identity")
		return
	}
	updates, err := s.idx.SessionUpdates(machineID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": updates})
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
	filter.ProjectID = strings.TrimSpace(r.URL.Query().Get("project_id"))
	filter.Query = strings.TrimSpace(r.URL.Query().Get("q"))
	limit, err := queryInt(r, "limit")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if limit < 0 {
		writeError(w, http.StatusBadRequest, "limit must not be negative")
		return
	}
	offset, err := queryInt(r, "offset")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if offset < 0 {
		writeError(w, http.StatusBadRequest, "offset must not be negative")
		return
	}
	from, err := queryInt64(r, "from")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if from < 0 {
		writeError(w, http.StatusBadRequest, "from must not be negative")
		return
	}
	to, err := queryInt64(r, "to")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if to < 0 {
		writeError(w, http.StatusBadRequest, "to must not be negative")
		return
	}
	if cursor := strings.TrimSpace(r.URL.Query().Get("cursor")); cursor != "" {
		decoded, err := decodeCursor(cursor)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		offset = decoded
	}
	filter.From = from
	filter.To = to
	filter.Offset = offset

	effectiveLimit := limit
	if effectiveLimit == 0 {
		effectiveLimit = 100
	}
	filter.Limit = effectiveLimit + 1
	sessions, err := s.idx.ListSessions(filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	nextCursor := ""
	if len(sessions) > effectiveLimit {
		sessions = sessions[:effectiveLimit]
		nextCursor = encodeCursor(offset + effectiveLimit)
	}
	if sessions == nil {
		sessions = []index.SessionSummary{}
	}
	resp := map[string]any{"data": sessions}
	if nextCursor != "" {
		resp["next_cursor"] = nextCursor
	}
	writeJSON(w, http.StatusOK, resp)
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

const maxSessionSummaryHeader = 4096

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// encodeSessionSummaryHeader serializes the summary for the X-Session-Summary
// header while keeping the header bounded. Large free-text fields (notably a
// huge title) are truncated, and as a last resort only identifiers and a
// bounded title are sent. machine_id/session_id/latest_hash stay accurate.
func encodeSessionSummaryHeader(summary index.SessionSummary) string {
	marshal := func(v any) (string, bool) {
		b, err := json.Marshal(v)
		if err != nil || len(b) > maxSessionSummaryHeader {
			return "", false
		}
		return string(b), true
	}
	if out, ok := marshal(summary); ok {
		return out
	}
	capped := summary
	capped.MachineID = truncateRunes(capped.MachineID, 128)
	capped.SessionID = truncateRunes(capped.SessionID, 256)
	capped.MachineDisplayName = truncateRunes(capped.MachineDisplayName, 128)
	capped.MachineHostname = truncateRunes(capped.MachineHostname, 128)
	capped.ProjectID = truncateRunes(capped.ProjectID, 128)
	capped.Directory = truncateRunes(capped.Directory, 512)
	capped.Subpath = truncateRunes(capped.Subpath, 128)
	capped.Title = truncateRunes(capped.Title, 200)
	capped.ParentID = truncateRunes(capped.ParentID, 128)
	capped.Agent = truncateRunes(capped.Agent, 128)
	capped.ModelID = truncateRunes(capped.ModelID, 128)
	capped.ModelProvider = truncateRunes(capped.ModelProvider, 128)
	capped.Outcome = truncateRunes(capped.Outcome, 128)
	if out, ok := marshal(capped); ok {
		return out
	}
	minimal := map[string]any{
		"machine_id":  capped.MachineID,
		"session_id":  capped.SessionID,
		"latest_hash": summary.LatestHash,
		"title":       capped.Title,
	}
	if out, ok := marshal(minimal); ok {
		return out
	}
	return `{"machine_id":"","session_id":"","latest_hash":""}`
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
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Archive-Hash", summary.LatestHash)
	w.Header().Set("X-Session-Summary", encodeSessionSummaryHeader(summary))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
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
	filter.ProjectID = strings.TrimSpace(r.URL.Query().Get("project_id"))
	limit, err := queryInt(r, "limit")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if limit < 0 {
		writeError(w, http.StatusBadRequest, "limit must not be negative")
		return
	}
	from, err := queryInt64(r, "from")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if from < 0 {
		writeError(w, http.StatusBadRequest, "from must not be negative")
		return
	}
	to, err := queryInt64(r, "to")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if to < 0 {
		writeError(w, http.StatusBadRequest, "to must not be negative")
		return
	}
	offset, err := queryInt(r, "offset")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if offset < 0 {
		writeError(w, http.StatusBadRequest, "offset must not be negative")
		return
	}
	filter.Limit = limit
	filter.Offset = offset
	filter.From = from
	filter.To = to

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
	if from < 0 {
		writeError(w, http.StatusBadRequest, "from must not be negative")
		return
	}
	to, err := queryInt64(r, "to")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if to < 0 {
		writeError(w, http.StatusBadRequest, "to must not be negative")
		return
	}
	if limit, err := queryInt(r, "limit"); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	} else if limit < 0 {
		writeError(w, http.StatusBadRequest, "limit must not be negative")
		return
	}
	groupBy := strings.TrimSpace(r.URL.Query().Get("group_by"))
	if groupBy == "" {
		groupBy = "machine"
	}
	rows, err := s.idx.Stats(from, to, groupBy)
	if err != nil {
		if errors.Is(err, index.ErrInvalidGroupBy) {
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

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("unexpected trailing JSON value")
		}
		return err
	}
	return nil
}

func (s *Server) handleRestores(w http.ResponseWriter, r *http.Request) {
	var req restoreRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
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
