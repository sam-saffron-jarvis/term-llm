import type { ReadonlySignal } from '@preact/signals';
import { isNativeImageType } from '../domain/attachments';
import type { Attachment } from '../domain/types';
import type { DraftBlobStore } from '../platform/draft-blobs';
import type { AppStoreServices } from './app-store-services';
import type { ComposerStore } from './composer-store';

interface Preparation {
  attachment: Attachment;
  id: string;
  draftId: string;
  source: Blob;
  refs: boolean;
  signal: AbortSignal;
  current: () => Attachment | undefined;
}

type AttachmentFilesHost = Pick<
  ComposerStore,
  'attachmentsAllowed' | 'attachmentPolicy' | 'persist' | 'removeAttachment'
>;

function imageDimensions(name: string, previewURL: string, signal: AbortSignal) {
  return new Promise<{ width: number; height: number }>((resolve, reject) => {
    const image = new Image();
    const cancelled = () => {
      image.onload = null;
      image.onerror = null;
      image.src = '';
      reject(signal.reason || new DOMException('Attachment cancelled', 'AbortError'));
    };
    signal.addEventListener('abort', cancelled, { once: true });
    image.onload = () => {
      signal.removeEventListener('abort', cancelled);
      resolve({ width: image.naturalWidth, height: image.naturalHeight });
    };
    image.onerror = () => {
      signal.removeEventListener('abort', cancelled);
      reject(new Error(`Could not decode ${name} as an image.`));
    };
    image.src = previewURL;
  });
}

/** File-only work and a transfer queue local to this composer. */
export class ComposerAttachmentFiles {
  private readonly storage: DraftBlobStore;
  /** Uploaded originals, in memory only, so a reopened draft still shows its thumbnails. */
  private readonly uploaded = new Map<string, Blob>();
  private readonly uploadQueue: Array<() => Promise<void>> = [];
  private activeUploads = 0;

  constructor(
    private readonly blobs: typeof import('../platform/draft-blobs'),
    private readonly composer: AttachmentFilesHost,
    private readonly linkedDevicesMode: ReadonlySignal<boolean>,
    private readonly local: Storage,
    private readonly endpoints: AppStoreServices['endpoints'],
    private readonly uploadScope: () => string,
    private readonly update: (id: string, patch: Partial<Attachment>) => void,
  ) {
    this.storage = new blobs.DraftBlobStore();
  }

  async savedSource(attachment: Attachment, draftId: string): Promise<Blob> {
    const record = attachment.blobRef && (await this.storage.get(attachment.blobRef));
    if (!record || record.draftId !== draftId)
      throw new Error(
        `The saved original for ${attachment.name} is unavailable. Remove and select it again.`,
      );
    return record.blob;
  }

  close(): void {
    this.storage.close();
  }

  /** Lets go of files that were sent or removed. */
  async forget(ids: string[]): Promise<void> {
    for (const id of ids) this.uploaded.delete(id);
    await this.deleteUnneeded(ids);
  }

  /** Deletes saved copies the server has or nobody needs: of these files, or any left behind. */
  async deleteUnneeded(ids?: string[]): Promise<void> {
    // A copy that can't be deleted now is swept on the next visit.
    await this.storage.deleteUnneeded(this.local, ids).catch(() => undefined);
  }

  async readDataURL({ blobRef, file }: Attachment): Promise<string | undefined> {
    const original = (blobRef && (await this.storage.get(blobRef))?.blob) || file;
    if (original) return this.blobs.blobToDataURL(original);
  }

  async restore(
    draftId: string,
    id: string,
    blobRef: string,
    current: () => Attachment | undefined,
  ): Promise<void> {
    const record = await this.storage.get(blobRef);
    const attachment = current();
    if (!attachment) return;
    const uploadId = this.scopedUploadId(attachment);
    const original = record?.draftId === draftId ? record.blob : this.uploaded.get(id);
    if (!original) {
      if (uploadId) {
        this.update(id, { status: 'ready', progress: 1, error: '' });
      } else if (this.uploadRefs || attachment.uploadScope) {
        this.update(id, {
          status: 'error',
          progress: 0,
          error: 'Local attachment unavailable; reselect the file before sending.',
        });
        this.composer.persist();
      } else {
        // Preserve the legacy behavior for old inline drafts only.
        this.composer.removeAttachment(id);
      }
      return;
    }
    const previewURL = isNativeImageType(original.type) ? URL.createObjectURL(original) : undefined;
    if (!current()) {
      if (previewURL) URL.revokeObjectURL(previewURL);
      return;
    }
    this.update(id, {
      file: original,
      previewURL,
      ...this.localStatus(uploadId),
    });
  }

  async prepare(job: Preparation): Promise<void> {
    const { attachment, id, draftId, source, refs, signal, current } = job;
    let previewURL = '';
    let retained = false;
    const revokePreview = () => {
      if (previewURL) URL.revokeObjectURL(previewURL);
      previewURL = '';
    };
    signal.addEventListener('abort', revokePreview, { once: true });
    try {
      let dimensions: { width: number; height: number } | undefined;
      if (isNativeImageType(source.type)) {
        previewURL = URL.createObjectURL(source);
        dimensions = await imageDimensions(attachment.name, previewURL, signal);
        if (!current()) return;
      }
      const checksum = await this.blobs.blobChecksum(source);
      if (!current()) return;
      await this.storage.put({
        id,
        draftId,
        blob: source,
        mime: source.type,
        size: source.size,
        checksum,
        updated: Date.now(),
      });
      if (!current()) return;
      // Selection/retry authorizes a transfer; a later policy upgrade does not.
      let uploadId = this.scopedUploadId(attachment);
      // Save the local original before transferring it, so reload or retry
      // after an upload failure doesn't need the original File object. Another
      // node's upload ID is no use here and would mark the original as sent.
      this.update(id, {
        blobRef: id,
        checksum,
        ...(refs && !uploadId ? { uploadId, uploadScope: this.uploadScope() } : {}),
      });
      if (!current()) return;
      this.composer.persist();
      if (!current()) return;
      if (refs && !uploadId && this.uploadRefs) uploadId = await this.upload(job);
      if (!current()) return;
      const dataURL = this.inlineAllowed() ? await this.blobs.blobToDataURL(source) : undefined;
      if (!current()) return;
      if (!this.composer.attachmentsAllowed.peek())
        throw new Error('This linked device does not support uploads.');
      this.update(id, {
        ...(uploadId ? { uploadId, uploadScope: this.uploadScope() } : {}),
        dataURL,
        previewURL: previewURL || undefined,
        width: dimensions?.width,
        height: dimensions?.height,
        ...this.localStatus(uploadId),
      });
      retained = true;
      if (uploadId) this.uploaded.set(id, source);
      if (current()) this.composer.persist();
    } finally {
      signal.removeEventListener('abort', revokePreview);
      if (!retained) revokePreview();
      // The server has it, or it was removed while being saved. A failed or
      // interrupted upload stays in the saved draft, which keeps the copy.
      void this.deleteUnneeded([id]);
    }
  }

  private get uploadRefs() {
    return this.composer.attachmentPolicy.peek().uploadRefs;
  }

  private scopedUploadId(attachment: Attachment) {
    return attachment.uploadScope === this.uploadScope() ? attachment.uploadId : undefined;
  }

  /** Restored and newly prepared originals follow the same live send policy. */
  private localStatus(uploadId?: string): Pick<Attachment, 'status' | 'progress' | 'error'> {
    return this.uploadRefs && !uploadId
      ? {
          status: 'error',
          progress: 0,
          error: 'Retry to upload this saved attachment to this node.',
        }
      : { status: 'ready', progress: 1, error: '' };
  }

  private inlineAllowed(): boolean {
    return !this.linkedDevicesMode.peek() && !this.uploadRefs;
  }

  /** Only actual requests hold a slot; 100% bytes is not completion until 201. */
  private upload({ attachment, id, source, signal, current }: Preparation) {
    return new Promise<string | undefined>((resolve, reject) => {
      const cancellation = () =>
        signal.reason || new DOMException('Upload cancelled', 'AbortError');
      const cancel = () => {
        const index = this.uploadQueue.indexOf(start);
        if (index >= 0) this.uploadQueue.splice(index, 1);
        reject(cancellation());
      };
      const start = async () => {
        if (!current()) {
          signal.removeEventListener('abort', cancel);
          reject(cancellation());
          return;
        }
        if (!this.composer.attachmentsAllowed.peek()) {
          signal.removeEventListener('abort', cancel);
          reject(new Error('This linked device does not support uploads.'));
          return;
        }
        if (!this.uploadRefs) {
          signal.removeEventListener('abort', cancel);
          resolve(undefined);
          return;
        }
        const upload = this.linkedDevicesMode.peek()
          ? this.endpoints.uploadLinkedAttachment
          : this.endpoints.uploadAttachment;
        this.activeUploads += 1;
        try {
          const result = await upload(source, attachment.name, {
            signal,
            onProgress: (loaded, total) => {
              if (current())
                this.update(id, {
                  progress: Math.min(0.99, loaded / (total || source.size || 1)),
                });
            },
          });
          if (!/^upl_[A-Za-z0-9_-]{43}$/.test(result.upload_id))
            throw new Error('Server returned an invalid upload ID.');
          resolve(result.upload_id);
        } catch (error) {
          if (this.inlineAllowed()) resolve(undefined);
          else reject(error);
        } finally {
          signal.removeEventListener('abort', cancel);
          this.activeUploads -= 1;
          this.drainUploads();
        }
      };
      signal.addEventListener('abort', cancel, { once: true });
      this.uploadQueue.push(start);
      this.drainUploads();
    });
  }

  private drainUploads(): void {
    while (this.activeUploads < 2 && this.uploadQueue.length) void this.uploadQueue.shift()!();
  }
}
