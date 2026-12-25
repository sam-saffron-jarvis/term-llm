package liveclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestToolDefinitionsPreserveWireDeclarations(t *testing.T) {
	raw := []json.RawMessage{
		json.RawMessage(`{"type":"function","name":"phone_ping","parameters":{"type":"object"}}`),
		json.RawMessage(`{"type":"function","function":{"name":"phone_status","parameters":{"type":"object"}}}`),
	}
	got, err := StartClientTools("server", raw)
	if err != nil || !reflect.DeepEqual(got, raw) {
		t.Fatalf("declarations = %s, %v", got, err)
	}
	if names := ToolNames(got); !reflect.DeepEqual(names, map[string]bool{"phone_ping": true, "phone_status": true}) {
		t.Fatalf("tool names = %v", names)
	}
	if _, err := StartClientTools("client", raw); err == nil || err.Error() != `client_tools is only accepted with "delegation_mode":"server"` {
		t.Fatalf("client-mode declaration = %v", err)
	}
	if tools, err := StartClientTools("client", nil); err != nil || tools != nil {
		t.Fatalf("empty declaration = %s, %v", tools, err)
	}
}

func TestToolDefinitionsRejectInvalidDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []json.RawMessage
		want string
	}{
		{"null", []json.RawMessage{json.RawMessage(`null`)}, "client_tools entries must be function tool objects"},
		{"wrong type", []json.RawMessage{json.RawMessage(`{"type":"shell"}`)}, `client_tools entries must have "type":"function"`},
		{"invalid name", []json.RawMessage{json.RawMessage(`{"type":"function","name":"phone ping"}`)}, "client_tools names must be 1-64 letters, digits, underscores, or hyphens"},
		{"duplicate", []json.RawMessage{json.RawMessage(`{"type":"function","name":"ping"}`), json.RawMessage(`{"type":"function","name":"ping"}`)}, `client_tools declares "ping" more than once`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ToolDefinitions(tc.raw); err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestValidateToolResultAlignsCallsAndPreservesEmptyOutput(t *testing.T) {
	pong, empty := "pong", ""
	calls := []ToolCall{{CallID: "one"}, {CallID: "two"}}
	result, err := ValidateToolResult(ToolResultRequest{Outputs: []ToolCallOutput{{CallID: "two", Output: &empty}, {CallID: "one", Output: &pong}}}, calls)
	if err != nil || !reflect.DeepEqual(result.Outputs, []string{"pong", ""}) {
		t.Fatalf("aligned result = %+v, %v", result, err)
	}
	replay, err := ValidateToolResult(ToolResultRequest{Outputs: []ToolCallOutput{{CallID: "one", Output: &pong}, {CallID: "two", Output: &empty}}}, calls)
	if err != nil || replay.Digest() != result.Digest() {
		t.Fatalf("reordered replay = %+v, %v", replay, err)
	}
	if _, err := ValidateToolResult(ToolResultRequest{Outputs: []ToolCallOutput{{CallID: "one", Output: &pong}}}, calls); err == nil || err.Error() != "outputs must answer exactly the requested calls" {
		t.Fatalf("incomplete result = %v", err)
	}
}

func TestDelegationFailureNormalizationIsBoundedUTF8(t *testing.T) {
	result, err := ValidateDelegationResult(DelegationResultRequest{Error: " " + strings.Repeat("界", 500) + " "})
	if err != nil || !utf8.ValidString(result.Error) || len(result.Error) > DelegationFailureLimitBytes+len("…") || !strings.HasSuffix(result.Error, "…") {
		t.Fatalf("bounded failure = %q, %v", result.Error, err)
	}
	if _, err := ValidateDelegationResult(DelegationResultRequest{Output: "answer", Error: "failure"}); err == nil || err.Error() != "provide exactly one of output or error" {
		t.Fatalf("conflicting result = %v", err)
	}
}

func TestDecodeBodyPreservesOpenAIErrorResponses(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		limit      int64
		status     int
		message    string
	}{
		{"overflow", `{"tools":["long declaration"]}`, 4, http.StatusRequestEntityTooLarge, "too large"},
		{"invalid", `not json`, 100, http.StatusBadRequest, "invalid request body: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			var body map[string]any
			if DecodeBody(response, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body)), tc.limit, "too large", &body) {
				t.Fatal("invalid body accepted")
			}
			var payload struct {
				Error struct{ Type, Message string }
			}
			must.NoErr(t, json.Unmarshal(response.Body.Bytes(), &payload))
			if response.Code != tc.status || payload.Error.Type != "invalid_request_error" || !strings.HasPrefix(payload.Error.Message, tc.message) {
				t.Fatalf("response = %d %s", response.Code, response.Body.String())
			}
		})
	}
}
