package scratch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// RecoveryMode determines how a saved automatic spill receipt is formatted.
type RecoveryMode uint8

const (
	RecoveryNone RecoveryMode = iota
	RecoveryURI
	RecoveryURIAndShell
	RecoveryShellPath
)

// SavedItem describes one published automatic overflow file.
type SavedItem struct {
	Name string
	Size int64
}

// FormatBytes renders byte sizes using IEC units matching the v1 spec ("4 KiB", "2.1 MiB").
func FormatBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const (
		kib = 1024
		mib = 1024 * 1024
	)
	if n < kib {
		return fmt.Sprintf("%d B", n)
	}
	if n < mib {
		s := fmt.Sprintf("%.1f", float64(n)/kib)
		if s == "1024.0" {
			return "1 MiB"
		}
		return strings.TrimSuffix(s, ".0") + " KiB"
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/mib), ".0") + " MiB"
}

// FormatSavedNotice formats the single short receipt appended after preview truncation.
func FormatSavedNotice(mode RecoveryMode, items []SavedItem) string {
	if len(items) == 0 || mode == RecoveryNone {
		return ""
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		ref := RefPrefix + item.Name
		if mode == RecoveryShellPath {
			ref = "$" + EnvVar + "/" + AutoDirName + "/" + item.Name
		}
		parts = append(parts, fmt.Sprintf("%s · %s", ref, FormatBytes(item.Size)))
	}
	notice := "[Saved: " + strings.Join(parts, ", ")
	if mode == RecoveryURIAndShell {
		if len(items) == 1 {
			notice += "; shell: $" + EnvVar + "/" + AutoDirName + "/" + items[0].Name
		} else {
			notice += "; shell: $" + EnvVar + "/" + AutoDirName + "/"
		}
	}
	return notice + "]"
}

// FormatNotSavedNotice formats the short unavailable notice appended when overflow saving fails.
func FormatNotSavedNotice(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "unavailable"
	}
	return "[Full output not saved: " + reason + "]"
}

type pendingStage struct {
	ext       string
	stagePath string
	size      int64
}

type streamState struct {
	ext              string
	preview          bytes.Buffer
	previewTruncated bool
	totalBytes       int64
	stageFile        *os.File
	stagePath        string
}

// ShellCapture captures bounded in-memory previews for stdout and stderr while
// lazily streaming overflowing streams to private staging files under a shared
// 128 MiB combined cap.
type ShellCapture struct {
	scope        *Scope
	previewLimit int64

	mu            sync.Mutex
	stdout        streamState
	stderr        streamState
	combinedBytes int64
	swept         bool
	aborted       bool
	abortReason   string
	discarded     bool
}

// NewShellCapture creates a coordinated stdout/stderr capture bound to scope.
func (s *Scope) NewShellCapture(previewLimit int64) *ShellCapture {
	if previewLimit < 0 {
		previewLimit = 0
	}
	return &ShellCapture{
		scope:        s,
		previewLimit: previewLimit,
		stdout:       streamState{ext: "stdout"},
		stderr:       streamState{ext: "stderr"},
	}
}

type streamWriter struct {
	capture *ShellCapture
	state   *streamState
}

func (w streamWriter) Write(p []byte) (int, error) { return w.capture.writeStream(w.state, p) }

func (c *ShellCapture) Stdout() io.Writer { return streamWriter{capture: c, state: &c.stdout} }
func (c *ShellCapture) Stderr() io.Writer { return streamWriter{capture: c, state: &c.stderr} }
func (c *ShellCapture) StdoutPreview() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stdout.preview.String()
}
func (c *ShellCapture) StderrPreview() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stderr.preview.String()
}
func (c *ShellCapture) StdoutTruncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stdout.previewTruncated
}
func (c *ShellCapture) StderrTruncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stderr.previewTruncated
}

func (c *ShellCapture) writeStream(st *streamState, p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if int64(st.preview.Len()) < c.previewLimit {
		rem := int(c.previewLimit - int64(st.preview.Len()))
		if len(p) <= rem {
			st.preview.Write(p)
		} else {
			st.preview.Write(p[:rem])
			st.previewTruncated = true
		}
	} else {
		st.previewTruncated = true
	}

	st.totalBytes += int64(len(p))
	c.combinedBytes += int64(len(p))
	if c.aborted || c.discarded || c.scope == nil {
		return len(p), nil
	}
	if c.combinedBytes > c.scope.maxCombinedBytes {
		c.abortLocked("exceeded 128 MiB limit")
		return len(p), nil
	}
	if !st.previewTruncated && st.stageFile == nil {
		return len(p), nil
	}
	if st.stageFile == nil {
		if !c.ensureOverflowCapacityLocked() {
			return len(p), nil
		}
		f, path, err := c.scope.createStagingFile(st.ext)
		if err != nil {
			c.abortLocked(classifyWriteError(err))
			return len(p), nil
		}
		st.stageFile, st.stagePath = f, path
		if priorLen := st.totalBytes - int64(len(p)); priorLen > 0 {
			prefix := st.preview.Bytes()
			if int64(len(prefix)) > priorLen {
				prefix = prefix[:priorLen]
			}
			if _, err := st.stageFile.Write(prefix); err != nil {
				c.abortLocked(classifyWriteError(err))
				return len(p), nil
			}
		}
	}
	if _, err := st.stageFile.Write(p); err != nil {
		c.abortLocked(classifyWriteError(err))
	}
	return len(p), nil
}

func (c *ShellCapture) ensureOverflowCapacityLocked() bool {
	if c.swept {
		return true
	}
	c.swept = true
	if reason := c.scope.checkOverflowCapacity(); reason != "" {
		c.abortLocked(reason)
		return false
	}
	return true
}

func (c *ShellCapture) abortLocked(reason string) {
	if !c.aborted {
		c.aborted = true
		c.abortReason = reason
	}
	c.cleanupStagingLocked()
}

func (c *ShellCapture) cleanupStagingLocked() {
	cleanupStreamStaging(&c.stdout)
	cleanupStreamStaging(&c.stderr)
}

func cleanupStreamStaging(st *streamState) {
	if st.stageFile != nil {
		unlockFile(st.stageFile)
		_ = st.stageFile.Close()
		st.stageFile = nil
	}
	if st.stagePath != "" {
		_ = os.Remove(st.stagePath)
		unregisterActiveStaging(st.stagePath)
		st.stagePath = ""
	}
}

// Discard removes any staged files and releases active-writer registrations.
func (c *ShellCapture) Discard() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.discarded = true
	c.cleanupStagingLocked()
}

// Publish atomically publishes complete nonempty streams if anything was cut.
func (c *ShellCapture) Publish(ctx context.Context, recovery RecoveryMode, engineCut bool) string {
	if c == nil || recovery == RecoveryNone {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.stdout.previewTruncated && !c.stderr.previewTruncated && !engineCut {
		c.cleanupStagingLocked()
		return ""
	}
	if c.aborted {
		c.cleanupStagingLocked()
		return FormatNotSavedNotice(c.abortReason)
	}
	if reason := cancelReason(ctx, "command"); reason != "" {
		c.cleanupStagingLocked()
		return FormatNotSavedNotice(reason)
	}
	if c.stdout.totalBytes == 0 && c.stderr.totalBytes == 0 {
		c.cleanupStagingLocked()
		return ""
	}
	if c.combinedBytes > c.scope.maxCombinedBytes {
		c.cleanupStagingLocked()
		return FormatNotSavedNotice("exceeded 128 MiB limit")
	}
	if !c.ensureOverflowCapacityLocked() {
		c.cleanupStagingLocked()
		return FormatNotSavedNotice(c.abortReason)
	}

	var pending []pendingStage
	for _, st := range []*streamState{&c.stdout, &c.stderr} {
		if st.totalBytes == 0 {
			cleanupStreamStaging(st)
			continue
		}
		if st.stageFile == nil {
			path, err := c.scope.stageMemoryBytes(st.ext, st.preview.Bytes())
			if err != nil {
				c.cleanupStagingLocked()
				return FormatNotSavedNotice(classifyWriteError(err))
			}
			st.stagePath = path
		} else {
			if err := finalizeStagingFile(st.stageFile); err != nil {
				st.stageFile = nil
				c.cleanupStagingLocked()
				return FormatNotSavedNotice(classifyWriteError(err))
			}
			st.stageFile = nil
		}
		pending = append(pending, pendingStage{ext: st.ext, stagePath: st.stagePath, size: st.totalBytes})
	}
	c.stdout.stagePath, c.stderr.stagePath = "", ""
	return c.scope.publishStaged(ctx, pending, recovery)
}

// SaveText atomically saves one complete text payload (such as a read_url body)
// into auto/<N>.<ext> and returns the formatted receipt or not-saved notice.
func (s *Scope) SaveText(ctx context.Context, ext, content string, recovery RecoveryMode) string {
	if s == nil || recovery == RecoveryNone || content == "" {
		return ""
	}
	if reason := cancelReason(ctx, "request"); reason != "" {
		return FormatNotSavedNotice(reason)
	}
	if int64(len(content)) > s.maxCombinedBytes {
		return FormatNotSavedNotice("exceeded 128 MiB limit")
	}
	if reason := s.checkOverflowCapacity(); reason != "" {
		return FormatNotSavedNotice(reason)
	}
	stagePath, err := s.stageMemoryBytes(ext, []byte(content))
	if err != nil {
		return FormatNotSavedNotice(classifyWriteError(err))
	}
	return s.publishStaged(ctx, []pendingStage{{ext: ext, stagePath: stagePath, size: int64(len(content))}}, recovery)
}

func (s *Scope) stageMemoryBytes(ext string, data []byte) (string, error) {
	f, path, err := s.createStagingFile(ext)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		unlockFile(f)
		_ = f.Close()
		_ = os.Remove(path)
		unregisterActiveStaging(path)
		return "", err
	}
	if err := finalizeStagingFile(f); err != nil {
		_ = os.Remove(path)
		unregisterActiveStaging(path)
		return "", err
	}
	return path, nil
}

func (s *Scope) checkOverflowCapacity() string {
	res, err := Sweep(s.userRoot, s.sweepConfig)
	if err != nil {
		return "scratch verification failed"
	}
	if !res.CanAutoSave {
		return "scratch cleanup target full of recent receipts"
	}
	return ""
}

func (s *Scope) publishStaged(ctx context.Context, pending []pendingStage, recovery RecoveryMode) string {
	cleanupAll := func(published []string) {
		for _, p := range published {
			_ = os.Remove(p)
		}
		for _, pf := range pending {
			_ = os.Remove(pf.stagePath)
			unregisterActiveStaging(pf.stagePath)
		}
	}
	if len(pending) == 0 {
		return ""
	}
	if s.reserveNumber == nil {
		cleanupAll(nil)
		return FormatNotSavedNotice("session counter unavailable")
	}
	num, err := s.reserveNumber(ctx)
	if err != nil || num <= 0 {
		cleanupAll(nil)
		return FormatNotSavedNotice("could not reserve spill number")
	}
	autoDir, err := s.EnsureAutoDir()
	if err != nil {
		cleanupAll(nil)
		return FormatNotSavedNotice("scratch verification failed")
	}

	pubNow := s.now()
	var (
		published []string
		items     []SavedItem
	)
	for _, pf := range pending {
		name := fmt.Sprintf("%d.%s", num, pf.ext)
		dest := filepath.Join(autoDir, name)
		if err := os.Rename(pf.stagePath, dest); err != nil {
			cleanupAll(published)
			return FormatNotSavedNotice(classifyWriteError(err))
		}
		// Refresh mtime at publication so the 5-minute grace window runs from
		// publication even after a long-running command whose last write was earlier.
		_ = os.Chtimes(dest, pubNow, pubNow)
		unregisterActiveStaging(pf.stagePath)
		published = append(published, dest)
		items = append(items, SavedItem{Name: name, Size: pf.size})
	}
	s.Touch()
	return FormatSavedNotice(recovery, items)
}

func finalizeStagingFile(f *os.File) error {
	if err := f.Sync(); err != nil {
		unlockFile(f)
		_ = f.Close()
		return err
	}
	unlockFile(f)
	return f.Close()
}

func (s *Scope) createStagingFile(ext string) (*os.File, string, error) {
	autoDir, err := s.EnsureAutoDir()
	if err != nil {
		return nil, "", err
	}
	f, err := os.CreateTemp(autoDir, fmt.Sprintf("%s%d-*.%s", stagingPrefix, os.Getpid(), ext))
	if err != nil {
		return nil, "", err
	}
	path := f.Name()
	registerActiveStaging(path)
	if locked, lerr := tryLockFile(f); lerr != nil || !locked {
		_ = f.Close()
		_ = os.Remove(path)
		unregisterActiveStaging(path)
		if lerr != nil {
			return nil, "", lerr
		}
		return nil, "", errors.New("could not lock staging file")
	}
	return f, path, nil
}

func cancelReason(ctx context.Context, kind string) string {
	if ctx == nil || ctx.Err() == nil {
		return ""
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return kind + " timed out"
	}
	return kind + " canceled"
}

func classifyWriteError(err error) string {
	if err == nil {
		return "write failed"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "no space left") || strings.Contains(msg, "enospc") || strings.Contains(msg, "disk full") {
		return "disk full"
	}
	return "write failed"
}
