import type { AppStore } from '../stores/app-store';
import { extensionPost } from './extension-post';
import {
  decodeRead,
  encodeFiles,
  type FileInput,
  type FileRead,
  type ReadOptions,
  type Revisions,
  type SaveResult,
} from './extension-files';

interface AgentFile {
  path: string;
  kind: 'file' | 'directory';
  size: number;
  executable: boolean;
}

export interface AgentPreferencesValues {
  provider?: string;
  model?: string;
  max_turns?: number;
  search?: boolean;
  tools_enabled?: string[];
  tools_disabled?: string[];
  mcp?: string[];
  spawn_allowed_agents?: string[];
}

export type AgentPreferencesPatch = {
  [K in keyof AgentPreferencesValues]?: AgentPreferencesValues[K] | null;
};

export interface AgentPreferencesResult {
  values: AgentPreferencesValues;
  revision: string;
}

/** Host API for approved extensions. The server owns validation and write admission. */
export function extensionAgents(store: AppStore) {
  const request = <T>(body: object): Promise<T> =>
    extensionPost<T>(store, '/admin/agents/files', body);
  const preferencesRequest = <T>(body: object): Promise<T> =>
    extensionPost<T>(store, '/admin/agents/preferences', body);

  async function read(
    name: string,
    path: string,
    options: { encoding: 'bytes' },
  ): Promise<FileRead<Uint8Array>>;
  async function read(
    name: string,
    path: string,
    options?: { encoding?: 'utf-8' },
  ): Promise<FileRead>;
  async function read(name: string, path: string, options?: ReadOptions) {
    return decodeRead(await request({ op: 'read', name, path }), options);
  }

  async function mutate<T>(request: Promise<T>): Promise<T> {
    const result = await request;
    // The write already committed. Never turn a refresh failure into a write
    // rejection (which could lead the extension to retry the mutation).
    await store.runtime.refreshAgents().catch(() => undefined);
    return result;
  }

  const save = async (
    op: 'create' | 'update',
    name: string,
    changes: Record<string, FileInput | null>,
    ifMatch?: Revisions,
  ) => mutate(request<SaveResult>({ op, name, files: encodeFiles(changes), if_match: ifMatch }));

  const preferences = (name: string): Promise<AgentPreferencesResult> =>
    preferencesRequest<AgentPreferencesResult>({ op: 'read', name });

  const updatePreferences = async (
    name: string,
    patch: AgentPreferencesPatch,
    options: { ifMatch: string },
  ): Promise<AgentPreferencesResult> => {
    if (!patch || typeof patch !== 'object' || Array.isArray(patch)) {
      throw new TypeError('Invalid patch');
    }
    // JSON.stringify would silently turn NaN and infinities into a reset.
    if (patch.max_turns != null && !Number.isSafeInteger(patch.max_turns)) {
      throw new TypeError('Invalid max_turns');
    }
    if (typeof options?.ifMatch !== 'string' || !options.ifMatch.trim()) {
      throw new TypeError('Missing ifMatch');
    }
    return mutate(
      preferencesRequest<AgentPreferencesResult>({
        op: 'update',
        name,
        patch,
        if_match: options.ifMatch,
      }),
    );
  };

  return Object.freeze({
    list: () => store.runtime.agentNames.peek(),
    catalog: async () => (await store.endpoints.agents()).agents ?? [],
    files: async (name: string, dir?: string) =>
      (await request<{ files: AgentFile[] | null }>({ op: 'list', name, path: dir })).files ?? [],
    read,
    create: (name: string, files: Record<string, FileInput>) => save('create', name, files),
    update: (
      name: string,
      changes: Record<string, FileInput | null>,
      options?: { ifMatch?: Revisions },
    ) => save('update', name, changes, options?.ifMatch),
    preferences,
    updatePreferences,
  });
}
