package agents

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/term-llm/term-llm/internal/filebundle"
)

// AgentFileEdit supplies complete new file contents. A nil edit deletes a
// file; a nil Executable preserves the existing execute bits, if any.
type AgentFileEdit = filebundle.Edit

// AgentFilesSaved identifies the actual agent lookup key and changed revisions.
type AgentFilesSaved struct {
	Name       string             `json:"name"`
	Revisions  map[string]*string `json:"revisions"`
	PromptOnly bool               `json:"-"` // Host lifecycle hint, not part of the file API.
}

// CreateAgentFiles creates a native user agent without touching any existing
// user directory. As in the CLI, the user copy can shadow a builtin or an
// agent on a configured search path.
func (r *Registry) CreateAgentFiles(name string, files map[string]*AgentFileEdit) (AgentFilesSaved, error) {
	if !IsLookupName(name) || filebundle.ValidatePath(name) != nil {
		return AgentFilesSaved{}, fmt.Errorf("%w: invalid new agent lookup name %q", ErrInvalidAgentFile, name)
	}
	if err := filebundle.ValidateEdits(files, "agent.yaml", true); err != nil {
		return AgentFilesSaved{}, err
	}
	if _, err := validateAgentDefinition(name, files["agent.yaml"].Data); err != nil {
		return AgentFilesSaved{}, err
	}

	agentFilesMu.Lock()
	defer agentFilesMu.Unlock()
	for _, sp := range r.searchPaths {
		if sp.source == SourceUser {
			canonical, revisions, err := filebundle.Create(sp.path, name, files, "agent.yaml", IsSafeLookupName)
			return agentFilesSaved(canonical, revisions, err)
		}
	}
	return AgentFilesSaved{}, errors.New("user agent collection is unavailable")
}

// UpdateAgentFiles applies sparse changes after checking every supplied
// condition and validating the resulting native definition.
func (r *Registry) UpdateAgentFiles(name string, files map[string]*AgentFileEdit, ifMatch map[string]*string) (AgentFilesSaved, error) {
	if err := filebundle.ValidateEdits(files, "agent.yaml", false); err != nil {
		return AgentFilesSaved{}, err
	}
	for file := range ifMatch {
		if err := filebundle.ValidatePath(file); err != nil {
			return AgentFilesSaved{}, err
		}
	}

	agentFilesMu.Lock()
	defer agentFilesMu.Unlock()
	scope, err := r.openAgentFiles(name, true)
	if err != nil {
		return AgentFilesSaved{}, err
	}
	defer scope.Close()
	if scope.source != SourceUser {
		return AgentFilesSaved{}, fmt.Errorf("%w: %q is not a user agent", ErrAgentFilesReadOnly, name)
	}
	var definition *Agent
	revisions, err := scope.Update(files, ifMatch, "agent.yaml", func(data []byte) error {
		var validateErr error
		definition, validateErr = validateAgentDefinition(scope.name, data)
		return validateErr
	})
	saved, err := agentFilesSaved(scope.name, revisions, err)
	if err == nil {
		saved.PromptOnly = scope.promptOnlyEdit(files, definition.Include)
	}
	return saved, err
}

// The caller holds agentFilesMu for the entire save. Invalidate cached lookups
// in *all* registries, including already running parent chats.
func agentFilesSaved(name string, revisions map[string]*string, err error) (AgentFilesSaved, error) {
	if err != nil {
		return AgentFilesSaved{}, err
	}
	agentFilesGeneration++
	return AgentFilesSaved{Name: name, Revisions: revisions}, nil
}

func validateAgentDefinition(name string, data []byte) (*Agent, error) {
	agent, err := decodeAgentYAML(name, data)
	if err != nil {
		return nil, fmt.Errorf("%w: parse agent.yaml: %w", ErrInvalidAgentFile, err)
	}
	if err := agent.Validate(); err != nil {
		return nil, fmt.Errorf("%w: validate agent.yaml: %w", ErrInvalidAgentFile, err)
	}
	return &agent, nil
}

// Check against the just-saved tree under the same lock as the edit. Only
// follow local prompt documents through the existing confined file bundle;
// a script, definition, or unknown asset may require a new runtime even when
// the list of enabled tools is unchanged.
func (scope agentFileScope) promptOnlyEdit(files map[string]*AgentFileEdit, includes []string) bool {
	pending := make(map[string]bool)
	for name, edit := range files {
		if (edit != nil && edit.Executable != nil) || (path.Ext(name) != ".md" && path.Ext(name) != ".txt") {
			return false
		}
		if name != "system.md" {
			pending[name] = true
		}
	}
	// LoadFromDir appends these files before expanding inline includes.
	for _, name := range includes {
		delete(pending, path.Clean(name))
	}
	seen := make(map[string]bool)
	budget := int64(filebundle.MaxFileBytes)
	var visit func(string, int)
	visit = func(name string, depth int) {
		if len(pending) == 0 || seen[name] || depth >= DefaultIncludeMaxDepth || budget <= 0 {
			return
		}
		seen[name] = true
		file, err := scope.ReadLimit(name, budget)
		if err != nil {
			return
		}
		budget -= int64(len(file.Data))
		for _, match := range fileIncludePattern.FindAllSubmatch(file.Data, -1) {
			target := strings.TrimSpace(string(match[1]))
			if target == "" || path.IsAbs(target) {
				continue
			}
			rel := path.Join(path.Dir(name), target)
			if filebundle.ValidatePath(rel) != nil {
				continue
			}
			delete(pending, rel)
			visit(rel, depth+1)
		}
	}
	visit("system.md", 0)
	return len(pending) == 0
}
