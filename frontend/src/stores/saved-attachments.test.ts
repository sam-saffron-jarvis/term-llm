import { Blob as StructuredCloneBlob } from 'node:buffer';
import { IDBFactory } from 'fake-indexeddb';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { APIError } from '../api/client';
import { DEFAULT_ATTACHMENT_POLICY } from '../domain/attachments';
import type { Attachment } from '../domain/types';
import * as blobs from '../platform/draft-blobs';
import { STORAGE_BASE_KEYS, persistPendingIntent, saveDraft } from '../platform/storage';
import { AppStore } from './app-store';
import { deferred, testConfig, testSession } from './store-test-fixtures';

const DATABASE = 'term_llm_draft_blobs';
const UPLOAD_REFS = { ...DEFAULT_ATTACHMENT_POLICY, uploadRefs: true };
const uploadId = `upl_${'a'.repeat(43)}`;
const image = () => new File(['data'], 'photo.png', { type: 'image/png' });
const stores: AppStore[] = [];
/** Holds back the end of a save, after the copy is already stored. */
let saveGate: Promise<void> | undefined;

const newStore = () => {
  const store = new AppStore(testConfig);
  stores.push(store);
  store.endpoints.uploadAttachment = vi.fn(async () => ({
    upload_id: uploadId,
    filename: 'photo.png',
    media_type: 'image/png',
    size_bytes: 4,
  }));
  return store;
};
const chat = (policy = DEFAULT_ATTACHMENT_POLICY) => {
  const store = newStore();
  store.sessions.value = [testSession(), testSession({ id: 's2' })];
  store.activeSessionId.value = 's1';
  store.draftActive.value = false;
  store.composer.applyAttachmentPolicy(policy);
  return store;
};
const attach = async (store: AppStore, status: Attachment['status'] = 'ready') => {
  store.addAttachments([image()]);
  await vi.waitFor(() => expect(store.attachments.value[0]?.status).toBe(status));
  return store.attachments.value[0].id!;
};
const open = (store: AppStore, id: string) => {
  store.activeSessionId.value = id;
  store.composer.restore(id, 'session');
};

const databaseNames = async () => (await indexedDB.databases()).map(({ name }) => name);
const savedIDs = async () => {
  if (!(await databaseNames()).includes(DATABASE)) return [];
  const result = <T>(request: IDBRequest<T>) =>
    new Promise<T>((resolve, reject) => {
      request.onsuccess = () => resolve(request.result);
      request.onerror = () => reject(request.error);
    });
  const db = await result(indexedDB.open(DATABASE));
  try {
    return await result(db.transaction('attachments').objectStore('attachments').getAllKeys());
  } finally {
    db.close();
  }
};
const expectSaved = (ids: string[]) =>
  vi.waitFor(async () => expect(await savedIDs()).toEqual(ids));
/** Gives a wrong deletion time to happen before checking that the copy is still there. */
const expectStillSaved = async (ids: string[]) => {
  await new Promise((resolve) => setTimeout(resolve, 50));
  expect(await savedIDs()).toEqual(ids);
};

beforeEach(() => {
  saveGate = undefined;
  vi.stubGlobal('indexedDB', new IDBFactory());
  vi.spyOn(blobs, 'blobChecksum').mockResolvedValue('checksum');
  // fake-indexeddb cannot clone jsdom's Blob, so save the same bytes as a native one.
  const put = blobs.DraftBlobStore.prototype.put;
  vi.spyOn(blobs.DraftBlobStore.prototype, 'put').mockImplementation(async function (
    this: blobs.DraftBlobStore,
    record,
  ) {
    const blob = new StructuredCloneBlob(['data'], { type: record.mime }) as unknown as Blob;
    await put.call(this, { ...record, blob });
    await saveGate;
  });
  vi.stubGlobal(
    'Image',
    class {
      naturalWidth = 10;
      naturalHeight = 10;
      onload: (() => void) | null = () => {};
      set src(_value: string) {
        queueMicrotask(() => this.onload?.());
      }
    },
  );
  URL.createObjectURL = vi.fn(() => 'blob:preview');
  URL.revokeObjectURL = vi.fn();
});
afterEach(() => {
  stores.splice(0).forEach((store) => store.dispose());
  vi.unstubAllGlobals();
});

describe('a file uploaded on selection', () => {
  it('leaves the browser once the server has it, and can still be sent after a reload', async () => {
    const store = chat(UPLOAD_REFS);
    await attach(store);
    await expectSaved([]);
    store.dispose();

    const reloaded = chat(UPLOAD_REFS);
    open(reloaded, 's1');
    await vi.waitFor(() => expect(reloaded.attachments.value[0]?.status).toBe('ready'));
    await expect(reloaded.composer.attachmentInput(reloaded.attachments.value[0])).resolves.toEqual(
      { type: 'input_upload', upload_id: uploadId },
    );
    expect(reloaded.endpoints.uploadAttachment).not.toHaveBeenCalled();
  });

  it('stays saved while its upload fails, then leaves after a retry on the next visit', async () => {
    const store = chat(UPLOAD_REFS);
    store.endpoints.uploadAttachment = vi.fn().mockRejectedValue(new Error('upload failed'));
    const id = await attach(store, 'error');
    await expectStillSaved([id]);
    store.dispose();

    const reloaded = chat(UPLOAD_REFS);
    open(reloaded, 's1');
    await vi.waitFor(() => expect(reloaded.attachments.value[0]?.error).toMatch(/^Retry/));
    reloaded.retryAttachment(id);
    await vi.waitFor(() => expect(reloaded.attachments.value[0]?.status).toBe('ready'));
    await expectSaved([]);
  });

  it('is ready without its original once a limit that blocked it is lifted', async () => {
    const store = chat(UPLOAD_REFS);
    const id = await attach(store);
    await expectSaved([]);
    store.dispose();

    const reloaded = chat({ ...UPLOAD_REFS, maxBytes: 1 });
    open(reloaded, 's1');
    expect(reloaded.attachments.value[0].status).toBe('error');
    reloaded.composer.applyAttachmentPolicy(UPLOAD_REFS);
    reloaded.retryAttachment(id);
    expect(reloaded.attachments.value[0]).toMatchObject({ status: 'ready', error: '' });
    expect(reloaded.endpoints.uploadAttachment).not.toHaveBeenCalled();
  });

  it('keeps its thumbnail when the chat is left and reopened', async () => {
    const store = chat(UPLOAD_REFS);
    await attach(store);
    await expectSaved([]);
    const { file } = store.attachments.value[0];

    open(store, 's2');
    expect(store.attachments.value).toEqual([]);
    open(store, 's1');
    await vi.waitFor(() =>
      expect(store.attachments.value[0]).toMatchObject({
        status: 'ready',
        previewURL: 'blob:preview',
      }),
    );
    expect(store.attachments.value[0].file).toBe(file);
  });

  it('can still go inline if the server stops taking references', async () => {
    const store = chat(UPLOAD_REFS);
    await attach(store);
    await expectSaved([]);
    store.composer.applyAttachmentPolicy(DEFAULT_ATTACHMENT_POLICY);
    await expect(store.composer.attachmentInput(store.attachments.value[0])).resolves.toMatchObject(
      { type: 'input_image', image_url: 'data:image/png;base64,ZGF0YQ==' },
    );
  });
});

describe('a file sent inside the message', () => {
  const accepted = () =>
    new Response(new ReadableStream(), { headers: { 'x-response-id': 'accepted' } });
  const refusal = (status: number, type: string) =>
    new Response(JSON.stringify({ error: { type, message: type } }), { status });

  it.each([
    ['accepted', accepted],
    ['already committed', () => refusal(409, 'client_message_already_committed')],
  ])('leaves the browser when the message is %s', async (_outcome, response) => {
    const store = chat();
    const id = await attach(store);
    await expectStillSaved([id]);
    const reply = deferred<Response>();
    store.endpoints.createResponse = vi.fn(() => reply.promise);
    store.endpoints.selectedSession = vi.fn(async () => ({}));
    store.endpoints.sessionState = vi.fn(async () => ({}));
    void store.send();
    await vi.waitFor(() => expect(store.endpoints.createResponse).toHaveBeenCalledOnce());
    await expectStillSaved([id]);
    reply.resolve(response());
    await expectSaved([]);
  });

  it('can be sent after a reload, and leaves the browser then', async () => {
    const store = chat();
    const id = await attach(store);
    store.dispose();

    const reloaded = chat();
    open(reloaded, 's1');
    await vi.waitFor(() => expect(reloaded.attachments.value[0]?.status).toBe('ready'));
    await expectStillSaved([id]);
    reloaded.endpoints.createResponse = vi.fn(async () => accepted());
    void reloaded.send();
    await expectSaved([]);
    expect(vi.mocked(reloaded.endpoints.createResponse).mock.calls[0][0]).toHaveProperty(
      'input.0.content.0.image_url',
      'data:image/png;base64,ZGF0YQ==',
    );
  });

  it('stays saved when the message is rejected and the draft comes back', async () => {
    const store = chat();
    store.prompt.value = 'Look at this';
    const id = await attach(store);
    store.endpoints.createResponse = vi.fn(async () => refusal(400, 'invalid_request_error'));
    await store.send();
    expect(store.attachments.value.map((entry) => entry.id)).toEqual([id]);
    await expectStillSaved([id]);
  });

  it('stays saved while the outcome is unknown, until the user discards the message', async () => {
    const store = chat();
    const id = await attach(store);
    store.endpoints.createResponse = vi.fn().mockRejectedValue(new TypeError('network'));
    await store.send();
    expect(store.pendingIntents.value.s1[0].state).toBe('unconfirmed');
    await expectStillSaved([id]);
    store.discardUnconfirmedSend('s1');
    await expectSaved([]);
  });

  it.each([
    ['leaves the browser when steering is accepted', true],
    ['stays saved when steering is rejected', false],
  ])('%s', async (_name, accept) => {
    const store = chat();
    const id = await attach(store);
    store.endpoints.interrupt = vi.fn(async () => {
      if (!accept) throw new APIError('rejected', 400);
      return {};
    });
    await store.steer('Look at this');
    if (accept) await expectSaved([]);
    else await expectStillSaved([id]);
  });
});

describe('a file the user removes', () => {
  it('leaves the browser', async () => {
    const store = chat();
    store.removeAttachment(await attach(store));
    await expectSaved([]);
  });

  it('leaves the browser even if it was still being saved', async () => {
    const store = chat();
    const saving = deferred<void>();
    saveGate = saving.promise;
    store.addAttachments([image()]);
    const { id } = store.attachments.value[0];
    await expectSaved([id!]);
    store.removeAttachment(id);
    saving.resolve();
    await expectSaved([]);
  });
});

describe('copies left behind', () => {
  const saved = (blobRef: string, patch: Partial<Attachment> = {}): Attachment => ({
    id: blobRef,
    name: 'photo.png',
    type: 'image/png',
    size: 4,
    status: 'ready',
    blobRef,
    ...patch,
  });
  const start = async () => {
    const store = newStore();
    store.endpoints.capabilities = vi.fn(async () => ({ projects: { enabled: false } }));
    store.endpoints.providers = vi.fn(async () => ({ object: 'list', data: [] }));
    store.endpoints.models = vi.fn(async () => ({ object: 'list', data: [] }));
    store.endpoints.sessions = vi.fn(async () => ({ sessions: [] }));
    store.endpoints.sessionStatus = vi.fn(async () => ({ sessions: [] }));
    vi.spyOn(store, 'loadWidgetStatus').mockResolvedValue(undefined);
    await store.bootstrap(true);
    return store;
  };

  it('are cleared at startup unless an unsent file on any Hub node still needs them', async () => {
    const drafts = STORAGE_BASE_KEYS.draftMessages;
    const draft = { sessionId: 's9', content: '', updated: 1 };
    saveDraft(localStorage, drafts, {
      ...draft,
      attachments: [saved('uploaded', { uploadId, uploadScope: 'this-node' })],
    });
    saveDraft(localStorage, `${drafts}:node-b`, { ...draft, attachments: [saved('unsent')] });
    persistPendingIntent(localStorage, `${STORAGE_BASE_KEYS.pendingIntents}:node-b`, 's9', {
      id: 'pending',
      clientMessageId: 'pending',
      content: '',
      created: 1,
      state: 'unconfirmed',
      attachments: [saved('unconfirmed')],
    });
    const originals = new blobs.DraftBlobStore();
    for (const id of ['orphan', 'uploaded', 'unsent', 'unconfirmed', 'new'])
      await originals.put({
        id,
        draftId: 's9',
        blob: image(),
        mime: 'image/png',
        size: 4,
        checksum: 'checksum',
        // Another tab saves a copy just before its draft mentions it.
        updated: id === 'new' ? Date.now() : 1,
      });
    originals.close();

    await start();
    await expectSaved(['new', 'unconfirmed', 'unsent']);
  });

  it('cost a text-only browser nothing', async () => {
    await start();
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(await databaseNames()).not.toContain(DATABASE);
  });

  it('go with the cached data, sent or not', async () => {
    const store = chat();
    await expectStillSaved([await attach(store)]);
    await store.clearLocalCache();
    expect(await databaseNames()).not.toContain(DATABASE);
  });
});
