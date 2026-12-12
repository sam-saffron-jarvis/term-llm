import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { readInjectedConfig } from '../app/config';
import { AppStore } from '../stores/app-store';
import { activateExtension, type ExtensionHost } from '../stores/extension-host';
import { extensionRuntime } from '../stores/extension-runtime';
import { deferred } from '../stores/store-test-fixtures';
import { extensionDB } from './extension-db';

const id = 'task-board';
const generation = 'activation-snapshot';
const rows = { rows: [{ task: 'one', rank: 2, completed_at: null }], truncated: false };
const entry = { id, title: 'Task board', description: '', js: 'entry.js' };
const openAIError = (status: number, message: string, type: string) =>
  Response.json({ error: { message, type } }, { status });

let store: AppStore;
const transport = vi.fn<typeof fetch>();

beforeEach(() => {
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
  store = new AppStore(
    readInjectedConfig({
      TERM_LLM_UI_PREFIX: '/hub/node/tasks/ui',
      TERM_LLM_UI_VERSION: 'ui-version',
      TERM_LLM_HUB: { nodeId: 'tasks' },
    } as Window),
  );
  store.token.value = 'auth-token';
  extensionRuntime.errors.value = [];
  transport.mockReset().mockImplementation(async () => Response.json(rows));
  vi.stubGlobal('fetch', transport);
});

afterEach(() => {
  store.dispose();
  vi.unstubAllGlobals();
});

describe('extension database capability', () => {
  it('is only on opted-in hosts, is frozen, and posts the activation binding with auth', async () => {
    const activate = vi.fn<(ui: ExtensionHost) => void>();
    await activateExtension(store, entry, generation, { activate });
    expect(Object.hasOwn(activate.mock.calls[0][0], 'db')).toBe(false);

    await activateExtension(store, { ...entry, database: true }, generation, { activate });
    const host = activate.mock.calls[1][0];
    expect(Object.isFrozen(host)).toBe(true);
    expect(Object.isFrozen(host.db)).toBe(true);
    expect(transport).not.toHaveBeenCalled();

    extensionRuntime.generation.value = 'new-global-generation';
    const params = { team: 'infra', rank: 2, done: false, owner: null };
    expect(await host.db!.query('list_tasks', params)).toEqual(rows);
    const [url, init] = transport.mock.calls[0];
    expect(url).toBe('/hub/node/tasks/ui/admin/extensions/db');
    expect(init).toMatchObject({ method: 'POST', credentials: 'same-origin', redirect: 'error' });
    const headers = new Headers(init?.headers);
    expect(headers.get('Authorization')).toBe('Bearer auth-token');
    expect(headers.get('X-Term-LLM-UI-Version')).toBe('ui-version');
    expect(headers.get('Content-Type')).toBe('application/json');
    expect(JSON.parse(String(init?.body))).toEqual({
      id,
      generation,
      kind: 'query',
      name: 'list_tasks',
      params,
    });

    transport.mockResolvedValueOnce(Response.json({ changes: 2 }));
    expect(await host.db!.execute('clear_done')).toEqual({ changes: 2 });
    expect(JSON.parse(String(transport.mock.calls[1][1]?.body))).toEqual({
      id,
      generation,
      kind: 'execute',
      name: 'clear_done',
      params: {},
    });
  });

  it.each([
    null,
    [],
    { bad: [] },
    { bad: {} },
    { bad: NaN },
    { bad: Infinity },
    { bad: undefined },
    new Date(),
  ])('rejects invalid params before issuing a request (%o)', async (params) => {
    const { db } = extensionDB(store, id, generation);
    await expect(
      db.execute('create', params as Parameters<typeof db.execute>[1]),
    ).rejects.toBeInstanceOf(TypeError);
    expect(transport).not.toHaveBeenCalled();
  });

  it('does not retry or locally invalidate after rejected or uncertain writes', async () => {
    const { db } = extensionDB(store, id, generation);
    const onResult = vi.fn();
    db.watch('list_tasks', {}, onResult);
    await vi.waitFor(() => expect(onResult).toHaveBeenCalledOnce());

    transport.mockResolvedValueOnce(openAIError(503, 'database is busy', 'database_busy'));
    await expect(db.execute('insert')).rejects.toMatchObject({
      status: 503,
      message: 'database is busy',
      type: 'database_busy',
    });
    transport.mockRejectedValueOnce(new TypeError('network failed after dispatch'));
    await expect(db.execute('insert')).rejects.toThrow('network failed after dispatch');
    expect(transport).toHaveBeenCalledTimes(3);
    expect(transport.mock.calls[1][1]).toMatchObject({ __termLLMRetrySafe: false });
    expect(onResult).toHaveBeenCalledOnce();
    expect(extensionRuntime.errors.peek()).toContain(
      'task-board database: APIError: database is busy',
    );
  });

  it('surfaces the conflict in Settings and retires a stale watch without adopting a new generation', async () => {
    const { db } = extensionDB(store, id, generation);
    const onResult = vi.fn();
    const onError = vi.fn();
    transport.mockResolvedValueOnce(
      openAIError(
        409,
        'extension not active in this generation; reload the UI',
        'extension_database',
      ),
    );
    db.watch('list_tasks', undefined, onResult, onError);
    await vi.waitFor(() =>
      expect(onError).toHaveBeenCalledExactlyOnceWith(
        expect.objectContaining({
          status: 409,
          message: expect.stringContaining('reload the UI'),
          type: 'extension_database',
        }),
      ),
    );
    expect(onResult).not.toHaveBeenCalled();
    expect(extensionRuntime.errors.peek()).toEqual([
      expect.stringContaining(
        'task-board database: APIError: extension not active in this generation',
      ),
    ]);
    store.serverEventCoordinator.extensionDBChanged?.(id);
    await Promise.resolve();
    expect(transport).toHaveBeenCalledOnce();
  });
});

describe('extension database watches', () => {
  it('refreshes when the tab becomes visible even without a replayed DB event', async () => {
    const { db } = extensionDB(store, id, generation);
    const onResult = vi.fn();
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
    store.serverEventCoordinator.mode = 'unsupported';
    const refreshSidebar = vi.spyOn(store, 'refreshSidebar').mockResolvedValue(undefined);
    const refreshStatus = vi.spyOn(store, 'refreshStatus').mockResolvedValue(undefined);
    const refreshAgents = vi.spyOn(store, 'refreshHubAgents').mockResolvedValue(undefined);
    try {
      (store as unknown as { installLifecycle(): void }).installLifecycle();
      db.watch('list_tasks', undefined, onResult);
      await vi.waitFor(() => expect(onResult).toHaveBeenCalledOnce());
      document.dispatchEvent(new Event('visibilitychange'));
      await Promise.resolve();
      expect(transport).toHaveBeenCalledOnce();

      visibility.mockReturnValue('visible');
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.waitFor(() => expect(onResult).toHaveBeenCalledTimes(2));
      expect(transport).toHaveBeenCalledTimes(2);
    } finally {
      visibility.mockRestore();
      refreshSidebar.mockRestore();
      refreshStatus.mockRestore();
      refreshAgents.mockRestore();
    }
  });

  it('delivers ordered results during continuous invalidation and coalesces follow-up reads', async () => {
    const { db } = extensionDB(store, id, generation);
    const event = store.serverEventCoordinator.extensionDBChanged!;
    const initial = deferred<Response>();
    const latest = { ...rows, truncated: true };
    transport.mockImplementationOnce(() => initial.promise);
    const onResult = vi.fn();
    const params = { team: 'original' };
    const stop = db.watch('list_tasks', params, onResult);
    expect(typeof stop).toBe('function');
    params.team = 'changed';
    await Promise.resolve();
    expect(transport).toHaveBeenCalledOnce();
    event('other-extension');
    event(id);
    event(id);
    transport.mockResolvedValueOnce(Response.json({ changes: 1 }));
    await db.execute('add_task');
    expect(transport).toHaveBeenCalledTimes(2);

    transport.mockResolvedValueOnce(Response.json(latest));
    initial.resolve(Response.json(rows));
    await vi.waitFor(() => expect(onResult).toHaveBeenCalledTimes(2));
    expect(onResult).toHaveBeenNthCalledWith(1, rows);
    expect(onResult).toHaveBeenNthCalledWith(2, latest);
    expect(transport).toHaveBeenCalledTimes(3);
    expect(JSON.parse(String(transport.mock.calls[2][1]?.body)).params).toEqual({
      team: 'original',
    });
    event('other-extension');
    await Promise.resolve();
    expect(transport).toHaveBeenCalledTimes(3);

    event(); // reconnect / authoritative recovery, including visibility
    event();
    await vi.waitFor(() => expect(onResult).toHaveBeenCalledTimes(3));
    expect(transport).toHaveBeenCalledTimes(4);
    stop();
    stop();
    event();
    await Promise.resolve();
    expect(transport).toHaveBeenCalledTimes(4);
  });

  it('continues refreshing after transport errors and isolates failed callbacks', async () => {
    const { db } = extensionDB(store, id, generation);
    const event = store.serverEventCoordinator.extensionDBChanged!;
    const onResult = vi.fn().mockRejectedValueOnce(new Error('result renderer failed'));
    const onError = vi.fn(() => {
      throw new Error('error renderer failed');
    });
    transport.mockResolvedValueOnce(openAIError(400, 'unknown operation', 'invalid_request_error'));
    db.watch('bad_name', {}, onResult, onError);
    await vi.waitFor(() =>
      expect(onError).toHaveBeenCalledExactlyOnceWith(
        expect.objectContaining({ message: 'unknown operation' }),
      ),
    );
    expect(onResult).not.toHaveBeenCalled();
    expect(extensionRuntime.errors.peek()).toContain(
      'task-board database: Error: error renderer failed',
    );
    event(id);
    await vi.waitFor(() =>
      expect(extensionRuntime.errors.peek()).toContain(
        'task-board database: Error: result renderer failed',
      ),
    );
    event(id);
    await vi.waitFor(() => expect(onResult).toHaveBeenCalledTimes(2));
  });

  it('reports watch failures without onError', async () => {
    const { db } = extensionDB(store, id, generation);
    transport.mockResolvedValueOnce(openAIError(400, 'unknown operation', 'invalid_request_error'));
    db.watch('bad_name', undefined, vi.fn());
    await vi.waitFor(() =>
      expect(extensionRuntime.errors.peek()).toContain(
        'task-board database: APIError: unknown operation',
      ),
    );
  });

  it.each(['unsubscribe', 'store dispose', 'activation failure'])(
    'aborts and ignores late reads on %s',
    async (cleanup) => {
      const pending = deferred<Response>();
      const onResult = vi.fn();
      const onError = vi.fn();
      transport.mockImplementationOnce(() => pending.promise);
      let stop!: () => void;
      let db!: NonNullable<ExtensionHost['db']>;
      const activate = async (host: ExtensionHost) => {
        db = host.db!;
        stop = db.watch('list_tasks', undefined, onResult, onError);
        await Promise.resolve(); // wait for the first request to be dispatched
        if (cleanup === 'activation failure') throw new Error('activation failed');
      };
      const activation = activateExtension(store, { ...entry, database: true }, generation, {
        activate,
      });
      if (cleanup === 'activation failure')
        await expect(activation).rejects.toThrow('activation failed');
      else await activation;
      expect(transport).toHaveBeenCalledOnce();
      const signal = transport.mock.calls[0][1]?.signal;
      if (cleanup === 'unsubscribe') stop();
      else if (cleanup === 'store dispose') store.dispose();
      expect(signal?.aborted).toBe(true);

      pending.resolve(Response.json(rows));
      store.serverEventCoordinator.extensionDBChanged?.(id);
      await vi.waitFor(() => expect(store.networkState.peek()).toBe('online'));
      expect(transport).toHaveBeenCalledOnce();
      expect(onResult).not.toHaveBeenCalled();
      expect(onError).not.toHaveBeenCalled();
      if (cleanup !== 'unsubscribe')
        await expect(db.execute('add_task')).rejects.toMatchObject({ name: 'AbortError' });
    },
  );
});
