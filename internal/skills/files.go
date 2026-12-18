package skills

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/term-llm/term-llm/internal/filebundle"
)

var (
	// API saves exclude each other and discovery readers in this process (lock
	// order: skillFilesMu, then Registry.mu); CLI processes are separate. Only
	// these saves advance the generation, which discards parsed skills cached
	// by every registry, including running chats.
	skillFilesMu         sync.RWMutex
	skillFilesGeneration atomic.Uint64
)

const skillManifestName = "SKILL.md"

// SkillFiles is a recursive bundle listing with a revision of the whole tree.
type SkillFiles struct {
	Revision string             `json:"revision"`
	Files    []filebundle.Entry `json:"files"`
}

// SkillFilesSaved identifies the directory and changed file revisions.
type SkillFilesSaved struct {
	Name      string             `json:"name"`
	Revisions map[string]*string `json:"revisions"`
}

func (r *Registry) syncFilesGenerationLocked() {
	if generation := skillFilesGeneration.Load(); r.cacheGeneration != generation {
		r.cache = make(map[string]*Skill)
		r.listCache = nil
		r.listCacheFingerprint = ""
		r.cacheGeneration = generation
	}
}

// isRemovedSkill reports a skill removed through the files API whose
// deletion is pending or failed.
func isRemovedSkill(dir string) bool { return strings.HasPrefix(dir, filebundle.RemovePrefix) }

// isSkillLookupName accepts any existing, non-hidden directory entry so a
// malformed skill can be repaired. New names must pass ValidateName.
func isSkillLookupName(name string) bool {
	return filebundle.ValidatePath(name) == nil && !strings.ContainsAny(name, "/") && !strings.HasPrefix(name, ".")
}

type skillScope struct {
	*filebundle.Bundle
	collection *os.Root // open only for writes
	name       string   // canonical directory entry for writes
	manifest   string
}

func (s *skillScope) Close() {
	s.Bundle.Close()
	if s.collection != nil {
		s.collection.Close()
	}
}

// paths snapshots the search paths, which Reload replaces.
func (r *Registry) paths() []searchPath {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.searchPaths)
}

// openSkillFiles resolves a directory name like Get's first pass: the first
// search path with a manifest wins. Only the term-llm user root is writable.
func (r *Registry) openSkillFiles(name string, forWrite bool) (*skillScope, error) {
	if !isSkillLookupName(name) {
		return nil, fmt.Errorf("%w: invalid skill name %q", filebundle.ErrInvalid, name)
	}
	for _, sp := range r.paths() {
		scope, err := openDiskSkillFiles(sp, name, forWrite)
		if !errors.Is(err, fs.ErrNotExist) {
			return scope, err
		}
	}
	return nil, fmt.Errorf("skill %q: %w", name, fs.ErrNotExist)
}

// openDiskSkillFiles opens a directory discovery would load. A manifest that
// discovery sees but the confined editor can't use (a link, a special file)
// is an error rather than absent, so a lower-precedence copy isn't edited.
func openDiskSkillFiles(sp searchPath, name string, forWrite bool) (_ *skillScope, err error) {
	if _, ok := findSkillManifest(filepath.Join(sp.path, name)); !ok {
		return nil, fs.ErrNotExist
	}
	collection, err := os.OpenRoot(sp.path)
	if err != nil {
		return nil, filebundle.IOError("open skill collection", "", err)
	}
	bundle, err := filebundle.Open(collection, name)
	if err != nil {
		collection.Close()
		return nil, err
	}
	bundle.LimitReads()
	scope := &skillScope{Bundle: bundle, collection: collection}
	defer func() {
		if err != nil {
			scope.Close()
		} else if !forWrite {
			collection.Close()
			scope.collection = nil
		}
	}()
	entries, err := fs.ReadDir(bundle.Root().FS(), ".")
	if err != nil {
		return nil, filebundle.IOError("list", name, err)
	}
	if scope.manifest, err = manifestEntry(entries); err != nil {
		return nil, err
	}
	if _, err = scope.RegularInfo(scope.manifest); err != nil {
		return nil, err
	}
	if forWrite {
		if !sp.editable {
			return nil, fmt.Errorf("%w: skill %q is not in the term-llm user skill directory", filebundle.ErrReadOnly, name)
		}
		if scope.name, err = filebundle.EntryName(collection, bundle.Root(), name, isSkillLookupName); err != nil {
			return nil, err
		}
	}
	return scope, nil
}

// manifestEntry returns the listed manifest spelling, so a legacy skill.md
// isn't mistaken for SKILL.md on a case-insensitive filesystem. The
// lowercase name is used only where SKILL.md is absent.
func manifestEntry(entries []fs.DirEntry) (string, error) {
	folded := ""
	for _, want := range skillManifestNames {
		for _, entry := range entries {
			if entry.Name() == want {
				return want, nil
			}
			if folded == "" && strings.EqualFold(entry.Name(), skillManifestName) {
				folded = entry.Name()
			}
		}
	}
	if folded == "" {
		return "", fmt.Errorf("%w: %s changed while opening", filebundle.ErrConflict, skillManifestName)
	}
	return folded, nil
}

func (r *Registry) editableSkillRoot() (string, error) {
	for _, sp := range r.paths() {
		if sp.editable {
			return sp.path, nil
		}
	}
	return "", errors.New("the term-llm user skill directory is unavailable")
}

// SkillFileTree lists a skill bundle recursively.
func (r *Registry) SkillFileTree(name string) (SkillFiles, error) {
	skillFilesMu.RLock()
	defer skillFilesMu.RUnlock()
	scope, err := r.openSkillFiles(name, false)
	if err != nil {
		return SkillFiles{}, err
	}
	defer scope.Close()
	files, revision, err := scope.Tree()
	return SkillFiles{Revision: revision, Files: files}, err
}

// ReadSkillFile reads raw source bytes.
func (r *Registry) ReadSkillFile(name, file string) (filebundle.File, error) {
	if err := filebundle.ValidatePath(file); err != nil {
		return filebundle.File{}, err
	}
	skillFilesMu.RLock()
	defer skillFilesMu.RUnlock()
	scope, err := r.openSkillFiles(name, false)
	if err != nil {
		return filebundle.File{}, err
	}
	defer scope.Close()
	return scope.Read(file)
}

// CreateSkillFiles creates a user skill. It may shadow a read-only skill.
func (r *Registry) CreateSkillFiles(name string, files map[string]*filebundle.Edit) (SkillFilesSaved, error) {
	if err := ValidateName(name); err != nil {
		return SkillFilesSaved{}, fmt.Errorf("%w: invalid skill name %q: %w", filebundle.ErrInvalid, name, err)
	}
	if _, _, err := r.inspectNewBundle(name, files); err != nil {
		return SkillFilesSaved{}, err
	}
	root, err := r.editableSkillRoot()
	if err != nil {
		return SkillFilesSaved{}, err
	}
	defer lockSkillFiles()()
	canonical, revisions, err := filebundle.Create(root, name, files, skillManifestName, isSkillLookupName)
	return skillFilesSaved(canonical, revisions, err)
}

// UpdateSkillFiles applies sparse changes. Every changed path needs a
// condition: its current revision, or nil when it must not exist.
func (r *Registry) UpdateSkillFiles(name string, files map[string]*filebundle.Edit, ifMatch map[string]*string) (SkillFilesSaved, error) {
	if err := filebundle.ValidateEdits(files, skillManifestName, false); err != nil {
		return SkillFilesSaved{}, err
	}
	for file := range files {
		if _, ok := ifMatch[file]; !ok {
			return SkillFilesSaved{}, fmt.Errorf("%w: ifMatch must include changed path %q", filebundle.ErrInvalid, file)
		}
	}
	defer lockSkillFiles()()
	scope, err := r.openSkillFiles(name, true)
	if err != nil {
		return SkillFilesSaved{}, err
	}
	defer scope.Close()
	if err := filebundle.CheckLimits(scope.Bundle, files); err != nil {
		return SkillFilesSaved{}, err
	}
	manifest := scope.manifest
	if _, ok := files[skillManifestName]; ok {
		manifest = skillManifestName
	} else if edit, ok := files[manifest]; ok && edit == nil {
		return SkillFilesSaved{}, fmt.Errorf("%w: the skill manifest cannot be deleted", filebundle.ErrInvalid)
	}
	revisions, err := scope.Update(files, ifMatch, manifest, func(data []byte) error {
		_, _, err := r.inspectAuthored(scope.name, data, true)
		return err
	})
	return skillFilesSaved(scope.name, revisions, err)
}

// RenameSkill moves a user skill to newName, rewriting a matching
// frontmatter name in place. revision is the SkillFileTree revision.
func (r *Registry) RenameSkill(name, newName, revision string) (SkillFilesSaved, error) {
	if err := ValidateName(newName); err != nil {
		return SkillFilesSaved{}, fmt.Errorf("%w: invalid skill name %q: %w", filebundle.ErrInvalid, newName, err)
	}
	if err := requireRevision(revision); err != nil {
		return SkillFilesSaved{}, err
	}
	defer lockSkillFiles()()
	scope, err := r.openSkillFiles(name, true)
	if err != nil {
		return SkillFilesSaved{}, err
	}
	defer scope.Close()
	if err := scope.checkTree(revision); err != nil {
		return SkillFilesSaved{}, err
	}
	current, err := scope.ReadLimit(scope.manifest, maxManifestBytes)
	if err != nil {
		return SkillFilesSaved{}, err
	}
	scope.Bundle.Close() // Windows can't rename a directory with an open handle
	data, err := renameManifest(current.Data, scope.name, newName)
	if err != nil {
		return SkillFilesSaved{}, err
	}
	if _, _, err := r.inspectAuthored(newName, data, true); err != nil {
		return SkillFilesSaved{}, err
	}
	if err := filebundle.RenameDir(scope.collection, scope.name, newName); err != nil {
		return SkillFilesSaved{}, err
	}
	revisions := map[string]*string{}
	if string(data) != string(current.Data) {
		revisions, err = rewriteRenamedManifest(scope, newName, data, current.Revision)
		if err != nil {
			// Restore the original name so the rename is all or nothing.
			return SkillFilesSaved{}, errors.Join(err, filebundle.RenameDir(scope.collection, newName, scope.name))
		}
	}
	return skillFilesSaved(newName, revisions, nil)
}

func rewriteRenamedManifest(scope *skillScope, newName string, data []byte, revision string) (map[string]*string, error) {
	bundle, err := filebundle.Open(scope.collection, newName)
	if err != nil {
		return nil, err
	}
	defer bundle.Close()
	edits := map[string]*filebundle.Edit{scope.manifest: {Data: data}}
	return bundle.Update(edits, map[string]*string{scope.manifest: &revision}, scope.manifest, func([]byte) error { return nil })
}

// RemoveSkill deletes a user skill. revision is the SkillFileTree revision.
func (r *Registry) RemoveSkill(name, revision string) error {
	if err := requireRevision(revision); err != nil {
		return err
	}
	defer lockSkillFiles()()
	scope, err := r.openSkillFiles(name, true)
	if err != nil {
		return err
	}
	defer scope.Close()
	if err := scope.checkTree(revision); err != nil {
		return err
	}
	scope.Bundle.Close()
	return filebundle.RemoveDir(scope.collection, scope.name, scope.manifest)
}

// lockSkillFiles excludes readers and other saves, and returns the unlock.
// Every attempt advances the generation, since a failed save or rollback may
// still have changed discovery.
func lockSkillFiles() func() {
	skillFilesMu.Lock()
	return func() {
		skillFilesGeneration.Add(1)
		skillFilesMu.Unlock()
	}
}

func requireRevision(revision string) error {
	if revision == "" {
		return fmt.Errorf("%w: revision is required", filebundle.ErrInvalid)
	}
	return nil
}

func (s *skillScope) checkTree(revision string) error {
	_, current, err := s.Tree()
	if err == nil && current != revision {
		err = fmt.Errorf("%w: skill %q changed since it was listed", filebundle.ErrConflict, s.name)
	}
	return err
}

func skillFilesSaved(name string, revisions map[string]*string, err error) (SkillFilesSaved, error) {
	if err != nil {
		return SkillFilesSaved{}, err
	}
	return SkillFilesSaved{Name: name, Revisions: revisions}, nil
}
