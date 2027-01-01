//go:build !js

package codemode

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

type swarmPlainHost struct {
	calls atomic.Int32
}

func (h *swarmPlainHost) Call(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	h.calls.Add(1)
	return json.RawMessage(`{}`), nil
}

func (h *swarmPlainHost) Describe(context.Context, []string) (json.RawMessage, error) {
	h.calls.Add(1)
	return json.RawMessage(`[]`), nil
}

type swarmProbeHost struct {
	swarmPlainHost
	limit   int
	receipt json.RawMessage
	err     error

	mu       sync.Mutex
	ops      []string
	requests []json.RawMessage
}

var _ SwarmHost = (*swarmProbeHost)(nil)

func (h *swarmProbeHost) SwarmLimit(context.Context) int { return h.limit }

func (h *swarmProbeHost) CallSwarm(_ context.Context, op string, args json.RawMessage) (json.RawMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ops = append(h.ops, op)
	h.requests = append(h.requests, append(json.RawMessage(nil), args...))
	return h.receipt, h.err
}

func (h *swarmProbeHost) requireRequests(t *testing.T, want ...string) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.calls.Load() != 0 || len(h.requests) != len(want) {
		t.Fatalf("ordinary calls = %d, typed requests = %s; want no ordinary calls and %d typed requests", h.calls.Load(), h.requests, len(want))
	}
	for i, args := range h.requests {
		assertSwarmJSON(t, args, want[i])
	}
}

func assertSwarmJSON(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	var actual, expected any
	must.NoErr(t, json.Unmarshal(got, &actual))
	must.NoErr(t, json.Unmarshal([]byte(want), &expected))
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("got %s; want %s", got, want)
	}
}

func swarmCellValue(t *testing.T, result Result) json.RawMessage {
	t.Helper()
	if result.Status != "completed" || len(result.Output) != 1 || result.Output[0].Kind != "text" {
		t.Fatalf("expected a completed cell with one text value: %+v", result)
	}
	return result.Output[0].Value
}

func startSwarmTestCell(t *testing.T, host Host, code string) json.RawMessage {
	t.Helper()
	var emitted []Emission
	cell, err := StartCell(t.Context(), CellSpec{Host: host, Names: []string{"probe"}, Input: Input{Code: code}, Sink: func(kind string, value json.RawMessage) error {
		emitted = append(emitted, Emission{Kind: kind, Value: append(json.RawMessage(nil), value...)})
		return nil
	}})
	must.NoErr(t, err)
	defer cell.Cancel()
	result := waitCellDone(t, cell)
	result.Output = emitted
	return swarmCellValue(t, result)
}

func TestSwarmHelpAndExample(t *testing.T) {
	t.Parallel()
	const receipt = `{"id":"run-1","status":"partial","counts":{"total":2,"completed":1,"failed":1},"members":[{"id":"w01","agent":"developer","agent_id":"a1","status":"completed","output":"Try empty input."},{"id":"w02","agent":"developer","agent_id":"a2","status":"failed","error":"no result"}]}`
	host := &swarmProbeHost{limit: 50, receipt: json.RawMessage(receipt)}
	value := startSwarmTestCell(t, host, `
const api = globalThis.swarm;
if (!Object.isFrozen(api) || typeof api.run !== 'function') throw Error('missing frozen swarm API');
if (Object.keys(tools).join(',') !== 'probe') throw Error('swarm leaked into tools');
const help = api.help();
const topics = [help, api.help('tools'), api.help('examples')];
if (topics.some(topic => typeof topic !== 'string' || !topic) || new Set(topics).size !== topics.length) {
  throw Error('help topics must return distinct strings synchronously');
}
try { api.help('not-a-topic'); }
catch (reason) {
  if (!String(reason).includes('tools') || !String(reason).includes('examples')) throw reason;
  return help;
}
throw Error('unknown topic should throw');`)
	host.requireRequests(t)

	var help string
	must.NoErr(t, json.Unmarshal(value, &help))
	if want := SwarmHelp(host.limit); help != want {
		t.Fatalf("JS swarm help = %q; want the Go overview %q", help, want)
	}
	if !strings.Contains(help, "Host concurrency: 50 swarm members at most") {
		t.Fatalf("swarm help omits concurrency: %s", help)
	}
	_, rest, found := strings.Cut(help, "```js\n")
	if !found {
		t.Fatalf("swarm help has no fenced JS example: %s", help)
	}
	example, _, found := strings.Cut(rest, "\n```")
	if !found {
		t.Fatalf("swarm help has an unterminated example: %s", help)
	}
	assertSwarmJSON(t, startSwarmTestCell(t, host, example), receipt)
	host.requireRequests(t, `{"agents":[{"name":"in1","agent":"developer","prompt":"List untested input edge cases. Post any that need an error-path test to err1."},{"name":"err1","agent":"developer","prompt":"List untested error paths. Include any that in1 posts to you."}]}`)
}

func TestSwarmBridgeRejectionReason(t *testing.T) {
	t.Parallel()
	host := &swarmProbeHost{
		limit: 50,
		err: &Error{
			Code:    "invalid_swarm",
			Message: "plan rejected",
			CallID:  "run-2",
			Outcome: "not_started",
		},
	}
	value := startSwarmTestCell(t, host, `
for await (const result of settleInOrder([swarm.run({agents: []})])) {
  const {status, reason} = result;
  if (status !== 'rejected' || !(reason instanceof Error)) throw Error('expected a rejected Error');
  return Object.assign({message: reason.message}, reason);
}
throw Error('no rejection observed');`)
	assertSwarmJSON(t, value, `{"code":"invalid_swarm","message":"plan rejected","call_id":"run-2","outcome":"not_started"}`)
	host.requireRequests(t, `{"agents":[]}`)
}

func TestSwarmUnavailableCells(t *testing.T) {
	t.Parallel()
	const code = `return [typeof swarm, Object.hasOwn(globalThis, 'swarm'), Object.keys(tools)];`
	const want = `["undefined",false,["probe"]]`

	t.Run("disabled async host", func(t *testing.T) {
		host := &swarmProbeHost{}
		assertSwarmJSON(t, startSwarmTestCell(t, host, code), want)
		host.requireRequests(t)
	})
	t.Run("ordinary async host", func(t *testing.T) {
		host := &swarmPlainHost{}
		assertSwarmJSON(t, startSwarmTestCell(t, host, code), want)
		if got := host.calls.Load(); got != 0 {
			t.Fatalf("unexpected host calls: %d", got)
		}
	})
	t.Run("enabled legacy host", func(t *testing.T) {
		host := &swarmProbeHost{limit: 50}
		value := swarmCellValue(t, Run(context.Background(), Input{Code: code}, []string{"probe"}, host, nil))
		assertSwarmJSON(t, value, want)
		host.requireRequests(t)
	})
}

func TestSwarmBoardCallsCarryOperation(t *testing.T) {
	t.Parallel()
	host := &swarmProbeHost{limit: 1, receipt: json.RawMessage(`{"ok":true}`)}
	startSwarmTestCell(t, host, `
await swarm.list();
await swarm.read('s1', { after: 4, id: 'other' });
await swarm.read('s1');
return await swarm.post('s1', { to: ['w01'], message: 'hi' });`)
	host.requireRequests(t, `{}`, `{"after":4,"id":"s1"}`, `{"id":"s1"}`, `{"id":"s1","to":["w01"],"message":"hi"}`)
	if got := strings.Join(host.ops, ","); got != "list,read,read,post" {
		t.Fatalf("operations = %s", got)
	}
}
