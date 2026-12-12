import { APIError } from './client';
import type { AppStore } from '../stores/app-store';
import { extensionRuntime } from '../stores/extension-runtime';
import type { ServerEventCoordinator } from '../stores/server-event-coordinator';
import { activationTimeout } from './extensions';

type Listener = (id?: string) => void;
const listeners = new WeakMap<ServerEventCoordinator, Set<Listener>>();

export async function activateWithDatabase(
  store: AppStore,
  id: string,
  generation: string,
  activate: (db: ExtensionDatabase) => unknown,
): Promise<void> {
  const { db, dispose } = extensionDB(store, id, generation);
  try {
    await activationTimeout(Promise.resolve(activate(db)));
  } catch (error) {
    dispose();
    throw error;
  }
}

type DBParams = Record<string, string | number | boolean | null>;
interface QueryResult {
  rows: Record<string, string | number | null>[];
  truncated: boolean;
}
interface ExecuteResult {
  changes: number;
}

export interface ExtensionDatabase {
  query(name: string, params?: DBParams): Promise<QueryResult>;
  execute(name: string, params?: DBParams): Promise<ExecuteResult>;
  watch(
    name: string,
    params: DBParams | undefined,
    onResult: (result: QueryResult) => void,
    onError?: (error: unknown) => void,
  ): () => void;
}

function namedParams(params: DBParams | undefined): DBParams {
  const values = Object.create(null) as DBParams;
  if (params === undefined) return values;
  if (params === null || typeof params !== 'object' || Array.isArray(params))
    throw new TypeError('Expected an object of named database parameters');
  const prototype: unknown = Object.getPrototypeOf(params);
  if (prototype !== null && prototype !== Object.prototype)
    throw new TypeError('Expected an object of named database parameters');
  for (const [key, value] of Object.entries(params)) {
    if (
      value !== null &&
      typeof value !== 'string' &&
      typeof value !== 'boolean' &&
      !Number.isFinite(value)
    )
      throw new TypeError(`Invalid database parameter: ${key}`);
    values[key] = value;
  }
  return values;
}

const reloadNeeded = (error: unknown): error is APIError =>
  error instanceof APIError && error.status === 409;

/** Constructed only for an approved JS activation; never derives authority from script arguments. */
export function extensionDB(store: AppStore, id: string, generation: string) {
  const events = store.serverEventCoordinator;
  let watchListeners = listeners.get(events);
  if (!watchListeners) {
    const callbacks = new Set<Listener>();
    listeners.set(events, callbacks);
    events.extensionDBChanged = (id) => callbacks.forEach((callback) => callback(id));
    watchListeners = callbacks;
  }
  const subscriptions = watchListeners;
  const lifetime = new AbortController();
  const dispose = () => {
    lifetime.abort();
    events.signal.removeEventListener('abort', dispose);
  };
  if (events.signal.aborted) dispose();
  else events.signal.addEventListener('abort', dispose);

  const report = (error: unknown) => {
    if (lifetime.signal.aborted) return;
    const message = `${id} database: ${String(error)}`;
    const errors = extensionRuntime.errors.peek();
    if (!errors.includes(message)) extensionRuntime.errors.value = [...errors, message];
  };
  const request = async <T>(
    kind: 'query' | 'execute',
    name: string,
    params: DBParams,
    signal = lifetime.signal,
  ): Promise<T> => {
    signal.throwIfAborted();
    if (typeof name !== 'string') throw new TypeError('Expected a named database operation');
    try {
      const result = await store.api.json<T>(
        '/admin/extensions/db',
        {
          method: 'POST',
          redirect: 'error',
          body: JSON.stringify({ id, generation, kind, name, params }),
          signal,
        },
        { policy: 'mutation', auth: 'session' },
      );
      signal.throwIfAborted();
      return result;
    } catch (error) {
      // Record request failures in Settings even when an extension handles the rejection.
      if (!signal.aborted) report(error);
      throw error;
    }
  };

  const db: ExtensionDatabase = Object.freeze({
    async query(name: string, params?: DBParams) {
      return request<QueryResult>('query', name, namedParams(params));
    },
    async execute(name: string, params?: DBParams) {
      const result = await request<ExecuteResult>('execute', name, namedParams(params));
      events.extensionDBChanged?.(id);
      return result;
    },
    watch(
      name: string,
      params: DBParams | undefined,
      onResult: (result: QueryResult) => void,
      onError?: (error: unknown) => void,
    ) {
      const controller = new AbortController();
      const { signal } = controller;
      let dirty = false;
      let busy = false;
      const stop = () => {
        controller.abort();
        subscriptions.delete(invalidate);
        lifetime.signal.removeEventListener('abort', stop);
      };
      // Isolate thrown and rejected callbacks without blocking later refreshes.
      const notify = async <T>(callback: (value: T) => void, value: T) => {
        try {
          await callback(value);
        } catch (error) {
          if (!signal.aborted) report(error);
        }
      };
      const fail = (error: unknown) => {
        if (onError) void notify(onError, error);
        else report(error);
      };
      let values: DBParams;
      const refresh = async () => {
        if (signal.aborted) return;
        dirty = false;
        try {
          const result = await request<QueryResult>('query', name, values, signal);
          // Reads are serial. If writes outpace round trips, dropping each dirty
          // result would starve the watch. Deliver it, then read the latest page.
          if (!signal.aborted) void notify(onResult, result);
        } catch (error) {
          if (!signal.aborted) {
            fail(error);
            if (reloadNeeded(error)) stop();
          }
        } finally {
          busy = false;
          if (dirty) invalidate();
        }
      };
      const invalidate = (changed?: string) => {
        if (signal.aborted || (changed !== undefined && changed !== id)) return;
        dirty = true;
        if (busy) return;
        // One in-flight read per watch. Changes during that read need one follow-up.
        busy = true;
        queueMicrotask(() => void refresh());
      };
      if (lifetime.signal.aborted) return stop;
      try {
        // A watch keeps the parameters it was registered with, not a mutable input object.
        values = namedParams(params);
      } catch (error) {
        queueMicrotask(() => {
          if (!signal.aborted && !lifetime.signal.aborted) fail(error);
        });
        return stop;
      }
      subscriptions.add(invalidate);
      lifetime.signal.addEventListener('abort', stop);
      invalidate();
      return stop;
    },
  });
  return { db, dispose };
}
