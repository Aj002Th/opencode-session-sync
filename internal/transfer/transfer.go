// Package transfer models the OpenCode session export document and flattens
// it into searchable message and tool-call rows.
package transfer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Document is an OpenCode session export: {info, messages}.
type Document struct {
	Info     Info              `json:"info"`
	Messages []json.RawMessage `json:"messages"`
}

// Info is the session metadata carried by an export document.
type Info struct {
	ID        string   `json:"id"`
	ParentID  string   `json:"parentID"`
	ProjectID string   `json:"projectID"`
	Agent     string   `json:"agent"`
	Outcome   string   `json:"outcome"`
	Title     string   `json:"title"`
	Subpath   string   `json:"subpath"`
	Model     *Model   `json:"model"`
	Cost      float64  `json:"cost"`
	Tokens    Tokens   `json:"tokens"`
	Time      Time     `json:"time"`
	Location  Location `json:"location"`
}

// Model describes the model that ran a session.
type Model struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
	Variant    string `json:"variant"`
}

// Tokens holds cumulative token counts. The export nests cache counts under
// "cache": {"read": ..., "write": ...}.
type Tokens struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	Reasoning  int64 `json:"reasoning"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
}

// UnmarshalJSON accepts the nested cache shape used by session exports.
func (t *Tokens) UnmarshalJSON(data []byte) error {
	var aux struct {
		Input     int64 `json:"input"`
		Output    int64 `json:"output"`
		Reasoning int64 `json:"reasoning"`
		Cache     *struct {
			Read  int64 `json:"read"`
			Write int64 `json:"write"`
		} `json:"cache"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	t.Input = aux.Input
	t.Output = aux.Output
	t.Reasoning = aux.Reasoning
	if aux.Cache != nil {
		t.CacheRead = aux.Cache.Read
		t.CacheWrite = aux.Cache.Write
	}
	return nil
}

// Time holds session or message timestamps in milliseconds since Unix epoch.
type Time struct {
	Created  int64  `json:"created"`
	Updated  int64  `json:"updated"`
	Busy     *int64 `json:"busy"`
	Idle     *int64 `json:"idle"`
	Viewed   *int64 `json:"viewed"`
	Archived *int64 `json:"archived"`
}

// Location is the working directory associated with a session.
type Location struct {
	Directory string `json:"directory"`
}

// FlatMessage is the flattened, indexable form of one message. PartCount is
// the number of content parts in the message (a message without a content
// array counts as one part), carried from traversal so the index does not have
// to re-parse the raw message content.
type FlatMessage struct {
	MessageID    string
	Seq          int
	Type         string
	TimeCreated  int64
	Agent        string
	ModelID      string
	Text         string
	HasTool      bool
	Cost         float64
	TokensInput  int64
	TokensOutput int64
	PartCount    int
}

// FlatToolCall is one tool call extracted from assistant content.
type FlatToolCall struct {
	MessageID   string
	Ordinal     int
	ToolName    string
	Status      string
	TimeCreated int64
	Truncated   bool
}

// Parse validates an export document and decodes its info section.
func Parse(raw []byte) (*Document, error) {
	var env struct {
		Info     json.RawMessage `json:"info"`
		Messages json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("invalid transfer document: %w", err)
	}

	doc := &Document{}
	updatedPresent := false
	if trimmed := bytes.TrimSpace(env.Info); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &doc.Info); err != nil {
			return nil, fmt.Errorf("invalid info: %w", err)
		}
		// Distinguish an explicit epoch-zero time.updated from a missing field:
		// the OpenCode export shape allows zero only when the key is present.
		var probe struct {
			Time map[string]json.RawMessage `json:"time"`
		}
		if err := json.Unmarshal(trimmed, &probe); err != nil {
			return nil, fmt.Errorf("invalid info: %w", err)
		}
		if rawUpdated, ok := probe.Time["updated"]; ok {
			trimmedUpdated := bytes.TrimSpace(rawUpdated)
			if len(trimmedUpdated) > 0 && !bytes.Equal(trimmedUpdated, []byte("null")) {
				updatedPresent = true
			}
		}
	}
	if err := validateInfo(&doc.Info, updatedPresent); err != nil {
		return nil, err
	}

	messages := bytes.TrimSpace(env.Messages)
	if len(messages) == 0 || messages[0] != '[' {
		return nil, fmt.Errorf("missing messages: messages must be an array")
	}
	if err := json.Unmarshal(messages, &doc.Messages); err != nil {
		return nil, fmt.Errorf("invalid messages: %w", err)
	}
	if err := validateMessages(doc.Messages); err != nil {
		return nil, err
	}
	return doc, nil
}

// validateMessages ensures every message is a JSON object with a non-empty
// string id and that ids are unique within the session. This runs before any
// archive write so malformed exports can never poison the manifest or index.
func validateMessages(messages []json.RawMessage) error {
	seen := make(map[string]bool, len(messages))
	for i, raw := range messages {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return fmt.Errorf("invalid message %d: must be a JSON object", i)
		}
		var m struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return fmt.Errorf("invalid message %d: %w", i, err)
		}
		if len(clipRaw(m.ID)) == 0 {
			return fmt.Errorf("invalid message %d: missing id", i)
		}
		var id string
		if err := json.Unmarshal(m.ID, &id); err != nil {
			return fmt.Errorf("invalid message %d: id must be a string", i)
		}
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("invalid message %d: id must not be empty", i)
		}
		if seen[id] {
			return fmt.Errorf("invalid message %d: duplicate id %q", i, id)
		}
		seen[id] = true
	}
	return nil
}

func clipRaw(raw json.RawMessage) []byte {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return trimmed
}

func validateInfo(info *Info, updatedPresent bool) error {
	if info.ID == "" {
		return fmt.Errorf("missing info.id")
	}
	if info.ProjectID == "" {
		return fmt.Errorf("missing info.projectID")
	}
	if info.Location.Directory == "" {
		return fmt.Errorf("missing info.location.directory")
	}
	if !updatedPresent {
		return fmt.Errorf("missing info.time.updated")
	}
	if info.Time.Updated < 0 {
		return fmt.Errorf("invalid info.time.updated: must not be negative")
	}
	return nil
}

type rawMessage struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Time    Time            `json:"time"`
	Agent   string          `json:"agent"`
	ModelID string          `json:"modelID"`
	Model   *Model          `json:"model"`
	Cost    float64         `json:"cost"`
	Tokens  Tokens          `json:"tokens"`
	Text    string          `json:"text"`
	Summary string          `json:"summary"`
	Content json.RawMessage `json:"content"`
}

type rawContent struct {
	Type  string       `json:"type"`
	Text  string       `json:"text"`
	Name  string       `json:"name"`
	State rawToolState `json:"state"`
}

type rawToolState struct {
	Status   string          `json:"status"`
	Input    json.RawMessage `json:"input"`
	Metadata *struct {
		Truncated bool `json:"truncated"`
	} `json:"metadata"`
}

// Flatten turns the document's messages into indexable rows. Messages are
// returned in order with Seq equal to their position. Unknown message and
// content types are tolerated and yield empty text.
func (d *Document) Flatten() ([]FlatMessage, []FlatToolCall) {
	if d == nil {
		return nil, nil
	}
	messages := make([]FlatMessage, 0, len(d.Messages))
	var toolCalls []FlatToolCall

	for i, raw := range d.Messages {
		var m rawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			messages = append(messages, FlatMessage{Seq: i, PartCount: 1})
			continue
		}

		msgType := m.Type
		if msgType == "" {
			msgType = m.Role
		}
		modelID := m.ModelID
		if modelID == "" && m.Model != nil {
			modelID = m.Model.ID
		}
		partCount := 1
		if trimmed := bytes.TrimSpace(m.Content); len(trimmed) > 0 && trimmed[0] == '[' {
			var items []json.RawMessage
			if err := json.Unmarshal(trimmed, &items); err == nil {
				partCount = len(items)
			}
		}
		fm := FlatMessage{
			MessageID:    m.ID,
			Seq:          i,
			Type:         msgType,
			TimeCreated:  m.Time.Created,
			Agent:        m.Agent,
			ModelID:      modelID,
			Cost:         m.Cost,
			TokensInput:  m.Tokens.Input,
			TokensOutput: m.Tokens.Output,
			PartCount:    partCount,
		}

		switch msgType {
		case "assistant":
			fm.Text, fm.HasTool, toolCalls = flattenAssistant(m, fm.MessageID, toolCalls)
		case "compaction":
			fm.Text = m.Summary
		default:
			fm.Text = m.Text
		}
		messages = append(messages, fm)
	}
	return messages, toolCalls
}

func parseContent(raw json.RawMessage) []rawContent {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil
	}
	contents := make([]rawContent, len(items))
	for i, item := range items {
		// Malformed or unknown items decode to their zero value and are ignored.
		_ = json.Unmarshal(item, &contents[i])
	}
	return contents
}

func flattenAssistant(m rawMessage, messageID string, toolCalls []FlatToolCall) (string, bool, []FlatToolCall) {
	contents := parseContent(m.Content)
	if len(contents) == 0 {
		return "", false, toolCalls
	}
	hasTool := false
	parts := make([]string, 0, len(contents))
	for index, item := range contents {
		switch item.Type {
		case "text":
			if item.Text != "" {
				parts = append(parts, item.Text)
			}
		case "tool":
			hasTool = true
			input := compactJSON(item.State.Input)
			if runes := []rune(input); len(runes) > 200 {
				input = string(runes[:200])
			}
			parts = append(parts, fmt.Sprintf("[tool %s] %s", item.Name, input))

			truncated := false
			if item.State.Metadata != nil {
				truncated = item.State.Metadata.Truncated
			}
			toolCalls = append(toolCalls, FlatToolCall{
				MessageID:   messageID,
				Ordinal:     index,
				ToolName:    item.Name,
				Status:      item.State.Status,
				TimeCreated: m.Time.Created,
				Truncated:   truncated,
			})
		}
	}
	// Join parts with a newline. This is intentional: each text/tool part is a
	// separate logical block, and newline joining keeps multi-part assistant
	// messages readable in search results and the UI instead of gluing blocks
	// together with no separator.
	return strings.Join(parts, "\n"), hasTool, toolCalls
}

func compactJSON(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "null"
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err != nil {
		return string(trimmed)
	}
	return buf.String()
}
