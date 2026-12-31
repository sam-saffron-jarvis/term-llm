import { useLayoutEffect, useRef } from 'preact/hooks';
import { useStore } from '../app/context';
import { rebaseHubAssetURL } from '../app/config';
import type { ToolCall } from '../domain/types';
import type { AppStore } from '../stores/app-store';
import type { DecorationTool, ToolDecorationMount } from '../stores/extension-projects';
import { extensionRuntime } from '../stores/extension-runtime';
import { gallerySource, openMediaGallery } from './transcript-media';

// Only host-sourced image parts can be registered with the native viewer.
function summary(tool: ToolCall) {
  const { id, name, status, resultStatus } = tool;
  const ordered = tool.contentParts?.flatMap((part) =>
    part.type === 'image' && part.url ? [part.url] : [],
  );
  const urls = ordered?.length ? ordered : tool.images || [];
  return { id, name, status, resultStatus, urls };
}

function snapshot(
  store: AppStore,
  { id, name, status, resultStatus, urls }: ReturnType<typeof summary>,
): DecorationTool {
  const images = urls.map((url, index) =>
    Object.freeze({
      createButton() {
        const src = rebaseHubAssetURL(store.config, url);
        const button = document.createElement('button');
        button.type = 'button';
        button.className = 'message-image-button';
        const image = document.createElement('img');
        image.alt = `${name} image ${index + 1}`;
        image.loading = 'lazy';
        image.src = src;
        button.append(image);
        gallerySource(
          button,
          src,
          'image',
          image.alt,
          status === 'done' && resultStatus !== 'error',
        );
        button.onclick = () => openMediaGallery(store, src, 'image', undefined, undefined, button);
        return button;
      },
    }),
  );
  return Object.freeze({ id, name, status, resultStatus, images: Object.freeze(images) });
}

type Props = { tools: ToolCall[]; expanded: boolean };
export function ToolDecorations({ tools, expanded }: Props) {
  const mounts = useStore().extensionProjects.value?.toolDecorations.value;
  if (!mounts?.length || extensionRuntime.safeMode.value) return null;
  const loaded = extensionRuntime.loaded.value;
  return (
    <>
      {mounts.map(
        (mount) =>
          loaded.includes(mount.extension) && (
            <Slot key={mount.key} mount={mount} tools={tools} expanded={expanded} />
          ),
      )}
    </>
  );
}

function Slot({ mount, tools, expanded }: Props & { mount: ToolDecorationMount }) {
  const store = useStore();
  const ref = useRef<HTMLDivElement>(null);
  // The reducer can recreate every group for an unrelated argument delta.
  // Keep focus and scroll until something visible to the renderer changes.
  const previous = useRef<ReturnType<typeof summary>[]>([]);
  const next = tools.map(summary);
  if (
    next.length !== previous.current.length ||
    next.some((tool, i) => {
      const old = previous.current[i];
      return (
        tool.id !== old.id ||
        tool.name !== old.name ||
        tool.status !== old.status ||
        tool.resultStatus !== old.resultStatus ||
        tool.urls.length !== old.urls.length ||
        tool.urls.some((url, j) => url !== old.urls[j])
      );
    })
  )
    previous.current = next;
  const summaries = previous.current;
  useLayoutEffect(() => {
    const element = ref.current!;
    const cleanup = mount.render({
      element,
      expanded,
      tools: Object.freeze(summaries.map((tool) => snapshot(store, tool))),
    });
    return () => {
      cleanup?.();
      element.replaceChildren();
    };
  }, [mount, store, summaries, expanded]);
  return <div ref={ref} data-extension-slot={mount.extension} />;
}
