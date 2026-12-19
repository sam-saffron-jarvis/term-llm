package agentpolicy

import (
	"strings"
	"testing"
)

func ptr(s string) *string { return &s }

func TestContinueLabelError(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		label                *string
		status, instructions string
		want                 string
	}{
		{"omitted", nil, "running", "", ""},
		{"stopped child may relabel without instructions", ptr("Review"), "completed", "", ""},
		{"clear while stopped", ptr("  "), "failed", "", ""},
		{"invalid", ptr("ping @jarvis"), "", "", "without @mentions"},
		{"too long", ptr(strings.Repeat("x", 77)), "", "", "at most 76"},
		{"queued needs instructions", ptr("Review"), "queued", " ", "requires nonblank instructions"},
		{"running needs instructions", ptr(""), "running", "", "requires nonblank instructions"},
		{"running with instructions", ptr("Review"), "awaiting_approval", "go", ""},
	} {
		err := ContinueLabelError(tc.label, tc.status, tc.instructions)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err=%v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestNormalizedLabelKeepsNullDistinctFromClear(t *testing.T) {
	if NormalizedLabel(nil) != nil || RetryLabelAdvice(nil) != "" {
		t.Fatal("omitted label became a change")
	}
	if got := NormalizedLabel(ptr(" \t ")); got == nil || *got != "" {
		t.Fatalf("blank label = %v, want clear", got)
	}
	if got := *NormalizedLabel(ptr(" Review\n races ")); got != "Review races" {
		t.Fatalf("normalized = %q", got)
	}
	if got := RetryLabelAdvice(ptr("Review")); !strings.Contains(got, `NOT changed; include "label":"Review"`) {
		t.Fatalf("advice = %q", got)
	}
}
