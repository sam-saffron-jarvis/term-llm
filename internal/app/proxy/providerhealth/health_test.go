package providerhealth

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/providercheck"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func New() *Tracker {
	return &Tracker{routes: map[string]routeEntry{}, nowFn: time.Now}
}

type fakeTimeoutErr struct{}

func (fakeTimeoutErr) Error() string   { return "timeout" }
func (fakeTimeoutErr) Timeout() bool   { return true }
func (fakeTimeoutErr) Temporary() bool { return true }

func TestTrackerLifecycleAnd24hExpiry(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	tr := New()
	tr.SetClock(func() time.Time { return now })

	route := RouteSpec{Name: "openai", Enabled: true, RouteFingerprint: "fp1", IdentityKey: "id1"}
	got := Evaluate(tr, []RouteSpec{route}, nil)
	if got.Status != "grey" || got.Reason != "" || got.LastSuccessMS != 0 || got.LastTestMS != 0 || got.LastTestOK != nil {
		t.Fatalf("initial state: %+v", got)
	}

	// Completed 2xx request verifies the provider.
	tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: 200, Outcome: "complete"})
	got = Evaluate(tr, []RouteSpec{route}, nil)
	if got.Status != "green" || got.Reason != "" || got.LastSuccessMS != now.UnixMilli() || got.LastSuccessSource != SourceRequest || got.LastTestMS != 0 || got.LastTestOK != nil {
		t.Fatalf("after 200 request: %+v", got)
	}

	// Still green right at 24h boundary.
	now = now.Add(SuccessTTL)
	if got = Evaluate(tr, []RouteSpec{route}, nil); got.Status != "green" {
		t.Fatalf("at 24h boundary: %+v", got)
	}

	// Stale after 24h: neutral grey with empty reason, preserving last_success_ms.
	now = now.Add(time.Second)
	got = Evaluate(tr, []RouteSpec{route}, nil)
	if got.Status != "grey" || got.Reason != "" || got.LastSuccessMS == 0 || got.LastSuccessSource != SourceRequest {
		t.Fatalf("after 24h expiry: %+v", got)
	}
}

func TestExcludesAppFailuresCancellationsIncompleteAnd4xxInput(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	tr := New()
	tr.SetClock(func() time.Time { return now })
	route := RouteSpec{Name: "openai", Enabled: true, RouteFingerprint: "fp1", IdentityKey: "id1"}

	excluded := []struct {
		name string
		obs  DispatchObservation
	}{
		{"incomplete outcome", DispatchObservation{Status: 200, Outcome: "incomplete"}},
		{"canceled outcome", DispatchObservation{Status: 200, Outcome: "canceled_or_timeout"}},
		{"revoked outcome", DispatchObservation{Status: 200, Outcome: "closed_by_revocation"}},
		{"not dispatched", DispatchObservation{Status: 502, Outcome: "not_dispatched"}},
		{"partial usage", DispatchObservation{Status: 200, Outcome: "complete", Usage: &usagetap.ObservedUsage{Usage: usagetap.Usage{Source: usagetap.Partial}}}},
		{"partial response meta", DispatchObservation{Status: 200, Outcome: "complete", ResponseMeta: &usagetap.ResponseMetadata{State: "partial", Status: "completed"}}},
		{"failed response meta", DispatchObservation{Status: 200, Outcome: "complete", ResponseMeta: &usagetap.ResponseMetadata{State: "observed", Status: "failed"}}},
		{"cancelled response meta", DispatchObservation{Status: 200, Outcome: "complete", ResponseMeta: &usagetap.ResponseMetadata{State: "observed", Status: "cancelled"}}},
		{"incomplete response meta", DispatchObservation{Status: 200, Outcome: "complete", ResponseMeta: &usagetap.ResponseMetadata{State: "observed", Status: "incomplete"}}},
		{"interaction error", DispatchObservation{Status: 200, Outcome: "complete", ResponseMeta: &usagetap.ResponseMetadata{State: "observed", Interaction: &usagetap.InteractionMetadata{ErrorCount: 1}}}},
		{"3xx redirect", DispatchObservation{Status: 307, Outcome: "complete"}},
		{"101 websocket", DispatchObservation{Status: 101, Outcome: "closed_by_client"}},
		{"400 bad input", DispatchObservation{Status: 400, Outcome: "http_error"}},
		{"404 not found", DispatchObservation{Status: 404, Outcome: "http_error"}},
		{"422 unprocessable", DispatchObservation{Status: 422, Outcome: "http_error"}},
		{"client max bytes", DispatchObservation{Status: 502, Outcome: "transport_error", TransportErr: &http.MaxBytesError{Limit: 10}}},
		{"client context canceled", DispatchObservation{Status: 502, Outcome: "transport_error", TransportErr: context.Canceled}},
	}
	for _, tc := range excluded {
		t.Run(tc.name, func(t *testing.T) {
			tr.RecordDispatch("openai", "fp1", "id1", 0, tc.obs)
			got := Evaluate(tr, []RouteSpec{route}, nil)
			if got.Status != "grey" || got.Reason != "" || got.LastSuccessMS != 0 {
				t.Fatalf("%s unexpectedly changed status: %+v", tc.name, got)
			}
		})
	}

	// Verify 4xx invalid input also never degrades a green provider.
	tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: 200, Outcome: "complete"})
	for _, code := range []int{400, 404, 405, 409, 413, 415, 422} {
		tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: code, Outcome: "http_error"})
	}
	if got := Evaluate(tr, []RouteSpec{route}, nil); got.Status != "green" || got.Reason != "" {
		t.Fatalf("4xx degraded green provider: %+v", got)
	}
}

func TestAuthErrorsOverrideSuccessAndAccountGenerationClears(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	tr := New()
	tr.SetClock(func() time.Time { return now })
	route := RouteSpec{Name: "copilot", Enabled: true, Account: "acc", RouteFingerprint: "fp1", IdentityKey: "id1", AccountGeneration: 2}
	accounts := map[string]AccountState{"acc": {State: "ready"}}

	// Verified green first.
	tr.RecordDispatch("copilot", "fp1", "id1", 2, DispatchObservation{Status: 200, Outcome: "complete"})
	if got := Evaluate(tr, []RouteSpec{route}, accounts); got.Status != "green" {
		t.Fatalf("expected green: %+v", got)
	}

	// 401 whose session was already auto-refreshed does not mark red.
	now = now.Add(time.Minute)
	tr.RecordDispatch("copilot", "fp1", "id1", 2, DispatchObservation{Status: 401, Outcome: "http_error", UpstreamAuth: "refreshed"})
	if got := Evaluate(tr, []RouteSpec{route}, accounts); got.Status != "green" {
		t.Fatalf("refreshed 401 should not flip red: %+v", got)
	}

	// Definitive 401 (refresh-limited / static rejection) overrides success immediately.
	now = now.Add(time.Minute)
	tr.RecordDispatch("copilot", "fp1", "id1", 2, DispatchObservation{Status: 401, Outcome: "http_error", UpstreamAuth: "refresh-limited"})
	got := Evaluate(tr, []RouteSpec{route}, accounts)
	if got.Status != "red" || got.Reason != "Upstream auth rejected (HTTP 401)" {
		t.Fatalf("definitive 401 did not override: %+v", got)
	}

	// Advancing the account generation clears the older generation's auth error.
	routeNextGen := route
	routeNextGen.AccountGeneration = 3
	if got = Evaluate(tr, []RouteSpec{routeNextGen}, accounts); got.Status != "green" || got.Reason != "" {
		t.Fatalf("new generation should clear old auth error: %+v", got)
	}

	// A 403 can be scoped to this resource. Repeated ones are a warning, not a key rejection.
	now = now.Add(time.Minute)
	for i, want := range []string{"green", "orange"} {
		tr.RecordDispatch("copilot", "fp1", "id1", 3, DispatchObservation{Status: 403, Outcome: "http_error"})
		if got = Evaluate(tr, []RouteSpec{routeNextGen}, accounts); got.Status != want {
			t.Fatalf("403 #%d: %+v", i+1, got)
		}
	}
	tr.RecordDispatch("copilot", "fp1", "id1", 3, DispatchObservation{Status: 401, Outcome: "http_error"})
	routeNextGen.InsecureHTTP = true
	if got = Evaluate(tr, []RouteSpec{routeNextGen}, accounts); got.Status != "red" {
		t.Fatalf("auth error masked by config warning: %+v", got)
	}
	routeNextGen.InsecureHTTP = false
	now = now.Add(23 * time.Hour)
	if got = Evaluate(tr, []RouteSpec{routeNextGen}, accounts); got.Status != "red" {
		t.Fatalf("auth error expired too early while older success still valid: %+v", got)
	}
	now = now.Add(2 * time.Hour)
	if got = Evaluate(tr, []RouteSpec{routeNextGen}, accounts); got.Status != "grey" || got.Reason != "" {
		t.Fatalf("both stale after 24h should become neutral grey: %+v", got)
	}
}

func TestTransientNonFlappingAndRecovery(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	tr := New()
	tr.SetClock(func() time.Time { return now })
	route := RouteSpec{Name: "openai", Enabled: true, RouteFingerprint: "fp1", IdentityKey: "id1"}

	// Unverified provider turns orange on first transient transport failure.
	tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: 502, Outcome: "transport_error", TransportErr: fakeTimeoutErr{}})
	got := Evaluate(tr, []RouteSpec{route}, nil)
	if got.Status != "orange" || got.Reason != "Upstream timed out" {
		t.Fatalf("unverified timeout: %+v", got)
	}

	// Transient expires back to neutral grey after TransientTTL.
	now = now.Add(TransientTTL + time.Second)
	if got = Evaluate(tr, []RouteSpec{route}, nil); got.Status != "grey" || got.Reason != "" {
		t.Fatalf("expired transient: %+v", got)
	}

	// Establish green provider.
	tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: 200, Outcome: "complete"})
	if got = Evaluate(tr, []RouteSpec{route}, nil); got.Status != "green" {
		t.Fatalf("expected green: %+v", got)
	}

	// Single transient blip does NOT flap a green provider.
	now = now.Add(time.Minute)
	tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: 503, Outcome: "http_error"})
	if got = Evaluate(tr, []RouteSpec{route}, nil); got.Status != "green" || got.Reason != "" {
		t.Fatalf("single 503 flapped green provider: %+v", got)
	}

	// A spaced-out blip past TransientTTL resets consecutive count rather than accumulating.
	now = now.Add(TransientTTL + time.Minute)
	tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: 429, Outcome: "http_error"})
	if got = Evaluate(tr, []RouteSpec{route}, nil); got.Status != "green" || got.Reason != "" {
		t.Fatalf("spaced-out blip should not accumulate: %+v", got)
	}

	// Second consecutive transient within TransientTTL degrades to orange.
	now = now.Add(time.Minute)
	tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: 502, Outcome: "http_error"})
	if got = Evaluate(tr, []RouteSpec{route}, nil); got.Status != "orange" || got.Reason != "Upstream error (HTTP 502)" {
		t.Fatalf("two consecutive transients should turn orange: %+v", got)
	}

	// A single successful request recovers immediately to green.
	now = now.Add(time.Minute)
	tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: 200, Outcome: "complete"})
	if got = Evaluate(tr, []RouteSpec{route}, nil); got.Status != "green" || got.Reason != "" {
		t.Fatalf("recovery failed: %+v", got)
	}
}

func TestManualTestRecordingAndLocalRefusals(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	tr := New()
	tr.SetClock(func() time.Time { return now })
	route := RouteSpec{Name: "openai", Enabled: true, RouteFingerprint: "fp1", IdentityKey: "id1"}

	// PolicyDenied, Untestable, and any Local result must be ignored completely.
	tr.RecordTest("openai", "fp1", "id1", 0, providercheck.PolicyDenied("openai"))
	tr.RecordTest("openai", "fp1", "id1", 0, providercheck.Untestable())
	tr.RecordTest("openai", "fp1", "id1", 0, providercheck.Result{Local: true, Route: "openai", Message: "any local message"})
	if got := Evaluate(tr, []RouteSpec{route}, nil); got.Status != "grey" || got.LastTestMS != 0 || got.LastTestOK != nil {
		t.Fatalf("local refusal modified state: %+v", got)
	}

	// Successful manual test verifies green with test metadata.
	tr.RecordTest("openai", "fp1", "id1", 0, providercheck.Result{OK: true, Route: "openai", Status: 200, Message: "Connected"})
	got := Evaluate(tr, []RouteSpec{route}, nil)
	if got.Status != "green" || got.LastSuccessSource != SourceTest || got.LastTestMS != now.UnixMilli() || got.LastTestOK == nil || !*got.LastTestOK {
		t.Fatalf("manual test success: %+v", got)
	}

	// Refreshed 401 records test metadata without flipping red.
	now = now.Add(time.Minute)
	tr.RecordTest("openai", "fp1", "id1", 0, providercheck.Result{OK: false, Refreshed: true, Route: "openai", Status: 401, Message: "refreshed"})
	got = Evaluate(tr, []RouteSpec{route}, nil)
	if got.Status != "green" || got.LastTestMS != now.UnixMilli() || got.LastTestOK == nil || *got.LastTestOK {
		t.Fatalf("refreshed test should not mark red: %+v", got)
	}

	// Invalid 200 body (!OK with Status 200) is classified generically as transient orange.
	now = now.Add(time.Minute)
	tr.RecordTest("openai", "fp1", "id1", 0, providercheck.Result{OK: false, Route: "openai", Status: 200, Message: "arbitrary parse error"})
	got = Evaluate(tr, []RouteSpec{route}, nil)
	if got.Status != "orange" || got.Reason != "Upstream test response invalid" || got.LastTestOK == nil || *got.LastTestOK {
		t.Fatalf("invalid 200 test: %+v", got)
	}

	// Status 0 non-local failure is classified as transport error.
	now = now.Add(time.Minute)
	tr.RecordTest("openai", "fp1", "id1", 0, providercheck.Result{OK: false, Route: "openai", Status: 0, Message: "arbitrary network error"})
	got = Evaluate(tr, []RouteSpec{route}, nil)
	if got.Status != "orange" || got.Reason != "Upstream unreachable" || got.LastTestOK == nil || *got.LastTestOK {
		t.Fatalf("status 0 test: %+v", got)
	}

	// Failed manual test with 500 degrades to orange immediately and sets last_test_ok=false.
	now = now.Add(time.Minute)
	tr.RecordTest("openai", "fp1", "id1", 0, providercheck.Result{OK: false, Route: "openai", Status: 500, Message: "server error"})
	got = Evaluate(tr, []RouteSpec{route}, nil)
	if got.Status != "orange" || got.Reason != "Upstream error (HTTP 500)" || got.LastTestMS != now.UnixMilli() || got.LastTestOK == nil || *got.LastTestOK {
		t.Fatalf("manual test 500: %+v", got)
	}

	// Subsequent client request succeeds -> green, keeps honest last_test_ok=false from earlier test.
	now = now.Add(time.Minute)
	tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: 200, Outcome: "complete"})
	got = Evaluate(tr, []RouteSpec{route}, nil)
	if got.Status != "green" || got.LastSuccessSource != SourceRequest || got.LastTestOK == nil || *got.LastTestOK {
		t.Fatalf("request recovery after failed test: %+v", got)
	}

	// Failed manual test with 401 turns red immediately.
	now = now.Add(time.Minute)
	tr.RecordTest("openai", "fp1", "id1", 0, providercheck.Result{OK: false, Route: "openai", Status: 401, Message: "The upstream rejected the proxy's credentials (HTTP 401)"})
	got = Evaluate(tr, []RouteSpec{route}, nil)
	if got.Status != "red" || got.Reason != "Upstream auth rejected (HTTP 401)" || got.LastTestOK == nil || *got.LastTestOK {
		t.Fatalf("manual test 401: %+v", got)
	}
}

func TestPersistenceAcrossRestartAndCorruptFallback(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	tr, err := Open(dir)
	must.NoErr(t, err)
	tr.SetClock(func() time.Time { return now })
	tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: 200, Outcome: "complete"})
	// Advance a few seconds and record another steady-state success (deferred flush on Close).
	now = now.Add(5 * time.Second)
	tr.RecordDispatch("openai", "fp1", "id1", 0, DispatchObservation{Status: 200, Outcome: "complete"})
	must.NoErr(t, tr.Close())

	reopened, err := Open(dir)
	must.NoErr(t, err)
	reopened.SetClock(func() time.Time { return now.Add(time.Minute) })
	route := RouteSpec{Name: "openai", Enabled: true, RouteFingerprint: "fp1", IdentityKey: "id1"}
	got := Evaluate(reopened, []RouteSpec{route}, nil)
	if got.Status != "green" || got.LastSuccessMS != now.UnixMilli() || got.LastSuccessSource != SourceRequest {
		t.Fatalf("reopened state lost: %+v", got)
	}

	// Fingerprint mismatch ignores persisted evidence.
	changed := route
	changed.IdentityKey = "id2"
	if got = Evaluate(reopened, []RouteSpec{changed}, nil); got.Status != "grey" || got.LastSuccessMS != 0 {
		t.Fatalf("changed fingerprint kept stale evidence: %+v", got)
	}

	// Corrupt state file degrades gracefully to empty tracker.
	must.NoErr(t, os.WriteFile(filepath.Join(dir, stateFileName), []byte("{corrupt"), 0o600))
	broken, err := Open(dir)
	if err == nil {
		t.Fatal("expected corrupt load error")
	}
	if got = Evaluate(broken, []RouteSpec{route}, nil); got.Status != "grey" {
		t.Fatalf("corrupt fallback: %+v", got)
	}
}

func TestFingerprintSensitivityAndReconcile(t *testing.T) {
	v1 := "val1"
	base := RouteFingerprintInput{
		Provider: "openai",
		Profile:  "openai",
		Allow:    []string{"POST /responses", "GET /models"},
		Destinations: []DestinationSpec{{
			Upstream:   "https://api.openai.com/v1",
			TargetURL:  "https://api.openai.com/v1",
			SetHeaders: map[string]HeaderRuleSpec{"Authorization": {Secret: "k", Prefix: "Bearer ", HasSecret: true}, "X-Static": {Value: &v1}},
			Headers:    http.Header{"Authorization": {"Bearer secret-one"}, "X-Static": {"val1"}},
		}},
	}
	fp1 := RouteFingerprint(base)

	// Reordering Allow slice does not change fingerprint.
	reordered := base
	reordered.Allow = []string{"GET /models", "POST /responses"}
	if RouteFingerprint(reordered) != fp1 {
		t.Fatal("allow order changed fingerprint")
	}

	// Rotating secret value MUST change fingerprint.
	rotated := base
	rotated.Destinations = []DestinationSpec{{
		Upstream:   base.Destinations[0].Upstream,
		TargetURL:  base.Destinations[0].TargetURL,
		SetHeaders: base.Destinations[0].SetHeaders,
		Headers:    http.Header{"Authorization": {"Bearer secret-two"}, "X-Static": {"val1"}},
	}}
	if RouteFingerprint(rotated) == fp1 {
		t.Fatal("secret rotation did not change fingerprint")
	}

	// Reconcile drops removed or mutated routes so recreating does not resurrect stale state.
	tr := New()
	tr.RecordDispatch("openai", fp1, fp1, 0, DispatchObservation{Status: 200, Outcome: "complete"})
	tr.Reconcile(map[string]string{"other": "other-fp"})
	if got := Evaluate(tr, []RouteSpec{{Name: "openai", Enabled: true, RouteFingerprint: fp1, IdentityKey: fp1}}, nil); got.Status != "grey" {
		t.Fatalf("reconcile did not prune deleted route: %+v", got)
	}

	// Transport generic error is reachable/unreachable.
	tr.RecordDispatch("openai", fp1, fp1, 0, DispatchObservation{Status: 502, Outcome: "transport_error", TransportErr: errors.New("dial tcp refused")})
	if got := Evaluate(tr, []RouteSpec{{Name: "openai", Enabled: true, RouteFingerprint: fp1, IdentityKey: fp1}}, nil); got.Status != "orange" || got.Reason != "Upstream unreachable" {
		t.Fatalf("unreachable error: %+v", got)
	}
}

func TestDraftEvidenceOnlySurvivesAnImmediateMatchingSave(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, fp string
		delay    time.Duration
		want     string
	}{
		{"unchanged", "a", time.Minute, "green"}, {"rotated", "b", time.Minute, "grey"}, {"expired", "a", 11 * time.Minute, "grey"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := New()
			clock := now
			tr.SetClock(func() time.Time { return clock })
			tr.RememberDraft("r", "a", true)
			routes := []RouteSpec{{Name: "r", Enabled: true, IdentityKey: tc.fp}}
			if got := Evaluate(tr, routes, nil); got.Status != "grey" {
				t.Fatal("draft changed live health")
			}
			clock = clock.Add(tc.delay)
			tr.Reconcile(map[string]string{"r": tc.fp})
			if got := Evaluate(tr, routes, nil); got.Status != tc.want || got.LastSuccessMS != 0 && got.LastSuccessMS != now.UnixMilli() {
				t.Fatalf("saved: %+v", got)
			}
		})
	}
}

func TestHealthWritesCoalescedUntilFlush(t *testing.T) {
	dir := t.TempDir()
	tr, err := Open(dir)
	must.NoErr(t, err)
	defer tr.Close()
	for range 100 {
		tr.RecordDispatch("r", "a", "a", 0, DispatchObservation{Outcome: "http_error", Status: 503})
	}
	if _, err := os.Stat(statePath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failures wrote health synchronously")
	}
	must.NoErr(t, tr.Close())
	entries, err := loadState(statePath(dir))
	if err != nil || entries["r"].TransientCount != 100 {
		t.Fatalf("not flushed on close: %+v %v", entries, err)
	}
}
