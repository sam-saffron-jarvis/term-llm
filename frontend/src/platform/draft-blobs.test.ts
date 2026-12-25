import { Blob as StructuredCloneBlob } from 'node:buffer';
import { describe, expect, it } from 'vitest';
import { blobChecksum, DraftBlobStore } from './draft-blobs';

describe('DraftBlobStore', () => {
  it('persists and restores prepared attachment blobs', async () => {
    const store = new DraftBlobStore();
    // fake-indexeddb cannot clone jsdom's Blob.
    const blob = new StructuredCloneBlob(['hello'], { type: 'text/plain' }) as unknown as Blob;
    const checksum = await blobChecksum(blob);
    await store.put({
      id: 'a1',
      draftId: 'd1',
      blob,
      mime: blob.type,
      size: blob.size,
      checksum,
      updated: 1,
    });

    const restored = await store.get('a1');
    expect(restored).toMatchObject({ id: 'a1', draftId: 'd1', size: 5, checksum });
    expect(restored!.blob.type).toBe('text/plain');
    expect(await blobChecksum(restored!.blob)).toBe(checksum);
    expect(await store.get('missing')).toBeNull();
    store.close();
  });
});
