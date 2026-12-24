package agents

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/term-llm/term-llm/internal/filebundle"
)

var (
	ErrInvalidAgentFile   = filebundle.ErrInvalid
	ErrAgentFileConflict  = filebundle.ErrConflict
	ErrAgentFilesReadOnly = filebundle.ErrReadOnly
	// Registry instances can address the same on-disk files. A shared lock
	// also covers lookup aliases on case-insensitive filesystems. Readers do
	// not observe intermediate states of API saves; CLI processes are separate.
	agentFilesMu sync.RWMutex
)

// AgentFileEntry describes one immediate child of a native agent directory.
type AgentFileEntry = filebundle.Entry

// AgentFile contains raw bytes and a revision for optimistic concurrency.
type AgentFile = filebundle.File

// ListAgentFiles returns one level of raw source entries in name order. Links
// and other special entries are not part of the editable file tree.
func (r *Registry) ListAgentFiles(name, dir string) ([]AgentFileEntry, error) {
	agentFilesMu.RLock()
	defer agentFilesMu.RUnlock()
	scope, err := r.openAgentFiles(name, false)
	if err != nil {
		return nil, err
	}
	defer scope.Close()
	return scope.List(dir)
}

// ReadAgentFile reads original source, without preferences, prompt expansion,
// or extraction of builtin resources to a writable cache.
func (r *Registry) ReadAgentFile(name, file string) (AgentFile, error) {
	if err := filebundle.ValidatePath(file); err != nil {
		return AgentFile{}, err
	}
	agentFilesMu.RLock()
	defer agentFilesMu.RUnlock()
	scope, err := r.openAgentFiles(name, false)
	if err != nil {
		return AgentFile{}, err
	}
	defer scope.Close()
	return scope.Read(file)
}

// WithAgentSource holds the agent file read lock while fn acts on the
// resolved source. An API create cannot shadow a built-in between a source
// check and a preference write. fn must not call agent file operations.
func (r *Registry) WithAgentSource(name string, fn func(AgentSource) error) error {
	agentFilesMu.RLock()
	defer agentFilesMu.RUnlock()
	scope, err := r.openAgentFiles(name, false)
	if err != nil {
		return err
	}
	defer scope.Close()
	return fn(scope.source)
}

type agentFileScope struct {
	*filebundle.Bundle
	name   string // canonical on-disk lookup key for writes
	source AgentSource
}

func (r *Registry) openAgentFiles(name string, forWrite bool) (agentFileScope, error) {
	if !IsSafeLookupName(name) || !filepath.IsLocal(name) {
		return agentFileScope{}, fmt.Errorf("%w: invalid agent lookup name %q", ErrInvalidAgentFile, name)
	}
	// These registry inputs are immutable. Do not use Get: its cached,
	// parsed, preference-merged result can't represent files in a broken
	// definition being repaired or tell us their current raw contents.
	for _, sp := range r.searchPaths {
		scope, err := openDiskAgentFiles(sp, name, forWrite)
		if !errors.Is(err, fs.ErrNotExist) {
			return scope, err
		}
	}
	if r.useBuiltin {
		dir := "builtin/" + name
		if _, err := fs.Stat(builtinFS, dir+"/agent.yaml"); err == nil {
			embedded, err := fs.Sub(builtinFS, dir)
			return agentFileScope{Bundle: filebundle.FromFS(embedded), source: SourceBuiltin}, err
		}
	}
	return agentFileScope{}, fmt.Errorf("%w: %q", ErrNotFound, name)
}

func openDiskAgentFiles(sp searchPath, name string, forWrite bool) (agentFileScope, error) {
	base, err := os.OpenRoot(sp.path)
	if err != nil {
		return agentFileScope{}, filebundle.IOError("open agent collection", "", err)
	}
	defer base.Close()
	bundle, err := filebundle.Open(base, name)
	if err != nil {
		return agentFileScope{}, err
	}
	scope := agentFileScope{Bundle: bundle, source: sp.source}
	if _, err := scope.RegularInfo("agent.yaml"); err != nil {
		scope.Close()
		return agentFileScope{}, err
	}
	if forWrite && sp.source == SourceUser {
		// Existing legacy names need only be safe, not match the new-name grammar.
		scope.name, err = filebundle.EntryName(base, bundle.Root(), name, IsSafeLookupName)
		if err != nil {
			scope.Close()
			return agentFileScope{}, err
		}
	}
	return scope, nil
}
