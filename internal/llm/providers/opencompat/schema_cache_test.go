package opencompat

import "testing"

func TestToolSchemaJSONCacheIsBounded(t *testing.T) {
	resetToolSchemaJSONCacheForTest(t)

	for i := 0; i < maxToolSchemaJSONCacheEntries+10; i++ {
		schema := map[string]interface{}{"type": "object", "x-index": i}
		if _, err := cachedToolSchemaJSON(schema); err != nil {
			t.Fatalf("cachedToolSchemaJSON(%d): %v", i, err)
		}
	}

	toolSchemaJSONCache.mu.Lock()
	entryCount := len(toolSchemaJSONCache.entries)
	orderCount := len(toolSchemaJSONCache.order)
	toolSchemaJSONCache.mu.Unlock()

	if entryCount != maxToolSchemaJSONCacheEntries || orderCount != maxToolSchemaJSONCacheEntries {
		t.Fatalf("cache size = entries %d order %d, want %d", entryCount, orderCount, maxToolSchemaJSONCacheEntries)
	}
}

func resetToolSchemaJSONCacheForTest(t *testing.T) {
	t.Helper()

	toolSchemaJSONCache.mu.Lock()
	oldEntries := toolSchemaJSONCache.entries
	oldOrder := toolSchemaJSONCache.order
	toolSchemaJSONCache.entries = make(map[uintptr]*toolSchemaJSONCacheEntry)
	toolSchemaJSONCache.order = nil
	toolSchemaJSONCache.mu.Unlock()

	t.Cleanup(func() {
		toolSchemaJSONCache.mu.Lock()
		toolSchemaJSONCache.entries = oldEntries
		toolSchemaJSONCache.order = oldOrder
		toolSchemaJSONCache.mu.Unlock()
	})
}
