package main

import (
	"bytes"
	"os"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tsgen"
)

func TestAPITypesUpToDate(t *testing.T) {
	got, err := tsgen.Generate("../..")
	must.NoErr(t, err)
	want, err := os.ReadFile("../../frontend/src/api/generated/types.ts")
	must.NoErr(t, err)
	if !bytes.Equal(got, want) {
		t.Fatal("generated API contract is stale; run make api-types")
	}
}
