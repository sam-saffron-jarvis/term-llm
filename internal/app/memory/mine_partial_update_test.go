package memory

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/engine"
	memorydb "github.com/term-llm/term-llm/internal/memory"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Updates replace the whole fragment, so one the miner can only partly read
// must survive an update attempt untouched.
func TestMiningUpdateRequiresCompleteRead(t *testing.T) {
	for _, tc := range []struct {
		name      string
		size      int
		readBytes int
		allowed   bool
	}{
		{"at configured limit", 100, 100, true},
		{"over configured limit", 101, 100, false},
		{"largest mined fragment", maxFragmentWriteBytes, 0, true},
		{"larger manual fragment", maxFragmentWriteBytes + 1, 0, false},
		{"limit cannot exceed the cap", maxFragmentWriteBytes + 1, 1 << 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := memorydb.NewStore(memorydb.Config{Path: filepath.Join(t.TempDir(), "memory.db")})
			must.NoErr(t, err)
			defer store.Close()

			const fragPath = "fragments/notes/long.md"
			original := strings.Repeat("a", tc.size-1) + "z"
			must.NoErr(t, store.CreateFragment(ctx, &memorydb.Fragment{Agent: "assistant", Path: fragPath, Content: original}))

			registry := engine.NewToolRegistry()
			collector := newMemoryExtractionCollector()
			_, cleanup := registerMemoryExtractionTools(engine.NewEngine(nil, registry), store, "assistant", collector, tc.readBytes, false, defaultProtection)
			defer cleanup()
			get, _ := registry.Get("memory_get_fragment")
			update, _ := registry.Get("memory_update_fragment")

			read, err := get.Execute(ctx, json.RawMessage(`{"path":"`+fragPath+`"}`))
			must.NoErr(t, err)
			if complete := strings.Contains(read.Content, original); complete != tc.allowed {
				t.Fatalf("complete read = %t, want %t", complete, tc.allowed)
			}

			_, err = update.Execute(ctx, json.RawMessage(`{"path":"`+fragPath+`","content":"replacement"}`))
			stored, getErr := store.GetFragment(ctx, "assistant", fragPath)
			must.NoErr(t, getErr)
			result := collector.result("")
			if tc.allowed {
				must.NoErr(t, err)
				if stored.Content != "replacement" || result.Updated != 1 {
					t.Fatal("fully readable fragment was not updated")
				}
				return
			}
			if err == nil || stored.Content != original || result.Updated != 0 {
				t.Fatal("partly read fragment was overwritten")
			}
			// The model can record the fact elsewhere, so this must not hold the cursor.
			must.NoErr(t, collector.pendingError())
		})
	}
}
