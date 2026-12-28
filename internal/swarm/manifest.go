package swarm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

const maxManifestBytes = 64 << 10

func loadManifest(ctx context.Context, path string) (manifest, string, error) {
	var m manifest
	if err := ctx.Err(); err != nil {
		return m, "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return m, "", fmt.Errorf("open swarm manifest: %w", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	_ = f.Close()
	if readErr != nil {
		return m, "", fmt.Errorf("read swarm manifest %q: %w", path, readErr)
	}
	if len(data) > maxManifestBytes {
		return m, "", fmt.Errorf("swarm manifest %q exceeds 64 KiB", path)
	}

	source := string(data)
	m, err = evalManifest(ctx, source, fmt.Sprintf("swarm manifest %q", path))
	if err != nil {
		return manifest{}, "", err
	}
	return m, source, nil
}

// evalManifest validates an in-memory module identically for CLI and Code Mode.
func evalManifest(ctx context.Context, source, description string) (manifest, error) {
	result, err := evalCell(ctx, source, manifestBody, nil)
	if err != nil {
		return manifest{}, fmt.Errorf("evaluate %s: %w", description, err)
	}
	if !json.Valid(result.Value) {
		return manifest{}, fmt.Errorf("%s did not return valid JSON", description)
	}
	var m manifest
	decoder := json.NewDecoder(bytes.NewReader(result.Value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil {
		return manifest{}, fmt.Errorf("decode %s: %w", description, err)
	}
	if m.Agents == nil {
		return manifest{}, fmt.Errorf("%s must contain an agents array", description)
	}
	return m, nil
}

// Validate the JS shape before JSON serialization can omit functions and
// undefined values. The original source retains each tool's execute method.
const manifestBody = `
const has = (value, key) => Object.prototype.hasOwnProperty.call(value, key);
const object = (value) => value !== null && typeof value === 'object' && !Array.isArray(value);
const fields = (value, at, names) => {
  if (!object(value)) throw new Error(at + ' must be an object');
  for (const key of Object.keys(value)) {
    if (!names.includes(key)) throw new Error(at + ' has unknown field ' + key);
  }
};
const stringField = (value, key, at) => {
  const s = has(value, key) ? value[key] : undefined;
  if (typeof s !== 'string') throw new Error(at + '.' + key + ' must be a string');
  return s;
};
fields(spec, 'manifest', ['agents', 'tools']);
const rawAgents = has(spec, 'agents') ? spec.agents : undefined;
if (!Array.isArray(rawAgents)) throw new Error('manifest.agents must be an array');
const agents = Array.from(rawAgents, (entry, index) => {
  const at = 'agents[' + index + ']';
  fields(entry, at, ['name', 'agent', 'model', 'prompt', 'count']);
  const agent = stringField(entry, 'agent', at);
  const prompt = stringField(entry, 'prompt', at);
  const count = has(entry, 'count') ? entry.count : 1;
  if (!Number.isSafeInteger(count) || count < 1) {
    throw new Error(at + '.count must be a positive integer');
  }
  const assignment = {agent, prompt, count};
  if (has(entry, 'name')) assignment.name = stringField(entry, 'name', at);
  if (has(entry, 'model')) assignment.model = stringField(entry, 'model', at);
  return assignment;
});
const rawTools = has(spec, 'tools') ? spec.tools : null;
if (rawTools === null) return {agents, tools: null};
if (!Array.isArray(rawTools)) throw new Error('manifest.tools must be an array or null');
const tools = Array.from(rawTools, (entry, index) => {
  if (typeof entry === 'string') return {name: entry};
  const at = 'tools[' + index + ']';
  fields(entry, at, ['name', 'description', 'parameters', 'execute']);
  const name = stringField(entry, 'name', at);
  if (name === 'board_read' || name === 'board_post') {
    throw new Error(at + ': built-in tool ' + name + ' must be specified by name');
  }
  if (!has(entry, 'execute') || typeof entry.execute !== 'function') {
    throw new Error(at + '.execute must be a function');
  }
  const description = stringField(entry, 'description', at);
  const parameters = has(entry, 'parameters') ? entry.parameters : undefined;
  if (!object(parameters)) throw new Error(at + '.parameters must be an object');
  return {name, description, parameters};
});
return {agents, tools};
`
