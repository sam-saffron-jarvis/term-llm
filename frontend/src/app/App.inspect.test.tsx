import { act, fireEvent, render, screen, waitFor } from '@testing-library/preact';
import { afterEach, expect, it, vi } from 'vitest';
import { App } from './App';
import { AppStore } from '../stores/app-store';
import { testConfig, testSession } from '../stores/store-test-fixtures';

let store: AppStore;
afterEach(() => store?.dispose());

function setup() {
  store = new AppStore(testConfig);
  store.bootstrap = vi.fn(async () => undefined);
  store.startupDone.value = true;
  store.sessions.value = [testSession()];
  store.activeSessionId.value = 's1';
  store.draftActive.value = false;
  store.endpoints.sessionInspect = vi.fn(async () => ({
    schema_version: 1 as const,
    session_id: 's1',
    transcript_rev: 1,
    scope: 'persisted_history' as const,
    header: { runtime: { loaded: false } },
    blocks: [],
  }));
  render(<App store={store} />);
}

it.each([
  ['MacIntel', { metaKey: true }, { ctrlKey: true }],
  ['Linux x86_64', { ctrlKey: true }, { metaKey: true }],
] as const)(
  'toggles Inspect with the platform primary+O on %s',
  async (platform, primary, wrong) => {
    const original = Object.getOwnPropertyDescriptor(navigator, 'platform');
    Object.defineProperty(navigator, 'platform', { configurable: true, value: platform });
    try {
      setup();
      const wrongEvent = new KeyboardEvent('keydown', { key: 'o', ...wrong, cancelable: true });
      fireEvent(window, wrongEvent);
      expect(wrongEvent.defaultPrevented).toBe(false);
      expect(store.modal.value).toBe('');
      const event = new KeyboardEvent('keydown', { key: 'o', ...primary, cancelable: true });
      fireEvent(window, event);
      expect(event.defaultPrevented).toBe(true);
      expect(store.modal.value).toBe('inspect');
      expect(await screen.findByRole('dialog', { name: 'Inspect' })).toBeVisible();
      fireEvent.keyDown(window, { key: 'O', ...primary });
      await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Inspect' })).toBeNull());
      expect(store.modal.value).toBe('');
    } finally {
      if (original) Object.defineProperty(navigator, 'platform', original);
      else Reflect.deleteProperty(navigator, 'platform');
    }
  },
);

it('closes the keepalive statistics with primary+O', async () => {
  setup();
  act(() => {
    store.modal.value = 'inspect-cache';
  });
  expect(await screen.findByRole('dialog', { name: 'Inspect' })).toBeVisible();
  const mac = /Mac|iPhone|iPad|iPod/.test(navigator.platform);
  fireEvent.keyDown(window, { key: 'o', ...(mac ? { metaKey: true } : { ctrlKey: true }) });
  expect(store.modal.value).toBe('');
});

it('leaves primary+O to the shared shell', () => {
  setup();
  const mac = /Mac|iPhone|iPad|iPod/.test(navigator.platform);
  const primary = mac ? { metaKey: true } : { ctrlKey: true };
  const shell = document.createElement('div');
  shell.className = 'shell-overlay';
  const terminal = document.createElement('textarea');
  shell.append(terminal);
  document.body.append(shell);
  try {
    const event = new KeyboardEvent('keydown', {
      key: 'o',
      ...primary,
      cancelable: true,
      bubbles: true,
    });
    fireEvent(terminal, event);
    expect(event.defaultPrevented).toBe(false);
    expect(store.modal.value).toBe('');
  } finally {
    shell.remove();
  }
});

it('leaves browser Open untouched without a session or while authentication is required', () => {
  setup();
  const mac = /Mac|iPhone|iPad|iPod/.test(navigator.platform);
  const primary = mac ? { metaKey: true } : { ctrlKey: true };
  act(() => {
    store.authRequired.value = true;
  });
  const unauthorized = new KeyboardEvent('keydown', { key: 'o', ...primary, cancelable: true });
  fireEvent(window, unauthorized);
  expect(unauthorized.defaultPrevented).toBe(false);
  expect(store.modal.value).toBe('');
  act(() => {
    store.authRequired.value = false;
    store.draftActive.value = true;
    store.activeSessionId.value = '';
  });
  const noSession = new KeyboardEvent('keydown', { key: 'o', ...primary, cancelable: true });
  fireEvent(window, noSession);
  expect(noSession.defaultPrevented).toBe(false);
  expect(store.modal.value).toBe('');
});

it('closes Widgets with primary+K after the last enabled widget disappears', async () => {
  setup();
  const mac = /Mac|iPhone|iPad|iPod/.test(navigator.platform);
  const shortcut = { key: 'k', ...(mac ? { metaKey: true } : { ctrlKey: true }) };
  act(() => {
    store.widgets.value = [{ id: 'usage', name: 'Usage', url: '/ui/widgets/usage/' }];
  });
  fireEvent.keyDown(window, shortcut);
  expect(await screen.findByRole('dialog', { name: 'Widgets' })).toBeVisible();

  act(() => {
    store.widgets.value = [];
  });
  expect(screen.getByText('No widgets available')).toBeVisible();
  fireEvent.keyDown(window, shortcut);
  expect(store.modal.value).toBe('');
  expect(screen.queryByRole('dialog', { name: 'Widgets' })).toBeNull();
  fireEvent.keyDown(window, shortcut);
  expect(store.modal.value).toBe('');
});
