package gitcommit

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestStagedDeletionIsSupportedAndIntentToAddIsBlocked(t *testing.T) {
	t.Parallel()
	r := repoTest(t)
	must.NoErr(t, os.Remove(filepath.Join(r.root, "base.txt")))
	gitTest(t, r.root, "add", "-A")
	state, err := r.Inspect(context.Background())
	must.NoErr(t, err, "staged deletion rejected")
	if len(state.Staged) != 1 || state.Staged[0].Kind != ChangeDeleted {
		t.Fatalf("staged deletion state = %+v", state.Staged)
	}

	gitTest(t, r.root, "reset", "--hard", "-q", "HEAD")
	writeTest(t, r.root, "intent.txt", "intent\n")
	gitTest(t, r.root, "add", "-N", "intent.txt")
	if _, err := r.Inspect(context.Background()); !IsKind(err, ErrIntentToAdd) {
		t.Fatalf("intent-to-add error = %v", err)
	}
}
