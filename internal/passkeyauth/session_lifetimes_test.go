package passkeyauth

import (
	"encoding/base64"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSessionLifetimesResolve(t *testing.T) {
	got, err := SessionLifetimes{}.Resolve()
	if err != nil || got.Idle != SessionIdleLifetime || got.Absolute != SessionAbsoluteLifetime {
		t.Fatalf("defaults = %+v, %v", got, err)
	}
	for _, tc := range []struct {
		name string
		in   SessionLifetimes
		want string
	}{
		{"idle above default absolute", SessionLifetimes{Idle: 30 * 24 * time.Hour}, "exceeds absolute"},
		{"idle above absolute", SessionLifetimes{Idle: 48 * time.Hour, Absolute: 24 * time.Hour}, "exceeds absolute"},
		{"too short", SessionLifetimes{Idle: time.Second}, "at least one minute"},
		{"negative", SessionLifetimes{Absolute: -time.Hour}, "at least one minute"},
		{"above cookie cap", SessionLifetimes{Absolute: MaxSessionLifetime + time.Hour}, "maximum"},
	} {
		if _, err := tc.in.Resolve(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if _, err := newSessions(SessionsOptions{Lifetimes: SessionLifetimes{Idle: 48 * time.Hour, Absolute: 24 * time.Hour}}); err == nil {
		t.Fatal("newSessions accepted invalid lifetimes")
	}
}

func TestSessionsHonorConfiguredLifetimes(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	lifetimes := SessionLifetimes{Idle: 30 * 24 * time.Hour, Absolute: 90 * 24 * time.Hour}
	sessions, err := newSessions(SessionsOptions{Now: func() time.Time { return now }, Lifetimes: lifetimes})
	must.NoErr(t, err)
	if sessions.Lifetimes() != lifetimes {
		t.Fatalf("Lifetimes() = %+v", sessions.Lifetimes())
	}
	issued, err := sessions.Create("cred")
	must.NoErr(t, err)
	if !issued.Info.IdleExpiresAt.Equal(now.Add(lifetimes.Idle)) || !issued.Info.AbsoluteExpiresAt.Equal(now.Add(lifetimes.Absolute)) {
		t.Fatalf("issued expiries = %+v", issued.Info)
	}
	// A day without use would sign out a default session; this one survives
	// and keeps sliding while used until the absolute cap.
	for range 3 {
		now = now.Add(29 * 24 * time.Hour)
		if _, err := sessions.Authenticate(issued.Token); err != nil {
			t.Fatalf("session expired at %s: %v", now, err)
		}
	}
	now = issued.Info.AbsoluteExpiresAt
	if _, err := sessions.Authenticate(issued.Token); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("session outlived absolute lifetime: %v", err)
	}
}

func TestDurableSessionsAdoptChangedLifetimes(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(privateTempDir(t), "sessions.json")
	opts := SessionsOptions{Path: path, RPID: "hub.example", UserID: "user-handle", ValidCredential: acceptAnyCredential, Now: func() time.Time { return now }}
	sessions, err := OpenSessions(opts)
	must.NoErr(t, err)
	issued, err := sessions.Create("cred")
	must.NoErr(t, err)
	must.NoErr(t, sessions.Close())

	// Raising the lifetimes keeps sessions issued under the old defaults and
	// extends them, rather than signing every browser out.
	opts.Lifetimes = SessionLifetimes{Idle: 30 * 24 * time.Hour, Absolute: 90 * 24 * time.Hour}
	now = issued.Info.IdleExpiresAt.Add(-time.Minute)
	longer, err := OpenSessions(opts)
	must.NoErr(t, err)
	// The new idle deadline must apply even before the first request.
	now = issued.Info.IdleExpiresAt.Add(time.Hour)
	p, err := longer.Authenticate(issued.Token)
	must.NoErr(t, err, "session issued under default lifetimes was dropped")
	info, err := longer.Info(p)
	must.NoErr(t, err)
	if !info.AbsoluteExpiresAt.Equal(issued.Info.CreatedAt.Add(opts.Lifetimes.Absolute)) {
		t.Fatalf("absolute expiry not recomputed: %s", info.AbsoluteExpiresAt)
	}
	must.NoErr(t, longer.Close())

	// Shortening them applies to existing sessions on the next start.
	opts.Lifetimes = SessionLifetimes{Idle: time.Hour, Absolute: 2 * time.Hour}
	shorter, err := OpenSessions(opts)
	must.NoErr(t, err)
	defer shorter.Close()
	if shorter.Count() != 0 {
		t.Fatal("session older than the new absolute lifetime survived restart")
	}
	if _, err := shorter.Authenticate(issued.Token); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("expired session authenticated: %v", err)
	}
}

func TestDurableSessionIdleDeadlineOnRestart(t *testing.T) {
	longer := SessionLifetimes{Idle: 30 * 24 * time.Hour, Absolute: 90 * 24 * time.Hour}
	short := SessionLifetimes{Idle: time.Minute}
	for _, tc := range []struct {
		name                  string
		before, after         SessionLifetimes
		restartAt, activityAt time.Duration
		wantValid             bool
	}{
		{name: "expired idle", after: longer, restartAt: SessionIdleLifetime},
		{name: "expired absolute", before: SessionLifetimes{Idle: SessionAbsoluteLifetime}, after: longer, restartAt: SessionAbsoluteLifetime},
		{name: "shorter idle only", after: short, restartAt: time.Minute},
		{name: "short idle checkpoint", before: short, after: short, restartAt: time.Minute, activityAt: 45 * time.Second, wantValid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			opts := SessionsOptions{
				Path: filepath.Join(privateTempDir(t), "sessions.json"), RPID: "hub.example", UserID: "user-handle",
				ValidCredential: acceptAnyCredential, Now: func() time.Time { return now }, Lifetimes: tc.before,
			}
			sessions, err := OpenSessions(opts)
			must.NoErr(t, err)
			issued, err := sessions.Create("cred")
			must.NoErr(t, err)
			if tc.activityAt > 0 {
				now = now.Add(tc.activityAt)
				must.NoErr(t, must.ErrOf(sessions.Authenticate(issued.Token)))
			}
			must.NoErr(t, sessions.Close())

			now = issued.Info.CreatedAt.Add(tc.restartAt)
			opts.Lifetimes = tc.after
			reopened, err := OpenSessions(opts)
			must.NoErr(t, err)
			defer reopened.Close()
			_, err = reopened.Authenticate(issued.Token)
			if tc.wantValid && err != nil {
				t.Fatalf("recent activity was lost on restart: %v", err)
			}
			if !tc.wantValid && !errors.Is(err, ErrInvalidSession) {
				t.Fatalf("expired session survived restart: %v", err)
			}
		})
	}
}

func TestPersistedSessionRejectsInconsistentDeadlines(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	saved := persistedSessionRecord{
		ID:                 base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
		Hash:               base64.RawURLEncoding.EncodeToString(make([]byte, 32)),
		CredentialRecordID: "cred", CreatedAt: now, LastSeenAt: now,
		IdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(MaxSessionLifetime),
	}
	must.NoErr(t, must.ErrOf(decodePersistedSession(saved)), "valid maximum lifetime rejected")
	for _, tc := range []struct {
		name           string
		idle, absolute time.Time
	}{
		{"missing idle", time.Time{}, saved.AbsoluteExpiresAt},
		{"idle before activity", now.Add(-time.Minute), saved.AbsoluteExpiresAt},
		{"idle beyond absolute", saved.IdleExpiresAt, now.Add(time.Minute)},
		{"above maximum", saved.IdleExpiresAt, saved.AbsoluteExpiresAt.Add(time.Second)},
	} {
		record := saved
		record.IdleExpiresAt, record.AbsoluteExpiresAt = tc.idle, tc.absolute
		if _, err := decodePersistedSession(record); err == nil {
			t.Errorf("accepted invalid record: %s", tc.name)
		}
	}
}

func TestOpenSessionsRejectsInvalidLifetimes(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "sessions.json")
	_, err := OpenSessions(SessionsOptions{Path: path, RPID: "hub.example", UserID: "user-handle", ValidCredential: acceptAnyCredential, Lifetimes: SessionLifetimes{Idle: 48 * time.Hour, Absolute: 24 * time.Hour}})
	if err == nil {
		t.Fatal("OpenSessions accepted idle lifetime above absolute lifetime")
	}
}
