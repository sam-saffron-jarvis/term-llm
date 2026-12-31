import { initialProjection, reduceResponse } from '../domain/response';
import type { ToolCall } from '../domain/types';
import { act, render } from '@testing-library/preact';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import { extensionHost } from '../stores/extension-host';
import { extensionRuntime } from '../stores/extension-runtime';
import { testConfig } from '../stores/store-test-fixtures';
import { ToolDecorations } from './ToolDecorations';

let store: AppStore;

beforeEach(() => {
  localStorage.clear();
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
  store = new AppStore(testConfig);
  extensionRuntime.loaded.value = ['meter'];
});

afterEach(() => {
  store.dispose();
  extensionRuntime.loaded.value = [];
  extensionRuntime.errors.value = [];
  extensionRuntime.safeMode.value = false;
});

it('refreshes immutable summaries, clears stale DOM and disposes registrations', () => {
  const ui = extensionHost(store, 'meter');
  const cleanup = vi.fn();
  const snapshots: unknown[] = [];
  const remove = ui.transcript.registerToolGroupDecoration(({ element, tools }) => {
    snapshots.push(tools);
    element.append(tools[0].status);
    return cleanup;
  });
  function card(status: 'running' | 'done') {
    return (
      <StoreContext.Provider value={store}>
        <ToolDecorations
          expanded={false}
          tools={[{ id: '1', name: 'shell', status, arguments: 'private', result: 'private' }]}
        />
      </StoreContext.Provider>
    );
  }
  const view = render(card('running'));
  expect(view.container.textContent).toBe('running');
  view.rerender(card('done'));
  expect(view.container.textContent).toBe('done');
  expect(cleanup).toHaveBeenCalledOnce();
  expect(snapshots[0]).toEqual([{ id: '1', name: 'shell', status: 'running', images: [] }]);
  expect(Object.isFrozen(snapshots[0])).toBe(true);
  act(remove);
  expect(view.container.textContent).toBe('');
  expect(cleanup).toHaveBeenCalledTimes(2);
});

it('isolates a broken renderer and ignores failed activations and safe mode', () => {
  const ui = extensionHost(store, 'meter');
  ui.transcript.registerToolGroupDecoration(({ element }) => {
    element.append('partial');
    throw Error('broken');
  });
  ui.transcript.registerToolGroupDecoration(({ element }) => element.append('visible'));
  extensionHost(store, 'missing').transcript.registerToolGroupDecoration(({ element }) =>
    element.append('never'),
  );
  const view = render(
    <StoreContext.Provider value={store}>
      <ToolDecorations expanded={false} tools={[{ id: '1', name: 'shell', status: 'done' }]} />
    </StoreContext.Provider>,
  );
  expect(view.container.textContent).toBe('visible');
  expect(extensionRuntime.errors.value).toContain('meter: Error: broken');
  act(() => {
    extensionRuntime.safeMode.value = true;
  });
  expect(view.container.textContent).toBe('');
});

it('keeps the focused preview when arguments stream into a later group', () => {
  extensionHost(store, 'meter').transcript.registerToolGroupDecoration(({ element, tools }) => {
    element.append(tools[0].images[0].createButton());
  });
  const before = initialProjection({
    responseId: 'r1',
    sessionId: 's1',
    epoch: 1,
    status: 'connecting',
    lastSequence: 0,
    startedRev: 0,
    reconnects: 0,
  });
  before.messages = [
    {
      id: 'first',
      role: 'tool-group',
      created: 1,
      content: '',
      tools: [{ id: 'v', name: 'view_image', status: 'done', images: ['/one.png'] }],
    },
    {
      id: 'later',
      role: 'tool-group',
      created: 2,
      content: '',
      tools: [{ id: 's', name: 'shell', status: 'running' }],
    },
  ];
  const card = (tools: ToolCall[]) => (
    <StoreContext.Provider value={store}>
      <ToolDecorations tools={tools} expanded={false} />
    </StoreContext.Provider>
  );
  const view = render(card(before.messages[0].tools!));
  const button = view.getByRole('button');
  button.focus();
  const after = reduceResponse(before, {
    type: 'response.function_call_arguments.delta',
    response_id: 'r1',
    run_epoch: 1,
    sequence_number: 1,
    call_id: 's',
    delta: '{"command":',
  });
  expect(after.messages[1].tools![0].arguments).toBe('{"command":');
  view.rerender(card(after.messages[0].tools!));
  expect(document.activeElement).toBe(button);
  view.rerender(card([{ ...after.messages[0].tools![0], images: ['/two.png'] }]));
  expect(view.getByRole('img')).toHaveAttribute('src', '/two.png');
});
