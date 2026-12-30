import { signal } from '@preact/signals';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { APIError } from '../api/client';
import { initialProjection } from '../domain/response';
import type { RuntimeSnapshot } from '../domain/runtime';
import type { Session } from '../domain/types';
import { STORAGE_BASE_KEYS } from '../platform/storage';
import { AppStore } from './app-store';
import { activateExtension, extensionHost } from './extension-host';
import { extensionRuntime } from './extension-runtime';
import type { RuntimeOption } from './store-types';
import { testConfig, testSession } from './store-test-fixtures';

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const OPENAI_MODELS: RuntimeOption[] = [
  {
    id: 'gpt-5',
    name: 'openai/gpt-5-2026-01-01',
    provider: 'openai',
    efforts: ['low', 'medium', 'high'],
  },
  {
    id: 'gpt-5-mini',
    name: 'GPT-5 Mini',
    provider: 'openai',
    efforts: ['low', 'medium'],
  },
];

const CHATGPT_MODELS: RuntimeOption[] = [
  {
    id: 'gpt-5.6-sol',
    name: 'Sol',
    provider: 'chatgpt',
    efforts: ['low', 'medium', 'high', 'xhigh'],
    service_tiers: [
      { id: 'priority', name: 'Fast', description: '2x speed' },
      { id: 'ultrafast', name: 'Ultrafast', description: 'Lowest latency' },
    ],
  },
  {
    id: 'gpt-6-astra',
    name: 'Astra',
    provider: 'chatgpt',
    efforts: ['medium', 'high'],
    additional_speed_tiers: ['fast'],
  },
];

const FIXED_MODELS: RuntimeOption[] = [
  {
    id: 'claude-opus',
    name: 'Claude Opus',
    provider: 'anthropic',
    efforts: ['low', 'high', 'max'],
  },
];

function setupStore(options: { session?: Session | null; preloadCatalogs?: boolean } = {}) {
  const store = new AppStore(testConfig);
  store.providers.value = [
    {
      id: 'openai',
      name: 'OpenAI',
      is_default: true,
      default_model: 'gpt-5',
      models: ['gpt-5'],
    },
    {
      id: 'chatgpt',
      name: 'ChatGPT',
      type: 'chatgpt',
      default_model: 'gpt-5.6-sol',
      models: ['gpt-5.6-sol'],
    },
    {
      id: 'anthropic',
      name: 'Anthropic',
      default_model: 'claude-opus',
      service_tier: 'flex',
      models: ['claude-opus'],
    },
  ];
  if (options.preloadCatalogs !== false) {
    store.runtime.modelCatalogs.value = {
      openai: OPENAI_MODELS,
      chatgpt: CHATGPT_MODELS,
      anthropic: FIXED_MODELS,
    };
    store.models.value = OPENAI_MODELS;
    store.endpoints.models = vi.fn(async (provider) => ({
      data:
        provider === 'chatgpt'
          ? CHATGPT_MODELS
          : provider === 'anthropic'
            ? FIXED_MODELS
            : OPENAI_MODELS,
    }));
  }
  if (options.session) {
    store.sessions.value = [options.session];
    store.activeSessionId.value = options.session.id;
    store.draftActive.value = false;
  } else {
    store.draftActive.value = true;
    store.activeSessionId.value = '';
  }
  return store;
}

function attachActiveRun(store: AppStore, sessionId = 's1', responseId = 'r1') {
  store.sessionStore.patch(sessionId, { activeRun: true, activeResponseId: responseId });
  store.runs.value = {
    ...store.runs.peek(),
    [sessionId]: initialProjection({
      responseId,
      sessionId,
      epoch: 1,
      status: 'streaming',
      lastSequence: 0,
      startedRev: 1,
      reconnects: 0,
    }),
  };
}

let store: AppStore | undefined;

beforeEach(() => {
  localStorage.clear();
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
  extensionRuntime.loaded.value = ['simple-models'];
  extensionRuntime.errors.value = [];
  extensionRuntime.safeMode.value = false;
});

afterEach(() => {
  store?.dispose();
  store = undefined;
  extensionRuntime.loaded.value = [];
  extensionRuntime.errors.value = [];
  extensionRuntime.safeMode.value = false;
});

describe('ui.runtime.current() and onChange()', () => {
  it('returns a deeply frozen effective snapshot matching Header resolution', () => {
    store = setupStore();
    store.selectedProvider.value = 'chatgpt';
    store.selectedModel.value = 'gpt-5.6-sol';
    store.selectedEffort.value = 'high';
    store.runtime.setSpeedTier('priority');

    const ui = extensionHost(store, 'simple-models');
    const snap = ui.runtime.current();

    expect(snap).toEqual({
      provider: 'chatgpt',
      model: 'gpt-5.6-sol',
      effort: 'high',
      speed: 'priority',
      modelName: 'Sol',
      listed: true,
      pending: false,
      locked: false,
      efforts: ['', 'low', 'medium', 'high', 'xhigh'],
      speeds: [
        { id: '', name: 'Standard' },
        { id: 'priority', name: 'Fast' },
        { id: 'ultrafast', name: 'Ultrafast' },
      ],
      fixedSpeed: false,
    });
    expect(Object.isFrozen(snap)).toBe(true);
    expect(Object.isFrozen(snap.efforts)).toBe(true);
    expect(Object.isFrozen(snap.speeds)).toBe(true);
    expect(Object.isFrozen(snap.speeds[0])).toBe(true);
  });

  it('reports pending, unlisted, fixedSpeed, and locked states accurately', () => {
    store = setupStore({ preloadCatalogs: false });
    const ui = extensionHost(store, 'simple-models');

    // Catalog not loaded yet -> listed is false.
    expect(ui.runtime.current()).toMatchObject({
      provider: 'openai',
      model: 'gpt-5',
      modelName: 'gpt-5',
      listed: false,
      pending: false,
      locked: false,
      speeds: [],
      fixedSpeed: false,
    });

    store.runtime.modelsLoadingProvider.value = 'openai';
    expect(ui.runtime.current()).toMatchObject({ pending: true, listed: false });
    store.runtime.modelsLoadingProvider.value = null;

    // Fixed speed provider exposes fixedSpeed=true, empty speeds, and configured speed.
    store.runtime.modelCatalogs.value = { anthropic: FIXED_MODELS };
    store.selectedProvider.value = 'anthropic';
    store.selectedModel.value = 'claude-opus';
    expect(ui.runtime.current()).toMatchObject({
      provider: 'anthropic',
      model: 'claude-opus',
      listed: true,
      speed: 'flex',
      speeds: [],
      fixedSpeed: true,
    });

    // Locks reflect sendPending and sessionCreating as well as runActive.
    store.sendPending.value = true;
    expect(ui.runtime.current().locked).toBe(true);
    store.sendPending.value = false;
    store.sessionCreating.value = true;
    expect(ui.runtime.current().locked).toBe(true);
    store.sessionCreating.value = false;
    expect(ui.runtime.current().locked).toBe(false);
  });

  it('fires onChange immediately, dedupes, runs untracked, isolates errors, and scopes to activation', async () => {
    const session = testSession({
      id: 's1',
      activeProvider: 'openai',
      activeModel: 'gpt-5',
      activeEffort: 'low',
    });
    store = setupStore({ session });
    const ui = extensionHost(store, 'simple-models');

    expect(() => ui.runtime.onChange(null as never)).toThrow(TypeError);

    const extra = signal(0);
    const seen: RuntimeSnapshot[] = [];
    const dispose = ui.runtime.onChange((snapshot) => {
      // Reading an unrelated signal must not subscribe this listener to it.
      void extra.value;
      seen.push(snapshot);
    });

    expect(seen).toHaveLength(1);
    expect(seen[0]).toMatchObject({ provider: 'openai', model: 'gpt-5', effort: 'low' });

    // Unrelated signal and unrelated session field do not emit duplicates.
    extra.value += 1;
    store.sessionStore.patch('s1', { title: 'Renamed' });
    expect(seen).toHaveLength(1);

    // A throwing listener is isolated and recorded without breaking healthy listeners.
    const disposeBad = ui.runtime.onChange(() => {
      throw new Error('listener boom');
    });
    expect(extensionRuntime.errors.value).toEqual(['simple-models: Error: listener boom']);

    store.selectedEffort.value = 'high';
    expect(seen).toHaveLength(2);
    expect(seen[1].effort).toBe('high');

    dispose();
    dispose(); // idempotent
    disposeBad();
    store.selectedEffort.value = 'medium';
    expect(seen).toHaveLength(2);

    // Activation-scoped: if activate() rejects, subscriptions made during it are torn down.
    const failedSeen: RuntimeSnapshot[] = [];
    await expect(
      activateExtension(store, { id: 'broken', title: 'Broken', description: '' }, 'gen-1', {
        activate: (host) => {
          host.runtime.onChange((snapshot) => failedSeen.push(snapshot));
          throw new Error('activate failed');
        },
      }),
    ).rejects.toThrow('activate failed');
    expect(failedSeen).toHaveLength(1);
    store.selectedEffort.value = 'low';
    expect(failedSeen).toHaveLength(1);
  });
});

describe('ui.runtime.set() validation, atomicity, and handover', () => {
  it('validates explicit fields strictly before mutating anything', async () => {
    store = setupStore();
    store.selectedProvider.value = 'openai';
    store.selectedModel.value = 'gpt-5';
    store.selectedEffort.value = 'medium';
    const ui = extensionHost(store, 'simple-models');

    await expect(ui.runtime.set(null as never)).rejects.toThrow(TypeError);
    await expect(ui.runtime.set([] as never)).rejects.toThrow(TypeError);
    await expect(ui.runtime.set({})).rejects.toThrow(TypeError);
    await expect(ui.runtime.set({ effort: 'high', bogus: true } as never)).rejects.toThrow(
      TypeError,
    );
    await expect(ui.runtime.set({ provider: '' })).rejects.toThrow(TypeError);
    await expect(ui.runtime.set({ provider: ' openai ', model: 'gpt-5' })).rejects.toThrow(
      TypeError,
    );
    await expect(ui.runtime.set({ model: '' })).rejects.toThrow(TypeError);
    await expect(ui.runtime.set({ effort: 123 as never })).rejects.toThrow(TypeError);
    await expect(ui.runtime.set({ speed: null as never })).rejects.toThrow(TypeError);
    // Changing provider requires an explicit model.
    await expect(ui.runtime.set({ provider: 'chatgpt' })).rejects.toThrow(TypeError);

    // Unsupported effort / speed / fixed speed / alias 'fast' reject as unavailable without mutation.
    await expect(ui.runtime.set({ effort: 'max' })).rejects.toMatchObject({ code: 'unavailable' });
    await expect(ui.runtime.set({ speed: 'priority' })).rejects.toMatchObject({
      code: 'unavailable',
    });
    await expect(
      ui.runtime.set({ provider: 'chatgpt', model: 'gpt-5.6-sol', speed: 'fast' }),
    ).rejects.toMatchObject({ code: 'unavailable' });
    await expect(
      ui.runtime.set({ provider: 'anthropic', model: 'claude-opus', speed: '' }),
    ).rejects.toMatchObject({ code: 'unavailable' });

    // Nothing mutated.
    expect(store.selectedProvider.value).toBe('openai');
    expect(store.selectedModel.value).toBe('gpt-5');
    expect(store.selectedEffort.value).toBe('medium');
    expect(localStorage.getItem(STORAGE_BASE_KEYS.selectedProvider)).toBeNull();
  });

  it('commits multi-field switches atomically in one notification, persists native prefs, preserves omitted fields, and keeps handover at send', async () => {
    const session = testSession({
      id: 's1',
      activeProvider: 'openai',
      activeModel: 'gpt-5',
      activeEffort: 'medium',
      lastResponseId: 'resp_prev',
    });
    store = setupStore({ session });
    store.selectedProvider.value = 'openai';
    store.selectedModel.value = 'gpt-5';
    store.selectedEffort.value = 'medium';
    const runtimePost = vi.spyOn(store.endpoints, 'runtime');

    const ui = extensionHost(store, 'simple-models');
    const seen: RuntimeSnapshot[] = [];
    const dispose = ui.runtime.onChange((snapshot) => seen.push(snapshot));
    expect(seen).toHaveLength(1);

    const next = await ui.runtime.set({
      provider: 'chatgpt',
      model: 'gpt-5.6-sol',
      effort: 'xhigh',
      speed: 'ultrafast',
    });

    // Exactly one atomic transition — no empty model or pending flash.
    expect(seen).toHaveLength(2);
    expect(next).toEqual(seen[1]);
    expect(next).toMatchObject({
      provider: 'chatgpt',
      model: 'gpt-5.6-sol',
      effort: 'xhigh',
      speed: 'ultrafast',
      modelName: 'Sol',
      listed: true,
      pending: false,
    });
    expect(store.models.value.map((m) => m.id)).toEqual(['gpt-5.6-sol', 'gpt-6-astra']);
    expect(localStorage.getItem(STORAGE_BASE_KEYS.selectedProvider)).toBe('chatgpt');
    expect(localStorage.getItem(STORAGE_BASE_KEYS.selectedModel)).toBe('gpt-5.6-sol');
    expect(localStorage.getItem(STORAGE_BASE_KEYS.selectedEffort)).toBe('xhigh');
    expect(localStorage.getItem(STORAGE_BASE_KEYS.selectedSpeedTier)).toBe('ultrafast');
    expect(runtimePost).not.toHaveBeenCalled();

    // Omitted effort and speed preferences are preserved per native on a model change.
    const switchedModel = await ui.runtime.set({ model: 'gpt-6-astra' });
    expect(switchedModel).toMatchObject({
      provider: 'chatgpt',
      model: 'gpt-6-astra',
      effort: '', // xhigh not supported on astra -> effective Auto, raw preference kept
      speed: 'priority', // ultrafast falls back to priority on astra, raw preference kept
    });
    expect(store.selectedEffort.value).toBe('xhigh');
    expect(store.runtime.preferredSpeedTier.value).toBe('ultrafast');

    // Explicit '' clears effort to Auto and sets explicit Standard speed.
    const cleared = await ui.runtime.set({ effort: '', speed: '' });
    expect(cleared).toMatchObject({ effort: '', speed: '' });
    expect(localStorage.getItem(STORAGE_BASE_KEYS.selectedEffort)).toBeNull();
    expect(localStorage.getItem(STORAGE_BASE_KEYS.selectedSpeedTier)).toBe('');

    // Handover happens on the next send, not during set().
    const bodies: Array<Record<string, unknown>> = [];
    store.endpoints.createResponse = vi.fn(async (body) => {
      bodies.push(body);
      throw new Error('stop after capture');
    });
    store.prompt.value = 'Hello';
    await store.send();
    expect(bodies).toHaveLength(1);
    expect(bodies[0]).toMatchObject({
      provider: 'chatgpt',
      model: 'gpt-6-astra',
      service_tier: '',
      model_swap: { mode: 'auto', fallback: 'handover' },
    });

    dispose();
  });

  it('allows setting provider equal to current effective provider without model and preserves selectedModel', async () => {
    store = setupStore();
    store.selectedProvider.value = '';
    store.selectedModel.value = 'gpt-5-mini';
    const ui = extensionHost(store, 'simple-models');

    const result = await ui.runtime.set({ provider: 'openai', effort: 'low' });
    expect(result).toMatchObject({ provider: 'openai', model: 'gpt-5-mini', effort: 'low' });
    expect(store.selectedProvider.value).toBe('openai');
    expect(store.selectedModel.value).toBe('gpt-5-mini');
  });
});

describe('ui.runtime.set() discovery, cache miss, and races', () => {
  it('uses non-publishing discovery for missing/stale catalogs and refreshes cache misses', async () => {
    store = setupStore({ preloadCatalogs: false });
    store.runtime.modelCatalogs.value = {
      openai: [OPENAI_MODELS[0]],
      // Stale chatgpt catalog missing gpt-6-astra.
      chatgpt: [CHATGPT_MODELS[0]],
    };
    store.selectedProvider.value = 'openai';
    store.selectedModel.value = 'gpt-5';

    const fetchGate = deferred<Record<string, unknown>>();
    const fetchModels = vi.fn(() => fetchGate.promise);
    store.endpoints.models = fetchModels;

    const ui = extensionHost(store, 'simple-models');
    const seen: RuntimeSnapshot[] = [];
    const dispose = ui.runtime.onChange((snapshot) => seen.push(snapshot));
    expect(seen).toHaveLength(1);

    const pendingSet = ui.runtime.set({
      provider: 'chatgpt',
      model: 'gpt-6-astra',
      effort: 'high',
      speed: 'priority',
    });

    // Non-publishing discovery must not flip pending or publish intermediate state.
    expect(fetchModels).toHaveBeenCalledWith('chatgpt', expect.any(AbortSignal));
    expect(store.runtime.modelsLoadingProvider.value).toBeNull();
    expect(store.selectedProvider.value).toBe('openai');
    expect(store.selectedModel.value).toBe('gpt-5');
    expect(seen).toHaveLength(1);

    fetchGate.resolve({ data: CHATGPT_MODELS });
    const snapshot = await pendingSet;

    expect(snapshot).toMatchObject({
      provider: 'chatgpt',
      model: 'gpt-6-astra',
      effort: 'high',
      speed: 'priority',
      listed: true,
    });
    expect(seen).toHaveLength(2);
    expect(store.runtime.modelCatalogs.value.chatgpt).toHaveLength(2);
    dispose();
  });

  it('rejects unavailable without mutating when refreshed catalog still lacks the model or fingerprint changes', async () => {
    store = setupStore({ preloadCatalogs: false });
    store.runtime.modelCatalogs.value = { openai: OPENAI_MODELS };
    store.selectedProvider.value = 'openai';
    store.selectedModel.value = 'gpt-5';

    const ui = extensionHost(store, 'simple-models');

    // Still missing after refresh.
    store.endpoints.models = vi.fn(async () => ({ data: [CHATGPT_MODELS[0]] }));
    await expect(
      ui.runtime.set({ provider: 'chatgpt', model: 'does-not-exist' }),
    ).rejects.toMatchObject({ code: 'unavailable' });
    expect(store.selectedProvider.value).toBe('openai');
    expect(store.selectedModel.value).toBe('gpt-5');

    // Provider fingerprint changes while discovery is in flight.
    const gate = deferred<Record<string, unknown>>();
    store.endpoints.models = vi.fn(() => gate.promise);
    const inFlight = ui.runtime.set({ provider: 'chatgpt', model: 'gpt-6-astra' });
    store.runtime.applyProviders({
      data: [
        ...store.providers.value.filter((p) => p.id !== 'chatgpt'),
        {
          id: 'chatgpt',
          name: 'ChatGPT',
          type: 'chatgpt',
          default_model: 'gpt-5.6-sol',
          service_tier: 'priority', // fingerprint changed
          models: ['gpt-5.6-sol'],
        },
      ],
    });
    gate.resolve({ data: CHATGPT_MODELS });
    await expect(inFlight).rejects.toMatchObject({ code: 'unavailable' });
    expect(store.selectedProvider.value).toBe('openai');
    expect(store.runtime.modelCatalogs.value.chatgpt).toBeUndefined();
  });

  it('guards committed selection against a stale background loadModels()', async () => {
    store = setupStore({ preloadCatalogs: false });
    const bgGate = deferred<Record<string, unknown>>();
    const extGate = deferred<Record<string, unknown>>();
    store.endpoints.models = vi.fn((provider) =>
      provider === 'openai' ? bgGate.promise : extGate.promise,
    );

    const bgLoad = store.runtime.loadModels('openai');
    const ui = extensionHost(store, 'simple-models');
    const extSet = ui.runtime.set({ provider: 'chatgpt', model: 'gpt-5.6-sol' });

    extGate.resolve({ data: CHATGPT_MODELS });
    await extSet;
    expect(store.selectedProvider.value).toBe('chatgpt');
    expect(store.models.value.map((m) => m.id)).toEqual(['gpt-5.6-sol', 'gpt-6-astra']);

    // Now the stale background load resolves — it must not clobber store.models.
    bgGate.resolve({ data: OPENAI_MODELS });
    await bgLoad;
    expect(store.selectedProvider.value).toBe('chatgpt');
    expect(store.selectedModel.value).toBe('gpt-5.6-sol');
    expect(store.models.value.map((m) => m.id)).toEqual(['gpt-5.6-sol', 'gpt-6-astra']);
  });

  it('lets the latest set() win and supersedes earlier in-flight requests', async () => {
    store = setupStore({ preloadCatalogs: false });
    const firstGate = deferred<Record<string, unknown>>();
    const secondGate = deferred<Record<string, unknown>>();
    const signals: AbortSignal[] = [];
    store.endpoints.models = vi.fn((provider, signal) => {
      if (signal) signals.push(signal);
      return provider === 'chatgpt' ? firstGate.promise : secondGate.promise;
    });

    const ui = extensionHost(store, 'simple-models');
    const first = ui.runtime.set({ provider: 'chatgpt', model: 'gpt-5.6-sol' });
    // Invalid TypeError must NOT supersede first.
    await expect(ui.runtime.set({ bad: 1 } as never)).rejects.toThrow(TypeError);
    expect(signals[0].aborted).toBe(false);

    const second = ui.runtime.set({ provider: 'anthropic', model: 'claude-opus', effort: 'high' });
    expect(signals[0].aborted).toBe(true);

    firstGate.resolve({ data: CHATGPT_MODELS });
    await expect(first).rejects.toMatchObject({ code: 'superseded' });

    secondGate.resolve({ data: FIXED_MODELS });
    const finalSnap = await second;
    expect(finalSnap).toMatchObject({
      provider: 'anthropic',
      model: 'claude-opus',
      effort: 'high',
    });
  });

  it('rechecks session navigation (incl drafts), activeSessionId, raw selection, and send/creation/run locks before commit', async () => {
    const s1 = testSession({ id: 's1', activeProvider: 'openai', activeModel: 'gpt-5' });
    const s2 = testSession({ id: 's2', activeProvider: 'openai', activeModel: 'gpt-5' });

    // 1. Draft navigation via newChat() bumps selectionStore.generation -> superseded.
    store = setupStore({ session: s1, preloadCatalogs: false });
    store.sessions.value = [s1, s2];
    let gate = deferred<Record<string, unknown>>();
    store.endpoints.models = vi.fn(() => gate.promise);
    let ui = extensionHost(store, 'simple-models');
    let req = ui.runtime.set({ provider: 'chatgpt', model: 'gpt-5.6-sol' });
    store.selectionStore.newChat();
    gate.resolve({ data: CHATGPT_MODELS });
    await expect(req).rejects.toMatchObject({ code: 'superseded' });
    expect(store.selectedProvider.value).toBe('');
    store.dispose();

    // 2. activeSessionId change -> superseded.
    store = setupStore({ session: s1, preloadCatalogs: false });
    store.sessions.value = [s1, s2];
    gate = deferred<Record<string, unknown>>();
    store.endpoints.models = vi.fn(() => gate.promise);
    ui = extensionHost(store, 'simple-models');
    req = ui.runtime.set({ provider: 'chatgpt', model: 'gpt-5.6-sol' });
    store.activeSessionId.value = 's2';
    gate.resolve({ data: CHATGPT_MODELS });
    await expect(req).rejects.toMatchObject({ code: 'superseded' });
    store.dispose();

    // 3. Raw selection change during await -> superseded.
    store = setupStore({ session: s1, preloadCatalogs: false });
    gate = deferred<Record<string, unknown>>();
    store.endpoints.models = vi.fn(() => gate.promise);
    ui = extensionHost(store, 'simple-models');
    req = ui.runtime.set({ provider: 'chatgpt', model: 'gpt-5.6-sol' });
    store.selectedEffort.value = 'low';
    gate.resolve({ data: CHATGPT_MODELS });
    await expect(req).rejects.toMatchObject({ code: 'superseded' });
    expect(store.selectedEffort.value).toBe('low');
    expect(store.selectedProvider.value).toBe('');
    store.dispose();

    // 4. sendPending starting before or during await -> locked (no change to in-flight send).
    store = setupStore({ session: s1, preloadCatalogs: false });
    gate = deferred<Record<string, unknown>>();
    store.endpoints.models = vi.fn(() => gate.promise);
    ui = extensionHost(store, 'simple-models');
    req = ui.runtime.set({ provider: 'chatgpt', model: 'gpt-5.6-sol' });
    store.sendPending.value = true;
    gate.resolve({ data: CHATGPT_MODELS });
    await expect(req).rejects.toMatchObject({ code: 'locked' });
    await expect(ui.runtime.set({ effort: 'high' })).rejects.toMatchObject({ code: 'locked' });
    store.dispose();

    // 5. Draft materialization (ensureSession) in flight -> locked.
    store = setupStore({ preloadCatalogs: true });
    const createGate = deferred<{ session: Record<string, unknown> }>();
    store.endpoints.createBlankSession = vi.fn(() => createGate.promise);
    ui = extensionHost(store, 'simple-models');
    const creating = store.ensureSession();
    expect(store.sessionCreating.value).toBe(true);
    await expect(
      ui.runtime.set({ provider: 'chatgpt', model: 'gpt-5.6-sol' }),
    ).rejects.toMatchObject({ code: 'locked' });
    createGate.resolve({ session: { id: 'created-1', number: 1 } });
    await creating;
    expect(store.sessionCreating.value).toBe(false);
  });
});

describe('ui.runtime.set() during active runs', () => {
  it('blocks provider/model/speed changes and mismatched running selections with locked', async () => {
    const session = testSession({
      id: 's1',
      activeProvider: 'chatgpt',
      activeModel: 'gpt-5.6-sol',
      activeEffort: 'medium',
    });
    store = setupStore({ session });
    store.selectedProvider.value = 'chatgpt';
    store.selectedModel.value = 'gpt-5.6-sol';
    attachActiveRun(store, 's1', 'r1');

    const ui = extensionHost(store, 'simple-models');
    const post = vi.spyOn(store.endpoints, 'runtime');

    await expect(ui.runtime.set({ provider: 'openai', model: 'gpt-5' })).rejects.toMatchObject({
      code: 'locked',
    });
    await expect(ui.runtime.set({ model: 'gpt-6-astra' })).rejects.toMatchObject({
      code: 'locked',
    });
    await expect(ui.runtime.set({ speed: 'priority' })).rejects.toMatchObject({
      code: 'locked',
    });
    await expect(
      ui.runtime.set({ provider: 'chatgpt', model: 'gpt-5.6-sol', effort: 'high' }),
    ).rejects.toMatchObject({ code: 'locked' });

    // Mismatched running model (e.g. selectedModel differs from session.activeModel).
    store.selectedModel.value = 'gpt-6-astra';
    await expect(ui.runtime.set({ effort: 'high' })).rejects.toMatchObject({ code: 'locked' });

    // Model swap in progress -> locked.
    store.selectedModel.value = 'gpt-5.6-sol';
    store.runs.value = {
      s1: {
        ...store.runs.value.s1,
        modelSwap: {
          stage: 'naive_start',
          content: 'Switching…',
          fromProvider: 'chatgpt',
          fromModel: 'gpt-5.6-sol',
          fromEffort: 'medium',
          toProvider: 'chatgpt',
          toModel: 'gpt-6-astra',
          toEffort: 'medium',
          swapStatus: 'started',
          swapStrategy: '',
        },
      },
    };
    await expect(ui.runtime.set({ effort: 'high' })).rejects.toMatchObject({ code: 'locked' });
    expect(post).not.toHaveBeenCalled();
  });

  it('does not delay an active effort POST behind expired discovery', async () => {
    const session = testSession({
      id: 's1',
      activeProvider: 'openai',
      activeModel: 'gpt-5',
      activeEffort: 'high',
    });
    store = setupStore({ session });
    store.selectedProvider.value = 'openai';
    store.selectedModel.value = 'gpt-5';
    const models = vi.fn(async () => ({ data: OPENAI_MODELS }));
    store.endpoints.models = models;
    const clock = vi.spyOn(Date, 'now').mockReturnValue(Date.now() - 11 * 60 * 1000);
    try {
      await store.runtime.loadModels('openai');
    } finally {
      clock.mockRestore();
    }
    expect(store.runtime.hasStaleCatalog('openai')).toBe(true);
    attachActiveRun(store, 's1', 'r1');
    store.endpoints.runtime = vi.fn(async () => ({ status: 'queued' }));
    await extensionHost(store, 'simple-models').runtime.set({ effort: 'low' });
    expect(store.endpoints.runtime).toHaveBeenCalledTimes(1);
    expect(models).toHaveBeenCalledTimes(1);
  });

  it('queues active-run effort once without replay, leaves confirmed state server-owned, guards overlapping POSTs, and sends model_swap if run ends before applying', async () => {
    const session = testSession({
      id: 's1',
      activeProvider: 'chatgpt',
      activeModel: 'gpt-5.6-sol',
      activeEffort: 'medium',
      confirmedEffort: 'medium',
      lastResponseId: 'resp_prev',
    });
    store = setupStore({ session });
    store.selectedProvider.value = 'chatgpt';
    store.selectedModel.value = 'gpt-5.6-sol';
    store.selectedEffort.value = 'medium';
    attachActiveRun(store, 's1', 'r1');

    const ui = extensionHost(store, 'simple-models');
    const runtimePost = vi.fn(async () => ({ status: 'queued' }));
    store.endpoints.runtime = runtimePost;

    // Offline rejects unavailable without hitting endpoint or mutating.
    store.networkState.value = 'offline';
    await expect(ui.runtime.set({ effort: 'high' })).rejects.toMatchObject({
      code: 'unavailable',
    });
    expect(runtimePost).not.toHaveBeenCalled();
    expect(store.selectedEffort.value).toBe('medium');

    // Back online: 409 rejects unavailable without mutating.
    store.networkState.value = 'online';
    runtimePost.mockRejectedValueOnce(
      new APIError('runtime effort switch can only target active model', 409, '', 'conflict_error'),
    );
    await expect(ui.runtime.set({ effort: 'high' })).rejects.toMatchObject({
      code: 'unavailable',
    });
    expect(runtimePost).toHaveBeenCalledTimes(1);
    expect(runtimePost).toHaveBeenCalledWith(
      's1',
      'effort',
      { model: 'gpt-5.6-sol', provider: 'chatgpt', reasoning_effort: 'high' },
      { policy: 'mutation', retries: 0 },
    );
    expect(store.selectedEffort.value).toBe('medium');
    expect(localStorage.getItem(STORAGE_BASE_KEYS.selectedEffort)).toBeNull();

    // Overlapping active-run effort POST is rejected with locked while awaiting ACK; first still commits.
    const inFlightPost = deferred<{ status: string }>();
    runtimePost.mockImplementationOnce(() => inFlightPost.promise);
    const first = ui.runtime.set({ effort: 'xhigh' });
    await expect(ui.runtime.set({ effort: 'low' })).rejects.toMatchObject({ code: 'locked' });
    expect(runtimePost).toHaveBeenCalledTimes(2);
    inFlightPost.resolve({ status: 'queued' });

    const queued = await first;
    expect(queued).toMatchObject({ effort: 'xhigh', locked: true });
    expect(store.selectedEffort.value).toBe('xhigh');
    expect(localStorage.getItem(STORAGE_BASE_KEYS.selectedEffort)).toBe('xhigh');
    // POST only queues for next turn; server-confirmed effort stays unchanged until server event.
    expect(store.activeSession.value?.activeEffort).toBe('medium');
    expect(store.activeSession.value?.confirmedEffort).toBe('medium');

    // If the run ends before server applies queued effort, next send still includes model_swap.
    store.sessionStore.patch('s1', { activeRun: false, activeResponseId: null });
    store.runs.value = {};
    const bodies: Array<Record<string, unknown>> = [];
    store.endpoints.createResponse = vi.fn(async (body) => {
      bodies.push(body);
      throw new APIError('stop', 400);
    });
    store.prompt.value = 'Retry with xhigh';
    await store.send();
    expect(bodies[0]).toMatchObject({
      provider: 'chatgpt',
      model: 'gpt-5.6-sol',
      reasoning_effort: 'xhigh',
      model_swap: { mode: 'auto', fallback: 'handover' },
    });

    // Re-enter active run and queue Auto (''); confirmed effort remains server-owned.
    attachActiveRun(store, 's1', 'r2');
    const auto = await ui.runtime.set({ effort: '' });
    expect(auto).toMatchObject({ effort: '', locked: true });
    expect(store.selectedEffort.value).toBe('');
    expect(localStorage.getItem(STORAGE_BASE_KEYS.selectedEffort)).toBeNull();
    expect(store.activeSession.value?.activeEffort).toBe('medium');
    expect(store.activeSession.value?.confirmedEffort).toBe('medium');

    // If run ends before Auto applies, next send sends model_swap and omits reasoning_effort.
    store.sessionStore.patch('s1', { activeRun: false, activeResponseId: null });
    store.runs.value = {};
    store.prompt.value = 'Retry with auto';
    await store.send();
    expect(bodies[1]).toMatchObject({
      provider: 'chatgpt',
      model: 'gpt-5.6-sol',
      model_swap: { mode: 'auto', fallback: 'handover' },
    });
    expect(bodies[1]).not.toHaveProperty('reasoning_effort');

    // If the run ends while awaiting /runtime/effort, reject superseded without mutating.
    attachActiveRun(store, 's1', 'r3');
    const slowEffort = deferred<{ status: string }>();
    runtimePost.mockImplementationOnce(() => slowEffort.promise);
    const pending = ui.runtime.set({ effort: 'low' });
    store.sessionStore.patch('s1', { activeRun: false, activeResponseId: null });
    store.runs.value = {};
    slowEffort.resolve({ status: 'queued' });
    await expect(pending).rejects.toMatchObject({ code: 'superseded' });
    expect(store.selectedEffort.value).toBe('');
  });

  it('sends active-run effort over HTTP once with no retry/replay on 500 or 409', async () => {
    const session = testSession({
      id: 's1',
      activeProvider: 'chatgpt',
      activeModel: 'gpt-5.6-sol',
      activeEffort: 'medium',
    });
    store = setupStore({ session });
    store.selectedProvider.value = 'chatgpt';
    store.selectedModel.value = 'gpt-5.6-sol';
    store.selectedEffort.value = 'medium';
    attachActiveRun(store, 's1', 'r1');

    const fetchMock = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ error: { message: 'boom' } }), { status: 500 }),
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ error: { message: 'conflict' } }), { status: 409 }),
      );
    try {
      const ui = extensionHost(store, 'simple-models');
      await expect(ui.runtime.set({ effort: 'high' })).rejects.toMatchObject({
        code: 'unavailable',
      });
      // Must NOT retry the 500 (retries: 0, policy: 'mutation').
      expect(fetchMock).toHaveBeenCalledTimes(1);
      expect(store.selectedEffort.value).toBe('medium');

      await expect(ui.runtime.set({ effort: 'high' })).rejects.toMatchObject({
        code: 'unavailable',
      });
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(store.selectedEffort.value).toBe('medium');
    } finally {
      fetchMock.mockRestore();
    }
  });
});

describe('ui.runtime.set() explicit Auto effort and catalog freshness regressions', () => {
  async function captureSendBody(s: AppStore): Promise<Record<string, unknown>> {
    const bodies: Array<Record<string, unknown>> = [];
    s.endpoints.createResponse = vi.fn(async (body) => {
      bodies.push(body);
      throw new APIError('stop', 400);
    });
    s.prompt.value = 'Hi';
    await s.send();
    return bodies[0] || {};
  }

  it('distinguishes explicit Auto effort on the same model from native/inherited empty and scopes it to the current session/selection', async () => {
    const s1 = testSession({
      id: 's1',
      activeProvider: 'openai',
      activeModel: 'gpt-5',
      activeEffort: 'high',
      confirmedEffort: 'high',
      lastResponseId: 'r0',
    });
    const s2 = testSession({
      id: 's2',
      activeProvider: 'openai',
      activeModel: 'gpt-5',
      activeEffort: 'high',
      confirmedEffort: 'high',
      lastResponseId: 'r2',
    });
    store = setupStore({ session: s1 });
    store.sessions.value = [s1, s2];
    store.selectedProvider.value = 'openai';
    store.selectedModel.value = 'gpt-5';
    store.selectedEffort.value = 'high';
    const ui = extensionHost(store, 'simple-models');

    // 1. Explicit { effort: '' } updates snapshot to '' and sends model_swap without reasoning_effort.
    const seen: string[] = [];
    const dispose = ui.runtime.onChange((snap) => seen.push(snap.effort));
    const snap = await ui.runtime.set({ effort: '' });
    expect(snap.effort).toBe('');
    expect(store.effectiveRuntime().effort).toBe('');
    expect(seen).toEqual(['high', '']);

    const reselected = await ui.runtime.set({ provider: 'openai', model: 'gpt-5' });
    expect(reselected.effort).toBe('');
    const autoBody = await captureSendBody(store);
    expect(autoBody).toMatchObject({
      provider: 'openai',
      model: 'gpt-5',
      model_swap: { mode: 'auto', fallback: 'handover' },
    });
    expect(autoBody).not.toHaveProperty('reasoning_effort');

    // 2. Full same-model patch with explicit effort: '' behaves identically.
    await ui.runtime.set({ provider: 'openai', model: 'gpt-5', effort: '' });
    const fullPatchBody = await captureSendBody(store);
    expect(fullPatchBody).toMatchObject({
      provider: 'openai',
      model: 'gpt-5',
      model_swap: { mode: 'auto', fallback: 'handover' },
    });
    expect(fullPatchBody).not.toHaveProperty('reasoning_effort');

    // 3. Explicit Auto does not leak to another chat and clears on navigation.
    store.activeSessionId.value = 's2';
    expect(ui.runtime.current().effort).toBe('high');
    store.activeSessionId.value = 's1';
    expect(ui.runtime.current().effort).toBe('');
    store.selectionStore.newChat();
    expect(store.runtime.explicitAutoEffort.value).toBeNull();

    // 4. Native setPreference('effort', '') keeps native inheritance behavior and clears explicit Auto.
    store.activeSessionId.value = 's1';
    store.draftActive.value = false;
    store.selectedProvider.value = 'openai';
    store.selectedModel.value = 'gpt-5';
    await ui.runtime.set({ effort: '' });
    expect(ui.runtime.current().effort).toBe('');
    store.setPreference('effort', '');
    expect(store.effectiveRuntime().effort).toBe('high');
    const nativeBody = await captureSendBody(store);
    expect(nativeBody.reasoning_effort).toBe('high');
    expect(nativeBody).not.toHaveProperty('model_swap');

    // 5. Once server confirms effort '' via response.completed, next send has no redundant model_swap.
    await ui.runtime.set({ effort: '' });
    attachActiveRun(store, 's1', 'r_auto');
    store.applyResponseEvent('s1', {
      type: 'response.completed',
      response_id: 'r_auto',
      run_epoch: 1,
      sequence_number: 1,
      response: { id: 'r_auto', provider: 'openai', model: 'gpt-5', reasoning_effort: '' },
    });
    store.sessionStore.patch('s1', { activeRun: false, activeResponseId: null });
    store.runs.value = {};
    expect(store.runtime.explicitAutoEffort.value).toBeNull();
    const afterConfirm = await captureSendBody(store);
    expect(afterConfirm).not.toHaveProperty('reasoning_effort');
    expect(afterConfirm).not.toHaveProperty('model_swap');

    dispose();
  });

  it('respects 10-minute freshness on cached hits/capabilities, skips network for fresh unsupported values, and preserves same-provider native refresh', async () => {
    vi.useFakeTimers();
    try {
      vi.setSystemTime(new Date('2026-12-30T12:00:00Z'));
      store = setupStore({ preloadCatalogs: false });
      const fetchModels = vi.fn(async () => ({ data: OPENAI_MODELS }));
      store.endpoints.models = fetchModels;
      const ui = extensionHost(store, 'simple-models');

      // Load fresh catalog (timestamped at t=0).
      await store.runtime.loadModels('openai');
      expect(fetchModels).toHaveBeenCalledTimes(1);
      expect(store.runtime.hasFreshCatalog('openai')).toBe(true);

      // Fresh catalog: known unsupported effort/speed rejects immediately with ZERO network calls.
      await expect(
        ui.runtime.set({ provider: 'openai', model: 'gpt-5', effort: 'max' }),
      ).rejects.toMatchObject({ code: 'unavailable' });
      await expect(
        ui.runtime.set({ provider: 'openai', model: 'gpt-5', speed: 'priority' }),
      ).rejects.toMatchObject({ code: 'unavailable' });
      expect(fetchModels).toHaveBeenCalledTimes(1);

      // After ten minutes, revalidate a switch to a different model even on a hit.
      vi.advanceTimersByTime(11 * 60 * 1_000);
      expect(store.runtime.hasStaleCatalog('openai')).toBe(true);

      // Adjusting the current model doesn't block on discovery, even if the catalog expired.
      await ui.runtime.set({ effort: 'low' });
      await ui.runtime.set({ speed: '' });
      await ui.runtime.set({ provider: 'openai', model: 'gpt-5', effort: '' });
      expect(fetchModels).toHaveBeenCalledTimes(1);

      // Case A: removed model in stale cache is rejected after refresh.
      fetchModels.mockResolvedValueOnce({
        data: [{ ...OPENAI_MODELS[0], efforts: ['low', 'medium', 'high', 'max'] }],
      });
      await expect(
        ui.runtime.set({ provider: 'openai', model: 'gpt-5-mini' }),
      ).rejects.toMatchObject({ code: 'unavailable' });
      expect(fetchModels).toHaveBeenCalledTimes(2);

      // Case B: stale catalog with newly added effort succeeds after refresh.
      fetchModels.mockResolvedValueOnce({
        data: [{ ...OPENAI_MODELS[0], efforts: ['low', 'medium', 'high', 'max'] }],
      });
      const updated = await ui.runtime.set({ provider: 'openai', model: 'gpt-5', effort: 'max' });
      expect(updated).toMatchObject({ provider: 'openai', model: 'gpt-5', effort: 'max' });
      expect(fetchModels).toHaveBeenCalledTimes(3);

      // Untimestamped catalog refreshes before rejecting a potentially stale capability.
      store.dispose();
      store = setupStore({ preloadCatalogs: true });
      const refreshModels = vi.fn(async () => ({
        data: [{ ...OPENAI_MODELS[0], efforts: ['low', 'high', 'max'] }],
      }));
      store.endpoints.models = refreshModels;
      const ui2 = extensionHost(store, 'simple-models');
      const upgraded = await ui2.runtime.set({ provider: 'openai', model: 'gpt-5', effort: 'max' });
      expect(upgraded.effort).toBe('max');
      expect(refreshModels).toHaveBeenCalledTimes(1);

      // Cached same-provider selection with no newly discovered catalog does NOT cancel same-provider refresh.
      store.dispose();
      store = setupStore({ preloadCatalogs: true });
      store.selectedProvider.value = 'openai';
      store.selectedModel.value = 'gpt-5';
      const bgGate = deferred<Record<string, unknown>>();
      let bgSignal: AbortSignal | undefined;
      store.endpoints.models = vi.fn((_provider, signal) => {
        bgSignal = signal;
        return bgGate.promise;
      });
      const ui3 = extensionHost(store, 'simple-models');
      const bg = store.runtime.refreshModelsInBackground('openai');
      await ui3.runtime.set({ model: 'gpt-5-mini' });
      expect(bgSignal?.aborted).toBe(false);
      bgGate.resolve({
        data: [...OPENAI_MODELS, { id: 'gpt-5-nano', name: 'Nano', provider: 'openai' }],
      });
      await bg;
      expect(store.runtime.modelCatalogs.value.openai.map((m) => m.id)).toContain('gpt-5-nano');
    } finally {
      vi.useRealTimers();
    }
  });
});
