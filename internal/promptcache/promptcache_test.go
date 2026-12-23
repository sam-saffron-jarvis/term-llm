package promptcache

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

type fixture struct {
	*testing.T
	store session.Store
	clock time.Time
}

func newFixture(t *testing.T) *fixture {
	store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Create(t.Context(), &session.Session{ID: "chat", Provider: "anthropic", Model: "claude-opus-5-6"}); err != nil {
		t.Fatal(err)
	}
	f := &fixture{T: t, store: store, clock: time.UnixMilli(1_000_000)}
	previous := now
	now = func() time.Time { return f.clock }
	t.Cleanup(func() { now = previous })
	return f
}

// request sends one request after a pause and reports whether it used an hour.
func (f *fixture) request(pause time.Duration, defaultMode string) bool {
	f.Helper()
	f.clock = f.clock.Add(pause)
	return core.UseExtendedPromptCache(Bind(f.Context(), f.store, "chat", defaultMode), core.Request{SessionID: "chat"})
}

func (f *fixture) command(value string) Status {
	f.Helper()
	status, err := Command(f.Context(), f.store, "chat", "auto", true, value, 120_400)
	if err != nil {
		f.Fatal(err)
	}
	return status
}

func TestAutoMovesToAnHourAfterTheFirstLongPause(t *testing.T) {
	f := newFixture(t)
	for i, step := range []struct {
		pause time.Duration
		want  bool
	}{{0, false}, {4 * time.Minute, false}, {6 * time.Minute, true}, {time.Second, true}} {
		if got := f.request(step.pause, "auto"); got != step.want {
			t.Fatalf("request %d: 1h = %v, want %v", i, got, step.want)
		}
	}
}

func TestConfiguredDefaultAppliesUntilTheChatChooses(t *testing.T) {
	f := newFixture(t)
	if !f.request(0, "1h") {
		t.Fatal("configured 1h ignored")
	}
	f.command("5m")
	if f.request(time.Hour, "1h") {
		t.Fatal("chat setting did not override the default")
	}
}

func TestOnlyTheChatsOwnRequestsAreExtended(t *testing.T) {
	f := newFixture(t)
	ctx := Bind(f.Context(), f.store, "chat", "1h")
	for name, req := range map[string]core.Request{
		"sub-agent": {SessionID: "child"},
		"helper":    {SessionID: "chat", Ephemeral: true},
		"unnamed":   {},
	} {
		if core.UseExtendedPromptCache(ctx, req) {
			t.Errorf("%s request used a 1-hour cache", name)
		}
	}
	if core.UseExtendedPromptCache(context.Background(), core.Request{SessionID: "chat"}) {
		t.Error("unbound request used a 1-hour cache")
	}
}

func TestCommandReportsAndWarns(t *testing.T) {
	f := newFixture(t)
	if got := f.command(""); got.Mode != "auto" || got.Active != "5m" || !strings.Contains(got.Message, "now 5 minutes") {
		t.Fatalf("status = %+v", got)
	}
	// Nothing is cached yet, so there is nothing to rewrite.
	if got := f.command("1h"); strings.Contains(got.Message, "rewrites") {
		t.Fatalf("warned without a cache: %+v", got)
	}
	f.command("5m")
	f.request(0, "auto")
	if got := f.command("1H"); got.Mode != "1h" || !strings.Contains(got.Message, "rewrites about 120K cached tokens") {
		t.Fatalf("no rewrite warning: %+v", got)
	}
	if got := f.command("5m"); strings.Contains(got.Message, "rewrites") {
		t.Fatalf("shortening warned: %+v", got)
	}

	// After a pause the cache is gone, so auto and 1h cost the same.
	f.command("auto")
	f.clock = f.clock.Add(10 * time.Minute)
	if got := f.command(""); got.Active != "1h" {
		t.Fatalf("idle auto status = %+v", got)
	}
	if got := f.command("1h"); strings.Contains(got.Message, "rewrites") {
		t.Fatalf("warned about an expired cache: %+v", got)
	}
}

func TestAutoKeepsWhatItLearnedOnlyWhileSelected(t *testing.T) {
	f := newFixture(t)
	f.request(0, "auto")
	f.request(10*time.Minute, "auto")
	if got := f.command("auto"); got.Active != "1h" {
		t.Fatalf("reselecting auto forgot the pause: %+v", got)
	}
	f.command("5m")
	if got := f.command("auto"); got.Active != "5m" {
		t.Fatalf("auto after a fixed lifetime = %+v", got)
	}
}

func TestCommandErrors(t *testing.T) {
	f := newFixture(t)
	if _, err := Command(f.Context(), f.store, "chat", "auto", false, "1h", 0); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unsupported error = %v", err)
	}
	for _, tc := range []struct {
		store     session.Store
		id, value string
		want      string
	}{
		{f.store, "chat", "2h", Usage},
		{f.store, "missing", "1h", "isn't saved yet"},
		{&session.NoopStore{}, "chat", "1h", "unavailable"},
	} {
		if _, err := Command(f.Context(), tc.store, tc.id, "auto", true, tc.value, 0); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Command(%s, %q) error = %v, want %q", tc.id, tc.value, err, tc.want)
		}
	}
}

// Keeping the cache alive during a slow tool closes the gap auto looks for. A
// pause of the person still counts.
func TestWarmedToolWaitIsNoPause(t *testing.T) {
	f := newFixture(t)
	f.request(0, "auto")
	ctx := Bind(f.Context(), f.store, "chat", "auto")
	core.NotePromptCacheUse(ctx, core.Request{SessionID: "chat"}, f.clock.Add(270*time.Second))
	core.NotePromptCacheUse(ctx, core.Request{SessionID: "child"}, f.clock.Add(time.Hour))
	if f.request(8*time.Minute, "auto") {
		t.Fatal("a warmed wait moved the chat to an hour")
	}
	// An older use never moves the last request back.
	core.NotePromptCacheUse(ctx, core.Request{SessionID: "chat"}, f.clock.Add(-time.Hour))
	if f.request(4*time.Minute, "auto") {
		t.Fatal("a stale use counted as a pause")
	}
	if !f.request(6*time.Minute, "auto") {
		t.Fatal("a real pause no longer moves the chat to an hour")
	}
}
