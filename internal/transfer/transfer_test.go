package transfer

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseRejectsMissingFields(t *testing.T) {
	validInfo := `{"id":"ses_1","projectID":"proj_1","location":{"directory":"/tmp/proj"},"time":{"created":1000,"updated":2000}}`
	tests := []struct {
		name      string
		raw       string
		wantError string
	}{
		{
			name:      "empty object",
			raw:       `{}`,
			wantError: "info.id",
		},
		{
			name:      "missing projectID",
			raw:       `{"info":{"id":"ses_1"},"messages":[]}`,
			wantError: "info.projectID",
		},
		{
			name:      "missing location directory",
			raw:       `{"info":{"id":"ses_1","projectID":"proj_1","time":{"updated":2000}},"messages":[]}`,
			wantError: "info.location.directory",
		},
		{
			name:      "missing time updated",
			raw:       `{"info":{"id":"ses_1","projectID":"proj_1","location":{"directory":"/tmp/proj"}},"messages":[]}`,
			wantError: "info.time.updated",
		},
		{
			name:      "messages null",
			raw:       `{"info":` + validInfo + `,"messages":null}`,
			wantError: "messages",
		},
		{
			name:      "messages missing",
			raw:       `{"info":` + validInfo + `}`,
			wantError: "messages",
		},
		{
			name:      "messages not an array",
			raw:       `{"info":` + validInfo + `,"messages":{}}`,
			wantError: "messages",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.raw))
			if err == nil {
				t.Fatalf("Parse(%s) succeeded, want error naming %q", tt.raw, tt.wantError)
			}
			if !strings.Contains(err.Error(), tt.wantError) {
				t.Errorf("Parse error = %q, want it to name %q", err.Error(), tt.wantError)
			}
		})
	}
}

func TestParseRejectsMalformedMessageIDs(t *testing.T) {
	validInfo := `{"id":"ses_1","projectID":"proj_1","location":{"directory":"/tmp/proj"},"time":{"created":1000,"updated":2000}}`
	tests := []struct {
		name      string
		messages  string
		wantError string
	}{
		{name: "non-object string", messages: `["oops"]`, wantError: "must be a JSON object"},
		{name: "non-object number", messages: `[123]`, wantError: "must be a JSON object"},
		{name: "non-object null", messages: `[null]`, wantError: "must be a JSON object"},
		{name: "missing id", messages: `[{"type":"user","text":"hi"}]`, wantError: "missing id"},
		{name: "empty id", messages: `[{"id":"","type":"user"}]`, wantError: "id must not be empty"},
		{name: "non-string id", messages: `[{"id":42,"type":"user"}]`, wantError: "id must be a string"},
		{name: "duplicate id", messages: `[{"id":"msg_1","type":"user"},{"id":"msg_1","type":"assistant"}]`, wantError: "duplicate id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := `{"info":` + validInfo + `,"messages":` + tt.messages + `}`
			_, err := Parse([]byte(raw))
			if err == nil {
				t.Fatalf("Parse(%s) succeeded, want error", raw)
			}
			if !strings.Contains(err.Error(), tt.wantError) {
				t.Errorf("Parse error = %q, want it to name %q", err.Error(), tt.wantError)
			}
		})
	}
}

func TestParseValidDocument(t *testing.T) {
	raw := []byte(`{
		"info": {
			"id": "ses_1",
			"parentID": "ses_parent",
			"projectID": "proj_1",
			"agent": "build",
			"outcome": "succeeded",
			"title": "Test session",
			"subpath": "sub",
			"model": {"id": "claude-sonnet", "providerID": "anthropic", "variant": "fast"},
			"cost": 1.25,
			"tokens": {"input": 1, "output": 2, "reasoning": 3, "cache": {"read": 4, "write": 5}},
			"time": {"created": 1000, "updated": 2000, "busy": 1500, "idle": 1700, "viewed": 1800, "archived": 1900},
			"location": {"directory": "/tmp/proj"}
		},
		"messages": [{"id": "msg_1", "type": "user", "text": "hi"}]
	}`)
	doc, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if doc.Info.ID != "ses_1" || doc.Info.ProjectID != "proj_1" || doc.Info.Location.Directory != "/tmp/proj" {
		t.Errorf("unexpected info: %+v", doc.Info)
	}
	if doc.Info.ParentID != "ses_parent" || doc.Info.Agent != "build" || doc.Info.Outcome != "succeeded" ||
		doc.Info.Title != "Test session" || doc.Info.Subpath != "sub" {
		t.Errorf("unexpected info string fields: %+v", doc.Info)
	}
	if doc.Info.Model == nil || doc.Info.Model.ID != "claude-sonnet" ||
		doc.Info.Model.ProviderID != "anthropic" || doc.Info.Model.Variant != "fast" {
		t.Errorf("unexpected model: %+v", doc.Info.Model)
	}
	if doc.Info.Cost != 1.25 || doc.Info.Time.Created != 1000 || doc.Info.Time.Updated != 2000 {
		t.Errorf("unexpected cost/time: %+v", doc.Info)
	}
	if doc.Info.Time.Busy == nil || *doc.Info.Time.Busy != 1500 ||
		doc.Info.Time.Idle == nil || *doc.Info.Time.Idle != 1700 ||
		doc.Info.Time.Viewed == nil || *doc.Info.Time.Viewed != 1800 ||
		doc.Info.Time.Archived == nil || *doc.Info.Time.Archived != 1900 {
		t.Errorf("unexpected pointer times: %+v", doc.Info.Time)
	}
	if len(doc.Messages) != 1 {
		t.Fatalf("len(Messages) = %d, want 1", len(doc.Messages))
	}
}

func TestParseFlattenTypes(t *testing.T) {
	raw := []byte(`{
		"info": {
			"id": "ses_1",
			"projectID": "proj_1",
			"location": {"directory": "/tmp/proj"},
			"time": {"created": 1000, "updated": 2000}
		},
		"messages": [
			{
				"id": "msg_1",
				"type": "user",
				"time": {"created": 1100},
				"text": "hello user"
			},
			{
				"id": "msg_2",
				"type": "assistant",
				"time": {"created": 1200},
				"agent": "build",
				"modelID": "claude-sonnet",
				"cost": 0.25,
				"tokens": {"input": 10, "output": 20, "reasoning": 5, "cache": {"read": 3, "write": 2}},
				"content": [
					{"type": "reasoning", "text": "private reasoning"},
					{"type": "text", "text": "hello answer"},
					{"type": "tool", "name": "websearch", "state": {"status": "completed", "input": {"query": "q"}, "metadata": {"truncated": true}}}
				]
			},
			{
				"id": "msg_3",
				"type": "compaction",
				"time": {"created": 1300},
				"summary": "compacted summary"
			},
			{
				"id": "msg_4",
				"type": "idle",
				"time": {"created": 1400}
			},
			{
				"id": "msg_5",
				"type": "mystery",
				"time": {"created": 1500}
			}
		]
	}`)
	doc, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	messages, tools := doc.Flatten()
	if len(messages) != 5 {
		t.Fatalf("len(messages) = %d, want 5", len(messages))
	}
	for i, m := range messages {
		if m.Seq != i {
			t.Errorf("messages[%d].Seq = %d, want %d", i, m.Seq, i)
		}
	}
	wantIDs := []string{"msg_1", "msg_2", "msg_3", "msg_4", "msg_5"}
	wantTypes := []string{"user", "assistant", "compaction", "idle", "mystery"}
	wantTimes := []int64{1100, 1200, 1300, 1400, 1500}
	for i := range wantIDs {
		if messages[i].MessageID != wantIDs[i] || messages[i].Type != wantTypes[i] || messages[i].TimeCreated != wantTimes[i] {
			t.Errorf("messages[%d] = %+v, want id=%s type=%s time=%d", i, messages[i], wantIDs[i], wantTypes[i], wantTimes[i])
		}
	}

	if got := messages[0].Text; got != "hello user" {
		t.Errorf("user text = %q, want %q", got, "hello user")
	}
	if messages[0].HasTool {
		t.Error("user HasTool = true, want false")
	}

	assistant := messages[1]
	if !strings.Contains(assistant.Text, "hello answer") {
		t.Errorf("assistant text = %q, want it to contain %q", assistant.Text, "hello answer")
	}
	if !strings.Contains(assistant.Text, `[tool websearch] {"query":"q"}`) {
		t.Errorf("assistant text = %q, want it to contain tool summary", assistant.Text)
	}
	if strings.Contains(assistant.Text, "private reasoning") {
		t.Errorf("assistant text = %q, should not contain reasoning text", assistant.Text)
	}
	if !assistant.HasTool {
		t.Error("assistant HasTool = false, want true")
	}
	if assistant.Agent != "build" || assistant.ModelID != "claude-sonnet" {
		t.Errorf("assistant agent/model = %q/%q, want build/claude-sonnet", assistant.Agent, assistant.ModelID)
	}
	if assistant.Cost != 0.25 || assistant.TokensInput != 10 || assistant.TokensOutput != 20 {
		t.Errorf("assistant cost/tokens = %v/%d/%d, want 0.25/10/20", assistant.Cost, assistant.TokensInput, assistant.TokensOutput)
	}

	if got := messages[2].Text; got != "compacted summary" {
		t.Errorf("compaction text = %q, want %q", got, "compacted summary")
	}
	if got := messages[3].Text; got != "" {
		t.Errorf("idle text = %q, want empty", got)
	}
	if got := messages[4].Text; got != "" {
		t.Errorf("unknown type text = %q, want empty", got)
	}

	if len(tools) != 1 {
		t.Fatalf("len(tools) = %d, want 1", len(tools))
	}
	wantTool := FlatToolCall{
		MessageID:   "msg_2",
		Ordinal:     2,
		ToolName:    "websearch",
		Status:      "completed",
		TimeCreated: 1200,
		Truncated:   true,
	}
	if tools[0] != wantTool {
		t.Errorf("tool[0] = %+v, want %+v", tools[0], wantTool)
	}
}

func TestFlattenToolInputTruncated(t *testing.T) {
	longInput := strings.Repeat("x", 500)
	raw := []byte(`{
		"info": {
			"id": "ses_1",
			"projectID": "proj_1",
			"location": {"directory": "/tmp/proj"},
			"time": {"created": 1000, "updated": 2000}
		},
		"messages": [
			{
				"id": "msg_1",
				"type": "assistant",
				"time": {"created": 1100},
				"content": [
					{"type": "tool", "name": "shell", "state": {"status": "completed", "input": {"cmd": "` + longInput + `"}}}
				]
			}
		]
	}`)
	doc, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	messages, tools := doc.Flatten()
	if len(messages) != 1 || len(tools) != 1 {
		t.Fatalf("got %d messages and %d tools, want 1 and 1", len(messages), len(tools))
	}
	const prefix = `[tool shell] `
	if !strings.HasPrefix(messages[0].Text, prefix) {
		t.Fatalf("assistant text = %q, want prefix %q", messages[0].Text, prefix)
	}
	summary := strings.TrimPrefix(messages[0].Text, prefix)
	if got := len([]rune(summary)); got != 200 {
		t.Errorf("tool input summary length = %d, want 200", got)
	}
	if tools[0].Truncated {
		t.Error("tool Truncated = true, want false when metadata absent")
	}
}

func TestTokensCacheShape(t *testing.T) {
	var tokens Tokens
	if err := json.Unmarshal([]byte(`{"input":1,"output":2,"reasoning":3,"cache":{"read":4,"write":5}}`), &tokens); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	want := Tokens{Input: 1, Output: 2, Reasoning: 3, CacheRead: 4, CacheWrite: 5}
	if tokens != want {
		t.Errorf("tokens = %+v, want %+v", tokens, want)
	}
}

func TestParseAllowsZeroTimeUpdatedWhenPresent(t *testing.T) {
	raw := []byte(`{"info":{"id":"ses_zero","projectID":"proj_1","location":{"directory":"/tmp/proj"},"time":{"created":0,"updated":0}},"messages":[]}`)
	doc, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse() epoch-zero updated error = %v, want nil", err)
	}
	if doc.Info.Time.Updated != 0 {
		t.Errorf("Time.Updated = %d, want 0", doc.Info.Time.Updated)
	}

	// Missing updated is still rejected (also covered by TestParseRejectsMissingFields).
	missing := []byte(`{"info":{"id":"ses_missing","projectID":"proj_1","location":{"directory":"/tmp/proj"},"time":{"created":0}},"messages":[]}`)
	if _, err := Parse(missing); err == nil || !strings.Contains(err.Error(), "info.time.updated") {
		t.Errorf("Parse() missing updated error = %v, want missing info.time.updated", err)
	}
	// Explicit null is not a present numeric timestamp.
	nullUpdated := []byte(`{"info":{"id":"ses_null","projectID":"proj_1","location":{"directory":"/tmp/proj"},"time":{"updated":null}},"messages":[]}`)
	if _, err := Parse(nullUpdated); err == nil || !strings.Contains(err.Error(), "info.time.updated") {
		t.Errorf("Parse() null updated error = %v, want missing info.time.updated", err)
	}
	// Negative timestamps are still invalid.
	negative := []byte(`{"info":{"id":"ses_neg","projectID":"proj_1","location":{"directory":"/tmp/proj"},"time":{"updated":-1}},"messages":[]}`)
	if _, err := Parse(negative); err == nil || !strings.Contains(err.Error(), "must not be negative") {
		t.Errorf("Parse() negative updated error = %v, want negative error", err)
	}
}

func TestAssistantPartsJoinedWithNewlineAndPartCounts(t *testing.T) {
	raw := []byte(`{
		"info": {
			"id": "ses_join",
			"projectID": "proj_1",
			"location": {"directory": "/tmp/proj"},
			"time": {"created": 1000, "updated": 2000}
		},
		"messages": [
			{
				"id": "msg_assistant",
				"type": "assistant",
				"content": [
					{"type": "text", "text": "first line"},
					{"type": "text", "text": "second line"},
					{"type": "tool", "name": "shell", "state": {"status": "completed", "input": {"cmd": "ls"}}}
				]
			},
			{"id": "msg_user", "type": "user", "text": "plain"},
			{"id": "msg_empty_parts", "type": "assistant", "content": []}
		]
	}`)
	doc, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	messages, _ := doc.Flatten()
	if len(messages) != 3 {
		t.Fatalf("len(messages) = %d, want 3", len(messages))
	}
	wantText := "first line\nsecond line\n[tool shell] {\"cmd\":\"ls\"}"
	if messages[0].Text != wantText {
		t.Errorf("assistant text = %q, want newline-joined %q", messages[0].Text, wantText)
	}
	wantParts := []int{3, 1, 0}
	for i, want := range wantParts {
		if messages[i].PartCount != want {
			t.Errorf("messages[%d].PartCount = %d, want %d", i, messages[i].PartCount, want)
		}
	}
	// A message with content array counts its parts; a message without one counts 1.
	rawNoContent := []byte(`{"info":{"id":"ses_pc","projectID":"p","location":{"directory":"/d"},"time":{"updated":0}},"messages":[{"id":"m1","type":"user","text":"hi"}]}`)
	doc, err = Parse(rawNoContent)
	if err != nil {
		t.Fatalf("Parse() no-content error = %v", err)
	}
	messages, _ = doc.Flatten()
	if len(messages) != 1 || messages[0].PartCount != 1 {
		t.Errorf("no-content message PartCount = %+v, want 1", messages)
	}
}
