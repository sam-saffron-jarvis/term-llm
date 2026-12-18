package filebundle

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
)

// MaxTreeEntries bounds a recursive listing.
const MaxTreeEntries = 5000

// Tree lists every regular file and directory with file revisions, and
// returns a revision of the whole bundle. Links and special files are not
// listed, but their names and types still change the bundle revision so a
// destructive operation can't silently discard them.
func (b *Bundle) Tree() ([]Entry, string, error) {
	var entries []Entry
	h := sha256.New()
	err := fs.WalkDir(b.fsys, ".", func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return IOError("list", file, err)
		}
		if file == "." {
			return nil
		}
		if len(entries) >= MaxTreeEntries {
			return fmt.Errorf("%w: more than %d entries", ErrInvalid, MaxTreeEntries)
		}
		entry := Entry{Path: file}
		switch {
		case d.IsDir():
			entry.Kind = "directory"
		case d.Type().IsRegular():
			info, err := d.Info()
			if err != nil {
				return IOError("inspect", file, err)
			}
			if entry.Revision, err = b.revision(file); err != nil {
				return err
			}
			entry.Kind, entry.Size, entry.Executable = "file", info.Size(), executable(info.Mode())
		default:
			entry.Kind = "other:" + d.Type().String()
		}
		fmt.Fprintf(h, "%q %s %s\n", file, entry.Kind, entry.Revision)
		if ValidatePath(file) == nil && (entry.Kind == "file" || entry.Kind == "directory") {
			entries = append(entries, entry)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return entries, fmt.Sprintf("%x", h.Sum(nil)), nil
}

// CheckLimits is an opt-in policy for edits to b, or to a new bundle when b
// is nil: each file is at most MaxFileBytes, and the bundle stays within what
// Tree lists, so it can still be renamed or removed. Deletions aren't
// credited, keeping the check a cheap upper bound.
func CheckLimits(b *Bundle, files map[string]*Edit) error {
	for file, edit := range files {
		if err := ValidatePath(file); err != nil {
			return err
		}
		if edit != nil && len(edit.Data) > MaxFileBytes {
			return fmt.Errorf("%w: %q is larger than %d MiB", ErrInvalid, file, MaxFileBytes>>20)
		}
	}
	if b == nil {
		return checkCapacity(files, func(string) (bool, error) { return false, nil }, 0)
	}
	exists := func(file string) (bool, error) {
		_, err := b.Info(file)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	existing := 0
	err := fs.WalkDir(b.fsys, ".", func(file string, _ fs.DirEntry, err error) error {
		if err != nil {
			return IOError("list", file, err)
		}
		if file != "." {
			existing++
		}
		if existing > MaxTreeEntries {
			return errTooMany
		}
		return nil
	})
	if err != nil {
		return err
	}
	return checkCapacity(files, exists, existing)
}

var errTooMany = fmt.Errorf("%w: a bundle may hold at most %d files and directories", ErrInvalid, MaxTreeEntries)

// checkCapacity counts new files and the parent directories they create.
func checkCapacity(files map[string]*Edit, exists func(string) (bool, error), existing int) error {
	added := map[string]bool{}
	for file, edit := range files {
		for p := file; edit != nil && p != "." && !added[p]; p = path.Dir(p) {
			found, err := exists(p)
			if err != nil {
				return err
			}
			if found {
				break
			}
			added[p] = true
		}
	}
	if existing+len(added) > MaxTreeEntries {
		return errTooMany
	}
	return nil
}

// RemovePrefix marks a removed bundle's hidden name until it is deleted.
// Discovery must ignore it even if deletion fails.
const RemovePrefix = ".term-llm-remove-"

// RenameDir moves collection/from to an absent collection/to.
func RenameDir(collection *os.Root, from, to string) error {
	if _, err := collection.Lstat(to); err == nil {
		return fmt.Errorf("%w: path %q already exists", ErrConflict, to)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return IOError("inspect", to, err)
	}
	return IOError("rename", from, collection.Rename(from, to))
}

// RemoveDir first moves collection/name to a hidden name, so the bundle
// disappears at once and its name is free, then deletes the manifest so a
// partial failure can't leave a discoverable copy, then everything else.
func RemoveDir(collection *os.Root, name, manifest string) error {
	trash := RemovePrefix + rand.Text()
	if err := collection.Rename(name, trash); err != nil {
		return IOError("remove", name, err)
	}
	err := collection.Remove(trash + "/" + manifest)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err == nil {
		err = collection.RemoveAll(trash)
	}
	return IOError("delete removed files in", trash, err)
}
