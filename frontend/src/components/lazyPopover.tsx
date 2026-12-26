import type { ComponentType } from 'preact';
import { useEffect, useRef } from 'preact/hooks';
import { useStore } from '../app/context';
import { lazyComponent } from './lazyComponent';

/**
 * A header popover loaded on first use. A failed import closes it and says so,
 * rather than leaving its trigger expanded over nothing.
 */
export function lazyPopover<Props extends { onClose: () => void }>(
  name: string,
  load: () => Promise<ComponentType<Props>>,
) {
  function PopoverLoadError({ onClose }: Props) {
    const store = useStore();
    const reported = useRef(false);
    useEffect(() => {
      if (reported.current) return;
      reported.current = true;
      store.toast(`Could not load the ${name}. Reload the page to retry.`, 'error');
      onClose();
    }, [store, onClose]);
    return null;
  }
  return lazyComponent<Props>(() =>
    load().catch((error: unknown) => {
      console.error(`Failed to load the ${name}`, error);
      return PopoverLoadError;
    }),
  );
}
