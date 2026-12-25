package webtest

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestServeAndJSON(t *testing.T) {
	rr := Serve(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, r.Method, " ", r.URL, " ", r.Header.Get("Content-Type"), " ", string(body), " ", err)
	}, JSON(http.MethodPost, "/v1/items?a=1", `{"name":"x"}`))
	want := `POST /v1/items?a=1 application/json {"name":"x"} <nil>`
	if got := rr.Body.String(); rr.Code != http.StatusCreated || got != want {
		t.Fatalf("response = %d %q, want 201 %q", rr.Code, got, want)
	}
}

// recorder stands in for a test and keeps what would have stopped it.
type recorder struct {
	testing.TB
	helper bool
	failed string
}

func (r *recorder) Helper()                           { r.helper = true }
func (r *recorder) Fatalf(format string, args ...any) { r.failed = fmt.Sprintf(format, args...) }

func TestStatus(t *testing.T) {
	rr := httptest.NewRecorder()
	rr.WriteHeader(http.StatusInternalServerError)
	fmt.Fprint(rr, "boom")
	for _, tc := range []struct {
		want   int
		label  []string
		failed string
	}{
		{500, nil, ""},
		{500, []string{"create"}, ""},
		{200, nil, "status = 500, want 200; body = boom"},
		{200, []string{"create"}, "create: status = 500, want 200; body = boom"},
	} {
		r := &recorder{}
		Status(r, rr, tc.want, tc.label...)
		if r.failed != tc.failed || r.helper != (tc.failed != "") {
			t.Errorf("Status(%d, %q) failed with %q, helper %v; want %q", tc.want, tc.label, r.failed, r.helper, tc.failed)
		}
	}
}
