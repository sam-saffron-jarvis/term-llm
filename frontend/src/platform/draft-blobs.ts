import type { Attachment } from '../domain/types';
import { DRAFT_BLOB_DATABASE } from './persistent-cache';
import { STORAGE_BASE_KEYS, readJSON, storageKeysWithPrefix } from './storage';

const STORE = 'attachments';
const VERSION = 1;
/** A file is saved just before its draft says so; a sweep must not delete it in between. */
const SWEEP_AFTER_MS = 60_000;

export interface DraftBlobRecord {
  id: string;
  draftId: string;
  blob: Blob;
  mime: string;
  size: number;
  checksum: string;
  updated: number;
}

const requestResult = <T>(request: IDBRequest<T>): Promise<T> =>
  new Promise((resolve, reject) => {
    request.onsuccess = () => resolve(request.result);
    request.onerror = () => reject(request.error || new Error('IndexedDB request failed'));
  });

/**
 * Files that only this browser has: a draft or pending send lists them without an upload ID.
 * Every Hub node on this origin shares the file database, so this reads the records of all
 * nodes, not just the open one's.
 */
function unsentFiles(local: Storage): Set<unknown> {
  const { draftMessages, pendingIntents } = STORAGE_BASE_KEYS;
  const attachments = [draftMessages, pendingIntents]
    .flatMap((base) => storageKeysWithPrefix(local, base))
    .flatMap((key) => readJSON<{ attachments?: Attachment[] }>(local, key, {}).attachments || []);
  return new Set(attachments.filter(({ uploadId }) => !uploadId).map(({ blobRef }) => blobRef));
}

/** Originals of attached files, kept only until the server has them. */
export class DraftBlobStore {
  private database: Promise<IDBDatabase> | null = null;

  private open(): Promise<IDBDatabase> {
    if (this.database) return this.database;
    this.database = new Promise((resolve, reject) => {
      if (!globalThis.indexedDB) {
        reject(new Error('Attachment draft storage is unavailable in this browser.'));
        return;
      }
      const request = indexedDB.open(DRAFT_BLOB_DATABASE, VERSION);
      request.onupgradeneeded = () => {
        const db = request.result;
        if (!db.objectStoreNames.contains(STORE)) {
          const store = db.createObjectStore(STORE, { keyPath: 'id' });
          store.createIndex('draftId', 'draftId', { unique: false });
          store.createIndex('updated', 'updated', { unique: false });
        }
      };
      request.onsuccess = () => {
        // Don't block another page that is deleting the database.
        request.result.onversionchange = () => this.close();
        resolve(request.result);
      };
      request.onerror = () =>
        reject(request.error || new Error('Could not open attachment drafts.'));
    });
    return this.database;
  }

  async put(record: DraftBlobRecord): Promise<void> {
    const db = await this.open();
    const transaction = db.transaction(STORE, 'readwrite');
    transaction.objectStore(STORE).put(record);
    await new Promise<void>((resolve, reject) => {
      transaction.oncomplete = () => resolve();
      transaction.onerror = () =>
        reject(transaction.error || new Error('Could not save attachment.'));
      transaction.onabort = () =>
        reject(transaction.error || new Error('Attachment save aborted.'));
    });
  }

  /** Deletes the given files, or without IDs every settled one, except those still unsent. */
  async deleteUnneeded(local: Storage, ids?: IDBValidKey[]): Promise<void> {
    const db = await this.open();
    const store = db.transaction(STORE, 'readwrite').objectStore(STORE);
    // Keys alone, because reading the records would load every file.
    ids ??= await requestResult(
      store.index('updated').getAllKeys(IDBKeyRange.upperBound(Date.now() - SWEEP_AFTER_MS)),
    );
    const unsent = unsentFiles(local);
    for (const id of ids) if (!unsent.has(id)) store.delete(id);
  }

  async get(id: string): Promise<DraftBlobRecord | null> {
    const db = await this.open();
    const record: DraftBlobRecord | undefined = await requestResult(
      db.transaction(STORE).objectStore(STORE).get(id),
    );
    if (!record) return null;
    // Copied into memory: Safari and Firefox can lose a stored Blob's bytes once its record or
    // database is deleted (webkit.org/b/216298, bugzil.la/2033168).
    return { ...record, blob: new Blob([await record.blob.arrayBuffer()], { type: record.mime }) };
  }

  close(): void {
    void this.database?.then((database) => database.close()).catch(() => undefined);
    this.database = null;
  }
}

export async function blobChecksum(blob: Blob): Promise<string> {
  const bytes = await blob.arrayBuffer();
  const digest = await crypto.subtle.digest('SHA-256', bytes);
  return [...new Uint8Array(digest)].map((value) => value.toString(16).padStart(2, '0')).join('');
}

export const blobToDataURL = (blob: Blob): Promise<string> =>
  new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result || ''));
    reader.onerror = () => reject(reader.error || new Error('Could not read attachment.'));
    reader.onabort = () => reject(new DOMException('Attachment read aborted', 'AbortError'));
    reader.readAsDataURL(blob);
  });
