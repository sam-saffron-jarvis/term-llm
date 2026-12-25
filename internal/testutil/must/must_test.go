package must

import (
	"errors"
	"fmt"
	"testing"
)

// recorder stands in for a test and keeps what would have stopped it.
type recorder struct {
	testing.TB
	helper bool
	failed []string
}

func (r *recorder) Helper()                           { r.helper = true }
func (r *recorder) Fatal(args ...any)                 { r.failed = append(r.failed, fmt.Sprint(args...)) }
func (r *recorder) Fatalf(format string, args ...any) { r.Fatal(fmt.Sprintf(format, args...)) }

func TestNoErr(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		err   error
		label []string
		want  string
	}{
		{nil, nil, "[]"},
		{nil, []string{"create"}, "[]"},
		{boom, nil, "[boom]"},
		{boom, []string{"create"}, "[create: boom]"},
	} {
		r := &recorder{}
		NoErr(r, tc.err, tc.label...)
		if got := fmt.Sprint(r.failed); got != tc.want || r.helper != (tc.err != nil) {
			t.Errorf("NoErr(%v, %q) failed with %s, helper %v; want %s", tc.err, tc.label, got, r.helper, tc.want)
		}
	}
}

func TestErrOf(t *testing.T) {
	boom := errors.New("boom")
	pair := func(err error) (int, error) { return 42, err }
	if ErrOf(pair(nil)) != nil || ErrOf(pair(boom)) != boom {
		t.Fatal("ErrOf must return the second result")
	}
}
