package scratch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const RefPrefix = "spill://"

var (
	ErrInvalidRef   = errors.New("invalid spill reference")
	ErrReadOnlyAuto = errors.New("automatic spill files are read-only")
	ErrUnavailable  = errors.New("session scratch is unavailable")
)

// ParsedRef is a validated spill:// reference.
type ParsedRef struct {
	Raw    string
	Name   string
	IsAuto bool
}

// ResolvedFile is a verified file location inside a session's scratch directory.
type ResolvedFile struct {
	RootDir string
	Name    string
	AbsPath string
	IsAuto  bool
}

// IsRef reports whether raw uses the spill:// scheme.
func IsRef(raw string) bool { return strings.HasPrefix(raw, RefPrefix) }

// IsAutoName reports whether name matches N.stdout, N.stderr, or N.txt
// where N is a positive decimal integer without leading zeros.
func IsAutoName(name string) bool {
	dot := strings.IndexByte(name, '.')
	if dot <= 0 {
		return false
	}
	num, ext := name[:dot], name[dot+1:]
	if ext != "stdout" && ext != "stderr" && ext != "txt" {
		return false
	}
	if num[0] < '1' || num[0] > '9' {
		return false
	}
	for i := 1; i < len(num); i++ {
		if num[i] < '0' || num[i] > '9' {
			return false
		}
	}
	return true
}

func validateSafeBasename(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("%w: must name a single file", ErrInvalidRef)
	}
	if name == AutoDirName {
		return fmt.Errorf("%w: %q is reserved", ErrInvalidRef, AutoDirName)
	}
	for _, r := range name {
		if r == '/' || r == '\\' || r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: %q must be a single safe filename", ErrInvalidRef, name)
		}
	}
	return nil
}

// ParseRef validates a spill:// reference before any filesystem access.
func ParseRef(raw string) (ParsedRef, error) {
	if !IsRef(raw) {
		return ParsedRef{}, fmt.Errorf("%w: missing %s prefix", ErrInvalidRef, RefPrefix)
	}
	name := strings.TrimPrefix(raw, RefPrefix)
	if err := validateSafeBasename(name); err != nil {
		return ParsedRef{}, err
	}
	return ParsedRef{Raw: raw, Name: name, IsAuto: IsAutoName(name)}, nil
}

// ScopeOptions configures a session scratch scope.
type ScopeOptions struct {
	UserRoot         string
	StoreIdentity    string
	SessionID        string
	ReserveNumber    func(context.Context) (int64, error)
	MaxCombinedBytes int64
	SweepConfig      SweepConfig
	Now              func() time.Time
}

// Scope binds scratch path verification, file access, and auto-spill publishing
// to one retained local session.
type Scope struct {
	userRoot         string
	storeIdentity    string
	sessionID        string
	sessionDir       string
	reserveNumber    func(context.Context) (int64, error)
	maxCombinedBytes int64
	sweepConfig      SweepConfig
	nowFn            func() time.Time
}

// NewScope constructs a scratch scope for one retained session.
func NewScope(opts ScopeOptions) (*Scope, error) {
	if !Supported() {
		return nil, ErrUnsupportedPlatform
	}
	if strings.TrimSpace(opts.StoreIdentity) == "" || strings.TrimSpace(opts.SessionID) == "" {
		return nil, ErrUnavailable
	}
	userRoot := opts.UserRoot
	if userRoot == "" {
		userRoot = DefaultUserRoot()
	} else {
		userRoot = filepath.Clean(userRoot)
	}
	maxBytes := opts.MaxCombinedBytes
	if maxBytes <= 0 {
		maxBytes = MaxCombinedBytes
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sweepCfg := opts.SweepConfig
	if sweepCfg.Now == nil {
		sweepCfg.Now = nowFn
	}
	sweepCfg = sweepCfg.withDefaults()
	return &Scope{
		userRoot:         userRoot,
		storeIdentity:    opts.StoreIdentity,
		sessionID:        opts.SessionID,
		sessionDir:       SessionDirPath(userRoot, opts.StoreIdentity, opts.SessionID),
		reserveNumber:    opts.ReserveNumber,
		maxCombinedBytes: maxBytes,
		sweepConfig:      sweepCfg,
		nowFn:            nowFn,
	}, nil
}

func (s *Scope) SessionID() string          { return s.sessionID }
func (s *Scope) UserRoot() string           { return s.userRoot }
func (s *Scope) Dir() string                { return s.sessionDir }
func (s *Scope) AutoDir() string            { return filepath.Join(s.sessionDir, AutoDirName) }
func (s *Scope) ContainsPath(p string) bool { return s != nil && pathWithinDir(p, s.sessionDir) }

func (s *Scope) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// EnsureDir lazily creates and verifies the user root and session scratch directory.
func (s *Scope) EnsureDir() (string, error) {
	if s == nil {
		return "", ErrUnavailable
	}
	if err := ensureOwnedPrivateDir(s.userRoot); err != nil {
		return "", err
	}
	if err := ensureOwnedPrivateDir(s.sessionDir); err != nil {
		return "", err
	}
	s.Touch()
	return s.sessionDir, nil
}

// EnsureAutoDir lazily creates and verifies the session's auto/ subdirectory.
func (s *Scope) EnsureAutoDir() (string, error) {
	if _, err := s.EnsureDir(); err != nil {
		return "", err
	}
	autoDir := s.AutoDir()
	if err := ensureOwnedPrivateDir(autoDir); err != nil {
		return "", err
	}
	return autoDir, nil
}

// Touch refreshes the session scratch directory's activity timestamp.
func (s *Scope) Touch() {
	if s == nil {
		return
	}
	if exists, err := VerifyExistingDir(s.sessionDir); err == nil && exists {
		now := s.now()
		_ = os.Chtimes(s.sessionDir, now, now)
	}
}

func (s *Scope) verifyExistingDirs(needAuto bool) (bool, error) {
	for _, dir := range []string{s.userRoot, s.sessionDir} {
		exists, err := VerifyExistingDir(dir)
		if err != nil || !exists {
			return false, err
		}
	}
	if needAuto {
		return VerifyExistingDir(s.AutoDir())
	}
	return true, nil
}

func (s *Scope) resolveValidatedTarget(name string, isAuto, isWrite bool, display string) (ResolvedFile, error) {
	if isAuto && isWrite {
		return ResolvedFile{}, fmt.Errorf("%w: %s", ErrReadOnlyAuto, display)
	}
	if s == nil {
		return ResolvedFile{}, ErrUnavailable
	}
	if isWrite {
		if _, err := s.EnsureDir(); err != nil {
			return ResolvedFile{}, err
		}
		target := filepath.Join(s.sessionDir, name)
		if _, err := verifyRegularNonSymlinkFile(target); err != nil && !os.IsNotExist(err) {
			return ResolvedFile{}, err
		}
		s.Touch()
		return ResolvedFile{RootDir: s.sessionDir, Name: name, AbsPath: target}, nil
	}
	exists, err := s.verifyExistingDirs(isAuto)
	if err != nil {
		return ResolvedFile{}, err
	}
	if !exists {
		return ResolvedFile{}, os.ErrNotExist
	}
	rootDir := s.sessionDir
	if isAuto {
		rootDir = s.AutoDir()
	}
	target := filepath.Join(rootDir, name)
	if _, err := verifyRegularNonSymlinkFile(target); err != nil {
		return ResolvedFile{}, err
	}
	s.Touch()
	return ResolvedFile{RootDir: rootDir, Name: name, AbsPath: target, IsAuto: isAuto}, nil
}

// ResolveRef resolves a spill:// reference for read/grep (isWrite=false) or write (isWrite=true).
func (s *Scope) ResolveRef(raw string, isWrite bool) (ResolvedFile, error) {
	ref, err := ParseRef(raw)
	if err != nil {
		return ResolvedFile{}, err
	}
	return s.resolveValidatedTarget(ref.Name, ref.IsAuto, isWrite, raw)
}

func pathWithinDir(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	cleanPath, cleanDir := filepath.Clean(path), filepath.Clean(dir)
	if cleanPath == cleanDir {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(cleanDir, sep) {
		cleanDir += sep
	}
	return strings.HasPrefix(cleanPath, cleanDir)
}

// ClassifyDirectPath checks whether a direct filesystem path targets this
// session's scratch directory and enforces the same restrictions as spill://.
func (s *Scope) ClassifyDirectPath(rawAbs, canonicalAbs string, isWrite bool) (bool, ResolvedFile, error) {
	if s == nil {
		return false, ResolvedFile{}, nil
	}
	rawIn, canonIn := pathWithinDir(rawAbs, s.sessionDir), pathWithinDir(canonicalAbs, s.sessionDir)
	if !rawIn && !canonIn {
		return false, ResolvedFile{}, nil
	}
	if rawAbs != "" {
		if info, err := os.Lstat(rawAbs); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return true, ResolvedFile{}, fmt.Errorf("scratch target must not be a symlink: %s", rawAbs)
		}
	}
	target := canonicalAbs
	if rawIn {
		target = filepath.Clean(rawAbs)
	}
	rel, err := filepath.Rel(s.sessionDir, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true, ResolvedFile{}, fmt.Errorf("%w: scratch directory root cannot be accessed directly", ErrInvalidRef)
	}
	if rel == AutoDirName {
		return true, ResolvedFile{}, fmt.Errorf("%w: %q is reserved", ErrInvalidRef, AutoDirName)
	}
	autoPrefix := AutoDirName + string(filepath.Separator)
	if strings.HasPrefix(rel, autoPrefix) {
		name := strings.TrimPrefix(rel, autoPrefix)
		if strings.ContainsAny(name, `/\`) || !IsAutoName(name) {
			return true, ResolvedFile{}, fmt.Errorf("%w: %q is not a valid automatic spill file", ErrInvalidRef, rel)
		}
		rf, err := s.resolveValidatedTarget(name, true, isWrite, rel)
		return true, rf, err
	}
	if err := validateSafeBasename(rel); err != nil {
		return true, ResolvedFile{}, err
	}
	rf, err := s.resolveValidatedTarget(rel, false, isWrite, rel)
	return true, rf, err
}

// OpenRead safely opens a resolved scratch file through os.OpenRoot so symlink
// swaps cannot escape the verified directory.
func (s *Scope) OpenRead(f ResolvedFile) (*os.File, error) {
	if s == nil {
		return nil, ErrUnavailable
	}
	if _, err := s.verifyExistingDirs(f.IsAuto); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(f.RootDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := root.Open(f.Name)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || verifyFileOwnership(f.AbsPath, info) != nil {
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("scratch target must be an owned regular file: %s", f.Name)
	}
	s.Touch()
	return file, nil
}

// WriteManual atomically writes a manual file in the session scratch root with 0600 permissions.
func (s *Scope) WriteManual(f ResolvedFile, content []byte) error {
	if s == nil {
		return ErrUnavailable
	}
	if f.IsAuto || f.RootDir != s.sessionDir {
		return fmt.Errorf("%w: %s", ErrReadOnlyAuto, f.Name)
	}
	if _, err := s.EnsureDir(); err != nil {
		return err
	}
	if _, err := verifyRegularNonSymlinkFile(f.AbsPath); err != nil && !os.IsNotExist(err) {
		return err
	}

	tf, err := os.CreateTemp(s.sessionDir, ".write-*.tmp")
	if err != nil {
		return fmt.Errorf("create scratch temp file: %w", err)
	}
	tmpPath := tf.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tf.Write(content); err != nil {
		_ = tf.Close()
		return fmt.Errorf("write scratch temp file: %w", err)
	}
	if err := tf.Sync(); err != nil {
		_ = tf.Close()
		return fmt.Errorf("sync scratch temp file: %w", err)
	}
	if err := tf.Close(); err != nil {
		return fmt.Errorf("close scratch temp file: %w", err)
	}
	if _, err := verifyRegularNonSymlinkFile(f.AbsPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(tmpPath, f.AbsPath); err != nil {
		return fmt.Errorf("publish scratch file: %w", err)
	}
	cleanup = false
	s.Touch()
	return nil
}
