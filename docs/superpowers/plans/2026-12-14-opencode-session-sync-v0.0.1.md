# OpenCode Session Sync v0.0.1 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Ship a working single-binary v0.0.1 that archives OpenCode sessions from multiple machines into a file-backed repo, indexes them in SQLite, exposes them via CLI/MCP/web UI, and restores any archived session into a running OpenCode.

**Architecture:** One Go binary with subcommands `server`, `agent`, `machines`, `tokens`, `sessions`, `restore`, `repo`. Two collection paths (`pull` scheduler in `server`, `push` in `agent`) share one ingest path: `archive.Repo.Ingest` writes content-addressed raw export JSON + fsynced manifest line, then `index.Index.Apply` updates rebuildable SQLite tables. Runtime state (machines, tokens, restorations) lives in `state.db`, separate from rebuildable `index.db`.

**Tech Stack:** Go 1.25+, cobra v1.10.2, gopkg.in/yaml.v3 v3.0.1, modernc.org/sqlite v1.64.0 (pure Go, FTS5), github.com/modelcontextprotocol/go-sdk v1.9.1 (Streamable HTTP MCP).

**Spec:** `docs/superpowers/specs/2026-12-14-opencode-session-sync-design.md` (appendix A and B are normative for this plan).

## Global Constraints

- Module path: `github.com/Aj002Th/opencode-session-sync`. Binary name: `opencode-sync`.
- Archive truth: `objects/<xx>/<sha256>.json` holds the export `data` object bytes unmodified; `manifest.jsonl` is append-only and fsynced before index updates. Never write to an object file twice.
- `index.db` is fully rebuildable by `repo rebuild`; `state.db` (machines, agent_tokens, restores) is never touched by rebuild.
- Time is milliseconds since Unix epoch in JSON input, manifest, and SQLite INTEGER columns. (Manifest `exported_at` may be RFC3339; this implementation uses epoch ms throughout for consistency.)
- Machine identity is `machine_id` (UUID); `display_name` is required and unique among non-archived machines (case-insensitive); hostname is display-only.
- Ingest dedupe key is `(machine_id, hash)`.
- Never auto-resolve a 409 import conflict: do not delete or rename session IDs.
- No slug, file snapshots, or inbox in the archive.
- v0.0.1 defers: `doctor` command, stdio MCP bridge, pull target hot reload, deleted-session propagation, paginated web UI, machine merge.

## Review Focus

- Large exports (multi-MB, e.g. 5.8 MB compressed session): ingest must accept at least 64 MB request bodies and never truncate raw bytes; test ingests a >2 MB synthetic export and checks byte equality via `repo.Get`.
- Malformed or unknown shapes: missing `info.location.directory`, non-array `messages`, unknown message/content types must be rejected before any object file is written (malformed) or ignored without panic (unknown message type).
- Chinese/short search: FTS5 trigram cannot match queries shorter than 3 runes; search must fall back to LIKE for queries under 3 runes so a 2-character Chinese query returns hits.
- OpenCode `/api/session` returns only the newest 50 by default: client must follow `cursor.next` until null; test uses 3 pages.
- Duplicate ingest race: a repeated `(machine_id, hash)` must not append a second manifest line nor violate uniqueness; test concurrent duplicate ingest produces exactly one manifest record.

---

### Task 1: Module scaffold and transfer document model

**Files:**
- Create: `go.mod`, `cmd/opencode-sync/main.go` (stub), `internal/transfer/transfer.go`, `internal/transfer/transfer_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces:
  - `type Document struct { Info Info; Messages []json.RawMessage }`
  - `func Parse(raw []byte) (*Document, error)` — validates `info.id`, `info.projectID`, `info.location.directory`, `info.time.updated`, and `messages` is an array.
  - `type Info struct { ID, ParentID, ProjectID, Agent, Outcome, Title, Subpath string; Model *Model; Cost float64; Tokens Tokens; Time Time; Location Location }`
  - `type Model struct { ID, ProviderID, Variant string }`; `type Tokens struct { Input, Output, Reasoning, CacheRead, CacheWrite int64 }`; `type Time struct { Created, Updated int64; Busy, Idle, Viewed, Archived *int64 }`; `type Location struct { Directory string }`
  - `func (d *Document) Flatten() ([]FlatMessage, []FlatToolCall)`
  - `type FlatMessage struct { MessageID string; Seq int; Type string; TimeCreated int64; Agent, ModelID string; Text string; HasTool bool; Cost float64; TokensInput, TokensOutput int64 }`
  - `type FlatToolCall struct { MessageID string; Ordinal int; ToolName, Status string; TimeCreated int64; Truncated bool }`

- [ ] **Step 1:** `go mod init github.com/Aj002Th/opencode-session-sync && go get github.com/spf13/cobra@v1.10.2 gopkg.in/yaml.v3@v3.0.1 modernc.org/sqlite@v1.64.0 github.com/modelcontextprotocol/go-sdk@v1.9.1` (create `cmd/opencode-sync/main.go` with `package main; func main() {}`).

- [ ] **Step 2:** Write `transfer_test.go` with table tests:
  - `TestParseRejectsMissingFields`: each of `{}`, `{"info":{"id":"ses_1"},"messages":[]}`, valid info with `"messages":null` → error naming the missing field.
  - `TestParseFlattenTypes`: fixture with one `user` (`text`), one `assistant` whose `content` has `reasoning`, `text`, and a `tool` item (`name:"websearch"`, `state.status:"completed"`, `state.input={"query":"q"}`, `state.metadata.truncated:true`), one `compaction` (`summary`), one `idle`, one unknown type `"mystery"` → assert text flattening for user/assistant/compaction, tool call with `Truncated:true`, unknown type yields an empty `FlatMessage` without panic, `Seq` equals position.
  - `TestTokensCacheShape`: tokens JSON `{"input":1,"output":2,"reasoning":3,"cache":{"read":4,"write":5}}` unmarshals to the five fields.

- [ ] **Step 3:** Run `go test ./internal/transfer/` → FAIL (undefined symbols).

- [ ] **Step 4:** Implement `transfer.go`: `Parse` uses `json.Unmarshal` into a raw envelope `{Info json.RawMessage; Messages json.RawMessage}`, checks `messages` starts with `[`, unmarshals typed `Info`, validates required fields with errors like `missing info.location.directory`. `Tokens.UnmarshalJSON` handles nested `cache`. `Flatten` iterates messages in order; assistant text = concatenation of `content[].text` where `type=="text"`, plus `[tool <name>] <json of state.input truncated to 200 chars>` per tool item; compaction text = `summary`; others use `text` if present; `HasTool` true if any tool items; tool ordinal is the content index; `TimeCreated = message.time.created`.

- [ ] **Step 5:** `gofmt -w internal/transfer && go test ./internal/transfer/` → PASS.

- [ ] **Step 6:** Commit.

```bash
git add go.mod go.sum cmd/opencode-sync/main.go internal/transfer
git commit -m "add transfer document model and flattening"
```

---

### Task 2: Archive repo (objects + manifest + ingest)

**Files:**
- Create: `internal/archive/archive.go`, `internal/archive/archive_test.go`

**Interfaces:**
- Consumes: `transfer.Parse`.
- Produces:
  - `type Repo struct { root string }`; `func Open(root string) (*Repo, error)` (creates `objects/` and empty `manifest.jsonl`).
  - `type Record struct { Hash, SessionID, MachineID, Hostname, ProjectID, Directory string; SessionUpdated int64; ExportedAt int64; Source string; AgentVersion string }` with JSON tags `hash, session_id, machine_id, hostname, project_id, directory, session_updated, exported_at, source, agent_version`.
  - `func (r *Repo) Ingest(rec Record, raw []byte) (hash string, duplicate bool, err error)` — parses/validates `raw`, computes SHA-256 hex, writes object atomically if absent, checks duplicate `(machine_id, hash)` against manifest, appends + fsyncs line if new.
  - `func (r *Repo) Get(hash string) ([]byte, error)`, `func (r *Repo) Has(hash string) bool`, `func (r *Repo) Records() ([]Record, error)`, `func (r *Repo) Verify() error` (each record's object exists and hashes correctly).

- [ ] **Step 1:** Tests:
  - `TestIngestPreservesBytes`: raw with weird key order/whitespace; `Ingest` returns hash `sha256hex(raw)`; `Get(hash)` bytes equal raw.
  - `TestIngestMalformedWritesNothing`: invalid raw → error, `objects/` empty, manifest file size 0.
  - `TestIngestDuplicateSameMachineHash`: call twice same `(MachineID, raw)` → second `duplicate=true`, manifest has 1 line; different machine same raw → manifest has 2 lines, one object file.
  - `TestIngestConcurrentDuplicate`: 8 goroutines ingest same rec/raw → exactly 1 manifest line, all return same hash, 1 file under objects.
  - `TestVerifyDetectsCorruption`: after ingest, overwrite object bytes → `Verify` errors.
  - `TestIngestLargeDocument` (Review Focus): ~2.5 MB raw valid document → round-trips byte-identical.

- [ ] **Step 2:** Run `go test ./internal/archive/` → FAIL.

- [ ] **Step 3:** Implement `archive.go`. Object path: `objects/<first2>/<hash>.json`. Write via temp file in same dir + `Sync` + `Rename`. Guard manifest read/append under a package-level per-path mutex (`sync.Map` of `*sync.Mutex`) so concurrent ingest in one process is serialized; `Ingest` re-reads manifest to check `(machine_id, hash)` then `O_APPEND|O_CREATE|O_WRONLY`, write JSON+`\n`, `Sync`, close. `Records()` scans lines, skipping none; corrupt line → error.

- [ ] **Step 4:** `go test ./internal/archive/` → PASS. Commit: `add archive repo with content-addressed objects and manifest`.

---

### Task 3: State store (machines, tokens, restores)

**Files:**
- Create: `internal/state/state.go`, `internal/state/state_test.go`

**Interfaces:**
- Produces:
  - `func Open(path string) (*State, error)` — opens `state.db`, WAL, foreign keys, creates schema:
    - `machines(machine_id TEXT PK, display_name TEXT NOT NULL, hostname TEXT NOT NULL DEFAULT '', opencode_version TEXT NOT NULL DEFAULT '', mode TEXT NOT NULL DEFAULT 'pull', created_at INTEGER NOT NULL, last_seen_at INTEGER, last_error TEXT NOT NULL DEFAULT '', consecutive_failures INTEGER NOT NULL DEFAULT 0, archived_at INTEGER)` + unique index `ON machines(display_name COLLATE NOCASE) WHERE archived_at IS NULL`.
    - `agent_tokens(token_id TEXT PK, machine_id TEXT NOT NULL REFERENCES machines, token_hash TEXT NOT NULL UNIQUE, created_at INTEGER NOT NULL, revoked_at INTEGER)`.
    - `restores(id INTEGER PK AUTOINCREMENT, session_id TEXT NOT NULL, from_machine_id TEXT, hash TEXT, to_target TEXT NOT NULL, time INTEGER NOT NULL, result TEXT NOT NULL)`.
  - `type Machine struct { MachineID, DisplayName, Hostname, OpencodeVersion, Mode string; CreatedAt int64; LastSeenAt *int64; LastError string; ConsecutiveFailures int; ArchivedAt *int64 }` — JSON tags snake_case (`machine_id`, `display_name`, `opencode_version`, `last_seen_at`, `last_error`, `consecutive_failures`, `archived_at`) so the same struct serves HTTP responses.
  - `func (s *State) AddMachine(name, mode string) (Machine, error)` — generates UUID (`crypto/rand` v4), rejects empty/duplicate active `display_name` case-insensitively.
  - `func (s *State) EnsureMachine(name, mode string) (Machine, error)` — returns existing active by name or adds it (pull targets at server start).
  - `func (s *State) RenameMachine(ref, newName string) error`
  - `func (s *State) ArchiveMachine(ref string) error`
  - `func (s *State) ResolveMachine(ref string) (Machine, error)` — order: exact machine_id, exact display_name (case-insensitive), exact hostname, unique prefix of machine_id; ambiguous → error listing candidates.
  - `func (s *State) ListMachines(includeArchived bool) ([]Machine, error)`
  - `func (s *State) GetMachine(machineID string) (Machine, error)`
  - `func (s *State) CreateToken(machineRef string) (token string, tokenID string, err error)` — token = `"ocs_" + hex(32 random bytes)`; stores SHA-256 hex only; returns plaintext once.
  - `func (s *State) VerifyAgentToken(token string) (machineID string, ok bool, err error)` — rejects revoked/archived machines.
  - `func (s *State) RecordMachineCheck(machineID, hostname, version string, ok bool, errMsg string, now int64) error` — success resets failures and sets last_seen; failure increments and stores last_error.
  - `func (s *State) RecordRestore(sessionID, fromMachineID, hash, toTarget, result string) error`

- [ ] **Step 1:** Tests: add + duplicate name (different case) errors; `EnsureMachine` idempotent; rename keeps machine_id and history lookup by new name; archive frees name for reuse; token verify maps to machine, bad token false, revoked false (add `RevokeToken` too); `ResolveMachine` prefix unique vs ambiguous; `RecordMachineCheck` failure counter resets on success.

- [ ] **Step 2:** Run `go test ./internal/state/` → FAIL.

- [ ] **Step 3:** Implement `state.go` with `modernc.org/sqlite` driver name `"sqlite"`, DSN `file:<path>?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)`. Token hashing `sha256.Sum256([]byte(token))` hex.

- [ ] **Step 4:** `go test ./internal/state/` → PASS. Commit: `add state store for machines tokens and restores`.

---

### Task 4: Index store (schema, apply, queries, rebuild)

**Files:**
- Create: `internal/index/schema.sql` (embedded with `//go:embed`), `internal/index/index.go`, `internal/index/index_test.go`

**Interfaces:**
- Consumes: `transfer.*`, `archive.Record`, `transfer.Document.Flatten`.
- Produces (all in `index` package):
  - Tables exactly as design appendix A: `objects(hash PK, bytes, created_at)`, `session_versions(ingest_id INTEGER PK AUTOINCREMENT, hash, machine_id, session_id, hostname_snapshot, source, session_updated, exported_at, agent_version, UNIQUE(machine_id, hash))`, `sessions(machine_id, session_id, project_id, directory, subpath, title, parent_id, agent, model_id, model_provider, outcome, cost, tokens_input, tokens_output, tokens_reasoning, tokens_cache_read, tokens_cache_write, time_created, time_updated, time_busy, time_idle, time_viewed, time_archived, latest_hash, message_count, part_count, last_ingested_at, PRIMARY KEY(machine_id, session_id))`, `messages(rowid INTEGER PK AUTOINCREMENT, machine_id, session_id, message_id, seq, type, time_created, agent, model_id, text, has_tool, cost, tokens_input, tokens_output, UNIQUE(machine_id, session_id, message_id))`, `messages_fts` (FTS5 `text`, external content on `messages`, `content_rowid='rowid'`, tokenizer `trigram`), `tool_calls(machine_id, session_id, message_id, ordinal, tool_name, status, time_created, truncated, PRIMARY KEY(machine_id, session_id, message_id, ordinal))`.
  - `type Index struct{ db *sql.DB }`; `func Open(path string) (*Index, error)`.
  - `func (ix *Index) Apply(rec archive.Record, raw []byte) error` — one transaction: insert-or-ignore `objects`; insert-or-ignore `session_versions`; if session absent or `rec.SessionUpdated >= sessions.time_updated`, replace `sessions` row, delete then reinsert `messages`/`messages_fts`/`tool_calls` for `(machine_id, session_id)` (update A/B/C/D row fields from `transfer.Info`; count messages and content items).
  - `func (ix *Index) Latest(machineID, sessionID string) (sessionUpdated int64, hash string, ok bool, err error)`.
  - `type SessionFilter struct { MachineID, ProjectID, Query string; Limit int; Offset int; From, To int64 }`
  - `type SessionSummary struct { MachineID, SessionID, ProjectID, Directory, Subpath, Title, ParentID, Agent, ModelID, ModelProvider, Outcome, LatestHash string; Cost float64; TokensInput, TokensOutput, TokensReasoning, TokensCacheRead, TokensCacheWrite int64; TimeCreated, TimeUpdated int64; MessageCount, PartCount int }` (JSON tags `machine_id`, `session_id`, ... snake_case).
  - `func (ix *Index) ListSessions(f SessionFilter) ([]SessionSummary, error)` — newest `time_updated` first, default limit 100.
  - `type MessageHit struct { MachineID, SessionID, SessionTitle, MessageID, Type, Text string; TimeCreated int64 }`
  - `func (ix *Index) SearchMessages(q string, f SessionFilter) ([]MessageHit, error)` — rune length <3 → `LIKE '%'||?||'%'` on `messages.text`; otherwise `messages_fts MATCH ?` with the query wrapped in double quotes; joins `sessions` for title; limit default 50.
  - `type StatRow struct { Key string; Sessions, Messages int64; Cost float64; TokensInput, TokensOutput, TokensReasoning, TokensCacheRead, TokensCacheWrite int64 }`; `func (ix *Index) Stats(from, to int64, groupBy string) ([]StatRow, error)` (`machine|project|model` only; invalid groupBy error).
  - `func (ix *Index) SessionRawMeta(machineID, sessionID string) (hash string, ok bool, err error)` — returns `latest_hash` for raw fetch.
  - `func (ix *Index) Reset() error` — drops all rows from index tables.
  - `func (ix *Index) Database() *sql.DB` for tests only.

- [ ] **Step 1:** Tests using an in-memory-like temp file DB and synthetic raw docs:
  - `TestApplyAndList`: two machines each one session; list filter by machine/project returns right rows newest first; tokens/cost/time mapped.
  - `TestApplyNewerVersionReplacesAndOlderIgnored`: apply v2 (updated 200, different text) then stale v1 (updated 100) → sessions row stays v2 (`Latest` returns v2 hash), `session_versions` has 2 rows, messages reflect v2 only.
  - `TestSearchChineseShortAndLong` (Review Focus): message text `"登录失败排查"` → `SearchMessages("登录", ...)` (2 runes, LIKE path) finds it; `SearchMessages("登录失败", ...)` (FTS path) finds it; search for `"不存在的词"` finds none.
  - `TestUnknownMessageTypeNoPanic`: raw containing a `"mystery"` message type → Apply succeeds, message row stored with empty text.
  - `TestStatsGroupBy`: 2 machines, verify per-machine and per-project aggregation sums.
  - `TestResetAndReapply`: after Reset all tables empty, Apply works again.

- [ ] **Step 2:** Run `go test ./internal/index/` → FAIL.

- [ ] **Step 3:** Implement `index.go` and `schema.sql`. Use `PRAGMA foreign_keys=OFF` inside Apply only if needed (no FK enforcement needed in index). For FTS: delete `INSERT INTO messages_fts(messages_fts, rowid, text) SELECT 'delete', rowid, text FROM messages WHERE ...` then delete messages, insert messages, then `INSERT INTO messages_fts(rowid, text) SELECT rowid, text FROM messages WHERE ...`.

- [ ] **Step 4:** `go test ./internal/index/` → PASS. Commit: `add rebuildable sqlite index with fts and stats`.

---

### Task 5: OpenCode HTTP client

**Files:**
- Create: `internal/opencode/client.go`, `internal/opencode/client_test.go`

**Interfaces:**
- Produces:
  - `type Client struct{ baseURL, username, password string; hc *http.Client }`
  - `func New(baseURL, password string) *Client` (username fixed `"opencode"`, Basic auth, 60s timeout)
  - `func NewFromServiceJSON(serviceJSONPath, baseURLOverride string) (*Client, error)` — reads `{hostname, port, password}` (path default `~/.config/opencode/service.json`), base URL `http://<hostname>:<port>` unless override.
  - `type ServerInfo struct { Version string; Hostname *string; PID int; URLs []string }`; `func (c *Client) Info(ctx context.Context) (ServerInfo, error)`
  - `type SessionInfo struct { ID, ParentID, ProjectID, Title string; Time struct{ Updated int64 } }`; `func (c *Client) ListSessions(ctx context.Context) ([]SessionInfo, error)` — `GET /api/session`, follows `cursor.next` (`?cursor=<url-escaped>`) until null, concatenates `data`.
  - `func (c *Client) Export(ctx context.Context, sessionID string) (json.RawMessage, error)` — `GET /api/experimental/session/{id}/export`, returns the raw `data` object bytes (not re-marshalled: decode envelope as `{Data json.RawMessage}`).
  - `func (c *Client) Import(ctx context.Context, raw json.RawMessage, location string) (json.RawMessage, error)` — `POST /api/experimental/session/import` with body `{"info":<raw info>,"messages":<raw messages>}` and `"location":{"directory":location}` only when location non-empty; non-2xx returns error containing status and response body snippet.

- [ ] **Step 1:** Tests with `httptest.NewServer`:
  - `TestInfoRequiresBasicAuthAndParses`: handler checks `r.BasicAuth()` is `opencode`/`pw`; 401 JSON otherwise; asserts hostname parse.
  - `TestListSessionsFollowsCursor` (Review Focus): 3 pages (next cursors `c2`, `c3`, then null), assert 55+ sessions concatenated, handler records query values `cursor=c2`, `cursor=c3` and default first call has no cursor.
  - `TestExportPreservesRawBytes`: handler writes `{"data": <raw with unusual spacing>}`; returned `json.RawMessage` byte-equals raw.
  - `TestImportShapeAndLocation`: handler decodes body and asserts `info`/`messages` present and `location.directory` equals arg; without location arg key absent.
  - `TestImportConflictError`: 409 body `{"_tag":"ConflictError",...}` → error contains `409`.
  - `TestNewFromServiceJSON`: temp JSON file with hostname/port/password → client hits correct base URL.

- [ ] **Step 2:** Run `go test ./internal/opencode/` → FAIL.

- [ ] **Step 3:** Implement `client.go`. Query path building with `url.Values`. Envelope helpers for error body reading limited to 4 KiB.

- [ ] **Step 4:** `go test ./internal/opencode/` → PASS. Commit: `add opencode http client with export import and pagination`.

---

### Task 6: Server core (config, auth, ingest, read API)

**Files:**
- Create: `internal/server/server.go`, `internal/server/api.go`, `internal/server/server_test.go`

**Interfaces:**
- Consumes: `archive`, `index`, `state`, `transfer`, `opencode`.
- Produces:
  - Config structs in `internal/server/config.go`:
    ```go
    type Config struct {
      Addr string `yaml:"addr"` // default 127.0.0.1:8080
      DataDir string `yaml:"data_dir"`
      APIToken string `yaml:"api_token"`
      PullTargets []PullTarget `yaml:"pull_targets"`
    }
    type PullTarget struct { Name, URL, OpencodePassword string; Interval time.Duration `yaml:"interval"` } // yaml keys: name, url, opencode_password, interval; duration parsed via time.ParseDuration from string
    ```
    Add `func LoadConfig(path string) (Config, error)` and `PullTarget.UnmarshalYAML` or a `Duration` wrapper so `5m` parses.
  - `type Server struct { cfg Config; repo *archive.Repo; idx *index.Index; st *state.State; mux *http.ServeMux; httpSrv *http.Server }`
  - `func New(cfg Config) (*Server, error)` — opens repo/index/state under `DataDir`; for each pull target `st.EnsureMachine(t.Name, "pull")` (returning error if target names collide with existing non-pull machine? allow, just ensure).
  - `func (s *Server) Handler() http.Handler` — routes:
    - `POST /api/v1/ingest` (agent token): body `{"hostname":"...","agent_version":"...","data":{...}}`; machine_id from token; `repo.Ingest(rec, rawData)` then `idx.Apply(rec, rawData)`; on index error still return 500 with hash; on success `RecordMachineCheck(... ok)`; response `{"hash":"...","duplicate":bool}`.
    - Ops-token routes (Bearer equals `cfg.APIToken`, constant-time compare): `GET /api/v1/machines`, `GET /api/v1/sessions?machine=&limit=&offset=`, `GET /api/v1/sessions/{id}?machine=`, `GET /api/v1/sessions/{id}/raw?machine=`, `GET /api/v1/search?q=&machine=&limit=`, `GET /api/v1/stats?from=&to=&group_by=`, `POST /api/v1/restores`.
    - Machine refs in query/body resolve via `state.ResolveMachine`; session ID lookup across machines: if `machine` omitted and hits on multiple machines → 409 JSON `{"error":"ambiguous machine","candidates":[...]}`; zero hits → 404.
  - JSON error shape everywhere: `{"error":"<message>"}` with proper status (400/401/404/409/500); success shapes as fixed in Task 9 Interfaces (`{"data":...}` for lists, raw bytes + headers for `/raw`).

- [ ] **Step 1:** Tests:
  - `TestIngestRequiresAgentToken`: no/invalid token → 401; valid token → 200; machine hostname/last_seen updated; duplicate second call → `duplicate:true`; index has session (list via API).
  - `TestOpsRoutesRequireAPIToken`: each route without token → 401; wrong token → 401.
  - `TestReadAPIsAfterIngest`: ingest two sessions on two machines; `GET /api/v1/sessions?machine=<display_name>` filters; `GET /api/v1/sessions/{id}/raw` bytes equal originally ingested raw; ambiguous session ID across two machines without `machine` → 409; `GET /api/v1/search?q=登录` returns hit; `GET /api/v1/stats?group_by=machine` returns rows.
  - `TestRestoreAuditRecord`: POST `/api/v1/restores` inserts row visible via state (expose `ListRestores` helper on Server or test via state DB).
  - `TestIngestRejectsMalformedData`: valid auth + invalid doc (missing location) → 400, repo manifest unchanged.

- [ ] **Step 2:** Run `go test ./internal/server/` → FAIL.

- [ ] **Step 3:** Implement `config.go`, `server.go` (New, auth middleware, JSON helpers, `Run(ctx)` starting `http.Server` + pull goroutines) and `api.go` handlers. Raise `http.MaxBytesReader` limit to 128 MiB on ingest.

- [ ] **Step 4:** `go test ./internal/server/` → PASS. Commit: `add server ingest and read API with auth`.

---

### Task 7: Pull scheduler

**Files:**
- Create: `internal/server/pull.go`, `internal/server/pull_test.go`
- Modify: `internal/server/server.go` (start goroutines in `Run`)

**Interfaces:**
- Consumes: `opencode.NewFromServiceJSON`/`opencode.New`, `Server.repo/idx/st`.
- Produces:
  - `func (s *Server) PullOnce(ctx context.Context, target PullTarget) (ingested int, err error)` — for testability, accepts optional client override: `func (s *Server) pullWithClient(ctx context.Context, target PullTarget, cl *opencode.Client) (int, error)`.
  - Machine identity for target: `s.st.ResolveMachine(target.Name)`; `cl.Info` → `RecordMachineCheck(ok)` updating hostname/version; `cl.ListSessions`; for each session compare `s.idx.Latest(machineID, sess.ID)` with `sess.Time.Updated`; changed or missing → `cl.Export` → `s.repo.Ingest(rec{Source:"pull"}, raw)` → `s.idx.Apply`.
  - On any error: `RecordMachineCheck(..., false, err.Error(), now)` and return error.
  - `Run`: for each target a goroutine with ticker at `target.Interval` (default 5m), calls `PullOnce` immediately then on ticks; stops on ctx cancel.

- [ ] **Step 1:** Tests with `httptest` fake OpenCode server (Basic auth `opencode:pw`) and temp server data dir:
  - `TestPullOnceIngestsThenSkipsUnchanged`: fake serves info + 60 sessions across 2 pages (cursor) + export per session; first `PullOnce` ingests 60; reset export counter; second `PullOnce` exports 0; bump one session's `time.updated` and change its export → third pull ingests 1 (new version), `session_versions` has 61 rows.
  - `TestPullFailureRecordsMachineState`: fake returns 500 on `/api/info` → error, machine has `consecutive_failures=1`, `last_error` non-empty; next success resets failures and sets `last_seen_at`.
  - `TestPullUsesConfiguredNameForMachine`: target `name: Web 服务器` → machine created with that `display_name`, ingest record `machine_id` matches.

- [ ] **Step 2:** Run `go test ./internal/server/ -run TestPull` → FAIL.

- [ ] **Step 3:** Implement `pull.go`; wire `Run` to start pull goroutines.

- [ ] **Step 4:** `go test ./internal/server/` → PASS. Commit: `add pull scheduler for opencode targets`.

---

### Task 8: Agent (push)

**Files:**
- Create: `internal/agent/agent.go`, `internal/agent/agent_test.go`

**Interfaces:**
- Produces:
  - `type Config struct { ServerURL, Token, MachineID, OpenCodeURL, OpenCodePassword, StateFile, Hostname string; Interval time.Duration }` + `func LoadConfig(path string) (Config, error)` (yaml keys `server_url, token, machine_id, opencode_url, opencode_service_json, interval, state_file`; default `opencode_service_json: ~/.config/opencode/service.json`, default `state_file: ~/.local/share/opencode-sync/agent-state.json`, default interval 5m).
  - `type Agent struct { cfg Config; cl *opencode.Client; hc *http.Client; state map[string]int64 }`
  - `func New(cfg Config) (*Agent, error)` — client: if `OpenCodeURL` empty use `opencode.NewFromServiceJSON(serviceJSON, "")`, else `opencode.New(OpenCodeURL, OpenCodePassword)`.
  - `func (a *Agent) RunOnce(ctx context.Context) (pushed int, err error)` — `cl.Info` (hostname fallback config.Hostname/os.Hostname), `cl.ListSessions`; for each session where `sess.Time.Updated > a.state[sess.ID]` (or absent): `cl.Export` → `POST {ServerURL}/api/v1/ingest` Bearer `cfg.Token` body `{"hostname":..., "agent_version":"v0.0.1", "data": raw}`; on 200 update `a.state[sess.ID]=sess.Time.Updated` and persist state file atomically (temp+rename). If any push fails, return error with count pushed so far; successfully pushed ones stay updated in state.
  - `func (a *Agent) Run(ctx context.Context)` — ticker loop calling `RunOnce`, logging errors.

- [ ] **Step 1:** Tests with fake OpenCode httptest + fake sync-server httptest:
  - `TestRunOncePushesOnlyChanged`: 2 sessions, first run pushes 2; second run with no change pushes 0; bump one updated → pushes 1; state file reflects latest per session.
  - `TestPushFailureDoesNotAdvanceState`: server returns 500 → error returned and state file has no entry for that session; next run with server OK pushes it.
  - `TestHostnameFromOpenCodeInfo`: fake info hostname sent in ingest body.
  - `TestLoadConfigDefaultsAndServiceJSON`: temp yaml + service.json → base URL and password resolved.

- [ ] **Step 2:** Run `go test ./internal/agent/` → FAIL.

- [ ] **Step 3:** Implement `agent.go`. Use atomic state file write.

- [ ] **Step 4:** `go test ./internal/agent/` → PASS. Commit: `add push agent with incremental state`.

---

### Task 9: CLI + API client: local admin & archive commands

**Files:**
- Create: `internal/apiclient/client.go`, `internal/apiclient/client_test.go`, `internal/cli/root.go`, `internal/cli/admin.go`, `cmd/opencode-sync/main.go` (modify)
- Create: `internal/cli/cli_test.go`

**Interfaces:**
- Produces:
  - `apiclient.Client{BaseURL, Token string; HC *http.Client}` with methods `ListSessions(ctx, machine string, limit int) ([]index.SessionSummary, error)`, `RawSession(ctx, sessionID, machine string) (raw []byte, hash string, summary index.SessionSummary, err error)`, `Search(ctx, q, machine string) ([]index.MessageHit, error)`, `Machines(ctx) ([]state.Machine, error)`, `RecordRestore(ctx, body RestoreRequest) error` where `RestoreRequest{SessionID, Machine, Hash, ToTarget, Result string}` JSON tags `session_id, machine, hash, to_target, result`.
  - Server response envelopes fixed here so web UI and CLI share them: list endpoints return `{"data":[...]}`; raw endpoint returns the archive object bytes directly with `X-Archive-Hash` header and `X-Session-Summary` header containing JSON summary; errors always `{"error":"..."}`.
  - `func Execute(args []string, stdout, stderr io.Writer) int` in `cli` package — root command `opencode-sync`; `main.go` calls `os.Exit(cli.Execute(os.Args[1:], os.Stdout, os.Stderr))`.
  - Persistent flags: `--data-dir` (default `$OPENCODE_SYNC_DATA_DIR` or `~/.local/share/opencode-sync`), `--server`, `--token` (defaults env `OPENCODE_SYNC_SERVER`, `OPENCODE_SYNC_TOKEN`).
  - Commands (local admin, open `state`/`index`/`archive` at `--data-dir`):
    - `machines add --name <name> [--mode pull|push|both]` → prints machine_id and name.
    - `machines rename <machine> <new-name>`
    - `machines archive <machine>`
    - `machines list [--all]` → table `NAME  MACHINE_ID  HOSTNAME  MODE  STATUS  LAST_SEEN  LAST_ERROR` (STATUS: `ok` if `consecutive_failures==0` and `last_seen_at != nil`, `never` if never seen, `failing(<n>)` otherwise).
    - `tokens create --machine <machine>` → prints token plaintext once plus token id.
    - `repo verify` → runs `archive.Verify`, exits 0 or 1 with error text.
    - `repo rebuild` → `idx.Reset()` then replays `repo.Records()` in order: load `repo.Get(rec.Hash)` → `idx.Apply(rec, raw)`; prints count replayed. Must not touch `state.db`.
  - Commands (remote, use `--server/--token`):
    - `sessions list [--host <machine>] [--limit N]` table `MACHINE  SESSION_ID  UPDATED  MESSAGES  TITLE`.
    - `sessions search <query> [--host <machine>]` prints hits `MACHINE  SESSION_ID  TIME  TEXT-snippet`.
    - `sessions show <session-id> [--host <machine>]` prints session summary + all messages with type prefix and text flattened from raw document via `transfer.Parse/Flatten` (no raw dump).

- [ ] **Step 1:** Tests:
  - `TestMachinesAddRenameList`: via `Execute` with temp `--data-dir`; add "我的台式机", duplicate fails non-zero exit, rename to "工作机", list output contains new name and machine_id.
  - `TestTokensCreateAndVerify`: captured token printed; verifying through state store resolves machine.
  - `TestRepoRebuildPreservesStateDb`: ingest 2 docs via archive+index helper, add a machine named "保留我", delete `index.db`, run `repo rebuild`, then list sessions API (open index) has 2 sessions and state machine still "保留我".
  - `TestSessionsListSearchShowAgainstFakeServer`: httptest server returning canned JSON for list/search/raw; command output asserted; missing `--server` on remote command exits non-zero with helpful message.

- [ ] **Step 2:** Run `go test ./internal/cli/ ./internal/apiclient/` → FAIL.

- [ ] **Step 3:** Implement `apiclient`, then CLI commands with cobra. Keep command construction in `newRootCmd(stdout, stderr)` for testability.

- [ ] **Step 4:** `go test ./internal/cli/ ./internal/apiclient/` → PASS. Commit: `add cli and api client for admin archive and session browsing`.

---

### Task 10: Restore command

**Files:**
- Create: `internal/cli/restore.go`, `internal/cli/restore_test.go`
- Modify: `internal/cli/root.go` (add command)

**Interfaces:**
- Consumes: `apiclient.RawSession`, `opencode.NewFromServiceJSON`/`opencode.New`, `transfer.Parse`.
- Produces: command `restore <session-id> [--from <machine>] [--to local|<url>] [--location <dir>] [--password <opencode-password>] [--service-json <path>]`
  - `--to` default `local`; local uses `opencode.NewFromServiceJSON(serviceJSONPath, "")`; remote `--to URL` uses `opencode.New(URL, password)`.
  - Fetch raw via API; `transfer.Parse` to get default directory and session id; location = `--location` if set else `info.location.directory`; call `oc.Import(ctx, raw, location)`.
  - On success print `restored <session-id> to <target> (location: <dir>)`; `POST /api/v1/restores` audit (ignore audit failure with warning to stderr, exit stays 0).
  - On import error: record audit with error result, print error to stderr including status body, exit 1. Never delete/rename.

- [ ] **Step 1:** Tests with fake sync server (returns raw) and fake OpenCode httptest (asserts import body `location.directory`):
  - `TestRestoreUsesOverrideLocation`: `--location /tmp/x` overrides raw directory; audit POST body has result `ok`.
  - `TestRestoreDefaultsToOriginalDirectory`: no `--location` → fake OC receives original `info.location.directory`.
  - `TestRestoreConflictExitsNonZero`: fake OC returns 409 → exit 1, error output contains `409`, audit result contains conflict text.
  - `TestRestoreAmbiguousMachineFromServer`: server returns 409 JSON with candidates → CLI prints candidates and exits 1.

- [ ] **Step 2:** Run `go test ./internal/cli/ -run TestRestore` → FAIL.

- [ ] **Step 3:** Implement `restore.go`.

- [ ] **Step 4:** `go test ./internal/cli/` → PASS. Commit: `add restore command with audit and conflict passthrough`.

---

### Task 11: MCP server endpoint

**Files:**
- Create: `internal/server/mcp.go`, `internal/server/mcp_test.go`
- Modify: `internal/server/server.go` (mount `/mcp` under ops auth)

**Interfaces:**
- Consumes: `github.com/modelcontextprotocol/go-sdk/mcp`, server's `idx/repo/st`.
- Produces: `func (s *Server) mcpHandler() http.Handler` using `mcp.NewServer(&mcp.Implementation{Name:"opencode-sync", Version:"v0.0.1"}, nil)` with four `mcp.AddTool` tools:
  - `list_sessions` input `{machine, project_id string; from, to int64; limit int}` → output JSON `{sessions: []SessionSummary}`.
  - `search_messages` input `{query, machine string; limit int}` → `{hits: []MessageHit}`.
  - `get_session` input `{session_id, machine string}` → `{machine_id, session_id, hash, document json.RawMessage}` (raw archive doc).
  - `session_stats` input `{from, to int64; group_by string}` → `{rows: []StatRow}`.
  Machine refs resolve via `state.ResolveMachine` (optional empty = all machines); errors returned as tool errors with clear text.
  Handler wrapped: `mcp.NewStreamableHTTPHandler(func(*http.Request)*mcp.Server{return srv}, &mcp.StreamableHTTPOptions{Stateless:true})`, mounted at `/mcp` behind ops-token auth middleware.

- [ ] **Step 1:** Tests: seed server via ingest; use `mcp.NewClient` + `mcp.StreamableClientTransport{Endpoint: ts.URL+"/mcp", HTTPClient: bearerTransport(token)}`:
  - `TestMCPToolsListedAndListSessions`: `ListTools` contains the 4 names; `CallTool("list_sessions", {"machine":"我的台式机"})` returns the seeded session title.
  - `TestMCPSearchAndStats`: `search_messages` with 2-char Chinese query returns hit; `session_stats` group_by machine returns row.
  - `TestMCPGetSessionRawRoundTrip`: `get_session` document parsed via `transfer.Parse` and equals ingested messages count.
  - `TestMCPRequiresToken`: HTTP POST without Authorization → 401.

- [ ] **Step 2:** Run `go test ./internal/server/ -run TestMCP` → FAIL.

- [ ] **Step 3:** Implement `mcp.go` per SDK (`mcp.AddTool[In, Out]`; for `get_session` use Out struct with `json.RawMessage`).

- [ ] **Step 4:** `go test ./internal/server/` → PASS. Commit: `add MCP streamable http endpoint with four archive tools`.

---

### Task 12: Embedded web UI, server/agent Run commands, README

**Files:**
- Create: `internal/server/ui.go`, `internal/server/ui/index.html`, `internal/cli/serve.go` (server/agent subcommands), `README.md` (replace stub)
- Modify: `internal/server/server.go` (routes `GET /` and `GET /static/` to embedded UI; do not auth HTML shell), `internal/server/server_test.go` (UI test)

**Interfaces:**
- `server` subcommand: `opencode-sync server --config server.yaml` → `LoadConfig`, `New`, run until SIGINT/SIGTERM (context cancel), HTTP listen on `cfg.Addr`, pull goroutines start.
- `agent` subcommand: `opencode-sync agent --config agent.yaml` → `agent.LoadConfig`, `agent.New`, `Run(ctx)` until signal.
- UI (`index.html`, vanilla JS, no build step): token input (saved `localStorage["opsToken"]`); tabs: Machines (table from `/api/v1/machines`), Sessions (machine filter + list), Session detail (fetch `/api/v1/sessions/{id}/raw`, render `info.title` and each message text/tool name), Search (box + results). Fetch wrapper adds `Authorization: Bearer <token>`; 401 shows token prompt.
- README: install/build (`go build -o opencode-sync ./cmd/opencode-sync`), v0.0.1 quickstart matching design appendix B.6 (server init via `machines add`/`tokens create`/server yaml; agent yaml; sessions/restore/MCP/UI), and explicit "v0.0.1 已做 / 未做" list from Global Constraints.

- [ ] **Step 1:** Tests:
  - `TestUIRootServed`: `GET /` no auth → 200 `text/html`, body contains `opencode-sync` and `api/v1/sessions`.
  - `TestBuildServerAndAgentCommands`: CLI `Execute([]string{"server","--help"})` and `agent --help` exit 0 and show flags.
  - `TestServerRunStopsOnCancel`: start `Server.Run(ctx)` on `127.0.0.1:0`-like free port (add `Listener` injection or use `httptest` for handler; if port binding untestable, test `Run` accepts a pre-bound `net.Listener` via `Serve(ctx, ln) error` helper and cancels it) → returns nil within 1s after cancel.
- [ ] **Step 2:** Run `go test ./internal/server/ ./internal/cli/` → FAIL.
- [ ] **Step 3:** Implement `ui.go` (`//go:embed ui/index.html`), `serve.go`, README.
- [ ] **Step 4:** `go vet ./... && go test ./... && go build -o /tmp/opencode/opencode-sync ./cmd/opencode-sync` → all PASS.
- [ ] **Step 5:** Manual smoke (record output in commit message body): with temp `--data-dir`, run `machines add`, `tokens create`, start `server` on a free port; ingest a real local session via a one-off `agent --config` with a tiny interval against real OpenCode `~/.config/opencode/service.json`; open UI and `sessions list --server ...` shows the session; run `sessions search "登录"`; `restore` into a throwaway OpenCode data dir (or skip if risky — at minimum run `restore` against real OpenCode only if user approves; otherwise mark as pending in summary).
- [ ] **Step 6:** Commit: `add embedded web ui, server and agent commands, quickstart readme`.

---

## Self-Review (done at plan writing)

- Spec coverage: archive repo, state/index split, machines with display_name, tokens, ingest, pull, push, CLI, restore, MCP four tools, web UI, repo rebuild/verify all have tasks. Deferred list stated in header.
- Type consistency: `archive.Record`, `index.SessionFilter`, `index.SessionSummary`, `index.MessageHit`, `index.StatRow`, `state.Machine`, `opencode.Client`, `agent.Config` defined once and reused by name in later tasks.
- Review Focus items each assigned a test: large doc (Task 2), malformed/unknown (Task 1 & 4), Chinese short query (Task 4), pagination (Task 5 & 7), duplicate race (Task 2).
