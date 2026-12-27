//go:build !js

package swarm

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestEvalCellDefaultExportAndState(t *testing.T) {
	const source = `
		const increment = await Promise.resolve(2);
		export default { increment };
	`
	const body = `
		const n = load('n') + spec.increment;
		store('n', n);
		return {n};
	`
	got, err := evalCell(context.Background(), source, body, json.RawMessage(`{"n":40}`))
	if err != nil {
		t.Fatal(err)
	}
	for label, raw := range map[string]json.RawMessage{"value": got.Value, "state": got.State} {
		var decoded struct {
			N int `json:"n"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil || decoded.N != 42 {
			t.Errorf("%s = %s, want a JSON object with n=42 (decode error: %v)", label, raw, err)
		}
	}
}

func TestEvalCellHasNoAmbientHostCapabilities(t *testing.T) {
	const source = `
		if (Object.keys(tools).length !== 0 || typeof fetch !== 'undefined' || typeof process !== 'undefined') {
			throw new Error('unexpected ambient host capability');
		}
		export default null;
	`
	got, err := evalCell(context.Background(), source, `return spec;`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Value) != "null" {
		t.Fatalf("value = %s, want null", got.Value)
	}
}

func TestEvalCellRejectsInvalidExecution(t *testing.T) {
	const okSource = `export default {};`
	for _, tt := range []struct {
		name, source, body string
	}{
		{"static import", `import fs from 'node:fs'; export default fs;`, `return true;`},
		{"dynamic import", okSource, `await import('./other.js'); return true;`},
		{"host tool call", okSource, `await tools.read_file({}); return true;`},
		{"missing default export", `export const note = 1;`, `return true;`},
		{"module throw", `throw new Error('module failed'); export default {};`, `return true;`},
		{"undefined return", okSource, `return undefined;`},
		{"oversized source", okSource + "//" + strings.Repeat("x", 64<<10), `return spec;`},
		{"oversized output", okSource, `return 'x'.repeat(65537);`},
		{"side output", `text('extra'); export default {};`, `return spec;`},
		{"side output without return", okSource, `text('not a return value');`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := evalCell(context.Background(), tt.source, tt.body, nil); err == nil {
				t.Fatal("invalid cell unexpectedly succeeded")
			}
		})
	}
}
