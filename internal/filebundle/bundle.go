package filebundle

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

var (
	ErrInvalid  = errors.New("invalid file request")
	ErrConflict = errors.New("file conflict")
	ErrReadOnly = errors.New("files are read-only")
)

// Entry describes one regular file or directory in a bundle. Revision is
// populated only by Tree.
type Entry struct {
	Path       string `json:"path"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	Executable bool   `json:"executable"`
	Revision   string `json:"revision,omitempty"`
}

// File contains raw bytes and a revision for optimistic concurrency.
type File struct {
	Data       []byte `json:"data"`
	Revision   string `json:"revision"`
	Executable bool   `json:"executable"`
}

// Bundle is one opened source directory. Disk bundles are confined by
// os.Root; embedded bundles are read-only.
type Bundle struct {
	root    *os.Root
	fsys    fs.FS
	maxFile int64 // read limit from LimitReads; 0 is unbounded
}

// Open opens collection/name without following a link at name.
func Open(collection *os.Root, name string) (*Bundle, error) {
	info, err := collection.Lstat(name)
	if err != nil {
		return nil, IOError("inspect directory", name, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: directory %q is a symbolic link", ErrInvalid, name)
	}
	if !info.IsDir() {
		return nil, fs.ErrNotExist
	}
	root, err := collection.OpenRoot(name)
	if err != nil {
		return nil, IOError("open directory", name, err)
	}
	return &Bundle{root: root, fsys: root.FS()}, nil
}

// FromFS returns a read-only bundle such as an embedded builtin.
func FromFS(fsys fs.FS) *Bundle { return &Bundle{fsys: fsys} }

// Close releases the directory handle. It is safe to call more than once.
func (b *Bundle) Close() {
	if b != nil && b.root != nil {
		b.root.Close()
		b.root = nil
	}
}

// Root returns the confined directory handle, or nil for embedded bundles.
func (b *Bundle) Root() *os.Root { return b.root }

// List returns one level of entries in name order. Links and other special
// entries are not part of the editable file tree.
func (b *Bundle) List(dir string) ([]Entry, error) {
	if dir == "" {
		dir = "."
	} else if err := ValidatePath(dir); err != nil {
		return nil, err
	}
	info, err := b.Info(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: %q is not a directory", ErrInvalid, dir)
	}
	entries, err := fs.ReadDir(b.fsys, dir)
	if err != nil {
		return nil, IOError("list", dir, err)
	}
	files := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		child := path.Join(dir, entry.Name())
		if ValidatePath(child) != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, IOError("inspect", child, err)
		}
		switch {
		case info.IsDir():
			files = append(files, Entry{Path: child, Kind: "directory"})
		case info.Mode().IsRegular():
			files = append(files, Entry{Path: child, Kind: "file", Size: info.Size(), Executable: executable(info.Mode())})
		}
	}
	return files, nil
}

// Info inspects file without following links in any path component.
func (b *Bundle) Info(file string) (fs.FileInfo, error) {
	if b.root == nil {
		info, err := fs.Stat(b.fsys, file)
		return info, IOError("inspect", file, err)
	}
	return inspectPath(b.root, file)
}

// Lstat the components so even links targeting a location within the root
// aren't used as editor paths. Root confines the subsequent I/O independently.
func inspectPath(root *os.Root, file string) (fs.FileInfo, error) {
	var info fs.FileInfo
	var err error
	parts := strings.Split(file, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		info, err = root.Lstat(prefix)
		if err != nil {
			return nil, IOError("inspect", prefix, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: %q is a symbolic link", ErrInvalid, prefix)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return nil, fmt.Errorf("%w: %q is not a directory", ErrInvalid, prefix)
		}
	}
	return info, nil
}

// RegularInfo is Info restricted to regular files.
func (b *Bundle) RegularInfo(file string) (fs.FileInfo, error) {
	info, err := b.Info(file)
	if err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %q is not a regular file", ErrInvalid, file)
	}
	return info, err
}

func (b *Bundle) open(file string) (fs.File, fs.FileInfo, error) {
	if _, err := b.RegularInfo(file); err != nil {
		return nil, nil, err
	}
	f, err := b.fsys.Open(file)
	if err != nil {
		return nil, nil, IOError("open", file, err)
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = ErrInvalid
	}
	if err != nil {
		f.Close()
		return nil, nil, IOError("inspect", file, err)
	}
	return f, info, nil
}

// MaxFileBytes is the opt-in bound on one file read or written, so a large
// local asset can't exhaust memory. Revisions are streamed instead.
const MaxFileBytes = 16 << 20

// LimitReads bounds Read and ReadFile to MaxFileBytes.
func (b *Bundle) LimitReads() { b.maxFile = MaxFileBytes }

// Read returns the raw bytes, revision and execute bit of a regular file.
func (b *Bundle) Read(file string) (File, error) { return b.ReadLimit(file, b.maxFile) }

// ReadLimit is Read for files of at most limit bytes; 0 is unbounded.
func (b *Bundle) ReadLimit(file string, limit int64) (File, error) {
	if err := ValidatePath(file); err != nil {
		return File{}, err
	}
	f, info, err := b.open(file)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	data, err := readLimit(f, file, info.Size(), limit)
	if err != nil {
		return File{}, err
	}
	return File{Data: data, Revision: revision(sha256.Sum256(data), info.Mode()), Executable: executable(info.Mode())}, nil
}

func readLimit(f io.Reader, file string, size, limit int64) ([]byte, error) {
	if limit <= 0 {
		data, err := io.ReadAll(f)
		return data, IOError("read", file, err)
	}
	tooLarge := fmt.Errorf("%w: %q is larger than %d KiB; edit it locally", ErrInvalid, file, limit>>10)
	if size > limit {
		return nil, tooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, IOError("read", file, err)
	}
	if int64(len(data)) > limit {
		return nil, tooLarge
	}
	return data, nil
}

func (b *Bundle) revision(file string) (string, error) {
	f, info, err := b.open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", IOError("read revision for", file, err)
	}
	return revision([sha256.Size]byte(h.Sum(nil)), info.Mode()), nil
}

func revision(sum [sha256.Size]byte, mode fs.FileMode) string {
	return fmt.Sprintf("%x-%03o", sum, mode.Perm())
}

func executable(mode fs.FileMode) bool { return mode.Perm()&0o111 != 0 }

// ValidatePath accepts only local, slash-separated relative paths.
func ValidatePath(file string) error {
	_, err := filepath.Localize(file)
	if err != nil || file == "." || strings.ContainsAny(file, "\\\x00") {
		return fmt.Errorf("%w: expected a relative file path, got %q", ErrInvalid, file)
	}
	return nil
}

// IOError keeps underlying error kinds while avoiding rooted paths from OS
// errors in user-facing messages. file is a root-relative path or lookup key.
func IOError(op, file string, err error) error {
	if err == nil {
		return nil
	}
	switch e := err.(type) {
	case *fs.PathError:
		err = e.Err
	case *os.LinkError:
		err = e.Err
	}
	if file == "" {
		return fmt.Errorf("%s: %w", op, err)
	}
	return fmt.Errorf("%s %q: %w", op, file, err)
}

// EntryName returns the directory entry spelling the native catalog
// enumerates. Filesystem aliases include Unicode normalization on macOS and are
// not equivalent to a string case fold. safe filters candidate legacy names.
func EntryName(collection, dir *os.Root, requested string, safe func(string) bool) (string, error) {
	entries, err := fs.ReadDir(collection.FS(), ".")
	if err != nil {
		return "", IOError("list collection", "", err)
	}
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() == requested {
			return requested, nil
		}
	}
	opened, err := dir.Stat(".")
	if err != nil {
		return "", IOError("inspect directory", requested, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || !safe(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err == nil && os.SameFile(info, opened) {
			return entry.Name(), nil
		}
	}
	return "", fmt.Errorf("%w: cannot identify the directory entry for %q", ErrConflict, requested)
}
