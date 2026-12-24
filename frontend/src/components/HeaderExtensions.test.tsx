import { act, render } from '@testing-library/preact';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import { extensionHost } from '../stores/extension-host';
import { extensionRuntime } from '../stores/extension-runtime';
import { testConfig, testSession } from '../stores/store-test-fixtures';
import { Header } from './Header';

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

function show() {
  return render(
    <StoreContext.Provider value={store}>
      <Header />
    </StoreContext.Provider>,
  );
}
const slots = () =>
  [...document.querySelectorAll('.header-extensions > [data-extension-slot]')].map(
    (slot) => slot.textContent,
  );

describe('header extension mounts', () => {
  it('keeps one element across chats and loading, and cleans up when unregistered', () => {
    show();
    const cleanup = vi.fn();
    const renderSlot = vi.fn(({ element }: { element: HTMLElement }) => {
      element.textContent = '$1.23';
      return cleanup;
    });
    let unregister!: () => void;
    act(() => {
      unregister = extensionHost(store, 'meter').header.mount(renderSlot);
    });
    const slot = document.querySelector('.header-extensions > [data-extension-slot="meter"]');
    expect(slot).toHaveTextContent('$1.23');
    expect(slot!.closest('.header-title-row')).not.toBeNull();
    act(() => {
      store.selectionStore.headerLoading.value = true;
      store.sessions.value = [testSession({ id: 's1' })];
      store.activeSessionId.value = 's1';
    });
    act(() => {
      store.selectionStore.headerLoading.value = false;
    });
    expect(document.querySelector('[data-extension-slot="meter"]')).toBe(slot);
    expect(renderSlot).toHaveBeenCalledOnce();
    act(unregister);
    act(unregister);
    expect(cleanup).toHaveBeenCalledOnce();
    expect(document.querySelector('.header-extensions')).toBeNull();
  });

  it('isolates failures, and shows nothing for a failed activation or in safe mode', () => {
    const ui = extensionHost(store, 'meter');
    ui.header.mount(({ element }) => {
      element.textContent = 'half drawn';
      throw new Error('draw');
    });
    ui.header.mount(({ element }) => {
      element.textContent = 'fine';
      return () => {
        throw new Error('teardown');
      };
    });
    extensionHost(store, 'failed').header.mount(({ element }) => {
      element.textContent = 'never';
    });
    expect(() => ui.header.mount(null as never)).toThrow(TypeError);
    show();
    expect(slots()).toEqual(['', 'fine']);
    act(() => {
      extensionRuntime.safeMode.value = true;
    });
    expect(document.querySelector('.header-extensions')).toBeNull();
    expect(extensionRuntime.errors.value).toEqual(['meter: Error: draw', 'meter: Error: teardown']);
  });
});
