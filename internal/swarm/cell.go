package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/codemode"
)

const (
	cellImport     = "swarm:manifest"
	cellModuleName = "swarm-manifest.js"
	cellTimeout    = 5 * time.Second
)

// cellModule is an immutable in-memory snapshot, with no fallback resolver.
type cellModule string

func (cellModule) Normalize(base, specifier string) (string, error) {
	// codemode evaluates the host-supplied async body as cell.js. Reject
	// imports from the manifest itself, including imports of itself.
	if base == "cell.js" && specifier == cellImport {
		return cellModuleName, nil
	}
	return "", fmt.Errorf("swarm JavaScript import not allowed: %q", specifier)
}

func (m cellModule) Source(name string) (string, error) {
	if name != cellModuleName {
		return "", fmt.Errorf("swarm JavaScript module not admitted: %q", name)
	}
	return string(m), nil
}

func evalCell(ctx context.Context, source, body string, state json.RawMessage) (cellResult, error) {
	if len(source) > maxManifestBytes {
		return cellResult{}, fmt.Errorf("swarm JavaScript module exceeds %d bytes", maxManifestBytes)
	}
	ctx, cancel := context.WithTimeout(ctx, cellTimeout)
	defer cancel()

	// Capture codemode's output function before running module code. Only a
	// real body return can supply the result; a lone text() is not sufficient.
	code := `
const emitResult = text;
const manifestModule = await import("` + cellImport + `");
if (!("default" in manifestModule)) throw new Error("manifest must have a default export");
const value = await (async () => {
  const spec = manifestModule.default;
` + body + `
})();
if (value === undefined) throw new Error("swarm JavaScript must return a JSON value");
emitResult(value);
`
	result := codemode.Run(ctx, codemode.Input{Code: code, State: state}, nil, nil, cellModule(source))
	if result.Status != "completed" || !result.StateCommitted {
		if err := ctx.Err(); err != nil {
			return cellResult{}, fmt.Errorf("run swarm JavaScript: %w", err)
		}
		return cellResult{}, fmt.Errorf("run swarm JavaScript (%s): %s", result.Status, result.Error)
	}
	if len(result.Output) != 1 || result.Output[0].Kind != "text" || !json.Valid(result.Output[0].Value) {
		return cellResult{}, errors.New("swarm JavaScript must return one JSON value without additional output")
	}
	return cellResult{Value: result.Output[0].Value, State: result.State}, nil
}
