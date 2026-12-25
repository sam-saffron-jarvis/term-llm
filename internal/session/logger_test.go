package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

type responseRunStartErrorStore struct {
	NoopStore
	err error
}

func (s *responseRunStartErrorStore) GetResponseRunStartState(context.Context, string) (ResponseRunStartState, error) {
	return ResponseRunStartState{}, s.err
}

func TestLoggingStoreBatchTranscriptCapabilityReflectsWrappedStore(t *testing.T) {
	unsupported := NewLoggingStore(&responseRunStartErrorStore{}, func(string, ...any) {})
	if SupportsBatchTranscriptWriter(unsupported) {
		t.Fatal("capabilityless wrapped store reported batch support")
	}
	store, _ := newTranscriptTestStore(t)
	wrapped := NewLoggingStore(store, func(string, ...any) {})
	if !SupportsBatchTranscriptWriter(wrapped) {
		t.Fatal("SQLite-backed logging store did not report batch support")
	}
}

func TestLoggingStoreResponseRunStartStateIgnoresExpectedErrors(t *testing.T) {
	for _, expected := range []error{ErrNotFound, ErrTranscriptRevisionUnsupported} {
		t.Run(expected.Error(), func(t *testing.T) {
			var warnings []string
			store := NewLoggingStore(&responseRunStartErrorStore{err: expected}, func(format string, args ...any) {
				warnings = append(warnings, fmt.Sprintf(format, args...))
			})
			if _, err := store.GetResponseRunStartState(context.Background(), "missing"); !errors.Is(err, expected) {
				t.Fatalf("error = %v, want %v", err, expected)
			}
			if len(warnings) != 0 {
				t.Fatalf("warnings = %q, want none", warnings)
			}
		})
	}
}

func TestLoggingStoreIgnoresContextCancellation(t *testing.T) {
	var warnings []string
	store := NewLoggingStore(&NoopStore{}, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})

	store.logOnce("GetTranscriptSnapshot", fmt.Errorf("iterate transcript index: %w", context.Canceled))
	if len(warnings) != 0 {
		t.Fatalf("cancellation warnings = %q, want none", warnings)
	}

	store.logOnce("GetTranscriptSnapshot", errors.New("database unavailable"))
	if len(warnings) != 1 || !strings.Contains(warnings[0], "database unavailable") {
		t.Fatalf("warnings = %q, want the later persistence failure", warnings)
	}
}

func TestLoggingStoreTimedRenewalLogsUnexpectedErrorOnce(t *testing.T) {
	store, ctx, sid := newAttentionTestStore(t)
	lease, err := store.AdmitResponseRun(ctx, ResponseRunAdmission{Timed: true, SessionID: sid, ResponseID: "response", OwnerInstanceID: "owner"})
	must.NoErr(t, err)
	var warnings []string
	timing, ok := AsResponseRunTimingStore(NewLoggingStore(store, func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }))
	if !ok {
		t.Fatal("logging store did not expose timed renewal")
	}
	sample := &ResponseRunActiveCheckpoint{ActiveMs: 12, ActiveSeq: 1}
	if _, err := timing.RenewTimedResponseRunLease(ctx, lease.ResponseID, "wrong-owner", lease.FencingToken, sample); !errors.Is(err, ErrResponseRunLeaseLost) {
		t.Fatalf("lost fence error: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("expected fence loss was logged: %v", warnings)
	}
	renewed, err := timing.RenewTimedResponseRunLease(ctx, lease.ResponseID, "owner", lease.FencingToken, sample)
	if err != nil || renewed.Active == nil || *renewed.Active != *sample {
		t.Fatalf("timed renewal did not pass through: %+v %v", renewed.Active, err)
	}
	must.NoErr(t, store.Close())
	for range 2 {
		if _, err := timing.RenewTimedResponseRunLease(ctx, lease.ResponseID, "owner", lease.FencingToken, sample); err == nil {
			t.Fatal("renewal on closed store succeeded")
		}
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "RenewTimedResponseRunLease") {
		t.Fatalf("wanted one timed renewal warning: %q", warnings)
	}
}
