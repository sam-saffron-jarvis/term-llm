// Package webtest provides short helpers for exercising HTTP handlers in tests.
package webtest

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Serve passes req to handler and returns the recorded response.
func Serve(handler http.HandlerFunc, req *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	handler(rr, req)
	return rr
}

// JSON returns a request with a JSON body and content type.
func JSON(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// Status stops the test unless rr has the wanted status. The failure shows the response body. An
// optional label names the request.
func Status(t testing.TB, rr *httptest.ResponseRecorder, want int, label ...string) {
	if rr.Code == want {
		return
	}
	t.Helper()
	prefix := ""
	if len(label) > 0 {
		prefix = label[0] + ": "
	}
	t.Fatalf("%sstatus = %d, want %d; body = %s", prefix, rr.Code, want, rr.Body.String())
}
