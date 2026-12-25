package jobs

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// TestJobsV2LLMConfigParityRoundTrip verifies every new (and existing) field
// survives a JSON marshal/unmarshal round-trip under the documented key names.
func TestJobsV2LLMConfigParityRoundTrip(t *testing.T) {
	persist := false
	notifyOrigin := &NotifyOrigin{Origin: "web", SessionID: "sess-parent"}
	full := LLMConfig{
		AgentName:       "developer",
		Instructions:    "implement the spec",
		Progressive:     true,
		StopWhen:        "done",
		ContinueWith:    "keep going",
		PersistSession:  &persist,
		SessionID:       "sess-1",
		NotifyWhenDone:  true,
		NotifyOrigin:    notifyOrigin,
		Provider:        "claude-bin:opus-max",
		Model:           "opus-max",
		Cwd:             "/work/tree",
		ReadDir:         []string{"/a", "/b"},
		WriteDir:        []string{"/c"},
		Tools:           "all",
		MaxTurns:        400,
		MaxOutputTokens: 8192,
		Search:          true,
		SystemMessage:   "be terse",
		Skills:          "all",
	}

	data, err := json.Marshal(full)
	must.NoErr(t, err, "marshal")

	var got LLMConfig
	must.NoErr(t, json.Unmarshal(data, &got), "unmarshal")
	if !reflect.DeepEqual(full, got) {
		t.Fatalf("round-trip mismatch:\n got: %+v\nwant: %+v", got, full)
	}

	for _, key := range []string{
		"provider", "model", "cwd", "notify_when_done", "notify_origin", "read_dir", "write_dir", "tools",
		"max_turns", "max_output_tokens", "search", "system_message", "skills",
	} {
		if !strings.Contains(string(data), `"`+key+`"`) {
			t.Errorf("marshaled config missing documented key %q: %s", key, data)
		}
	}
}

// TestJobsV2LLMConfigBackwardCompatDefaults asserts that an existing job
// definition (only the original fields) deserializes unchanged, every new parity
// field defaults to its zero value, and omitempty keeps them out of the
// re-serialized form so the on-disk format is unchanged.
func TestJobsV2LLMConfigBackwardCompatDefaults(t *testing.T) {
	const legacy = `{"agent_name":"planner","instructions":"plan","progressive":true}`

	var cfg LLMConfig
	must.NoErr(t, json.Unmarshal([]byte(legacy), &cfg), "unmarshal legacy")
	if cfg.AgentName != "planner" || cfg.Instructions != "plan" || !cfg.Progressive {
		t.Fatalf("legacy fields not preserved: %+v", cfg)
	}
	if cfg.Provider != "" || cfg.Model != "" || cfg.Cwd != "" || cfg.Tools != "" ||
		cfg.MaxTurns != 0 || cfg.MaxOutputTokens != 0 || cfg.Search || cfg.NotifyWhenDone ||
		cfg.SystemMessage != "" || cfg.Skills != "" || cfg.NotifyOrigin != nil ||
		cfg.ReadDir != nil || cfg.WriteDir != nil {
		t.Fatalf("new parity fields should default to zero, got: %+v", cfg)
	}
	// Session persistence default (nil → enabled) must be unchanged.
	if !cfg.SessionPersistenceEnabled() {
		t.Fatal("sessionPersistenceEnabled() = false, want true by default")
	}

	out, err := json.Marshal(cfg)
	must.NoErr(t, err, "marshal")
	for _, key := range []string{
		"provider", "model", "read_dir", "write_dir", "tools",
		"max_turns", "max_output_tokens", "system_message", "skills", "notify_when_done", "notify_origin",
	} {
		if strings.Contains(string(out), `"`+key+`"`) {
			t.Errorf("omitempty broken: re-serialized legacy config unexpectedly contains %q: %s", key, out)
		}
	}
}
