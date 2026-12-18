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

interface SkillSummary {
  name: string;
  description?: string;
  userInvocable: boolean;
  modelInvocable: boolean;
  argumentHint?: string;
  execution?: 'main' | 'isolated';
  agent?: string;
  model?: string;
  /** Omitted when unrestricted; empty when the skill allows no tools. */
  allowedTools?: string[];
  mcp?: string[];
  tools?: string[];
}

interface SkillEntry extends Partial<SkillSummary> {
  /** The directory name used by every other call. */
  name: string;
  source: string;
  editable: boolean;
  shadowed?: boolean;
  /** Present for a malformed skill, which can still be read and repaired. */
  error?: string;
}

interface SkillFile {
  path: string;
  kind: 'file' | 'directory';
  size: number;
  executable: boolean;
  revision?: string;
}

type Draft = Record<string, FileInput>;

export type ExtensionSkills = ReturnType<typeof extensionSkills>;

/** Owner-only native skill bundles. Mutations are never retried. */
export function extensionSkills(store: AppStore) {
  const request = <T>(op: string, body: object = {}): Promise<T> =>
    extensionPost<T>(store, '/admin/skills/files', { ...body, op });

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
    return decodeRead(await request('read', { name, path }), options);
  }

  const mutate = async <T>(op: string, body: object): Promise<T> => {
    const result = await request<T>(op, body);
    // The write already committed; a slash-list refresh failure isn't a rejection.
    await store.loadSkills().catch(() => undefined);
    return result;
  };

  return Object.freeze({
    catalog: async () => (await request<{ skills: SkillEntry[] | null }>('catalog')).skills ?? [],
    files: (name: string) =>
      request<{ revision: string; files: SkillFile[] }>('files', { name }).then((tree) => ({
        ...tree,
        files: tree.files ?? [],
      })),
    read,
    create: (name: string, files: Draft) =>
      mutate<SaveResult>('create', { name, files: encodeFiles(files) }),
    update: (
      name: string,
      changes: Record<string, FileInput | null>,
      options: { ifMatch: Revisions },
    ) =>
      mutate<SaveResult>('update', {
        name,
        files: encodeFiles(changes),
        ifMatch: options?.ifMatch,
      }),
    rename: (name: string, newName: string, options: { revision: string }) =>
      mutate<SaveResult>('rename', { name, newName, revision: options?.revision }),
    remove: (name: string, options: { revision: string }) =>
      mutate<{ name: string }>('remove', { name, revision: options?.revision }),
    validate: (files: Draft) =>
      request<{ valid: boolean; error?: string; skill?: SkillSummary }>('validate', {
        files: encodeFiles(files),
      }),
    preview: (files: Draft, args = '') =>
      request<{ skill: SkillSummary; instructions: string }>('preview', {
        files: encodeFiles(files),
        args: args || undefined,
      }),
  });
}
