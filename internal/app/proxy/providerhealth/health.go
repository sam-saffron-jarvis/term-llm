package providerhealth

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/providercheck"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

const (
	// SuccessTTL is how long a verified request or manual test keeps a provider green.
	SuccessTTL = 24 * time.Hour
	// AuthErrorTTL is how long a definitive upstream auth rejection overrides prior success.
	AuthErrorTTL = 24 * time.Hour
	// TransientTTL bounds transient orange status and the window for consecutive failures.
	TransientTTL = 10 * time.Minute
	// TransientThreshold is the consecutive transient client failures required to
	// degrade an already-verified green provider to orange without flapping.
	TransientThreshold = 2

	SourceRequest = "request"
	SourceTest    = "test"

	persistInterval = 30 * time.Second
)

// RouteSpec describes one route of a provider for status evaluation.
type RouteSpec struct {
	Name              string
	Enabled           bool
	Account           string
	MissingSecret     bool
	ExchangeError     string
	InsecureHTTP      bool
	RouteFingerprint  string
	IdentityKey       string
	AccountGeneration int64
}

// AccountState summarizes the custody state of an account referenced by a route.
type AccountState struct {
	State           string
	AuthMode        string
	ExpiresAt       int64
	MigrationNeeded bool
}

// DispatchObservation is the terminal signal from one dispatched client HTTP request.
type DispatchObservation struct {
	Status          int
	Outcome         string
	UpstreamAuth    string
	RefusedRedirect bool
	TransportErr    error
	Usage           *usagetap.ObservedUsage
	ResponseMeta    *usagetap.ResponseMetadata
}

// TurnObservation is the terminal signal from one observed Responses WebSocket turn.
type TurnObservation struct {
	Outcome      string
	Usage        *usagetap.ObservedUsage
	ResponseMeta *usagetap.ResponseMetadata
}

// Summary is the resolved provider status and optional passive health timestamps.
type Summary struct {
	Status            string `json:"status"`
	Reason            string `json:"reason"`
	LastSuccessMS     int64  `json:"last_success_ms,omitempty"`
	LastSuccessSource string `json:"last_success_source,omitempty"`
	LastTestMS        int64  `json:"last_test_ms,omitempty"`
	LastTestOK        *bool  `json:"last_test_ok,omitempty"`
}

type routeEntry struct {
	RouteFingerprint    string `json:"route_fp,omitempty"`
	IdentityKey         string `json:"identity_key"`
	LastSuccessMS       int64  `json:"last_success_ms,omitempty"`
	LastSuccessSource   string `json:"last_success_source,omitempty"`
	LastTestMS          int64  `json:"last_test_ms,omitempty"`
	LastTestOK          *bool  `json:"last_test_ok,omitempty"`
	AuthErrorMS         int64  `json:"auth_error_ms,omitempty"`
	AuthErrorReason     string `json:"auth_error_reason,omitempty"`
	AuthErrorGeneration int64  `json:"auth_error_generation,omitempty"`
	TransientMS         int64  `json:"transient_ms,omitempty"`
	TransientReason     string `json:"transient_reason,omitempty"`
	TransientCount      int    `json:"transient_count,omitempty"`
	TransientFromTest   bool   `json:"transient_from_test,omitempty"`
}

// Tracker stores passive route health evidence in memory with lightweight atomic persistence.
type Tracker struct {
	// Only a digest and timestamp, never draft values. Consumed on next publish.
	pendingName string
	pending     routeEntry
	mu          sync.Mutex
	path        string
	routes      map[string]routeEntry
	nowFn       func() time.Time
	dirty       bool
	timer       *time.Timer
	writer      sync.Mutex
	logFailure  sync.Once
	closed      bool
}

// Open creates a health tracker backed by a private JSON file in stateDir.
// Missing files start empty with nil error; corrupt files start empty and return
// the load error so callers can log and keep serving.
func Open(stateDir string) (*Tracker, error) {
	path := statePath(stateDir)
	routes, err := loadState(path)
	return &Tracker{path: path, routes: routes, nowFn: time.Now}, err
}

// SetClock overrides the time source (intended for deterministic tests).
func (t *Tracker) SetClock(fn func() time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if fn == nil {
		t.nowFn = time.Now
		return
	}
	t.nowFn = fn
}

// Close flushes any deferred in-memory updates to disk.
func (t *Tracker) Close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	t.closed = true
	if t.timer != nil {
		t.timer.Stop()
	}
	t.mu.Unlock()
	return t.flush()
}

// Coalesce updates (including failure storms) without disk I/O on dispatch or
// activation. The writer lock serializes the timer and the final Close flush.
func (t *Tracker) changedLocked() {
	if t.path == "" || t.closed {
		return
	}
	t.dirty = true
	if t.timer == nil {
		t.timer = time.AfterFunc(persistInterval, func() {
			if err := t.flush(); err != nil {
				t.logFailure.Do(func() { log.Print("proxy: could not persist provider health; retrying") })
			}
		})
	}
}

func (t *Tracker) flush() error {
	t.writer.Lock()
	defer t.writer.Unlock()
	t.mu.Lock()
	t.timer = nil
	if !t.dirty {
		t.mu.Unlock()
		return nil
	}
	snapshot := maps.Clone(t.routes)
	t.dirty = false
	t.mu.Unlock()
	if err := saveState(t.path, snapshot); err != nil {
		t.mu.Lock()
		t.dirty = true
		t.changedLocked()
		t.mu.Unlock()
		return err
	}
	return nil
}

func (t *Tracker) now() time.Time {
	if t.nowFn != nil {
		return t.nowFn()
	}
	return time.Now()
}

// RememberDraft lets an immediate save of a new or changed destination inherit
// its successful check. Drafts never affect a live route or write to disk.
func (t *Tracker) RememberDraft(name, fingerprint string, ok bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pendingName, t.pending = "", routeEntry{}
	if ok {
		ms := t.now().UnixMilli()
		t.pendingName = name
		t.pending = routeEntry{RouteFingerprint: fingerprint, IdentityKey: fingerprint, LastSuccessMS: ms, LastSuccessSource: SourceTest, LastTestMS: ms, LastTestOK: &ok}
	}
}

// Reconcile drops entries for deleted routes or routes whose base fingerprint changed.
func (t *Tracker) Reconcile(routeFingerprints map[string]string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	changed := false
	for name, entry := range t.routes {
		fp, ok := routeFingerprints[name]
		if !ok || (entry.RouteFingerprint != "" && entry.RouteFingerprint != fp) {
			delete(t.routes, name)
			changed = true
		}
	}
	if name, e := t.pendingName, t.pending; name != "" {
		if routeFingerprints[name] == e.RouteFingerprint && t.now().Sub(time.UnixMilli(e.LastTestMS)) < 10*time.Minute {
			t.routes[name] = e
			changed = true
		}
		t.pendingName, t.pending = "", routeEntry{}
	}
	if changed {
		t.changedLocked()
	}
	t.mu.Unlock()
}

// RecordDispatch records the outcome of one dispatched client HTTP request.
func (t *Tracker) RecordDispatch(routeName, routeFP, identityKey string, accountGen int64, obs DispatchObservation) {
	if t == nil || routeName == "" || identityKey == "" {
		return
	}
	if isSuccessfulHTTP(obs) {
		t.recordSuccess(routeName, routeFP, identityKey, SourceRequest, false)
		return
	}
	if reason, authErr := classifyDispatchAuthError(obs); authErr {
		t.recordAuthError(routeName, routeFP, identityKey, accountGen, reason, false)
		return
	}
	if reason, transient := classifyDispatchTransient(obs); transient {
		t.recordTransient(routeName, routeFP, identityKey, reason, false)
	}
}

// RecordWebSocketTurn records one server-observed Responses WebSocket turn.
func (t *Tracker) RecordWebSocketTurn(routeName, routeFP, identityKey string, obs TurnObservation) {
	if t == nil || routeName == "" || identityKey == "" {
		return
	}
	if isSuccessfulTurn(obs) {
		t.recordSuccess(routeName, routeFP, identityKey, SourceRequest, false)
	}
}

// RecordTest records the outcome of one manual check on a saved route.
// Local refusals and untestable results are ignored.
func (t *Tracker) RecordTest(routeName, routeFP, identityKey string, accountGen int64, result providercheck.Result) {
	if t == nil || routeName == "" || identityKey == "" {
		return
	}
	if result.OK {
		t.recordSuccess(routeName, routeFP, identityKey, SourceTest, true)
		return
	}
	if result.Local {
		return
	}
	if result.Refreshed || result.OutcomeOnly {
		t.recordTestOutcomeOnly(routeName, routeFP, identityKey, false)
		return
	}
	if reason, authErr := classifyTestAuthError(result); authErr {
		t.recordAuthError(routeName, routeFP, identityKey, accountGen, reason, true)
		return
	}
	t.recordTransient(routeName, routeFP, identityKey, classifyTestTransient(result), true)
}

func (t *Tracker) entryForLocked(routeName, routeFP, identityKey string) routeEntry {
	prev, exists := t.routes[routeName]
	if exists && prev.IdentityKey == identityKey {
		prev.RouteFingerprint = routeFP
		return prev
	}
	if !exists && len(t.routes) >= maxTrackedRoutes {
		t.evictOldestLocked()
	}
	return routeEntry{RouteFingerprint: routeFP, IdentityKey: identityKey}
}

func (t *Tracker) evictOldestLocked() {
	var oldestName string
	var oldestMS int64
	for name, entry := range t.routes {
		ts := max(entry.LastSuccessMS, entry.LastTestMS, entry.AuthErrorMS, entry.TransientMS)
		if oldestName == "" || ts < oldestMS {
			oldestName, oldestMS = name, ts
		}
	}
	if oldestName != "" {
		delete(t.routes, oldestName)
	}
}

func (t *Tracker) recordSuccess(routeName, routeFP, identityKey, source string, isTest bool) {
	t.mu.Lock()
	now := t.now()
	nowMS := now.UnixMilli()
	entry := t.entryForLocked(routeName, routeFP, identityKey)
	entry.LastSuccessMS = nowMS
	entry.LastSuccessSource = source
	if isTest {
		ok := true
		entry.LastTestMS = nowMS
		entry.LastTestOK = &ok
	}
	entry.AuthErrorMS, entry.AuthErrorReason, entry.AuthErrorGeneration = 0, "", 0
	entry.TransientMS, entry.TransientReason, entry.TransientCount, entry.TransientFromTest = 0, "", 0, false
	t.routes[routeName] = entry
	t.changedLocked()
	t.mu.Unlock()
}

func (t *Tracker) recordAuthError(routeName, routeFP, identityKey string, accountGen int64, reason string, isTest bool) {
	t.mu.Lock()
	nowMS := t.now().UnixMilli()
	entry := t.entryForLocked(routeName, routeFP, identityKey)
	if isTest {
		ok := false
		entry.LastTestMS = nowMS
		entry.LastTestOK = &ok
	}
	entry.AuthErrorMS = nowMS
	entry.AuthErrorReason = reason
	entry.AuthErrorGeneration = accountGen
	t.routes[routeName] = entry
	t.changedLocked()
	t.mu.Unlock()
}

func (t *Tracker) recordTransient(routeName, routeFP, identityKey, reason string, isTest bool) {
	t.mu.Lock()
	now := t.now()
	nowMS := now.UnixMilli()
	entry := t.entryForLocked(routeName, routeFP, identityKey)
	if isTest {
		ok := false
		entry.LastTestMS = nowMS
		entry.LastTestOK = &ok
		entry.TransientFromTest = true
	}
	if entry.TransientMS > 0 && now.Sub(time.UnixMilli(entry.TransientMS)) <= TransientTTL && entry.TransientMS >= entry.LastSuccessMS {
		if entry.TransientCount < 100 {
			entry.TransientCount++
		}
	} else {
		entry.TransientCount = 1
	}
	entry.TransientMS = nowMS
	entry.TransientReason = reason
	t.routes[routeName] = entry
	t.changedLocked()
	t.mu.Unlock()
}

func (t *Tracker) recordTestOutcomeOnly(routeName, routeFP, identityKey string, ok bool) {
	t.mu.Lock()
	nowMS := t.now().UnixMilli()
	entry := t.entryForLocked(routeName, routeFP, identityKey)
	val := ok
	entry.LastTestMS = nowMS
	entry.LastTestOK = &val
	t.routes[routeName] = entry
	t.changedLocked()
	t.mu.Unlock()
}

// Evaluate computes a provider's status, reason, and optional health timestamps.
// Config, account, and disabled checks always take precedence over passive runtime health.
func Evaluate(tracker *Tracker, routes []RouteSpec, accounts map[string]AccountState) Summary {
	now := time.Now()
	if tracker != nil {
		tracker.mu.Lock()
		now = tracker.now()
		tracker.mu.Unlock()
	}
	return evaluateAt(tracker, routes, accounts, now)
}

type evalAccumulator struct {
	missingSecret, signIn, migration, refreshing, insecure, disabled, enabled bool
	hasFreshSuccess                                                           bool
	exchangeError                                                             string
	bestAuthMS, bestTransientMS                                               int64
	bestAuthReason, bestTransientReason                                       string
}

func (t *Tracker) snapshotEntries(routes []RouteSpec) ([]routeEntry, []bool) {
	entries := make([]routeEntry, len(routes))
	hasEntry := make([]bool, len(routes))
	if t == nil {
		return entries, hasEntry
	}
	t.mu.Lock()
	for i, r := range routes {
		if e, ok := t.routes[r.Name]; ok && e.IdentityKey == r.IdentityKey && r.IdentityKey != "" {
			entries[i] = e
			hasEntry[i] = true
		}
	}
	t.mu.Unlock()
	return entries, hasEntry
}

func (a *evalAccumulator) observeAccount(acct AccountState, nowSec int64) {
	if acct.MigrationNeeded {
		a.migration = true
		return
	}
	expired := acct.AuthMode == "token_only" && acct.ExpiresAt > 0 && acct.ExpiresAt <= nowSec
	a.signIn = a.signIn || (acct.State != "ready" && acct.State != "refreshing") || expired
	a.refreshing = a.refreshing || acct.State == "refreshing"
}

func (a *evalAccumulator) observeRuntime(r RouteSpec, e routeEntry, now time.Time) {
	fresh := e.LastSuccessMS > 0 && now.Sub(time.UnixMilli(e.LastSuccessMS)) <= SuccessTTL
	if fresh {
		a.hasFreshSuccess = true
	}
	if activeAuthError(e, r.Account, r.AccountGeneration, now) && e.AuthErrorMS >= a.bestAuthMS {
		a.bestAuthMS, a.bestAuthReason = e.AuthErrorMS, e.AuthErrorReason
	}
	if activeTransientError(e, fresh, now) && e.TransientMS >= a.bestTransientMS {
		a.bestTransientMS, a.bestTransientReason = e.TransientMS, e.TransientReason
	}
}

func (a evalAccumulator) resolveStatus() (string, string) {
	switch {
	case a.missingSecret:
		return "red", "API key missing"
	case a.signIn:
		return "red", "Sign-in needed"
	case a.migration:
		return "red", "Migration needed"
	case !a.enabled:
		return "grey", "Disabled"
	case a.exchangeError != "":
		return "red", "Credential exchange failed: " + a.exchangeError
	case a.bestAuthMS > 0:
		return "red", a.bestAuthReason
	case a.refreshing:
		return "orange", "Refreshing sign-in"
	case a.insecure:
		return "orange", "Unencrypted upstream"
	case a.disabled:
		return "orange", "Partly disabled"
	case a.bestTransientMS > 0:
		return "orange", a.bestTransientReason
	case a.hasFreshSuccess:
		return "green", ""
	default:
		return "grey", ""
	}
}

func evaluateAt(tracker *Tracker, routes []RouteSpec, accounts map[string]AccountState, now time.Time) Summary {
	nowSec := now.Unix()
	var summary Summary
	var acc evalAccumulator

	entries, hasEntry := tracker.snapshotEntries(routes)
	for i, r := range routes {
		if hasEntry[i] {
			mergeMetadata(&summary, entries[i])
		}
		acc.disabled = acc.disabled || !r.Enabled
		acc.enabled = acc.enabled || r.Enabled
		if r.Account != "" {
			acc.observeAccount(accounts[r.Account], nowSec)
		}
		acc.missingSecret = acc.missingSecret || r.MissingSecret
		acc.insecure = acc.insecure || (r.Enabled && r.InsecureHTTP)
		if r.Enabled && r.ExchangeError != "" && acc.exchangeError == "" {
			acc.exchangeError = r.ExchangeError
		}
		if r.Enabled && hasEntry[i] {
			acc.observeRuntime(r, entries[i], now)
		}
	}

	summary.Status, summary.Reason = acc.resolveStatus()
	return summary
}

func mergeMetadata(dst *Summary, e routeEntry) {
	if e.LastSuccessMS > dst.LastSuccessMS {
		dst.LastSuccessMS = e.LastSuccessMS
		dst.LastSuccessSource = e.LastSuccessSource
	}
	if e.LastTestMS > dst.LastTestMS && e.LastTestOK != nil {
		ok := *e.LastTestOK
		dst.LastTestMS = e.LastTestMS
		dst.LastTestOK = &ok
	}
}

func activeAuthError(e routeEntry, account string, accountGen int64, now time.Time) bool {
	if e.AuthErrorMS == 0 || e.AuthErrorMS < e.LastSuccessMS {
		return false
	}
	if now.Sub(time.UnixMilli(e.AuthErrorMS)) > AuthErrorTTL {
		return false
	}
	if account != "" && e.AuthErrorGeneration > 0 && accountGen > e.AuthErrorGeneration {
		return false
	}
	return true
}

func activeTransientError(e routeEntry, hasFreshSuccess bool, now time.Time) bool {
	if e.TransientMS == 0 || e.TransientMS < e.LastSuccessMS {
		return false
	}
	if now.Sub(time.UnixMilli(e.TransientMS)) > TransientTTL {
		return false
	}
	if e.TransientFromTest || !hasFreshSuccess {
		return e.TransientCount >= 1
	}
	return e.TransientCount >= TransientThreshold
}

func isSuccessfulHTTP(obs DispatchObservation) bool {
	if obs.Outcome != "complete" || obs.Status < 200 || obs.Status >= 300 || obs.RefusedRedirect {
		return false
	}
	if obs.Usage != nil && obs.Usage.Usage.Source == usagetap.Partial {
		return false
	}
	return !hasAppFailure(obs.ResponseMeta)
}

func isSuccessfulTurn(obs TurnObservation) bool {
	if obs.Outcome != "complete" {
		return false
	}
	if obs.Usage != nil && obs.Usage.Usage.Source == usagetap.Partial {
		return false
	}
	return !hasAppFailure(obs.ResponseMeta)
}

func hasAppFailure(meta *usagetap.ResponseMetadata) bool {
	if meta == nil {
		return false
	}
	if meta.State == "partial" {
		return true
	}
	if meta.Status != "" && meta.Status != "completed" {
		return true
	}
	return meta.Interaction != nil && meta.Interaction.ErrorCount > 0
}

func classifyDispatchAuthError(obs DispatchObservation) (string, bool) {
	if obs.Outcome != "http_error" || obs.RefusedRedirect {
		return "", false
	}
	switch obs.Status {
	case http.StatusUnauthorized:
		if obs.UpstreamAuth == "refreshed" {
			return "", false
		}
		return "Upstream auth rejected (HTTP 401)", true
	}
	return "", false
}

func classifyDispatchTransient(obs DispatchObservation) (string, bool) {
	if obs.Outcome == "http_error" {
		if obs.RefusedRedirect {
			return "Upstream redirect refused", true
		}
		if obs.Status == http.StatusForbidden {
			return "Upstream access denied (HTTP 403)", true
		}
		if obs.Status == http.StatusTooManyRequests {
			return "Upstream rate limited (HTTP 429)", true
		}
		if obs.Status >= 500 && obs.Status <= 599 {
			return fmt.Sprintf("Upstream error (HTTP %d)", obs.Status), true
		}
		return "", false
	}
	if obs.Outcome != "transport_error" {
		return "", false
	}
	var maxBytesErr *http.MaxBytesError
	if errors.As(obs.TransportErr, &maxBytesErr) || errors.Is(obs.TransportErr, context.Canceled) {
		return "", false
	}
	if isTimeoutError(obs.TransportErr) {
		return "Upstream timed out", true
	}
	return "Upstream unreachable", true
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func classifyTestAuthError(result providercheck.Result) (string, bool) {
	switch result.Status {
	case http.StatusUnauthorized:
		return "Upstream auth rejected (HTTP 401)", true
	case http.StatusForbidden:
		return "Upstream auth rejected (HTTP 403)", true
	}
	return "", false
}

func classifyTestTransient(result providercheck.Result) string {
	switch {
	case result.Status == http.StatusOK:
		return "Upstream test response invalid"
	case result.Status == http.StatusTooManyRequests:
		return "Upstream rate limited (HTTP 429)"
	case result.Status >= 500 && result.Status <= 599:
		return fmt.Sprintf("Upstream error (HTTP %d)", result.Status)
	case result.Status == http.StatusNotFound:
		return "Upstream endpoint not found (HTTP 404)"
	case result.Status > 0:
		return fmt.Sprintf("Test failed (HTTP %d)", result.Status)
	default:
		return "Upstream unreachable"
	}
}
