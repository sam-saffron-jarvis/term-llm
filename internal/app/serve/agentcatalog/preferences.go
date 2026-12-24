package agentcatalog

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/agents"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/tools"
)

const (
	maxPreferencesRequestBytes = 64 << 10
	maxPreferenceStringBytes   = 128
	maxPreferenceModelBytes    = 256
	maxPreferenceListItems     = 64
	maxPreferenceTurns         = 10000
)

// PreferencesRequest addresses one agent's preferences by lookup name.
type PreferencesRequest struct {
	Op      string                `json:"op"`
	Name    string                `json:"name"`
	Patch   *PreferencesPatchWire `json:"patch"`
	IfMatch *string               `json:"if_match"`
}

// PreferencesPatchWire accepts only the eight exposed snake_case fields.
// Unknown keys (including shell_allow, shell_auto_run, allowed_models) are
// rejected by json.RejectUnknownMembers(true).
type PreferencesPatchWire struct {
	Provider           patchField[string] `json:"provider"`
	Model              patchField[string] `json:"model"`
	MaxTurns           patchField[int]    `json:"max_turns"`
	Search             patchField[bool]   `json:"search"`
	ToolsEnabled       patchStringList    `json:"tools_enabled"`
	ToolsDisabled      patchStringList    `json:"tools_disabled"`
	MCP                patchStringList    `json:"mcp"`
	SpawnAllowedAgents patchStringList    `json:"spawn_allowed_agents"`
}

type patchField[T any] struct {
	Present bool
	Null    bool
	Value   T
}

func (f *patchField[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	f.Present = true
	if dec.PeekKind() == 'n' {
		if err := dec.SkipValue(); err != nil {
			return err
		}
		f.Null = true
		return nil
	}
	var v T
	if err := json.UnmarshalDecode(dec, &v); err != nil {
		return err
	}
	f.Value = v
	return nil
}

type patchStringList struct {
	Present bool
	Null    bool
	Value   []string
}

func (f *patchStringList) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	f.Present = true
	switch dec.PeekKind() {
	case 'n':
		if err := dec.SkipValue(); err != nil {
			return err
		}
		f.Null = true
		return nil
	case '[':
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		items := []string{}
		for dec.PeekKind() != ']' {
			if dec.PeekKind() != '"' {
				return fmt.Errorf("array elements must be strings")
			}
			var item string
			if err := json.UnmarshalDecode(dec, &item); err != nil {
				return err
			}
			items = append(items, item)
		}
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		f.Value = items
		return nil
	default:
		return fmt.Errorf("expected array of strings or null")
	}
}

// PreferencesHandlerFor serves the owner-only /admin/agents/preferences endpoint.
func PreferencesHandlerFor(live *appruntime.LiveConfig, fallback *config.Config, onChanged func(string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req PreferencesRequest
		if !wire.DecodeOwnerPost(w, r, maxPreferencesRequestBytes, &req, "agent preferences") {
			return
		}
		result, err := req.apply(live, fallback)
		if err != nil {
			writePreferencesError(w, err)
			return
		}
		if result.Changed && onChanged != nil {
			onChanged(req.Name)
		}
		wire.WriteLiteralJSON(w, result.Snapshot)
	}
}

func (req PreferencesRequest) apply(live *appruntime.LiveConfig, fallback *config.Config) (config.AgentPreferenceUpdateResult, error) {
	var result config.AgentPreferenceUpdateResult
	patch, err := req.validate()
	if err != nil {
		return result, err
	}
	registry, err := newRegistry(live.Current(fallback))
	if err != nil {
		return result, errors.New("cannot open the agent registry")
	}
	err = registry.WithAgentSource(req.Name, func(source agents.AgentSource) error {
		var err error
		if req.Op == "read" {
			result.Snapshot, err = config.ReadAgentPreferences(req.Name)
		} else if source != agents.SourceBuiltin {
			return agents.ErrAgentFilesReadOnly
		} else {
			result, err = live.UpdateAgentPreference(fallback, req.Name, patch, *req.IfMatch)
		}
		return err
	})
	return result, err
}

func (req PreferencesRequest) validate() (config.AgentPreferencePatch, error) {
	var empty config.AgentPreferencePatch
	switch req.Op {
	case "read":
		if req.Patch != nil || req.IfMatch != nil {
			return empty, fmt.Errorf("%w: patch and if_match require update", config.ErrInvalidAgentPreference)
		}
		return empty, nil
	case "update":
		if req.Patch == nil {
			return empty, fmt.Errorf("%w: patch object is required", config.ErrInvalidAgentPreference)
		}
		if req.IfMatch == nil || strings.TrimSpace(*req.IfMatch) == "" {
			return empty, fmt.Errorf("%w: if_match revision is required", config.ErrInvalidAgentPreference)
		}
		return req.Patch.toConfigPatch()
	default:
		return empty, fmt.Errorf("%w: op must be read or update", config.ErrInvalidAgentPreference)
	}
}

func (w PreferencesPatchWire) toConfigPatch() (config.AgentPreferencePatch, error) {
	var patch config.AgentPreferencePatch
	if err := applyStringField("provider", w.Provider, validateProviderValue, &patch.Provider); err != nil {
		return config.AgentPreferencePatch{}, err
	}
	if err := applyStringField("model", w.Model, validateModelValue, &patch.Model); err != nil {
		return config.AgentPreferencePatch{}, err
	}
	if w.MaxTurns.Present {
		if w.MaxTurns.Null {
			patch.MaxTurns.Clear = true
		} else {
			if w.MaxTurns.Value < 1 || w.MaxTurns.Value > maxPreferenceTurns {
				return config.AgentPreferencePatch{}, fmt.Errorf("%w: max_turns must be between 1 and %d", config.ErrInvalidAgentPreference, maxPreferenceTurns)
			}
			patch.MaxTurns = config.AgentPreferenceField[int]{Set: true, Value: w.MaxTurns.Value}
		}
	}
	if w.Search.Present {
		if w.Search.Null {
			patch.Search.Clear = true
		} else {
			patch.Search = config.AgentPreferenceField[bool]{Set: true, Value: w.Search.Value}
		}
	}
	if err := applyListField("tools_enabled", w.ToolsEnabled, false, validateToolEntry, &patch.ToolsEnabled); err != nil {
		return config.AgentPreferencePatch{}, err
	}
	if err := applyListField("tools_disabled", w.ToolsDisabled, false, validateToolEntry, &patch.ToolsDisabled); err != nil {
		return config.AgentPreferencePatch{}, err
	}
	if patch.ToolsEnabled.Set && patch.ToolsDisabled.Set {
		return config.AgentPreferencePatch{}, fmt.Errorf("%w: cannot specify both tools_enabled and tools_disabled", config.ErrInvalidAgentPreference)
	}
	if err := applyListField("mcp", w.MCP, true, validateMCPEntry, &patch.MCP); err != nil {
		return config.AgentPreferencePatch{}, err
	}
	if err := applyListField("spawn_allowed_agents", w.SpawnAllowedAgents, false, validateSpawnAgentEntry, &patch.SpawnAllowedAgents); err != nil {
		return config.AgentPreferencePatch{}, err
	}
	return patch, nil
}

func applyStringField(name string, in patchField[string], validate func(string) error, out *config.AgentPreferenceField[string]) error {
	if !in.Present {
		return nil
	}
	if in.Null {
		out.Clear = true
		return nil
	}
	if err := validate(in.Value); err != nil {
		return fmt.Errorf("%w: %s: %s", config.ErrInvalidAgentPreference, name, err.Error())
	}
	*out = config.AgentPreferenceField[string]{Set: true, Value: in.Value}
	return nil
}

func applyListField(name string, in patchStringList, allowEmpty bool, validate func(string) error, out *config.AgentPreferenceField[[]string]) error {
	if !in.Present {
		return nil
	}
	if in.Null {
		out.Clear = true
		return nil
	}
	if !allowEmpty && len(in.Value) == 0 {
		return fmt.Errorf("%w: %s must not be empty; use null to clear", config.ErrInvalidAgentPreference, name)
	}
	if len(in.Value) > maxPreferenceListItems {
		return fmt.Errorf("%w: %s has too many entries (max %d)", config.ErrInvalidAgentPreference, name, maxPreferenceListItems)
	}
	seen := make(map[string]bool, len(in.Value))
	for _, entry := range in.Value {
		if err := validate(entry); err != nil {
			return fmt.Errorf("%w: %s: %s", config.ErrInvalidAgentPreference, name, err.Error())
		}
		if seen[entry] {
			return fmt.Errorf("%w: %s contains duplicate entry %q", config.ErrInvalidAgentPreference, name, entry)
		}
		seen[entry] = true
	}
	*out = config.AgentPreferenceField[[]string]{Set: true, Value: append([]string{}, in.Value...)}
	return nil
}

func validateProviderValue(v string) error {
	if v == "" || len(v) > maxPreferenceStringBytes || !utf8.ValidString(v) {
		return errors.New("must be a non-empty provider name")
	}
	for i, r := range v {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || (i > 0 && (r == '-' || r == '.'))
		if !valid {
			return errors.New("contains invalid characters")
		}
	}
	return nil
}

func validateModelValue(v string) error {
	if v == "" || len(v) > maxPreferenceModelBytes || !utf8.ValidString(v) {
		return errors.New("must be a non-empty model name")
	}
	for _, r := range v {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return errors.New("must not contain whitespace or control characters")
		}
	}
	return nil
}

func validateToolEntry(v string) error {
	if !tools.ValidToolName(v) {
		return fmt.Errorf("unknown tool %q", v)
	}
	return nil
}

func validateMCPEntry(v string) error {
	if v == "" || len(v) > maxPreferenceStringBytes || !utf8.ValidString(v) || strings.TrimSpace(v) != v {
		return errors.New("entries must be non-empty server names without surrounding whitespace")
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return errors.New("entries must not contain control characters")
		}
	}
	return nil
}

func validateSpawnAgentEntry(v string) error {
	if len(v) > maxPreferenceStringBytes || strings.TrimSpace(v) != v || !agents.IsSafeLookupName(v) {
		return fmt.Errorf("invalid agent name %q", v)
	}
	return nil
}

func writePreferencesError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, agents.ErrInvalidAgentFile), errors.Is(err, config.ErrInvalidAgentPreference):
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, agents.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found", "agent not found")
	case errors.Is(err, agents.ErrAgentFilesReadOnly):
		// Read-only is a conflict with the agent's source, not an auth failure:
		// the Web client treats 403 as a request to sign in again.
		wire.WriteOpenAIError(w, http.StatusConflict, "read_only", "only built-in agent preferences can be updated")
	case errors.Is(err, config.ErrAgentPreferenceConflict):
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict", "agent preferences changed; reload before retrying")
	case errors.Is(err, config.ErrUnsupportedAgentPreferenceYAML):
		wire.WriteOpenAIError(w, http.StatusConflict, "unsupported_config", err.Error())
	default:
		// Config parse or filesystem errors can include paths or secrets; never echo them.
		wire.WriteOpenAIError(w, http.StatusInternalServerError, "internal_error", "agent preferences operation failed")
	}
}
