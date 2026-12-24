import { useLayoutEffect, useRef } from 'preact/hooks';
import { useStore } from '../app/context';
import type { HeaderMount } from '../stores/extension-projects';
import { extensionRuntime } from '../stores/extension-runtime';

/** Sits outside the session controls, so changing chat does not remount extension DOM. */
export function HeaderExtensions() {
  const mounts = useStore().extensionProjects.value?.headerMounts.value;
  if (!mounts?.length || extensionRuntime.safeMode.value) return null;
  // A script may register before its activation fails or times out.
  const loaded = extensionRuntime.loaded.value;
  const ready = mounts.filter((mount) => loaded.includes(mount.extension));
  if (!ready.length) return null;
  return (
    <div class="header-extensions">
      {ready.map((mount) => (
        <HeaderSlot key={mount.key} mount={mount} />
      ))}
    </div>
  );
}

function HeaderSlot({ mount }: { mount: HeaderMount }) {
  const ref = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => mount.render({ element: ref.current! }), [mount]);
  return <div ref={ref} data-extension-slot={mount.extension} />;
}
