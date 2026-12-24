package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	// ErrAgentPreferenceConflict reports a stale revision precondition on update.
	ErrAgentPreferenceConflict = errors.New("agent preferences changed; reload before retrying")
	// ErrInvalidAgentPreference reports an invalid agent preference patch or value.
	ErrInvalidAgentPreference = errors.New("invalid agent preference")
	// ErrUnsupportedAgentPreferenceYAML reports YAML anchors, aliases, or merges
	// along the edited agent preference path that cannot be mutated safely.
	ErrUnsupportedAgentPreferenceYAML = errors.New("agent preferences cannot be safely edited when YAML anchors, aliases, or merge keys are used")
)

// AgentPreferenceValues is the owner-API view of one agent's preference
// overrides. Policy-sensitive keys (allowed_models, shell_allow, shell_auto_run)
// and unrelated config are deliberately excluded.
type AgentPreferenceValues struct {
	Provider           *string   `json:"provider,omitzero"`
	Model              *string   `json:"model,omitzero"`
	MaxTurns           *int      `json:"max_turns,omitzero"`
	Search             *bool     `json:"search,omitzero"`
	ToolsEnabled       *[]string `json:"tools_enabled,omitzero"`
	ToolsDisabled      *[]string `json:"tools_disabled,omitzero"`
	MCP                *[]string `json:"mcp,omitzero"`
	SpawnAllowedAgents *[]string `json:"spawn_allowed_agents,omitzero"`
}

// AgentPreferencesSnapshot is the read/update payload for one agent's preferences.
type AgentPreferencesSnapshot struct {
	Values   AgentPreferenceValues `json:"values"`
	Revision string                `json:"revision"`
}

// AgentPreferenceField models one patch key: omitted, cleared (null), or set.
type AgentPreferenceField[T any] struct {
	Set   bool
	Clear bool
	Value T
}

// AgentPreferencePatch describes a sparse update to one agent's exposed preferences.
type AgentPreferencePatch struct {
	Provider           AgentPreferenceField[string]
	Model              AgentPreferenceField[string]
	MaxTurns           AgentPreferenceField[int]
	Search             AgentPreferenceField[bool]
	ToolsEnabled       AgentPreferenceField[[]string]
	ToolsDisabled      AgentPreferenceField[[]string]
	MCP                AgentPreferenceField[[]string]
	SpawnAllowedAgents AgentPreferenceField[[]string]
}

// AgentPreferenceUpdateResult carries the API snapshot and whether config changed.
type AgentPreferenceUpdateResult struct {
	Snapshot AgentPreferencesSnapshot
	Changed  bool
}

// ReadAgentPreferences reads one agent's exposed preferences from the active
// config file without resolving credentials or creating a missing config file.
func ReadAgentPreferences(agentName string) (AgentPreferencesSnapshot, error) {
	configEditMu.RLock()
	defer configEditMu.RUnlock()

	doc, _, err := readActiveConfigDocument()
	if err != nil {
		return AgentPreferencesSnapshot{}, err
	}
	prefNode, err := lookupAgentPreferenceMapping(doc.Content[0], agentName, false)
	if err != nil {
		return AgentPreferencesSnapshot{}, err
	}
	values, err := decodeAgentPreferenceNode(prefNode)
	if err != nil {
		return AgentPreferencesSnapshot{}, err
	}
	return AgentPreferencesSnapshot{
		Values:   values,
		Revision: agentPreferenceRevision(values),
	}, nil
}

// UpdateAgentPreferences atomically applies a validated sparse patch for one
// agent under an optimistic-concurrency revision check. Unrelated config,
// comments, other agents, and non-exposed preference keys are preserved.
func UpdateAgentPreferences(agentName string, patch AgentPreferencePatch, ifMatch string) (AgentPreferenceUpdateResult, error) {
	if strings.TrimSpace(ifMatch) == "" {
		return AgentPreferenceUpdateResult{}, fmt.Errorf("%w: if_match revision is required", ErrInvalidAgentPreference)
	}

	configEditMu.Lock()
	defer configEditMu.Unlock()

	doc, activePath, err := readActiveConfigDocument()
	if err != nil {
		return AgentPreferenceUpdateResult{}, err
	}
	root := doc.Content[0]
	prefNode, err := lookupAgentPreferenceMapping(root, agentName, true)
	if err != nil {
		return AgentPreferenceUpdateResult{}, err
	}
	currentValues, err := decodeAgentPreferenceNode(prefNode)
	if err != nil {
		return AgentPreferenceUpdateResult{}, err
	}
	currentRevision := agentPreferenceRevision(currentValues)
	if ifMatch != currentRevision {
		return AgentPreferenceUpdateResult{}, ErrAgentPreferenceConflict
	}

	nextValues := applyPreferencePatchToValues(currentValues, patch)
	if nextValues.ToolsEnabled != nil && nextValues.ToolsDisabled != nil {
		return AgentPreferenceUpdateResult{}, fmt.Errorf("%w: cannot specify both tools_enabled and tools_disabled", ErrInvalidAgentPreference)
	}

	changed, err := applyPreferencePatchToYAML(root, agentName, patch)
	if err != nil {
		return AgentPreferenceUpdateResult{}, err
	}
	if changed {
		targetPath := activePath
		if targetPath == "" {
			targetPath, err = GetConfigPath()
			if err != nil {
				return AgentPreferenceUpdateResult{}, err
			}
		}
		if err := writeConfigDocument(targetPath, doc); err != nil {
			return AgentPreferenceUpdateResult{}, err
		}
	}

	updatedNode, err := lookupAgentPreferenceMapping(root, agentName, false)
	if err != nil {
		return AgentPreferenceUpdateResult{}, err
	}
	updatedValues, err := decodeAgentPreferenceNode(updatedNode)
	if err != nil {
		return AgentPreferenceUpdateResult{}, err
	}
	return AgentPreferenceUpdateResult{
		Snapshot: AgentPreferencesSnapshot{
			Values:   updatedValues,
			Revision: agentPreferenceRevision(updatedValues),
		},
		Changed: changed,
	}, nil
}

func readActiveConfigDocument() (*yaml.Node, string, error) {
	path, err := FindConfigFile()
	if err != nil {
		return nil, "", err
	}
	if path == "" {
		return &yaml.Node{
			Kind:    yaml.DocumentNode,
			Content: []*yaml.Node{{Kind: yaml.MappingNode}},
		}, "", nil
	}
	doc, err := readConfigDocument(path)
	if err != nil {
		return nil, "", err
	}
	return doc, path, nil
}

func lookupAgentPreferenceMapping(root *yaml.Node, agentName string, forWrite bool) (*yaml.Node, error) {
	if err := guardMappingNode(root, forWrite); err != nil {
		return nil, err
	}
	agentsNode, err := lookupOptionalMapping(root, "agents", forWrite)
	if err != nil || agentsNode == nil {
		return nil, err
	}
	prefsNode, err := lookupOptionalMapping(agentsNode, "preferences", forWrite)
	if err != nil || prefsNode == nil {
		return nil, err
	}
	prefNode, err := lookupOptionalMapping(prefsNode, agentName, forWrite)
	if err != nil || prefNode == nil {
		return nil, err
	}
	if forWrite {
		if err := guardSubtreeNoAnchorsOrAliases(prefNode); err != nil {
			return nil, err
		}
	}
	return prefNode, nil
}

func lookupOptionalMapping(mapping *yaml.Node, key string, forWrite bool) (*yaml.Node, error) {
	if mapping == nil {
		return nil, nil
	}
	match := -1
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if strings.EqualFold(mapping.Content[i].Value, key) {
			if match >= 0 {
				return nil, fmt.Errorf("duplicate case-variant config key %q", key)
			}
			match = i + 1
		}
	}
	if match < 0 {
		return nil, nil
	}
	val := mapping.Content[match]
	if val.Kind == yaml.AliasNode {
		return nil, ErrUnsupportedAgentPreferenceYAML
	}
	if forWrite && (val.Anchor != "" || mapping.Content[match-1].Anchor != "") {
		return nil, ErrUnsupportedAgentPreferenceYAML
	}
	if isNullYAMLNode(val) {
		return nil, nil
	}
	if val.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config key %q must be a mapping", key)
	}
	if err := guardMappingNode(val, forWrite); err != nil {
		return nil, err
	}
	return val, nil
}

func guardMappingNode(mapping *yaml.Node, forWrite bool) error {
	if mapping == nil {
		return nil
	}
	if mapping.Kind == yaml.AliasNode {
		return ErrUnsupportedAgentPreferenceYAML
	}
	if forWrite && mapping.Anchor != "" {
		return ErrUnsupportedAgentPreferenceYAML
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		keyNode := mapping.Content[i]
		if keyNode.Tag == "!!merge" || keyNode.Value == "<<" {
			return ErrUnsupportedAgentPreferenceYAML
		}
	}
	return nil
}

func guardSubtreeNoAnchorsOrAliases(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.AliasNode || node.Anchor != "" || node.Tag == "!!merge" {
		return ErrUnsupportedAgentPreferenceYAML
	}
	for _, child := range node.Content {
		if err := guardSubtreeNoAnchorsOrAliases(child); err != nil {
			return err
		}
	}
	return nil
}

func isNullYAMLNode(n *yaml.Node) bool {
	return n == nil || (n.Kind == yaml.ScalarNode && n.Tag == "!!null")
}

func decodeAgentPreferenceNode(node *yaml.Node) (AgentPreferenceValues, error) {
	var values AgentPreferenceValues
	if node == nil || len(node.Content) == 0 {
		return values, nil
	}
	seen := make(map[string]bool, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := strings.ToLower(node.Content[i].Value)
		if seen[key] {
			return AgentPreferenceValues{}, fmt.Errorf("duplicate case-variant agent preference key %q", key)
		}
		seen[key] = true
		val := node.Content[i+1]
		if val.Kind == yaml.AliasNode {
			return AgentPreferenceValues{}, ErrUnsupportedAgentPreferenceYAML
		}
		if isNullYAMLNode(val) {
			continue
		}
		if err := decodeAgentPreferenceField(key, val, &values); err != nil {
			return AgentPreferenceValues{}, err
		}
	}
	return values, nil
}

func decodeAgentPreferenceField(key string, val *yaml.Node, values *AgentPreferenceValues) error {
	switch key {
	case "provider":
		var s string
		if err := val.Decode(&s); err != nil {
			return fmt.Errorf("decode preference %s: %w", key, err)
		}
		if s != "" {
			values.Provider = &s
		}
	case "model":
		var s string
		if err := val.Decode(&s); err != nil {
			return fmt.Errorf("decode preference %s: %w", key, err)
		}
		if s != "" {
			values.Model = &s
		}
	case "max_turns":
		var n int
		if err := val.Decode(&n); err != nil {
			return fmt.Errorf("decode preference %s: %w", key, err)
		}
		values.MaxTurns = &n
	case "search":
		var b bool
		if err := val.Decode(&b); err != nil {
			return fmt.Errorf("decode preference %s: %w", key, err)
		}
		values.Search = &b
	case "tools_enabled":
		var list []string
		if err := val.Decode(&list); err != nil {
			return fmt.Errorf("decode preference %s: %w", key, err)
		}
		if len(list) > 0 {
			v := append([]string(nil), list...)
			values.ToolsEnabled = &v
		}
	case "tools_disabled":
		var list []string
		if err := val.Decode(&list); err != nil {
			return fmt.Errorf("decode preference %s: %w", key, err)
		}
		if len(list) > 0 {
			v := append([]string(nil), list...)
			values.ToolsDisabled = &v
		}
	case "mcp":
		var list []string
		if err := val.Decode(&list); err != nil {
			return fmt.Errorf("decode preference %s: %w", key, err)
		}
		v := nonNilSlice(list)
		values.MCP = &v
	case "spawn_allowed_agents":
		var list []string
		if err := val.Decode(&list); err != nil {
			return fmt.Errorf("decode preference %s: %w", key, err)
		}
		if len(list) > 0 {
			v := append([]string(nil), list...)
			values.SpawnAllowedAgents = &v
		}
	}
	return nil
}

// ApplyAgentPreferencePatch merges only the explicitly patched fields into an
// existing in-memory AgentPreference, preserving non-exposed policy fields
// (allowed_models, shell_allow, shell_auto_run, spawn_max_*) untouched.
func ApplyAgentPreferencePatch(cur AgentPreference, patch AgentPreferencePatch) (AgentPreference, bool) {
	next := cur
	if patch.Provider.Clear {
		next.Provider = ""
	} else if patch.Provider.Set {
		next.Provider = patch.Provider.Value
	}
	if patch.Model.Clear {
		next.Model = ""
	} else if patch.Model.Set {
		next.Model = patch.Model.Value
	}
	if patch.MaxTurns.Clear {
		next.MaxTurns = nil
	} else if patch.MaxTurns.Set {
		v := patch.MaxTurns.Value
		next.MaxTurns = &v
	}
	if patch.Search.Clear {
		next.Search = nil
	} else if patch.Search.Set {
		v := patch.Search.Value
		next.Search = &v
	}
	if patch.ToolsEnabled.Clear {
		next.ToolsEnabled = nil
	} else if patch.ToolsEnabled.Set {
		next.ToolsEnabled = append([]string(nil), patch.ToolsEnabled.Value...)
	}
	if patch.ToolsDisabled.Clear {
		next.ToolsDisabled = nil
	} else if patch.ToolsDisabled.Set {
		next.ToolsDisabled = append([]string(nil), patch.ToolsDisabled.Value...)
	}
	if patch.MCP.Clear {
		next.MCP = nil
	} else if patch.MCP.Set {
		v := nonNilSlice(append([]string{}, patch.MCP.Value...))
		next.MCP = &v
	}
	if patch.SpawnAllowedAgents.Clear {
		next.SpawnAllowedAgents = nil
	} else if patch.SpawnAllowedAgents.Set {
		next.SpawnAllowedAgents = append([]string(nil), patch.SpawnAllowedAgents.Value...)
	}
	return next, !agentPreferenceEmpty(next)
}

func agentPreferenceEmpty(p AgentPreference) bool {
	return p.Provider == "" &&
		p.Model == "" &&
		len(p.ToolsEnabled) == 0 &&
		len(p.ToolsDisabled) == 0 &&
		p.MCP == nil &&
		len(p.ShellAllow) == 0 &&
		p.ShellAutoRun == nil &&
		p.SpawnMaxParallel == nil &&
		p.SpawnMaxDepth == nil &&
		p.SpawnTimeout == nil &&
		len(p.SpawnAllowedAgents) == 0 &&
		len(p.AllowedModels) == 0 &&
		p.MaxTurns == nil &&
		p.Search == nil
}

func applyPreferencePatchToValues(cur AgentPreferenceValues, patch AgentPreferencePatch) AgentPreferenceValues {
	next := cur
	applyScalarPatch(&next.Provider, patch.Provider)
	applyScalarPatch(&next.Model, patch.Model)
	applyScalarPatch(&next.MaxTurns, patch.MaxTurns)
	applyScalarPatch(&next.Search, patch.Search)
	applySlicePatch(&next.ToolsEnabled, patch.ToolsEnabled)
	applySlicePatch(&next.ToolsDisabled, patch.ToolsDisabled)
	applySlicePatch(&next.MCP, patch.MCP)
	applySlicePatch(&next.SpawnAllowedAgents, patch.SpawnAllowedAgents)
	return next
}

func applyScalarPatch[T any](dst **T, field AgentPreferenceField[T]) {
	if field.Clear {
		*dst = nil
	} else if field.Set {
		v := field.Value
		*dst = &v
	}
}

func applySlicePatch(dst **[]string, field AgentPreferenceField[[]string]) {
	if field.Clear {
		*dst = nil
	} else if field.Set {
		v := append([]string{}, field.Value...)
		*dst = &v
	}
}

type preferenceEditOp struct {
	key   string
	set   bool
	clear bool
	value any
}

func preferencePatchOps(patch AgentPreferencePatch) []preferenceEditOp {
	return []preferenceEditOp{
		{key: "provider", set: patch.Provider.Set, clear: patch.Provider.Clear, value: patch.Provider.Value},
		{key: "model", set: patch.Model.Set, clear: patch.Model.Clear, value: patch.Model.Value},
		{key: "max_turns", set: patch.MaxTurns.Set, clear: patch.MaxTurns.Clear, value: patch.MaxTurns.Value},
		{key: "search", set: patch.Search.Set, clear: patch.Search.Clear, value: patch.Search.Value},
		{key: "tools_enabled", set: patch.ToolsEnabled.Set, clear: patch.ToolsEnabled.Clear, value: append([]string{}, patch.ToolsEnabled.Value...)},
		{key: "tools_disabled", set: patch.ToolsDisabled.Set, clear: patch.ToolsDisabled.Clear, value: append([]string{}, patch.ToolsDisabled.Value...)},
		{key: "mcp", set: patch.MCP.Set, clear: patch.MCP.Clear, value: nonNilSlice(append([]string{}, patch.MCP.Value...))},
		{key: "spawn_allowed_agents", set: patch.SpawnAllowedAgents.Set, clear: patch.SpawnAllowedAgents.Clear, value: append([]string{}, patch.SpawnAllowedAgents.Value...)},
	}
}

func applyPreferencePatchToYAML(root *yaml.Node, agentName string, patch AgentPreferencePatch) (bool, error) {
	ops := preferencePatchOps(patch)
	hasSet := false
	for _, op := range ops {
		if op.set {
			hasSet = true
			break
		}
	}

	var prefNode *yaml.Node
	if hasSet {
		prefNode = childMapping(childMapping(childMapping(root, "agents"), "preferences"), agentName)
	} else {
		agentsNode := lookupMapping(root, "agents")
		if agentsNode == nil {
			return false, nil
		}
		prefsNode := lookupMapping(agentsNode, "preferences")
		if prefsNode == nil {
			return false, nil
		}
		prefNode = lookupMapping(prefsNode, agentName)
		if prefNode == nil {
			return false, nil
		}
	}

	changed := false
	for _, op := range ops {
		if op.clear {
			if deleteMappingKey(prefNode, op.key) {
				changed = true
			}
			continue
		}
		if !op.set {
			continue
		}
		if yamlMappingValueEquals(prefNode, op.key, op.value) {
			continue
		}
		if err := setConfigValue(prefNode, op.key, op.value); err != nil {
			return false, err
		}
		changed = true
	}

	if changed {
		pruneEmptyAgentPreferences(root, agentName)
	}
	return changed, nil
}

func yamlMappingValueEquals(mapping *yaml.Node, key string, want any) bool {
	idx := mappingValueIndex(mapping, key)
	if idx < 0 {
		return false
	}
	node := mapping.Content[idx]
	if isNullYAMLNode(node) {
		return false
	}
	switch v := want.(type) {
	case string:
		var got string
		return node.Kind == yaml.ScalarNode && node.Decode(&got) == nil && got == v
	case int:
		var got int
		return node.Kind == yaml.ScalarNode && node.Decode(&got) == nil && got == v
	case bool:
		var got bool
		return node.Kind == yaml.ScalarNode && node.Decode(&got) == nil && got == v
	case []string:
		var got []string
		if node.Kind != yaml.SequenceNode || node.Decode(&got) != nil {
			return false
		}
		return reflect.DeepEqual(nonNilSlice(got), nonNilSlice(v))
	default:
		return false
	}
}

func pruneEmptyAgentPreferences(root *yaml.Node, agentName string) {
	agentsNode := lookupMapping(root, "agents")
	if agentsNode == nil {
		return
	}
	prefsNode := lookupMapping(agentsNode, "preferences")
	if prefsNode == nil {
		return
	}
	if i := mappingValueIndex(prefsNode, agentName); i >= 0 && prefsNode.Content[i].Kind == yaml.MappingNode && len(prefsNode.Content[i].Content) == 0 {
		deleteMappingKey(prefsNode, agentName)
	}
	if len(prefsNode.Content) == 0 {
		deleteMappingKey(agentsNode, "preferences")
	}
}

func agentPreferenceRevision(values AgentPreferenceValues) string {
	raw, _ := json.Marshal(values)
	sum := sha256.Sum256(append([]byte("agent-preferences-v1:"), raw...))
	return hex.EncodeToString(sum[:])
}
