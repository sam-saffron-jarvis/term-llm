package scratch

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// activeStagingPaths tracks staging files currently owned by writers in this process.
var activeStagingPaths sync.Map // absPath string -> struct{}

func registerActiveStaging(path string) {
	if path != "" {
		activeStagingPaths.Store(path, struct{}{})
	}
}

func unregisterActiveStaging(path string) {
	if path != "" {
		activeStagingPaths.Delete(path)
	}
}

func isStagingFileActive(path string, modTime, now time.Time, grace time.Duration) bool {
	if _, ok := activeStagingPaths.Load(path); ok || now.Sub(modTime) < grace {
		return true
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return !os.IsNotExist(err)
	}
	defer f.Close()
	locked, err := tryLockFile(f)
	if err != nil || !locked {
		return true
	}
	unlockFile(f)
	return false
}

// SweepConfig tunes per-user cleanup thresholds. Zero values use spec defaults.
type SweepConfig struct {
	TargetBytes int64
	MaxAge      time.Duration
	GraceWindow time.Duration
	Now         func() time.Time
}

func (c SweepConfig) withDefaults() SweepConfig {
	if c.TargetBytes <= 0 {
		c.TargetBytes = DefaultSweepTargetBytes
	}
	if c.MaxAge <= 0 {
		c.MaxAge = DefaultMaxAge
	}
	if c.GraceWindow <= 0 {
		c.GraceWindow = DefaultGraceWindow
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// SweepResult summarizes one per-user cleanup pass.
type SweepResult struct {
	ProtectedBytes int64
	RemainingBytes int64
	EvictedFiles   int
	EvictedDirs    int
	CanAutoSave    bool
}

type evictCandidate struct {
	path    string
	size    int64
	modTime time.Time
}

type sweepScan struct {
	protectedBytes int64
	evictableBytes int64
	evictedFiles   int
	candidates     []evictCandidate
	sessionDirs    []string
	activeSessions map[string]bool
}

// Sweep enforces the per-user cleanup target (512 MiB default), 30-day retention,
// and 5-minute new-receipt grace window across derived session directories under
// userRoot without following links. Manual files never count or get evicted under pressure.
func Sweep(userRoot string, cfg SweepConfig) (SweepResult, error) {
	cfg = cfg.withDefaults()
	if userRoot == "" {
		userRoot = DefaultUserRoot()
	}
	exists, err := VerifyExistingDir(userRoot)
	if err != nil {
		return SweepResult{}, err
	}
	if !exists {
		return SweepResult{CanAutoSave: true}, nil
	}
	entries, err := os.ReadDir(userRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return SweepResult{CanAutoSave: true}, nil
		}
		return SweepResult{}, err
	}

	now := cfg.Now()
	scan := sweepScan{activeSessions: make(map[string]bool)}
	for _, entry := range entries {
		if !isDerivedSessionDirName(entry.Name()) {
			continue
		}
		sessionDir := filepath.Join(userRoot, entry.Name())
		if ok, verr := VerifyExistingDir(sessionDir); verr != nil || !ok {
			continue
		}
		scan.sessionDirs = append(scan.sessionDirs, sessionDir)
		scan.scanSessionAutoDir(sessionDir, now, cfg)
	}

	totalBytes, pressureEvicted := evictUnderPressure(scan.protectedBytes+scan.evictableBytes, cfg.TargetBytes, scan.candidates)
	evictedDirs := sweepIdleSessionDirs(scan.sessionDirs, scan.activeSessions, now, cfg.MaxAge)
	return SweepResult{
		ProtectedBytes: scan.protectedBytes,
		RemainingBytes: totalBytes,
		EvictedFiles:   scan.evictedFiles + pressureEvicted,
		EvictedDirs:    evictedDirs,
		CanAutoSave:    scan.protectedBytes < cfg.TargetBytes,
	}, nil
}

func (s *sweepScan) scanSessionAutoDir(sessionDir string, now time.Time, cfg SweepConfig) {
	autoDir := filepath.Join(sessionDir, AutoDirName)
	if exists, err := VerifyExistingDir(autoDir); err != nil || !exists {
		return
	}
	autoEntries, err := os.ReadDir(autoDir)
	if err != nil {
		return
	}
	for _, ae := range autoEntries {
		name := ae.Name()
		full := filepath.Join(autoDir, name)
		info, err := verifyRegularNonSymlinkFile(full)
		if err != nil {
			continue
		}
		if strings.HasPrefix(name, stagingPrefix) {
			if isStagingFileActive(full, info.ModTime(), now, cfg.GraceWindow) {
				s.protectedBytes += info.Size()
				s.activeSessions[sessionDir] = true
			} else if os.Remove(full) == nil {
				s.evictedFiles++
			}
			continue
		}
		if !IsAutoName(name) {
			continue
		}
		age := now.Sub(info.ModTime())
		switch {
		case age >= cfg.MaxAge:
			if os.Remove(full) == nil {
				s.evictedFiles++
			}
		case age < cfg.GraceWindow:
			s.protectedBytes += info.Size()
			s.activeSessions[sessionDir] = true
		default:
			s.evictableBytes += info.Size()
			s.candidates = append(s.candidates, evictCandidate{path: full, size: info.Size(), modTime: info.ModTime()})
		}
	}
}

func evictUnderPressure(totalBytes, targetBytes int64, candidates []evictCandidate) (int64, int) {
	if totalBytes <= targetBytes || len(candidates) == 0 {
		return totalBytes, 0
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].modTime.Equal(candidates[j].modTime) {
			return candidates[i].modTime.Before(candidates[j].modTime)
		}
		return candidates[i].path < candidates[j].path
	})
	evicted := 0
	for _, cand := range candidates {
		if totalBytes <= targetBytes {
			break
		}
		if err := os.Remove(cand.path); err == nil || os.IsNotExist(err) {
			totalBytes -= cand.size
			if err == nil {
				evicted++
			}
		}
	}
	return totalBytes, evicted
}

func sweepIdleSessionDirs(sessionDirs []string, active map[string]bool, now time.Time, maxAge time.Duration) int {
	evicted := 0
	for _, dir := range sessionDirs {
		if !active[dir] && dirIdleSince(dir, now, maxAge, true) && RemoveDirNoFollow(dir) == nil {
			evicted++
		}
	}
	return evicted
}

func dirIdleSince(dir string, now time.Time, maxAge time.Duration, checkAutoSubdir bool) bool {
	info, err := os.Lstat(dir)
	if err != nil || verifyDirOwnershipAndMode(dir, info) != nil || now.Sub(info.ModTime()) < maxAge {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		child := filepath.Join(dir, entry.Name())
		cinfo, err := os.Lstat(child)
		if err != nil {
			return false
		}
		if cinfo.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if cinfo.IsDir() {
			if checkAutoSubdir && entry.Name() == AutoDirName {
				if !dirIdleSince(child, now, maxAge, false) {
					return false
				}
			} else if now.Sub(cinfo.ModTime()) < maxAge {
				return false
			}
			continue
		}
		if now.Sub(cinfo.ModTime()) < maxAge {
			return false
		}
	}
	return true
}
