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
