import type { ToolCall } from '../domain/types';
import { signal, type Signal } from '@preact/signals';
import { extensionTitles } from '../api/extension-titles';
import { extensionAgents } from '../api/extension-agents';
import { SessionCostWatch } from '../api/extension-session-cost';
import type { AppStore } from './app-store';
import { reportExtensionError } from './extension-runtime';
import { ExtensionContextPolicies, type ContextPolicy } from './extension-context-policies';
import { ExtensionRuntimeController, type ExtensionRuntimeAPI } from './extension-runtime-api';

type Renderer<Slot> = (slot: Slot) => void | (() => void);
export type ProjectRenderer = Renderer<{ element: HTMLElement; projectId: string }>;

export type DecorationTool = Readonly<
  Pick<ToolCall, 'id' | 'name' | 'status' | 'resultStatus'> & {
    images: readonly Readonly<{ createButton(): HTMLButtonElement }>[];
  }
>;
export type ToolDecorationRenderer = Renderer<{
  element: HTMLElement;
  tools: readonly DecorationTool[];
  expanded: boolean;
}>;
export type ToolDecorationMount = ExtensionMount<ToolDecorationRenderer>;

export type HeaderRenderer = Renderer<{ element: HTMLElement }>;

export interface ExtensionMount<Renderer> {
  key: number;
  extension: string;
  render: Renderer;
}
export type ProjectMount = ExtensionMount<ProjectRenderer>;
export type HeaderMount = ExtensionMount<HeaderRenderer>;

export interface SessionOptions {
  projectId?: string;
  agent: string;
}

type OpenResult = 'opened' | 'missing' | 'superseded';

export interface ExtensionProjectsHost {
  header: { mount(render: HeaderRenderer): () => void };
  projects: { mount(render: ProjectRenderer): () => void };
  runtime: ExtensionRuntimeAPI;
  agents: ReturnType<typeof extensionAgents>;
  sessions: ReturnType<typeof extensionTitles> & {
    create(options: SessionOptions): Promise<string>;
    open(id: string): Promise<OpenResult>;
    setContextPolicy(sessionId: string, policy: ContextPolicy | null): void;
  };
}

/** Per workspace: extensions own their DOM and bookmarks, not the session or composer. */
export class ExtensionProjects {
  readonly mounts = signal<ProjectMount[]>([]);
  readonly toolDecorations = signal<ToolDecorationMount[]>([]);

  registerToolGroupDecoration(
    extension: string,
    render: ToolDecorationRenderer,
    activation?: AbortSignal,
  ) {
    if (activation?.aborted) return () => {};
    const remove = this.register(this.toolDecorations, extension, render);
    activation?.addEventListener('abort', remove, { once: true });
    return () => {
      activation?.removeEventListener('abort', remove);
      remove();
    };
  }

  readonly headerMounts = signal<HeaderMount[]>([]);
  readonly runtime: ExtensionRuntimeController;
  readonly contextPolicies: ExtensionContextPolicies;
  readonly cost: SessionCostWatch;
  private nextKey = 0;
  private navigation = 0;

  constructor(private readonly store: AppStore) {
    this.cost = new SessionCostWatch(store);
    this.runtime = new ExtensionRuntimeController(store);
    this.contextPolicies = new ExtensionContextPolicies(store.serverEventCoordinator.signal);
  }

  forExtension(extension: string, activation?: AbortSignal): ExtensionProjectsHost {
    return {
      header: Object.freeze({
        mount: (render: HeaderRenderer) => this.register(this.headerMounts, extension, render),
      }),
      projects: Object.freeze({
        mount: (render: ProjectRenderer) => this.register(this.mounts, extension, render),
      }),
      runtime: this.runtime.forExtension(extension, activation),
      agents: extensionAgents(this.store),
      sessions: Object.freeze({
        ...extensionTitles(this.store),
        create: (options: SessionOptions) => this.create(options),
        open: (id: string) => this.open(id),
        setContextPolicy: this.contextPolicies.bind(extension, activation),
      }),
    };
  }

  private register<Slot extends { element: HTMLElement }>(
    mounts: Signal<ExtensionMount<Renderer<Slot>>[]>,
    extension: string,
    render: Renderer<Slot>,
  ): () => void {
    if (typeof render !== 'function') throw new TypeError('Expected a renderer');
    const mount = { key: ++this.nextKey, extension, render: guardRenderer(extension, render) };
    mounts.value = [...mounts.peek(), mount];
    return () => {
      mounts.value = mounts.peek().filter((entry) => entry !== mount);
    };
  }

  private async create({ projectId, agent }: SessionOptions): Promise<string> {
    const { projectsEnabled, projects, runtime, endpoints } = this.store;
    const enabled = projectsEnabled.peek();
    if (projectId !== undefined) {
      const project = projects.peek().find((entry) => entry.id === projectId);
      if (!enabled || !project || project.archived || project.available === false)
        throw new Error('Project unavailable');
    }
    // Pinned hosts have no selectable agents. Never fall back to a different identity.
    if (!runtime.agentNames.peek().includes(agent)) throw new Error('Agent unavailable');

    // Unlike materializing the current draft, this must not rekey it, change the
    // picker preference or borrow another conversation's provider or worktree.
    const workspace = projectId
      ? { project_id: projectId }
      : enabled
        ? { no_project: true }
        : { use_default_workspace: true };
    const { session } = await endpoints.createBlankSession({ ...workspace, agent });
    if (!session || typeof session.id !== 'string' || !session.id)
      throw new Error('Server did not return a session id');
    if ((session.project_id ?? '') !== (projectId ?? '') || session.agent !== agent)
      throw new Error(`Created chat ${session.id} has a different project or agent binding`);
    return session.id;
  }

  private async open(sessionId: string): Promise<OpenResult> {
    const id = typeof sessionId === 'string' ? sessionId.trim() : '';
    if (!id) throw new TypeError('Expected a session id');
    const { store } = this;
    // A second lookup can start before either has advanced native selection.
    const request = ++this.navigation;
    const isCurrent = () => request === this.navigation && !store.services.isDisposed;
    const generation = store.selectionStore.generation;
    const session = await store.resolveAndSelectSession(id, false, {
      newChatOnMiss: false,
      propagateError: true,
      isCurrent,
    });
    if (!isCurrent()) return 'superseded';
    if (session) return store.activeSessionId.peek() === session.id ? 'opened' : 'superseded';
    return store.selectionStore.generation === generation ? 'missing' : 'superseded';
  }
}

// User callbacks run after activation, when an uncaught exception would take
// down the entire sidebar. Isolate both setup and teardown at the host boundary.
function guardRenderer<Slot extends { element: HTMLElement }>(
  id: string,
  render: Renderer<Slot>,
): Renderer<Slot> {
  const report = (error: unknown) => reportExtensionError(id, error);
  return (slot) => {
    try {
      const cleanup = render(slot);
      if (typeof cleanup === 'function') {
        return () => {
          try {
            cleanup();
          } catch (error) {
            report(error);
          }
        };
      }
    } catch (error) {
      slot.element.replaceChildren();
      report(error);
    }
  };
}
