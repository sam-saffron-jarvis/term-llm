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

/** Host API for approved extensions. The server owns validation and write admission. */
export function extensionAgents(store: AppStore) {
  const request = <T>(body: object): Promise<T> =>
    extensionPost<T>(store, '/admin/agents/files', body);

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

  const save = async (
    op: 'create' | 'update',
    name: string,
    changes: Record<string, FileInput | null>,
    ifMatch?: Revisions,
  ) => {
    const files = encodeFiles(changes);
    const result = await request<SaveResult>({ op, name, files, if_match: ifMatch });
    // The write already committed. Never turn a refresh failure into a write
    // rejection (which could lead the extension to retry the mutation).
    await store.runtime.refreshAgents().catch(() => undefined);
    return result;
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
  });
}
