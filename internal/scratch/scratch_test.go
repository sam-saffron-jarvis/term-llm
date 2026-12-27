package scratch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func newTestScope(t *testing.T, root, storeID, sessionID string, counter *atomic.Int64, mutate ...func(*ScopeOptions)) *Scope {
	t.Helper()
	opts := ScopeOptions{
		UserRoot:      root,
		StoreIdentity: storeID,
		SessionID:     sessionID,
		ReserveNumber: func(context.Context) (int64, error) {
			return counter.Add(1), nil
		},
	}
	for _, fn := range mutate {
		fn(&opts)
	}
	scope, err := NewScope(opts)
	must.NoErr(t, err)
	return scope
}

func TestParseRefAndAutoName(t *testing.T) {
	valid := []struct {
		raw    string
		name   string
		isAuto bool
	}{
		{"spill://1.stdout", "1.stdout", true},
		{"spill://42.stderr", "42.stderr", true},
		{"spill://999.txt", "999.txt", true},
		{"spill://page.md", "page.md", false},
		{"spill://tests.log", "tests.log", false},
		{"spill://0.stdout", "0.stdout", false},
		{"spill://01.stdout", "01.stdout", false},
		{"spill://1.json", "1.json", false},
	}
	for _, tc := range valid {
		got, err := ParseRef(tc.raw)
		if err != nil {
			t.Fatalf("ParseRef(%q) unexpected error: %v", tc.raw, err)
		}
		if got.Name != tc.name || got.IsAuto != tc.isAuto {
			t.Fatalf("ParseRef(%q) = %+v, want name=%q isAuto=%v", tc.raw, got, tc.name, tc.isAuto)
		}
	}

	invalid := []string{
		"not-a-ref",
		"spill://",
		"spill://.",
		"spill://..",
		"spill://auto",
		"spill://auto/1.stdout",
		"spill://sub/file.txt",
		"spill://../escape",
		"spill://a\\b",
		"spill://bad\x00name",
		"spill://bad\nname",
	}
	for _, raw := range invalid {
		if _, err := ParseRef(raw); err == nil {
			t.Fatalf("ParseRef(%q) succeeded, want error", raw)
		}
	}
}

func TestVerifyDirRejectsSymlinksAndUnsafePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions and symlinks test")
	}
	base := t.TempDir()
	var counter atomic.Int64

	t.Run("symlink root", func(t *testing.T) {
		target := filepath.Join(base, "real-root")
		must.NoErr(t, os.Mkdir(target, 0o700))
		linkRoot := filepath.Join(base, "link-root")
		must.NoErr(t, os.Symlink(target, linkRoot))

		scope := newTestScope(t, linkRoot, "store", "sess-1", &counter)
		if _, err := scope.EnsureDir(); err == nil {
			t.Fatal("EnsureDir succeeded on symlink root")
		}
		if _, err := scope.ResolveRef("spill://page.md", true); err == nil {
			t.Fatal("ResolveRef write succeeded on symlink root")
		}
	})

	t.Run("world writable root", func(t *testing.T) {
		badRoot := filepath.Join(base, "bad-perms")
		must.NoErr(t, os.Mkdir(badRoot, 0o755))
		must.NoErr(t, os.Chmod(badRoot, 0o755))

		scope := newTestScope(t, badRoot, "store", "sess-2", &counter)
		if _, err := scope.EnsureDir(); err == nil {
			t.Fatal("EnsureDir succeeded on 0755 root")
		}
	})

	t.Run("symlink target in scratch", func(t *testing.T) {
		root := filepath.Join(base, "good-root")
		scope := newTestScope(t, root, "store", "sess-3", &counter)
		dir, err := scope.EnsureDir()
		must.NoErr(t, err)

		secret := filepath.Join(base, "outside.txt")
		must.NoErr(t, os.WriteFile(secret, []byte("secret"), 0o600))
		must.NoErr(t, os.Symlink(secret, filepath.Join(dir, "leak.txt")))

		if _, err := scope.ResolveRef("spill://leak.txt", false); err == nil {
			t.Fatal("ResolveRef read followed symlink in scratch")
		}
		if _, err := scope.ResolveRef("spill://leak.txt", true); err == nil {
			t.Fatal("ResolveRef write accepted symlink in scratch")
		}
		if in, _, err := scope.ClassifyDirectPath(filepath.Join(dir, "leak.txt"), secret, false); !in || err == nil {
			t.Fatalf("ClassifyDirectPath symlink = (%v, %v), want (true, error)", in, err)
		}
	})
}

func TestAutoNeverFallsBackToManualAndRejectsAutoWrite(t *testing.T) {
	root := filepath.Join(t.TempDir(), "user-root")
	var counter atomic.Int64
	scope := newTestScope(t, root, "store", "sess-1", &counter)

	// Reject spill://auto before any directory exists and confirm nothing was created.
	if _, err := scope.ResolveRef("spill://auto", true); err == nil {
		t.Fatal("ResolveRef write(spill://auto) succeeded")
	}
	if _, err := scope.ResolveRef("spill://auto", false); err == nil {
		t.Fatal("ResolveRef read(spill://auto) succeeded")
	}
	if _, err := os.Stat(scope.Dir()); !os.IsNotExist(err) {
		t.Fatalf("rejected spill://auto created directory: %v", err)
	}

	// Reject write to automatic name.
	if _, err := scope.ResolveRef("spill://1.stdout", true); !errors.Is(err, ErrReadOnlyAuto) {
		t.Fatalf("ResolveRef write(spill://1.stdout) = %v, want ErrReadOnlyAuto", err)
	}

	// Create a manual file named "1.stdout" in the scratch root; spill://1.stdout must stay unavailable.
	dir, err := scope.EnsureDir()
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "1.stdout"), []byte("manual spoof"), 0o600))
	if _, err := scope.ResolveRef("spill://1.stdout", false); !os.IsNotExist(err) {
		t.Fatalf("ResolveRef read(spill://1.stdout) = %v, want os.ErrNotExist", err)
	}

	// Direct path restrictions mirror spill://.
	autoDir, err := scope.EnsureAutoDir()
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(filepath.Join(autoDir, "1.stdout"), []byte("real auto"), 0o600))
	must.NoErr(t, os.WriteFile(filepath.Join(autoDir, ".stage-123-abc.stdout"), []byte("staging"), 0o600))

	if in, _, err := scope.ClassifyDirectPath(filepath.Join(autoDir, "1.stdout"), filepath.Join(autoDir, "1.stdout"), true); !in || !errors.Is(err, ErrReadOnlyAuto) {
		t.Fatalf("direct write to auto/1.stdout = (%v, %v), want (true, ErrReadOnlyAuto)", in, err)
	}
	if in, _, err := scope.ClassifyDirectPath(filepath.Join(autoDir, ".stage-123-abc.stdout"), filepath.Join(autoDir, ".stage-123-abc.stdout"), false); !in || err == nil {
		t.Fatalf("direct read of staging file = (%v, %v), want (true, err)", in, err)
	}
	if in, _, err := scope.ClassifyDirectPath(filepath.Join(dir, "sub", "file.txt"), filepath.Join(dir, "sub", "file.txt"), true); !in || err == nil {
		t.Fatalf("direct write to subdir = (%v, %v), want (true, err)", in, err)
	}
	in, rf, err := scope.ClassifyDirectPath(filepath.Join(autoDir, "1.stdout"), filepath.Join(autoDir, "1.stdout"), false)
	if !in || err != nil || !rf.IsAuto || rf.Name != "1.stdout" {
		t.Fatalf("direct read of auto/1.stdout = (%v, %+v, %v)", in, rf, err)
	}
}

func TestShellCaptureThresholdsExactCapAndOverflowDrain(t *testing.T) {
	ctx := context.Background()

	t.Run("small result stays in memory with no file or counter increment", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "root")
		var counter atomic.Int64
		scope := newTestScope(t, root, "store", "sess-small", &counter)

		cap := scope.NewShellCapture(50 * 1024)
		defer cap.Discard()
		_, err := io.WriteString(cap.Stdout(), "small output\n")
		must.NoErr(t, err)
		notice := cap.Publish(ctx, RecoveryURI, false)
		if notice != "" || counter.Load() != 0 {
			t.Fatalf("notice=%q counter=%d, want empty and 0", notice, counter.Load())
		}
		if _, err := os.Stat(scope.Dir()); !os.IsNotExist(err) {
			t.Fatalf("small result created scratch dir: %v", err)
		}
	})

	t.Run("engine-only 30 KiB saves from memory with exact bytes", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "root")
		var counter atomic.Int64
		scope := newTestScope(t, root, "store", "sess-30k", &counter)

		payload := bytes.Repeat([]byte("A"), 30*1024)
		cap := scope.NewShellCapture(50 * 1024)
		defer cap.Discard()
		_, err := cap.Stdout().Write(payload)
		must.NoErr(t, err)
		if cap.StdoutTruncated() {
			t.Fatal("30 KiB should not truncate 50 KiB shell buffer")
		}
		notice := cap.Publish(ctx, RecoveryURI, true)
		if notice != "[Saved: spill://1.stdout · 30 KiB]" {
			t.Fatalf("notice = %q", notice)
		}
		got, err := os.ReadFile(filepath.Join(scope.AutoDir(), "1.stdout"))
		must.NoErr(t, err)
		if !bytes.Equal(got, payload) {
			t.Fatalf("saved bytes len=%d, want %d", len(got), len(payload))
		}
	})

	t.Run("80 KiB streams across prefix copy and saves stdout+stderr under one number", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "root")
		var counter atomic.Int64
		scope := newTestScope(t, root, "store", "sess-80k", &counter)

		outData := bytes.Repeat([]byte("0123456789abcdef"), 5*1024) // 80 KiB
		errData := bytes.Repeat([]byte("W"), 4*1024)                // 4 KiB
		cap := scope.NewShellCapture(50 * 1024)
		defer cap.Discard()

		// Write in multiple chunks crossing the 50 KiB boundary.
		for off := 0; off < len(outData); off += 7000 {
			end := min(off+7000, len(outData))
			_, err := cap.Stdout().Write(outData[off:end])
			must.NoErr(t, err)
		}
		_, err := cap.Stderr().Write(errData)
		must.NoErr(t, err)

		if !cap.StdoutTruncated() || len(cap.StdoutPreview()) != 50*1024 {
			t.Fatalf("preview len=%d truncated=%v", len(cap.StdoutPreview()), cap.StdoutTruncated())
		}
		notice := cap.Publish(ctx, RecoveryURI, true)
		if notice != "[Saved: spill://1.stdout · 80 KiB, spill://1.stderr · 4 KiB]" {
			t.Fatalf("notice = %q", notice)
		}
		gotOut, err := os.ReadFile(filepath.Join(scope.AutoDir(), "1.stdout"))
		must.NoErr(t, err)
		gotErr, err := os.ReadFile(filepath.Join(scope.AutoDir(), "1.stderr"))
		must.NoErr(t, err)
		if !bytes.Equal(gotOut, outData) || !bytes.Equal(gotErr, errData) {
			t.Fatal("saved stdout or stderr did not match exact source bytes")
		}
	})

	t.Run("exact combined cap succeeds while cap+1 discards staging and continues draining", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "root")
		var counter atomic.Int64
		const testCap = 128 * 1024
		scope := newTestScope(t, root, "store", "sess-cap", &counter, func(o *ScopeOptions) {
			o.MaxCombinedBytes = testCap
		})

		// Exact cap: 64 KiB stdout + 64 KiB stderr = 128 KiB -> succeeds.
		capExact := scope.NewShellCapture(16 * 1024)
		defer capExact.Discard()
		_, err := capExact.Stdout().Write(bytes.Repeat([]byte("a"), testCap/2))
		must.NoErr(t, err)
		_, err = capExact.Stderr().Write(bytes.Repeat([]byte("b"), testCap/2))
		must.NoErr(t, err)
		notice := capExact.Publish(ctx, RecoveryURI, true)
		if notice != "[Saved: spill://1.stdout · 64 KiB, spill://1.stderr · 64 KiB]" {
			t.Fatalf("exact cap notice = %q", notice)
		}

		// Cap + 1 byte: must continue accepting writes (draining) and discard staging without incrementing counter.
		capOver := scope.NewShellCapture(16 * 1024)
		defer capOver.Discard()
		_, err = capOver.Stdout().Write(bytes.Repeat([]byte("x"), testCap/2))
		must.NoErr(t, err)
		_, err = capOver.Stderr().Write(bytes.Repeat([]byte("y"), testCap/2+1))
		must.NoErr(t, err)
		// Additional writes after cap must still drain cleanly with nil error.
		n, err := capOver.Stdout().Write([]byte("trailing bytes"))
		if err != nil || n != len("trailing bytes") {
			t.Fatalf("post-cap drain write = (%d, %v)", n, err)
		}
		notice = capOver.Publish(ctx, RecoveryURI, true)
		if !strings.Contains(notice, "not saved") || !strings.Contains(notice, "128 MiB") {
			t.Fatalf("over-cap notice = %q", notice)
		}
		if counter.Load() != 1 {
			t.Fatalf("over-cap spill consumed counter: got %d, want 1", counter.Load())
		}
		entries, err := os.ReadDir(scope.AutoDir())
		must.NoErr(t, err)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), stagingPrefix) {
				t.Fatalf("leftover staging file after cap overflow: %s", e.Name())
			}
		}
	})

	t.Run("shell-only recovery formats shell path notice", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "root")
		var counter atomic.Int64
		scope := newTestScope(t, root, "store", "sess-shell-only", &counter)
		notice := scope.SaveText(ctx, "txt", strings.Repeat("z", 2048), RecoveryShellPath)
		if notice != "[Saved: $TERM_LLM_SCRATCH/auto/1.txt · 2 KiB]" {
			t.Fatalf("shell-only notice = %q", notice)
		}
	})
}

func TestSweepEvictionGraceActiveWritersManualPreservationAndIdleDirs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	must.NoErr(t, os.Mkdir(root, 0o700))

	now := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	var counter atomic.Int64
	sA := newTestScope(t, root, "store", "sess-A", &counter, func(o *ScopeOptions) { o.Now = func() time.Time { return now } })
	sB := newTestScope(t, root, "store", "sess-B", &counter, func(o *ScopeOptions) { o.Now = func() time.Time { return now } })
	sIdle := newTestScope(t, root, "store", "sess-idle", &counter, func(o *ScopeOptions) { o.Now = func() time.Time { return now } })

	autoA, err := sA.EnsureAutoDir()
	must.NoErr(t, err)
	autoB, err := sB.EnsureAutoDir()
	must.NoErr(t, err)
	idleDir, err := sIdle.EnsureDir()
	must.NoErr(t, err)

	// Manual file in sA (huge compared to target) must never count or be evicted under pressure.
	manualA := filepath.Join(sA.Dir(), "tests.log")
	must.NoErr(t, os.WriteFile(manualA, bytes.Repeat([]byte("M"), 5000), 0o600))

	// Expired auto file (>30 days)
	expired := filepath.Join(autoA, "1.stdout")
	must.NoErr(t, os.WriteFile(expired, bytes.Repeat([]byte("e"), 500), 0o600))
	must.NoErr(t, os.Chtimes(expired, now.Add(-31*24*time.Hour), now.Add(-31*24*time.Hour)))

	// Two evictable files (>5 min, <30 days): old1 (20m ago, 600B), old2 (10m ago, 600B)
	old1 := filepath.Join(autoA, "2.stdout")
	must.NoErr(t, os.WriteFile(old1, bytes.Repeat([]byte("1"), 600), 0o600))
	must.NoErr(t, os.Chtimes(old1, now.Add(-20*time.Minute), now.Add(-20*time.Minute)))

	old2 := filepath.Join(autoB, "1.stdout")
	must.NoErr(t, os.WriteFile(old2, bytes.Repeat([]byte("2"), 600), 0o600))
	must.NoErr(t, os.Chtimes(old2, now.Add(-10*time.Minute), now.Add(-10*time.Minute)))

	// Fresh protected receipt (2m ago, 500B) -> within 5-minute grace window!
	fresh := filepath.Join(autoB, "2.stdout")
	must.NoErr(t, os.WriteFile(fresh, bytes.Repeat([]byte("f"), 500), 0o600))
	must.NoErr(t, os.Chtimes(fresh, now.Add(-2*time.Minute), now.Add(-2*time.Minute)))

	// Active writer staging file (locked & registered) -> must be spared even if mtime is old!
	activeStage, activePath, err := sA.createStagingFile("stdout")
	must.NoErr(t, err)
	_, err = activeStage.Write(bytes.Repeat([]byte("w"), 300))
	must.NoErr(t, err)
	must.NoErr(t, os.Chtimes(activePath, now.Add(-2*time.Hour), now.Add(-2*time.Hour)))
	defer func() {
		unlockFile(activeStage)
		_ = activeStage.Close()
		unregisterActiveStaging(activePath)
		_ = os.Remove(activePath)
	}()

	// Idle session dir (31 days old) containing a symlink pointing to an external file!
	externalVictim := filepath.Join(t.TempDir(), "do-not-delete.txt")
	must.NoErr(t, os.WriteFile(externalVictim, []byte("precious"), 0o600))
	if runtime.GOOS != "windows" {
		must.NoErr(t, os.Symlink(externalVictim, filepath.Join(idleDir, "escape-link")))
	}
	idleFile := filepath.Join(idleDir, "old.log")
	must.NoErr(t, os.WriteFile(idleFile, []byte("stale"), 0o600))
	oldTime := now.Add(-31 * 24 * time.Hour)
	must.NoErr(t, os.Chtimes(idleFile, oldTime, oldTime))
	must.NoErr(t, os.Chtimes(idleDir, oldTime, oldTime))

	// Another 31-day-old session dir whose activity is refreshed by reading its file must survive!
	sTouched := newTestScope(t, root, "store", "sess-touched", &counter, func(o *ScopeOptions) { o.Now = func() time.Time { return now } })
	touchedDir, err := sTouched.EnsureDir()
	must.NoErr(t, err)
	touchedFile := filepath.Join(touchedDir, "note.txt")
	must.NoErr(t, os.WriteFile(touchedFile, []byte("keep-me"), 0o600))
	must.NoErr(t, os.Chtimes(touchedFile, oldTime, oldTime))
	must.NoErr(t, os.Chtimes(touchedDir, oldTime, oldTime))
	_, err = sTouched.ResolveRef("spill://note.txt", false)
	must.NoErr(t, err)

	// Unrelated private subdirectory in userRoot (not a 32-hex derived session dir) must never be swept.
	unrelatedDir := filepath.Join(root, "unrelated-private-dir")
	must.NoErr(t, os.Mkdir(unrelatedDir, 0o700))
	unrelatedFile := filepath.Join(unrelatedDir, "keep.txt")
	must.NoErr(t, os.WriteFile(unrelatedFile, []byte("keep"), 0o600))
	must.NoErr(t, os.Chtimes(unrelatedFile, oldTime, oldTime))
	must.NoErr(t, os.Chtimes(unrelatedDir, oldTime, oldTime))

	// Target = 1500 bytes: protected = 500 (fresh) + 300 (active) = 800.
	// With old1 (600) + old2 (600) = 2000 > 1500 -> evict oldest (old1) -> remaining = 1400 <= 1500!
	res, err := Sweep(root, SweepConfig{
		TargetBytes: 1500,
		MaxAge:      30 * 24 * time.Hour,
		GraceWindow: 5 * time.Minute,
		Now:         func() time.Time { return now },
	})
	must.NoErr(t, err)

	if !res.CanAutoSave || res.ProtectedBytes != 800 || res.RemainingBytes != 1400 {
		t.Fatalf("Sweep result = %+v, want CanAutoSave=true Protected=800 Remaining=1400", res)
	}
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Fatal("expired file survived")
	}
	if _, err := os.Stat(old1); !os.IsNotExist(err) {
		t.Fatal("oldest file under pressure survived")
	}
	if _, err := os.Stat(old2); err != nil {
		t.Fatalf("newer evictable file was over-evicted: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("grace-window receipt was evicted: %v", err)
	}
	if _, err := os.Stat(activePath); err != nil {
		t.Fatalf("active staging writer was evicted: %v", err)
	}
	if _, err := os.Stat(manualA); err != nil {
		t.Fatalf("manual file was evicted under pressure: %v", err)
	}
	if _, err := os.Stat(idleDir); !os.IsNotExist(err) {
		t.Fatal("31-day idle session dir survived")
	}
	if _, err := os.Stat(externalVictim); err != nil {
		t.Fatalf("idle dir sweep followed symlink and deleted external file: %v", err)
	}
	if _, err := os.Stat(touchedFile); err != nil {
		t.Fatalf("activity-refreshed session dir was wrongly evicted: %v", err)
	}
	if _, err := os.Stat(unrelatedFile); err != nil {
		t.Fatalf("sweep touched unrelated private directory in userRoot: %v", err)
	}

	// Now lower target below protectedBytes (800): must NOT evict fresh/active, and must report CanAutoSave=false!
	tightScope := newTestScope(t, root, "store", "sess-A", &counter, func(o *ScopeOptions) {
		o.Now = func() time.Time { return now }
		o.SweepConfig = SweepConfig{TargetBytes: 700, MaxAge: 30 * 24 * time.Hour, GraceWindow: 5 * time.Minute}
	})
	notice := tightScope.SaveText(context.Background(), "txt", "new-overflow-body", RecoveryURI)
	if !strings.HasPrefix(notice, "[Full output not saved:") {
		t.Fatalf("SaveText under protected pressure = %q, want not-saved notice", notice)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("protected fresh receipt evicted under tight target: %v", err)
	}
	if _, err := os.Stat(activePath); err != nil {
		t.Fatalf("active staging file evicted under tight target: %v", err)
	}
}

func TestConcurrentSavesAndSweepsRace(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	var counter atomic.Int64
	scope := newTestScope(t, root, "store", "sess-race", &counter, func(o *ScopeOptions) {
		o.SweepConfig = SweepConfig{TargetBytes: 512 * 1024, GraceWindow: 5 * time.Minute, MaxAge: 30 * 24 * time.Hour}
	})

	ctx := context.Background()
	const workers = 12
	var wg sync.WaitGroup
	notices := make([]string, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				cap := scope.NewShellCapture(1024)
				defer cap.Discard()
				var streamWG sync.WaitGroup
				streamWG.Add(2)
				go func() {
					defer streamWG.Done()
					_, _ = cap.Stdout().Write(bytes.Repeat([]byte(fmt.Sprintf("%d", idx)), 4096))
				}()
				go func() {
					defer streamWG.Done()
					_, _ = cap.Stderr().Write(bytes.Repeat([]byte("e"), 2048))
				}()
				streamWG.Wait()
				notices[idx] = cap.Publish(ctx, RecoveryURI, true)
			} else {
				notices[idx] = scope.SaveText(ctx, "txt", strings.Repeat("t", 4096), RecoveryURI)
			}
		}(i)
	}
	// Run concurrent sweeps alongside writers.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = Sweep(root, scope.sweepConfig)
		}()
	}
	wg.Wait()

	seen := make(map[string]bool)
	for i, n := range notices {
		if !strings.HasPrefix(n, "[Saved: spill://") {
			t.Fatalf("worker %d notice = %q", i, n)
		}
		if seen[n] {
			t.Fatalf("duplicate spill receipt across concurrent workers: %q", n)
		}
		seen[n] = true
	}
	if counter.Load() != workers {
		t.Fatalf("reserved count = %d, want %d", counter.Load(), workers)
	}
}

func TestGraceWindowMeasuredFromPublicationTimeAfterLongShell(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	var counter atomic.Int64
	pubTime := time.Date(2026, 12, 27, 16, 0, 0, 0, time.UTC)
	scope := newTestScope(t, root, "store", "sess-long", &counter, func(o *ScopeOptions) {
		o.Now = func() time.Time { return pubTime }
	})

	cap := scope.NewShellCapture(1024)
	defer cap.Discard()
	_, err := cap.Stdout().Write(bytes.Repeat([]byte("L"), 4096))
	must.NoErr(t, err)

	// Simulate a long-running shell whose last write happened 10 minutes before publication.
	cap.mu.Lock()
	stagePath := cap.stdout.stagePath
	cap.mu.Unlock()
	staleWriteTime := pubTime.Add(-10 * time.Minute)
	must.NoErr(t, os.Chtimes(stagePath, staleWriteTime, staleWriteTime))

	notice := cap.Publish(context.Background(), RecoveryURI, true)
	if !strings.HasPrefix(notice, "[Saved: spill://1.stdout") {
		t.Fatalf("notice = %q", notice)
	}

	// Sweeping 1 minute after publication under tight pressure must protect 1.stdout!
	res, err := Sweep(root, SweepConfig{
		TargetBytes: 100,
		GraceWindow: 5 * time.Minute,
		MaxAge:      30 * 24 * time.Hour,
		Now:         func() time.Time { return pubTime.Add(1 * time.Minute) },
	})
	must.NoErr(t, err)
	if res.CanAutoSave || res.ProtectedBytes != 4096 {
		t.Fatalf("sweep 1m after publish = %+v, want protected=4096 CanAutoSave=false", res)
	}
	if _, err := os.Stat(filepath.Join(scope.AutoDir(), "1.stdout")); err != nil {
		t.Fatalf("newly published receipt evicted before 5m grace from publication: %v", err)
	}
}

func TestFormatSavedNoticeRecoveryModes(t *testing.T) {
	single := []SavedItem{{Name: "1.stdout", Size: 2048}}
	paired := []SavedItem{{Name: "1.stdout", Size: 2048}, {Name: "1.stderr", Size: 512}}

	cases := []struct {
		name  string
		mode  RecoveryMode
		items []SavedItem
		want  string
	}{
		{"uri single", RecoveryURI, single, "[Saved: spill://1.stdout · 2 KiB]"},
		{"uri+shell single", RecoveryURIAndShell, single, "[Saved: spill://1.stdout · 2 KiB; shell: $TERM_LLM_SCRATCH/auto/1.stdout]"},
		{"uri+shell paired", RecoveryURIAndShell, paired, "[Saved: spill://1.stdout · 2 KiB, spill://1.stderr · 512 B; shell: $TERM_LLM_SCRATCH/auto/]"},
		{"shell only", RecoveryShellPath, single, "[Saved: $TERM_LLM_SCRATCH/auto/1.stdout · 2 KiB]"},
		{"none", RecoveryNone, single, ""},
	}
	for _, tc := range cases {
		if got := FormatSavedNotice(tc.mode, tc.items); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
