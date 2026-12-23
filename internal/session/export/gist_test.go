package export

import "testing"

func TestGistPreviewURLRejectsInvalidID(t *testing.T) {
	if got := GistPreviewURL("ABC/123"); got != "" {
		t.Fatalf("GistPreviewURL invalid = %q", got)
	}
}
