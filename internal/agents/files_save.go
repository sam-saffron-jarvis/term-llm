package agents

import (
	"errors"
	"fmt"

	"github.com/term-llm/term-llm/internal/filebundle"
)

// AgentFileEdit supplies complete new file contents. A nil edit deletes a
// file; a nil Executable preserves the existing execute bits, if any.
type AgentFileEdit = filebundle.Edit

// AgentFilesSaved identifies the actual agent lookup key and changed revisions.
type AgentFilesSaved struct {
	Name      string             `json:"name"`
	Revisions map[string]*string `json:"revisions"`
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
	if err := validateAgentDefinition(name, files["agent.yaml"].Data); err != nil {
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
	revisions, err := scope.Update(files, ifMatch, "agent.yaml", func(data []byte) error {
		return validateAgentDefinition(scope.name, data)
	})
	return agentFilesSaved(scope.name, revisions, err)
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

func validateAgentDefinition(name string, data []byte) error {
	agent, err := decodeAgentYAML(name, data)
	if err != nil {
		return fmt.Errorf("%w: parse agent.yaml: %w", ErrInvalidAgentFile, err)
	}
	if err := agent.Validate(); err != nil {
		return fmt.Errorf("%w: validate agent.yaml: %w", ErrInvalidAgentFile, err)
	}
	return nil
}
