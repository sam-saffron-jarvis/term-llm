// Package must provides one-line error guards for Go tests.
package must

import "testing"

// NoErr stops the test when err is not nil. An optional label names the step that failed.
func NoErr(t testing.TB, err error, label ...string) {
	if err == nil {
		return
	}
	t.Helper()
	if len(label) == 0 {
		t.Fatal(err)
	} else {
		t.Fatalf("%s: %v", label[0], err)
	}
}

// ErrOf returns the error of a call whose other result does not matter:
//
//	must.NoErr(t, must.ErrOf(f()))
func ErrOf(_ any, err error) error {
	return err
}
