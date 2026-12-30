import { act, fireEvent, render, screen } from '@testing-library/preact';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import { extensionHost } from '../stores/extension-host';
import { extensionRuntime } from '../stores/extension-runtime';
import { testConfig } from '../stores/store-test-fixtures';
import { Header, RuntimeSettings } from './Header';

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

let store: AppStore | undefined;

beforeEach(async () => {
  localStorage.clear();
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
  extensionRuntime.loaded.value = ['picker-a', 'picker-b'];
  extensionRuntime.errors.value = [];
  extensionRuntime.safeMode.value = false;
  await RuntimeSettings.preload();
});

afterEach(() => {
  store?.dispose();
  store = undefined;
  extensionRuntime.loaded.value = [];
  extensionRuntime.errors.value = [];
  extensionRuntime.safeMode.value = false;
});

function setup() {
  store = new AppStore(testConfig);
  store.providers.value = [
    { id: 'openai', name: 'OpenAI', is_default: true, default_model: 'gpt-5', models: ['gpt-5'] },
    { id: 'chatgpt', name: 'ChatGPT', type: 'chatgpt', default_model: 'sol', models: ['sol'] },
  ];
  store.runtime.modelCatalogs.value = {
    openai: [{ id: 'gpt-5', name: 'GPT-5', provider: 'openai', efforts: ['low', 'high'] }],
  };
  store.models.value = store.runtime.modelCatalogs.value.openai;
  store.selectedProvider.value = 'openai';
  store.selectedModel.value = 'gpt-5';
  render(
    <StoreContext.Provider value={store}>
      <Header />
    </StoreContext.Provider>,
  );
  return store;
}

async function openPopover() {
  const trigger = screen.getByRole('button', { name: /^Runtime settings:/ });
  await userEvent.click(trigger);
  const dialog = await screen.findByRole('dialog', { name: 'Runtime settings' });
  return { trigger, dialog: dialog as HTMLDialogElement };
}

describe('RuntimeSettings extension picker slot', () => {
  it('replaces provider through speed while retaining header, close, focus, and MCP row', async () => {
    const s = setup();
    const ui = extensionHost(s, 'picker-a');
    expect(() => ui.runtime.registerPicker(null as never)).toThrow(TypeError);

    const disposeRender = vi.fn();
    ui.runtime.registerPicker(({ element }) => {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.textContent = 'Fast Preset';
      element.append(btn);
      return disposeRender;
    });

    const { trigger, dialog } = await openPopover();

    // Custom slot is mounted; native provider/model/effort selects are replaced.
    expect(screen.getByRole('button', { name: 'Fast Preset' })).toBeVisible();
    expect(screen.queryByRole('combobox', { name: 'Provider' })).not.toBeInTheDocument();
    expect(screen.queryByRole('combobox', { name: 'Runtime model' })).not.toBeInTheDocument();
    expect(screen.queryByRole('combobox', { name: 'Reasoning effort' })).not.toBeInTheDocument();

    // Host retains header title, close button (with opening focus), and MCP row.
    expect(dialog.querySelector('.runtime-popover-title')).toHaveTextContent('Runtime');
    const closeBtn = screen.getByRole('button', { name: 'Close runtime settings' });
    expect(closeBtn).toHaveFocus();
    expect(screen.getByRole('button', { name: 'Manage MCP servers' })).toBeVisible();

    await userEvent.click(closeBtn);
    expect(disposeRender).toHaveBeenCalledOnce();
    expect(screen.queryByRole('dialog', { name: 'Runtime settings' })).not.toBeInTheDocument();
    expect(trigger).toHaveFocus();
  });

  it('respects safe mode and failed-activation gates like HeaderExtensions', async () => {
    const s = setup();
    extensionHost(s, 'failed-ext').runtime.registerPicker(({ element }) => {
      element.textContent = 'Unloaded picker';
    });

    // Unloaded extension is ignored -> native controls render.
    await openPopover();
    expect(screen.getByRole('combobox', { name: 'Provider' })).toBeVisible();
    expect(screen.queryByText('Unloaded picker')).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Close runtime settings' }));

    // Ready extension renders, then safe mode turns on while open -> falls back to native.
    const cleanup = vi.fn();
    extensionHost(s, 'picker-a').runtime.registerPicker(({ element }) => {
      element.textContent = 'Ready picker';
      return cleanup;
    });
    const { dialog } = await openPopover();
    expect(screen.getByText('Ready picker')).toBeVisible();

    act(() => {
      extensionRuntime.safeMode.value = true;
    });
    expect(cleanup).toHaveBeenCalledOnce();
    expect(screen.queryByText('Ready picker')).not.toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'Provider' })).toBeVisible();
    expect(dialog).toBeInTheDocument();
  });

  it('uses last registration at open, falls back to native on disposal/throw/empty render, and allows synchronous placeholders', async () => {
    const s = setup();
    const uiA = extensionHost(s, 'picker-a');
    const uiB = extensionHost(s, 'picker-b');

    uiA.runtime.registerPicker(({ element }) => {
      element.textContent = 'Picker A';
    });
    const disposeB = uiB.runtime.registerPicker(({ element }) => {
      const box = document.createElement('div');
      box.textContent = 'Loading presets…';
      element.append(box);
      return () => {
        throw new Error('cleanup boom');
      };
    });

    // Last registration (B) wins at open; synchronous placeholder stays mounted.
    await openPopover();
    expect(screen.getByText('Loading presets…')).toBeVisible();
    expect(screen.queryByText('Picker A')).not.toBeInTheDocument();

    // A later registration added while open does not hijack the open popover.
    const disposeC = uiA.runtime.registerPicker(({ element }) => {
      element.textContent = 'Picker C';
    });
    expect(screen.getByText('Loading presets…')).toBeVisible();

    // Disposing the open registration (B) falls back to native and isolates cleanup errors.
    act(() => {
      disposeB();
    });
    expect(screen.getByRole('combobox', { name: 'Provider' })).toBeVisible();
    expect(extensionRuntime.errors.value).toContain('picker-b: Error: cleanup boom');
    await userEvent.click(screen.getByRole('button', { name: 'Close runtime settings' }));

    // Next open picks up Picker C (last registration at open).
    await openPopover();
    expect(screen.getByText('Picker C')).toBeVisible();
    await userEvent.click(screen.getByRole('button', { name: 'Close runtime settings' }));
    disposeC();

    // Empty synchronous render cleans up and falls back to native.
    const emptyCleanup = vi.fn();
    const disposeEmpty = uiA.runtime.registerPicker(() => emptyCleanup);
    await openPopover();
    expect(emptyCleanup).toHaveBeenCalledOnce();
    expect(screen.getByRole('combobox', { name: 'Provider' })).toBeVisible();
    await userEvent.click(screen.getByRole('button', { name: 'Close runtime settings' }));
    disposeEmpty();

    // Synchronous throw clears partial DOM, reports error, and falls back to native.
    const disposeThrow = uiA.runtime.registerPicker(({ element }) => {
      element.textContent = 'Half drawn';
      throw new Error('render boom');
    });
    await openPopover();
    expect(screen.queryByText('Half drawn')).not.toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'Provider' })).toBeVisible();
    expect(extensionRuntime.errors.value).toContain('picker-a: Error: render boom');
    await userEvent.click(screen.getByRole('button', { name: 'Close runtime settings' }));
    disposeThrow();

    // Synchronous showDefault() cleans up and falls back to native immediately.
    const syncDefaultCleanup = vi.fn();
    const disposeSyncDefault = uiA.runtime.registerPicker(({ element, showDefault }) => {
      element.textContent = 'Ignored';
      showDefault();
      return syncDefaultCleanup;
    });
    await openPopover();
    expect(syncDefaultCleanup).toHaveBeenCalledOnce();
    expect(screen.queryByText('Ignored')).not.toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'Provider' })).toBeVisible();
    await userEvent.click(screen.getByRole('button', { name: 'Close runtime settings' }));
    disposeSyncDefault();
  });

  it('applies showDefault for this opening only and does not cancel an initiated set() on close', async () => {
    const s = setup();
    const gate = deferred<Record<string, unknown>>();
    s.endpoints.models = vi.fn(() => gate.promise);

    const ui = extensionHost(s, 'picker-a');
    let pendingSet: Promise<unknown> | undefined;
    const cleanup = vi.fn();

    ui.runtime.registerPicker(({ element, showDefault }) => {
      const fullBtn = document.createElement('button');
      fullBtn.type = 'button';
      fullBtn.textContent = 'Full picker';
      fullBtn.onclick = () => showDefault();

      const pickBtn = document.createElement('button');
      pickBtn.type = 'button';
      pickBtn.textContent = 'Pick Sol';
      pickBtn.onclick = () => {
        pendingSet = ui.runtime.set({ provider: 'chatgpt', model: 'sol', effort: 'high' });
      };

      element.append(fullBtn, pickBtn);
      return cleanup;
    });

    // showDefault switches to native for this opening only.
    const { dialog } = await openPopover();
    await userEvent.click(screen.getByRole('button', { name: 'Full picker' }));
    expect(cleanup).toHaveBeenCalledTimes(1);
    expect(screen.getByRole('combobox', { name: 'Provider' })).toBeVisible();
    expect(dialog.contains(document.activeElement)).toBe(true);
    await userEvent.click(screen.getByRole('button', { name: 'Close runtime settings' }));

    // Reopening mounts the custom picker again.
    await openPopover();
    await userEvent.click(screen.getByRole('button', { name: 'Pick Sol' }));
    expect(pendingSet).toBeDefined();

    // Closing the popover before discovery resolves must not cancel the initiated set().
    await userEvent.click(screen.getByRole('button', { name: 'Close runtime settings' }));
    expect(screen.queryByRole('dialog', { name: 'Runtime settings' })).not.toBeInTheDocument();

    gate.resolve({
      data: [{ id: 'sol', name: 'Sol', provider: 'chatgpt', efforts: ['low', 'high'] }],
    });
    await expect(pendingSet).resolves.toMatchObject({
      provider: 'chatgpt',
      model: 'sol',
      effort: 'high',
    });
    expect(screen.getByRole('button', { name: /^Runtime settings:/ })).toHaveTextContent('Sol');
  });

  it('requires both press and release outside the dialog to dismiss on backdrop click', async () => {
    setup();
    const { trigger, dialog } = await openPopover();
    vi.spyOn(dialog, 'getBoundingClientRect').mockReturnValue({
      left: 100,
      top: 60,
      right: 460,
      bottom: 320,
      width: 360,
      height: 260,
      x: 100,
      y: 60,
      toJSON: () => ({}),
    });

    const provider = screen.getByRole('combobox', { name: 'Provider' });

    // 1. Drag from child inside -> release outside: must NOT close.
    fireEvent.pointerDown(provider, { pointerId: 1, button: 0, clientX: 200, clientY: 120 });
    fireEvent.pointerUp(dialog, { pointerId: 1, button: 0, clientX: 10, clientY: 10 });
    fireEvent.click(dialog, { clientX: 10, clientY: 10 });
    expect(screen.getByRole('dialog', { name: 'Runtime settings' })).toBeInTheDocument();

    // 2. Drag from dialog padding inside -> release outside: must NOT close.
    fireEvent.pointerDown(dialog, { pointerId: 2, button: 0, clientX: 105, clientY: 65 });
    fireEvent.pointerUp(dialog, { pointerId: 2, button: 0, clientX: 10, clientY: 10 });
    fireEvent.click(dialog, { clientX: 10, clientY: 10 });
    expect(screen.getByRole('dialog', { name: 'Runtime settings' })).toBeInTheDocument();

    // 3. Press outside -> drag and release inside dialog: must NOT close.
    fireEvent.pointerDown(dialog, { pointerId: 3, button: 0, clientX: 10, clientY: 10 });
    fireEvent.pointerUp(dialog, { pointerId: 3, button: 0, clientX: 120, clientY: 100 });
    fireEvent.click(dialog, { clientX: 120, clientY: 100 });
    expect(screen.getByRole('dialog', { name: 'Runtime settings' })).toBeInTheDocument();

    // 4. Click inside dialog padding: must NOT close.
    fireEvent.pointerDown(dialog, { pointerId: 4, button: 0, clientX: 105, clientY: 65 });
    fireEvent.pointerUp(dialog, { pointerId: 4, button: 0, clientX: 105, clientY: 65 });
    fireEvent.click(dialog, { clientX: 105, clientY: 65 });
    expect(screen.getByRole('dialog', { name: 'Runtime settings' })).toBeInTheDocument();

    // 5. Press outside -> pointercancel: must NOT close.
    fireEvent.pointerDown(dialog, { pointerId: 5, button: 0, clientX: 10, clientY: 10 });
    fireEvent.pointerCancel(dialog, { pointerId: 5 });
    fireEvent.pointerUp(dialog, { pointerId: 5, button: 0, clientX: 10, clientY: 10 });
    fireEvent.click(dialog, { clientX: 10, clientY: 10 });
    expect(screen.getByRole('dialog', { name: 'Runtime settings' })).toBeInTheDocument();

    // 6. Press outside AND release outside: closes and restores focus to trigger.
    fireEvent.pointerDown(dialog, { pointerId: 6, button: 0, clientX: 10, clientY: 10 });
    fireEvent.pointerUp(dialog, { pointerId: 6, button: 0, clientX: 12, clientY: 12 });
    fireEvent.click(dialog, { clientX: 12, clientY: 12 });
    expect(screen.queryByRole('dialog', { name: 'Runtime settings' })).not.toBeInTheDocument();
    expect(trigger).toHaveFocus();
  });
});
