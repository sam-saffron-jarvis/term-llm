import { computed, effect } from '@preact/signals';
import type { AppStore } from './app-store';
import { ExtensionProjects, type ExtensionProjectsHost } from './extension-projects';
import type { ContextUsage } from '../domain/types';
import { iconElement } from '../components/Icon';

export interface ExtensionHost extends ExtensionProjectsHost {
  root: HTMLElement;
  mount: HTMLElement;
  getContext(): { sessionId: string; version: string; prefix: string };
  onSessionChanged(callback: (sessionId: string) => void): () => void;
  getContextUsage(): Readonly<ContextUsage> | null;
  onContextUsageChanged(callback: (usage: Readonly<ContextUsage> | null) => void): () => void;
  insertComposerText(text: string): void;
  /** A line icon drawn like the app's own, including any extension replacement. */
  icon(name: string): SVGSVGElement;
}

export function extensionHost(store: AppStore, id: string): ExtensionHost {
  const projects = (store.extensionProjects.value ??= new ExtensionProjects(store));
  const root = document.getElementById('root')!;
  const mount = document.createElement('div');
  const contextUsage = computed(() => store.activeSession.value?.contextUsage ?? null);
  const publicContextUsage = (
    usage: ContextUsage | null = contextUsage.peek(),
  ): Readonly<ContextUsage> | null => (usage ? Object.freeze({ ...usage }) : null);
  mount.dataset.extension = id;
  document.getElementById('extension-mount')!.append(mount);
  return Object.freeze({
    root,
    mount,
    ...projects.forExtension(id),
    getContext: () => ({
      sessionId: store.activeSessionId.peek(),
      version: store.config.version,
      prefix: store.config.prefix,
    }),
    onSessionChanged: (callback: (id: string) => void) =>
      effect(() => callback(store.activeSessionId.value)),
    getContextUsage: publicContextUsage,
    onContextUsageChanged: (callback: (usage: Readonly<ContextUsage> | null) => void) =>
      effect(() => callback(publicContextUsage(contextUsage.value))),
    insertComposerText: (text: string) => {
      store.composer.prompt.value += String(text);
    },
    icon: iconElement,
  });
}
