import { effect, signal, untracked } from '@preact/signals';
import {
  isChatGPTProvider,
  resolveRuntimeModel,
  resolveRuntimeSpeed,
  type RuntimeSpeedOption,
  supportedEfforts,
  type EffectiveRuntime,
  type ExplicitAutoEffortScope,
  type RuntimeSnapshot,
} from '../domain/runtime';
import { errorMessage } from '../domain/text';
import type { AppStore } from './app-store';
import { reportExtensionError } from './extension-runtime';
import type { DiscoveredModels } from './runtime-store';
import type { RuntimeOption } from './store-types';

const STANDARD_SPEED: RuntimeSpeedOption = Object.freeze({ id: '', name: 'Standard' });
const EMPTY_SPEEDS: readonly RuntimeSpeedOption[] = Object.freeze([]);

function toRuntimeSnapshot(effective: EffectiveRuntime): RuntimeSnapshot {
  const speeds = effective.tiers.length
    ? Object.freeze([
        STANDARD_SPEED,
        ...effective.tiers.map((tier) => Object.freeze({ id: tier.id, name: tier.name })),
      ])
    : EMPTY_SPEEDS;
  return Object.freeze({
    provider: effective.providerID,
    model: effective.selection.model,
    effort: effective.effort,
    speed: effective.speedTier,
    modelName: effective.modelName,
    listed: effective.listed,
    pending: effective.pending,
    locked: effective.locked,
    efforts: Object.freeze([...effective.efforts]),
    speeds,
    fixedSpeed: effective.fixedTier,
  });
}

function sameRuntimeSnapshot(a: RuntimeSnapshot | undefined, b: RuntimeSnapshot): boolean {
  if (!a) return false;
  if (
    a.provider !== b.provider ||
    a.model !== b.model ||
    a.effort !== b.effort ||
    a.speed !== b.speed ||
    a.modelName !== b.modelName ||
    a.listed !== b.listed ||
    a.pending !== b.pending ||
    a.locked !== b.locked ||
    a.fixedSpeed !== b.fixedSpeed ||
    a.efforts.length !== b.efforts.length ||
    a.speeds.length !== b.speeds.length
  )
    return false;
  for (let i = 0; i < a.efforts.length; i += 1) {
    if (a.efforts[i] !== b.efforts[i]) return false;
  }
  for (let i = 0; i < a.speeds.length; i += 1) {
    if (a.speeds[i].id !== b.speeds[i].id || a.speeds[i].name !== b.speeds[i].name) return false;
  }
  return true;
}

export type ExtensionRuntimeErrorCode = 'locked' | 'unavailable' | 'superseded';

export class ExtensionRuntimeError extends Error {
  readonly code: ExtensionRuntimeErrorCode;

  constructor(code: ExtensionRuntimeErrorCode, message: string, options?: { cause?: unknown }) {
    super(message, options);
    this.name = 'ExtensionRuntimeError';
    this.code = code;
  }
}

export interface RuntimeSelectionPatch {
  provider?: string;
  model?: string;
  effort?: string;
  speed?: string;
}

export type RuntimeChangeListener = (snapshot: RuntimeSnapshot) => void;

export interface RuntimePickerSlot {
  readonly element: HTMLElement;
  readonly showDefault: () => void;
}

export type RuntimePickerRenderer = (slot: RuntimePickerSlot) => void | (() => void);

export interface RuntimePickerMount {
  readonly key: number;
  readonly extension: string;
  readonly render: RuntimePickerRenderer;
}

export interface ExtensionRuntimeAPI {
  current(): RuntimeSnapshot;
  onChange(callback: RuntimeChangeListener): () => void;
  set(partial: RuntimeSelectionPatch): Promise<RuntimeSnapshot>;
  registerPicker(render: RuntimePickerRenderer): () => void;
}

const ALLOWED_SET_KEYS = new Set(['provider', 'model', 'effort', 'speed']);

interface GuardSnapshot {
  generation: number;
  activeSessionId: string;
  draftActive: boolean;
  draftId: string;
  selectedProvider: string;
  selectedModel: string;
  selectedEffort: string;
  explicitAutoEffort: ExplicitAutoEffortScope | null;
  preferredSpeedTier: string | undefined;
  activeResponseId: string;
}

function parsePatch(partial: unknown): RuntimeSelectionPatch {
  if (!partial || typeof partial !== 'object' || Array.isArray(partial)) {
    throw new TypeError('Expected a runtime selection object');
  }
  const record = partial as Record<string, unknown>;
  for (const key of Object.keys(record)) {
    if (!ALLOWED_SET_KEYS.has(key)) throw new TypeError(`Unknown runtime field: ${key}`);
  }
  const readString = (name: string, value: unknown): string => {
    if (typeof value !== 'string') throw new TypeError(`Expected ${name} to be a string`);
    return value;
  };
  const patch: RuntimeSelectionPatch = {};
  if (record.provider !== undefined) {
    const provider = readString('provider', record.provider);
    if (!provider || provider !== provider.trim()) {
      throw new TypeError('Expected provider to be a non-empty string');
    }
    patch.provider = provider;
  }
  if (record.model !== undefined) {
    const model = readString('model', record.model);
    if (!model || model !== model.trim()) {
      throw new TypeError('Expected model to be a non-empty string');
    }
    patch.model = model;
  }
  if (record.effort !== undefined) patch.effort = readString('effort', record.effort);
  if (record.speed !== undefined) patch.speed = readString('speed', record.speed);
  if (
    patch.provider === undefined &&
    patch.model === undefined &&
    patch.effort === undefined &&
    patch.speed === undefined
  ) {
    throw new TypeError('Expected at least one runtime field');
  }
  return patch;
}

/** Per workspace: exposes public runtime state, atomic updates, and picker slot overrides. */
export class ExtensionRuntimeController {
  readonly pickerMounts = signal<RuntimePickerMount[]>([]);
  private nextPickerKey = 0;
  private setSeq = 0;
  private activeDiscoveryAbort: AbortController | null = null;
  private activeEffortPostInFlight = false;

  constructor(private readonly store: AppStore) {
    store.serverEventCoordinator.signal.addEventListener(
      'abort',
      () => {
        this.activeDiscoveryAbort?.abort();
        this.activeDiscoveryAbort = null;
        this.activeEffortPostInFlight = false;
        this.setSeq += 1;
        this.pickerMounts.value = [];
      },
      { once: true },
    );
  }

  forExtension(extension: string, activation?: AbortSignal): ExtensionRuntimeAPI {
    return Object.freeze({
      current: () => this.current(),
      onChange: (callback: RuntimeChangeListener) => this.onChange(extension, callback, activation),
      set: (partial: RuntimeSelectionPatch) => this.set(partial, activation),
      registerPicker: (render: RuntimePickerRenderer) =>
        this.registerPicker(extension, render, activation),
    });
  }

  current(): RuntimeSnapshot {
    return untracked(() => toRuntimeSnapshot(this.store.effectiveRuntime()));
  }

  private lifetimeSignal(activation?: AbortSignal): AbortSignal {
    return activation
      ? AbortSignal.any([activation, this.store.serverEventCoordinator.signal])
      : this.store.serverEventCoordinator.signal;
  }

  private onChange(
    extension: string,
    callback: RuntimeChangeListener,
    activation?: AbortSignal,
  ): () => void {
    if (typeof callback !== 'function') throw new TypeError('Expected a runtime listener');
    const lifetime = this.lifetimeSignal(activation);
    if (lifetime.aborted) return () => {};

    let active = true;
    let last: RuntimeSnapshot | undefined;

    const unsubscribe = effect(() => {
      const next = toRuntimeSnapshot(this.store.effectiveRuntime());
      if (!active || sameRuntimeSnapshot(last, next)) return;
      last = next;
      untracked(() => {
        try {
          callback(next);
        } catch (error) {
          reportExtensionError(extension, error);
        }
      });
    });

    const dispose = () => {
      if (!active) return;
      active = false;
      lifetime.removeEventListener('abort', dispose);
      unsubscribe();
    };
    if (lifetime.aborted) dispose();
    else lifetime.addEventListener('abort', dispose);
    return dispose;
  }

  private registerPicker(
    extension: string,
    render: RuntimePickerRenderer,
    activation?: AbortSignal,
  ): () => void {
    if (typeof render !== 'function') throw new TypeError('Expected a runtime picker renderer');
    const lifetime = this.lifetimeSignal(activation);
    if (lifetime.aborted) return () => {};

    const mount: RuntimePickerMount = { key: ++this.nextPickerKey, extension, render };
    this.pickerMounts.value = [...this.pickerMounts.peek(), mount];
    let active = true;
    const dispose = () => {
      if (!active) return;
      active = false;
      lifetime.removeEventListener('abort', dispose);
      this.pickerMounts.value = this.pickerMounts.peek().filter((entry) => entry !== mount);
    };
    if (lifetime.aborted) dispose();
    else lifetime.addEventListener('abort', dispose);
    return dispose;
  }

  private captureGuard(): GuardSnapshot {
    const { store } = this;
    return {
      generation: store.selectionStore.generation,
      activeSessionId: store.activeSessionId.peek(),
      draftActive: store.draftActive.peek(),
      draftId: store.composer.runtimeDraftId(),
      selectedProvider: store.selectedProvider.peek(),
      selectedModel: store.selectedModel.peek(),
      selectedEffort: store.selectedEffort.peek(),
      explicitAutoEffort: store.runtime.explicitAutoEffort.peek(),
      preferredSpeedTier: store.runtime.preferredSpeedTier.peek(),
      activeResponseId:
        store.activeProjection.peek()?.run.responseId ||
        store.activeSession.peek()?.activeResponseId ||
        '',
    };
  }

  private isSuperseded(seq: number, initial: GuardSnapshot, activation?: AbortSignal): boolean {
    const { store } = this;
    return (
      seq !== this.setSeq ||
      store.services.isDisposed ||
      Boolean(activation?.aborted) ||
      store.selectionStore.generation !== initial.generation ||
      store.activeSessionId.peek() !== initial.activeSessionId ||
      store.draftActive.peek() !== initial.draftActive ||
      store.composer.runtimeDraftId() !== initial.draftId ||
      store.selectedProvider.peek() !== initial.selectedProvider ||
      store.selectedModel.peek() !== initial.selectedModel ||
      store.selectedEffort.peek() !== initial.selectedEffort ||
      store.runtime.explicitAutoEffort.peek() !== initial.explicitAutoEffort ||
      store.runtime.preferredSpeedTier.peek() !== initial.preferredSpeedTier
    );
  }

  private beginRequest(): number {
    const seq = ++this.setSeq;
    this.activeDiscoveryAbort?.abort();
    this.activeDiscoveryAbort = null;
    return seq;
  }

  private async discoverForSet(
    provider: string,
    seq: number,
    initial: GuardSnapshot,
    activation?: AbortSignal,
  ): Promise<DiscoveredModels> {
    const controller = new AbortController();
    this.activeDiscoveryAbort = controller;
    const lifetime = this.lifetimeSignal(activation);
    const onAbort = () => controller.abort();
    if (lifetime.aborted) controller.abort();
    else lifetime.addEventListener('abort', onAbort, { once: true });
    try {
      const discovered = await this.store.runtime.discoverModels(provider, controller.signal);
      if (this.isSuperseded(seq, initial, activation)) {
        throw new ExtensionRuntimeError('superseded', 'Runtime update was superseded');
      }
      if (this.store.runtime.catalogFingerprint(provider) !== discovered.fingerprint) {
        throw new ExtensionRuntimeError('unavailable', 'Provider configuration changed');
      }
      return discovered;
    } catch (error) {
      if (error instanceof ExtensionRuntimeError) throw error;
      if (this.isSuperseded(seq, initial, activation)) {
        throw new ExtensionRuntimeError('superseded', 'Runtime update was superseded');
      }
      throw new ExtensionRuntimeError('unavailable', errorMessage(error), { cause: error });
    } finally {
      lifetime.removeEventListener('abort', onAbort);
      if (this.activeDiscoveryAbort === controller) this.activeDiscoveryAbort = null;
    }
  }

  private runningSelectionMatches(effectiveProvider: string, effectiveModel: string) {
    const { store } = this;
    const session = store.activeSession.peek();
    if (!session || store.draftActive.peek() || store.activeProjection.peek()?.modelSwap) {
      return null;
    }
    const runningProvider = session.activeProvider || '';
    const runningProviderInfo = runningProvider
      ? store.runtime.providerFor(runningProvider)
      : undefined;
    const runningChatGPT = isChatGPTProvider(runningProviderInfo, runningProvider);
    const runningSelection = resolveRuntimeModel(
      session.activeModel || '',
      session.activeEffort || '',
      (id) => store.runtime.modelFor(runningProvider, id),
      runningChatGPT,
    );
    if (
      !runningProvider ||
      !runningSelection.model ||
      effectiveProvider !== runningProvider ||
      effectiveModel !== runningSelection.model
    ) {
      return null;
    }
    return { session, runningProvider, runningProviderInfo, runningSelection };
  }

  private async set(
    partial: RuntimeSelectionPatch,
    activation?: AbortSignal,
  ): Promise<RuntimeSnapshot> {
    const patch = parsePatch(partial);
    const current = untracked(() => this.store.effectiveRuntime());
    if (
      patch.provider !== undefined &&
      patch.model === undefined &&
      patch.provider !== current.providerID
    ) {
      throw new TypeError('Changing provider requires an explicit model');
    }
    if (this.store.services.isDisposed || activation?.aborted) {
      throw new ExtensionRuntimeError('superseded', 'Extension is no longer active');
    }
    if (this.store.sendPending.peek() || this.store.sessionCreating.peek()) {
      throw new ExtensionRuntimeError('locked', 'Runtime is locked while a message is being sent');
    }
    if (this.store.runActive.peek()) {
      return this.setDuringActiveRun(
        patch,
        current.providerID,
        current.selection.model,
        activation,
      );
    }
    return this.setWhenIdle(patch, current, activation);
  }

  private async setDuringActiveRun(
    patch: RuntimeSelectionPatch,
    effectiveProvider: string,
    effectiveModel: string,
    activation?: AbortSignal,
  ): Promise<RuntimeSnapshot> {
    if (
      patch.provider !== undefined ||
      patch.model !== undefined ||
      patch.speed !== undefined ||
      patch.effort === undefined
    ) {
      throw new ExtensionRuntimeError(
        'locked',
        'Only reasoning effort can be changed while a response is running',
      );
    }
    if (this.activeEffortPostInFlight) {
      throw new ExtensionRuntimeError(
        'locked',
        'An active-run effort update is already in progress',
      );
    }
    const matched = this.runningSelectionMatches(effectiveProvider, effectiveModel);
    if (!matched) {
      throw new ExtensionRuntimeError(
        'locked',
        'Reasoning effort can only be changed while the selected runtime matches the active run',
      );
    }
    if (this.store.networkState.peek() === 'offline') {
      throw new ExtensionRuntimeError(
        'unavailable',
        'Cannot change reasoning effort while offline during an active run',
      );
    }

    const { store } = this;
    const { runtime } = store;
    const seq = this.beginRequest();
    const initial = this.captureGuard();
    const { session, runningProvider, runningProviderInfo, runningSelection } = matched;
    const initialFingerprint = runtime.catalogFingerprint(runningProvider);
    const fresh = runtime.hasFreshCatalog(runningProvider);

    let modelInfo: RuntimeOption | undefined = runningSelection.info;
    let discovered: DiscoveredModels | undefined;
    const refresh = async () => {
      discovered = await this.discoverForSet(runningProvider, seq, initial, activation);
      modelInfo = discovered.models.find((entry) => entry.id === runningSelection.model);
    };
    if (runningProviderInfo && !runtime.modelCatalogs.peek()[runningProvider] && !modelInfo) {
      await refresh();
    }
    if (!supportedEfforts(modelInfo).includes(patch.effort)) {
      if (!discovered && !fresh && runningProviderInfo) await refresh();
      if (!supportedEfforts(modelInfo).includes(patch.effort)) {
        throw new ExtensionRuntimeError(
          'unavailable',
          `Reasoning effort "${patch.effort}" is not supported for ${runningSelection.model}`,
        );
      }
    }

    this.assertActiveRunStillCurrent(seq, initial, effectiveProvider, effectiveModel, activation);
    if (this.activeEffortPostInFlight) {
      throw new ExtensionRuntimeError(
        'locked',
        'An active-run effort update is already in progress',
      );
    }
    if (store.networkState.peek() === 'offline') {
      throw new ExtensionRuntimeError(
        'unavailable',
        'Cannot change reasoning effort while offline during an active run',
      );
    }

    this.activeEffortPostInFlight = true;
    try {
      await store.endpoints.runtime(
        session.id,
        'effort',
        {
          model: runningSelection.model,
          provider: runningProvider,
          reasoning_effort: patch.effort,
        },
        { policy: 'mutation', retries: 0 },
      );
    } catch (error) {
      if (this.isSuperseded(seq, initial, activation) || this.activeRunChanged(initial)) {
        throw new ExtensionRuntimeError('superseded', 'Runtime update was superseded');
      }
      throw new ExtensionRuntimeError('unavailable', errorMessage(error), { cause: error });
    } finally {
      this.activeEffortPostInFlight = false;
    }

    this.assertActiveRunStillCurrent(seq, initial, effectiveProvider, effectiveModel, activation);
    const catalogToCommit =
      discovered && runtime.catalogFingerprint(runningProvider) === initialFingerprint
        ? discovered
        : undefined;
    // POST queues effort for the next turn only; session.activeEffort/confirmedEffort stay server-owned.
    runtime.commitSelection({
      effort: patch.effort,
      explicitAutoEffort:
        patch.effort === ''
          ? { sessionId: session.id, provider: runningProvider, model: runningSelection.model }
          : null,
      ...(catalogToCommit
        ? { catalog: catalogToCommit, activeCatalogProvider: runningProvider }
        : {}),
    });
    return this.current();
  }

  private activeRunChanged(initial: GuardSnapshot): boolean {
    const { store } = this;
    const responseId =
      store.activeProjection.peek()?.run.responseId ||
      store.activeSession.peek()?.activeResponseId ||
      '';
    return !store.runActive.peek() || responseId !== initial.activeResponseId;
  }

  private assertActiveRunStillCurrent(
    seq: number,
    initial: GuardSnapshot,
    effectiveProvider: string,
    effectiveModel: string,
    activation?: AbortSignal,
  ): void {
    const { store } = this;
    if (this.isSuperseded(seq, initial, activation) || this.activeRunChanged(initial)) {
      throw new ExtensionRuntimeError('superseded', 'Runtime update was superseded');
    }
    if (store.sendPending.peek() || store.sessionCreating.peek()) {
      throw new ExtensionRuntimeError('locked', 'Runtime is locked while a message is being sent');
    }
    if (!this.runningSelectionMatches(effectiveProvider, effectiveModel)) {
      throw new ExtensionRuntimeError('superseded', 'Active run runtime changed');
    }
  }

  private async setWhenIdle(
    patch: RuntimeSelectionPatch,
    current: ReturnType<AppStore['effectiveRuntime']>,
    activation?: AbortSignal,
  ): Promise<RuntimeSnapshot> {
    const { store } = this;
    const { runtime } = store;
    const seq = this.beginRequest();
    const initial = this.captureGuard();
    const targetProvider = patch.provider ?? current.providerID;
    const providerInfo = targetProvider
      ? store.providers.peek().find((entry) => entry.id === targetProvider)
      : undefined;
    if (!providerInfo) {
      throw new ExtensionRuntimeError(
        'unavailable',
        targetProvider ? `Provider "${targetProvider}" is unavailable` : 'No provider available',
      );
    }

    const initialFingerprint = runtime.catalogFingerprint(targetProvider);
    const targetModel = patch.model ?? current.selection.model;
    const selectsModel = patch.provider !== undefined || patch.model !== undefined;
    const fresh = runtime.hasFreshCatalog(targetProvider);
    // Revalidate an expired target before switching. A supported effort/speed
    // change on the current model must not wait for provider discovery.
    const switching =
      targetProvider !== current.providerID || targetModel !== current.selection.model;

    let catalog = runtime.modelCatalogs.peek()[targetProvider];
    let discovered: DiscoveredModels | undefined;
    let modelInfo: RuntimeOption | undefined;
    const refresh = async () => {
      discovered = await this.discoverForSet(targetProvider, seq, initial, activation);
      catalog = discovered.models;
      modelInfo = targetModel ? catalog.find((entry) => entry.id === targetModel) : undefined;
    };

    if (selectsModel) {
      if (!catalog || (switching && runtime.hasStaleCatalog(targetProvider))) {
        await refresh();
      } else if (targetModel) {
        modelInfo = catalog.find((entry) => entry.id === targetModel);
        if (!modelInfo) await refresh();
      }
      if (targetModel && !modelInfo) {
        throw new ExtensionRuntimeError(
          'unavailable',
          `Model "${targetModel}" is unavailable for provider "${targetProvider}"`,
        );
      }
    } else {
      modelInfo = targetModel ? runtime.modelFor(targetProvider, targetModel) : undefined;
      if (!catalog && targetModel && !modelInfo) await refresh();
    }

    const chatGPT = isChatGPTProvider(providerInfo, targetProvider);
    const suffixTier = selectsModel ? undefined : current.selection.suffixTier;
    const checkCapabilities = (
      info: RuntimeOption | undefined,
    ): { ok: true } | { ok: false; message: string; refreshable: boolean } => {
      if (patch.effort !== undefined && !supportedEfforts(info).includes(patch.effort)) {
        return {
          ok: false,
          message: `Reasoning effort "${patch.effort}" is not supported`,
          refreshable: true,
        };
      }
      if (patch.speed !== undefined) {
        const speedState = resolveRuntimeSpeed(
          { model: targetModel, effort: '', info, suffixTier },
          providerInfo,
          chatGPT,
          undefined,
        );
        if (speedState.fixedTier) {
          return { ok: false, message: 'Speed is fixed by the provider', refreshable: false };
        }
        if (patch.speed !== '' && !speedState.tiers.some((tier) => tier.id === patch.speed)) {
          return {
            ok: false,
            message: `Speed tier "${patch.speed}" is not available`,
            refreshable: true,
          };
        }
      }
      return { ok: true };
    };

    let capability = checkCapabilities(modelInfo);
    if (!capability.ok && capability.refreshable && !discovered && !fresh) {
      await refresh();
      if (selectsModel && targetModel && !modelInfo) {
        throw new ExtensionRuntimeError(
          'unavailable',
          `Model "${targetModel}" is unavailable for provider "${targetProvider}"`,
        );
      }
      capability = checkCapabilities(modelInfo);
    }
    if (!capability.ok) {
      throw new ExtensionRuntimeError('unavailable', capability.message);
    }

    if (this.isSuperseded(seq, initial, activation)) {
      throw new ExtensionRuntimeError('superseded', 'Runtime update was superseded');
    }
    if (store.sendPending.peek() || store.sessionCreating.peek() || store.runActive.peek()) {
      throw new ExtensionRuntimeError('locked', 'Runtime became locked before commit');
    }
    const latestProvider = store.providers.peek().find((entry) => entry.id === targetProvider);
    if (!latestProvider || runtime.catalogFingerprint(targetProvider) !== initialFingerprint) {
      throw new ExtensionRuntimeError('unavailable', 'Provider configuration changed');
    }

    const activeSessionId = !store.draftActive.peek() ? store.activeSession.peek()?.id || '' : '';
    const explicitAutoEffort =
      patch.effort === '' && activeSessionId
        ? { sessionId: activeSessionId, provider: targetProvider, model: targetModel }
        : patch.effort === undefined &&
            !switching &&
            initial.explicitAutoEffort?.sessionId === activeSessionId
          ? initial.explicitAutoEffort
          : null;

    runtime.commitSelection({
      ...(patch.provider !== undefined ? { provider: targetProvider } : {}),
      ...(patch.model !== undefined ? { model: targetModel } : {}),
      ...(patch.effort !== undefined ? { effort: patch.effort } : {}),
      explicitAutoEffort,
      ...(patch.speed !== undefined ? { speed: patch.speed } : {}),
      ...(discovered ? { catalog: discovered } : {}),
      ...(selectsModel || discovered ? { activeCatalogProvider: targetProvider } : {}),
    });
    return this.current();
  }
}
