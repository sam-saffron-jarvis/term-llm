import { render } from '@testing-library/preact';
import { expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import { testConfig } from '../stores/store-test-fixtures';
import { lazyPopover } from './lazyPopover';

it('closes a popover that cannot load and says so on every attempt', async () => {
  const store = new AppStore(testConfig);
  const toast = vi.spyOn(store, 'toast');
  const logged = vi.spyOn(console, 'error').mockImplementation(() => undefined);
  const load = vi.fn(async () => {
    throw new Error('Chunk unavailable');
  });
  const Popover = lazyPopover<{ onClose: () => void }>('runtime settings', load);
  try {
    for (const attempt of [1, 2]) {
      const onClose = vi.fn();
      const { container, unmount } = render(
        <StoreContext.Provider value={store}>
          <Popover onClose={onClose} />
        </StoreContext.Provider>,
      );
      await vi.waitFor(() => expect(onClose).toHaveBeenCalledOnce());
      expect(container).toBeEmptyDOMElement();
      expect(toast).toHaveBeenCalledTimes(attempt);
      expect(toast).toHaveBeenLastCalledWith(
        'Could not load the runtime settings. Reload the page to retry.',
        'error',
      );
      unmount();
    }
    expect(load).toHaveBeenCalledOnce();
    expect(logged).toHaveBeenCalledWith('Failed to load the runtime settings', expect.any(Error));
  } finally {
    store.dispose();
  }
});
