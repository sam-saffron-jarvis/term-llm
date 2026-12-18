package filebundle

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
)

// Edit supplies complete new file contents. A nil edit deletes a file; a nil
// Executable preserves the existing execute bits, if any.
type Edit struct {
	Data       []byte
	Executable *bool
}

// ValidateEdits checks a save before any I/O. manifest names the root
// definition file, which is required on create and can never be deleted.
func ValidateEdits(files map[string]*Edit, manifest string, create bool) error {
	if len(files) == 0 {
		return fmt.Errorf("%w: save requires at least one file", ErrInvalid)
	}
	if edit, changed := files[manifest]; (create || changed) && edit == nil {
		return fmt.Errorf("%w: root %s is required and cannot be deleted", ErrInvalid, manifest)
	}
	for file, edit := range files {
		if err := ValidatePath(file); err != nil {
			return err
		}
		if create {
			if edit == nil {
				return fmt.Errorf("%w: cannot delete %q when creating", ErrInvalid, file)
			}
			// Don't publish an alternate spelling of the definition first on
			// filesystems that fold case or remove trailing dots/spaces.
			first, _, _ := strings.Cut(file, "/")
			if file != manifest && strings.EqualFold(strings.TrimRight(first, ". "), manifest) {
				return fmt.Errorf("%w: use %s for the definition, not %q", ErrInvalid, manifest, file)
			}
		}
		for parent := path.Dir(file); parent != "."; parent = path.Dir(parent) {
			if _, exists := files[parent]; exists {
				return fmt.Errorf("%w: %q cannot be both a file and a parent directory", ErrInvalid, parent)
			}
		}
	}
	return nil
}

// ReadFile returns the current bytes of a regular file.
func (b *Bundle) ReadFile(file string) ([]byte, error) {
	f, info, err := b.open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readLimit(f, file, info.Size(), b.maxFile)
}

// CheckRevisions verifies every condition: a revision requires that regular
// file, and nil requires absence.
func (b *Bundle) CheckRevisions(ifMatch map[string]*string) error {
	for _, file := range slices.Sorted(maps.Keys(ifMatch)) {
		if err := ValidatePath(file); err != nil {
			return err
		}
		expected := ifMatch[file]
		info, err := b.Info(file)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if info == nil && expected == nil {
			continue
		}
		if info != nil && info.Mode().IsRegular() && expected != nil {
			revision, err := b.revision(file)
			if err != nil {
				return err
			}
			if revision == *expected {
				continue
			}
		}
		return fmt.Errorf("%w: %q does not match the expected revision", ErrConflict, file)
	}
	return nil
}

// Update applies validated sparse edits to a writable bundle after checking
// every condition and validating the resulting manifest bytes.
func (b *Bundle) Update(files map[string]*Edit, ifMatch map[string]*string, manifest string, validate func([]byte) error) (map[string]*string, error) {
	if b.root == nil {
		return nil, ErrReadOnly
	}
	if err := b.CheckRevisions(ifMatch); err != nil {
		return nil, err
	}
	data, err := b.finalManifest(files, manifest)
	if err != nil {
		return nil, err
	}
	if err := validate(data); err != nil {
		return nil, err
	}
	manifestInfo, err := b.RegularInfo(manifest)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	pending := plan(files, manifest)
	for i := range pending {
		file := pending[i].file
		info, err := b.RegularInfo(file)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if file != manifest && path.Dir(file) == "." && info != nil && manifestInfo != nil && os.SameFile(info, manifestInfo) {
			return nil, fmt.Errorf("%w: %q refers to %s; use %s to edit the definition", ErrInvalid, file, manifest, manifest)
		}
		pending[i].previous = info
	}
	return save(b.root, pending)
}

func (b *Bundle) finalManifest(files map[string]*Edit, manifest string) ([]byte, error) {
	if edit := files[manifest]; edit != nil {
		return edit.Data, nil
	}
	return b.ReadFile(manifest)
}

// Create reserves collection/name exclusively, then publishes files with the
// manifest last so discovery never sees an incomplete bundle. It returns the
// directory entry spelling and the new revisions.
func Create(collectionDir, name string, files map[string]*Edit, manifest string, safe func(string) bool) (canonical string, revisions map[string]*string, err error) {
	if err := os.MkdirAll(collectionDir, 0o700); err != nil {
		return "", nil, IOError("create collection", "", err)
	}
	base, err := os.OpenRoot(collectionDir)
	if err != nil {
		return "", nil, IOError("open collection", "", err)
	}
	defer base.Close()
	if err := base.Mkdir(name, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", nil, fmt.Errorf("%w: path %q already exists", ErrConflict, name)
		}
		return "", nil, IOError("create directory", name, err)
	}
	defer func() {
		if err != nil {
			// Don't recursively remove paths another process may have added.
			err = errors.Join(err, IOError("remove incomplete directory", name, base.Remove(name)))
		}
	}()
	root, err := base.OpenRoot(name)
	if err != nil {
		return "", nil, IOError("open directory", name, err)
	}
	defer root.Close()
	canonical, err = EntryName(base, root, name, safe)
	if err != nil {
		return "", nil, err
	}
	revisions, err = save(root, plan(files, manifest))
	return canonical, revisions, err
}

type pendingFile struct {
	file           string
	edit           *Edit
	previous       fs.FileInfo
	staged, backup string
	revision       *string
}

func plan(files map[string]*Edit, manifest string) []pendingFile {
	pending := make([]pendingFile, 0, len(files))
	for _, file := range slices.Sorted(maps.Keys(files)) {
		if file != manifest {
			pending = append(pending, pendingFile{file: file, edit: files[file]})
		}
	}
	if edit, ok := files[manifest]; ok {
		pending = append(pending, pendingFile{file: manifest, edit: edit})
	}
	return pending
}

// Stage only the touched files. Replacements are published with rename, not
// truncation, and originals are kept as hard links for rollback on I/O failure.
// This is deliberately not a crash-atomic multi-file filesystem transaction.
func save(root *os.Root, pending []pendingFile) (map[string]*string, error) {
	stage := ".term-llm-save-" + rand.Text()
	if err := root.Mkdir(stage, 0o700); err != nil {
		return nil, IOError("stage changes", "", err)
	}
	removeStage := true
	defer func() {
		if removeStage {
			// Cleanup cannot turn a completed write into a failed save.
			_ = root.RemoveAll(stage)
		}
	}()
	for i := range pending {
		if err := pending[i].prepare(root, stage, i); err != nil {
			return nil, err
		}
	}

	var createdDirs []string
	for i, file := range pending {
		if err := file.publish(root, &createdDirs); err != nil {
			rollbackErr := rollback(root, pending[:i], createdDirs)
			if rollbackErr != nil {
				removeStage = false // retain any unrecovered originals for local recovery
				return nil, errors.Join(err, fmt.Errorf("could not fully roll back changes; originals may remain in %q: %w", stage, rollbackErr))
			}
			return nil, err
		}
	}
	revisions := make(map[string]*string, len(pending))
	for _, file := range pending {
		revisions[file.file] = file.revision
	}
	return revisions, nil
}

func (p *pendingFile) prepare(root *os.Root, stage string, i int) error {
	if p.previous != nil {
		p.backup = fmt.Sprintf("%s/%d.old", stage, i)
		if err := root.Link(p.file, p.backup); err != nil {
			return IOError("back up", p.file, err)
		}
	}
	if p.edit == nil {
		return nil
	}
	p.staged = fmt.Sprintf("%s/%d.new", stage, i)
	mode, err := writeStaged(root, p.staged, p.edit.Data, p.mode())
	if err != nil {
		return IOError("stage", p.file, err)
	}
	rev := revision(sha256.Sum256(p.edit.Data), mode)
	p.revision = &rev
	return nil
}

func (p pendingFile) mode() fs.FileMode {
	mode := fs.FileMode(0o644)
	if p.previous != nil {
		mode = p.previous.Mode().Perm()
	}
	if p.edit.Executable != nil {
		if !*p.edit.Executable {
			mode &^= 0o111
		} else if !executable(mode) {
			mode |= 0o111
		}
	}
	return mode
}

func writeStaged(root *os.Root, file string, data []byte, mode fs.FileMode) (actual fs.FileMode, err error) {
	f, err := root.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err := f.Write(data); err != nil {
		return 0, err
	}
	if err := f.Chmod(mode); err != nil {
		return 0, err
	}
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Mode(), f.Sync()
}

func (p pendingFile) publish(root *os.Root, createdDirs *[]string) error {
	// Catch intervening replacements and paths that alias an earlier edit on
	// a case-insensitive filesystem before touching the destination.
	info, err := inspectPath(root, p.file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if (info == nil) != (p.previous == nil) || (info != nil && !os.SameFile(info, p.previous)) {
		return fmt.Errorf("%w: %q changed during the save", ErrConflict, p.file)
	}
	if p.edit == nil {
		if p.previous == nil {
			return nil
		}
		return IOError("delete", p.file, root.Remove(p.file))
	}
	if err := makeParents(root, path.Dir(p.file), createdDirs); err != nil {
		return err
	}
	return IOError("publish", p.file, root.Rename(p.staged, p.file))
}

func makeParents(root *os.Root, dir string, createdDirs *[]string) error {
	if dir == "." {
		return nil
	}
	info, err := inspectPath(root, dir)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%w: %q is not a directory", ErrInvalid, dir)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := makeParents(root, path.Dir(dir), createdDirs); err != nil {
		return err
	}
	if err := root.Mkdir(dir, 0o755); err != nil {
		return IOError("create parent directory", dir, err)
	}
	*createdDirs = append(*createdDirs, dir)
	return nil
}

func rollback(root *os.Root, applied []pendingFile, createdDirs []string) error {
	var err error
	for _, p := range slices.Backward(applied) {
		if p.previous != nil {
			err = errors.Join(err, IOError("restore", p.file, root.Rename(p.backup, p.file)))
		} else if p.edit != nil {
			err = errors.Join(err, IOError("remove new file", p.file, root.Remove(p.file)))
		}
	}
	for _, dir := range slices.Backward(createdDirs) {
		err = errors.Join(err, IOError("remove new directory", dir, root.Remove(dir)))
	}
	return err
}
