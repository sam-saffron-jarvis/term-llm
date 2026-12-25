import type { CacheBackend } from '../platform/persistent-cache';

type StoredRecord = Parameters<CacheBackend['put']>[0];

/** In-memory stand-in for the IndexedDB cache backend. */
export class MemoryBackend implements CacheBackend {
  readonly rows = new Map<string, StoredRecord>();
  async get(key: string) {
    const row = this.rows.get(key);
    return row ? { ...row } : undefined;
  }
  async put(record: StoredRecord) {
    this.rows.set(record.key, { ...record });
  }
  async touch(key: string, accessed: number) {
    const row = this.rows.get(key);
    if (row) row.accessed = accessed;
  }
  async delete(keys: string[]) {
    keys.forEach((key) => this.rows.delete(key));
  }
  async list(namespace: string) {
    return [...this.rows.values()]
      .filter((row) => row.namespace === namespace)
      .map(({ json: _json, ...meta }) => meta);
  }
  async deleteNamespacePrefix(prefix: string) {
    for (const key of [...this.rows.keys()]) if (key.startsWith(prefix)) this.rows.delete(key);
  }
  async clear() {
    this.rows.clear();
  }
}
