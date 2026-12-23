import { fireEvent, render, screen, waitFor } from '@testing-library/preact';
import { expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { composerCompletions } from '../domain/completions';
import { AppStore } from '../stores/app-store';
import { testConfig, testSession } from '../stores/store-test-fixtures';
import { Composer } from './Composer';

const setup = () => {
  const store = new AppStore(testConfig);
  store.sessions.value = [testSession()];
  store.activeSessionId.value = 's1';
  store.draftActive.value = false;
  store.startupDone.value = true;
  store.send = vi.fn(async () => undefined);
  store.toast = vi.fn();
  const promptCache = vi.fn(async (_id: string, mode = '') => ({
    mode: mode || 'auto',
    active: '5m',
    message: `Cache lifetime: ${mode || 'auto'}.`,
  }));
  store.endpoints.promptCache = promptCache;
  render(
    <StoreContext.Provider value={store}>
      <Composer />
    </StoreContext.Provider>,
  );
  const textbox = screen.getByRole<HTMLTextAreaElement>('textbox', { name: 'Message' });
  const type = (value: string) =>
    fireEvent.input(textbox, {
      target: { value, selectionStart: value.length, selectionEnd: value.length },
    });
  const submit = (value: string) => {
    type(value);
    fireEvent.keyDown(textbox, { key: 'Escape' });
    fireEvent.keyDown(textbox, { key: 'Enter' });
  };
  return { store, promptCache, submit, type };
};

it('shows and changes the cache lifetime', async () => {
  const { store, promptCache, submit } = setup();
  submit('/cache');
  await waitFor(() =>
    expect(store.toast).toHaveBeenLastCalledWith('Cache lifetime: auto.', 'success'),
  );
  submit('/cache 1H');
  await waitFor(() => expect(promptCache).toHaveBeenLastCalledWith('s1', '1h'));
  await waitFor(() =>
    expect(store.toast).toHaveBeenLastCalledWith('Cache lifetime: 1h.', 'success'),
  );
  expect(store.prompt.value).toBe('');
  expect(store.send).not.toHaveBeenCalled();
});

it('opens the keepalive statistics without a request, even during a run', () => {
  const { store, promptCache, submit } = setup();
  store.sessions.value = [testSession({ activeRun: true, activeResponseId: 'r1' })];
  expect(store.runActive.value).toBe(true);
  submit('/cache stats');
  expect(store.modal.value).toBe('inspect-cache');
  expect(store.prompt.value).toBe('');
  expect(promptCache).not.toHaveBeenCalled();
  expect(store.send).not.toHaveBeenCalled();
});

it('offers the statistics neither to unsent drafts nor to linked devices', () => {
  const { store, submit } = setup();
  store.draftActive.value = true;
  submit('/cache stats');
  expect(store.toast).toHaveBeenLastCalledWith(
    'Start the conversation before using /cache.',
    'error',
  );
  store.draftActive.value = false;
  store.linkedDevicesMode.value = true;
  submit('/cache stats');
  expect(store.toast).toHaveBeenLastCalledWith(
    '/cache is unavailable on this linked device.',
    'error',
  );
  expect(store.modal.value).toBe('');
});

it('rejects bad values, unsent drafts and linked devices without a request', () => {
  const { store, promptCache, submit, type } = setup();
  submit('/cache 2h');
  expect(store.toast).toHaveBeenLastCalledWith('Usage: /cache [auto|5m|1h|stats]', 'error');
  store.draftActive.value = true;
  submit('/cache 1h');
  expect(store.toast).toHaveBeenLastCalledWith(
    'Start the conversation before using /cache.',
    'error',
  );
  store.draftActive.value = false;
  store.linkedDevicesMode.value = true;
  submit('/cache 1h');
  expect(store.toast).toHaveBeenLastCalledWith(
    '/cache is unavailable on this linked device.',
    'error',
  );
  expect(promptCache).not.toHaveBeenCalled();
  type('/cache ');
  expect(screen.queryByRole('option', { name: /\/cache/ })).toBeNull();
  store.linkedDevicesMode.value = false;
  type('/cache 1');
  expect(screen.getByRole('option', { name: /\/cache 1h/ })).toBeInTheDocument();
});

it('completes the lifetimes, including during a run', () => {
  const values = (input: string) =>
    composerCompletions(input, [], [], true).map((entry) => entry.value);
  expect(values('/cac')).toEqual(['/cache']);
  expect(values('/cache ')).toEqual(['auto', '5m', '1h', 'stats']);
  expect(values('/cache 1')).toEqual(['1h']);
  expect(values('/cache s')).toEqual(['stats']);
});
