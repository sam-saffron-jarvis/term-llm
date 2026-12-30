import { batch, effect, signal, untracked } from '@preact/signals';
import {
  isChatGPTProvider,
  resolveRuntimeModel,
  resolveRuntimeSpeed,
  sameRuntimeSnapshot,
  supportedEfforts,
  toRuntimeSnapshot,
  type RuntimeSnapshot,
} from '../domain/runtime';
import { errorMessage } from '../domain/text';
import type { AppStore } from './app-store';
import { reportExtensionError } from './extension-projects';
import type { DiscoveredModels } from './runtime-store';
import type { RuntimeOption } from './store-types';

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

interface ParsedPatch {
  hasProvider: boolean;
  hasModel: boolean;
  hasEffort: boolean;
  hasSpeed: boolean;
  provider?: string;
  model?: string;
  effort?: string;
  speed?: string;
}

interface GuardSnapshot {
  generation: number;
  activeSessionId: string;
  draftActive: boolean;
  draftId: string;
  selectedProvider: string;
  selectedModel: string;
  selectedEffort: string;
  preferredSpeedTier: string | undefined;
  runActive: boolean;
  activeResponseId: string;
}

function parsePatch(partial: unknown): ParsedPatch {
  if (!partial || typeof partial !== 'object' || Array.isArray(partial)) {
    throw new TypeError('Expected a runtime selection object');
  }
  const record = partial as Record<string, unknown>;
  for (const key of Object.keys(record)) {
    if (!ALLOWED_SET_KEYS.has(key)) throw new TypeError(`Unknown runtime field: ${key}`);
  }
  const hasProvider = record.provider !== undefined;
  const hasModel = record.model !== undefined;
  const hasEffort = record.effort !== undefined;
  const hasSpeed = record.speed !== undefined;
  if (!hasProvider && !hasModel && !hasEffort && !hasSpeed) {
    throw new TypeError('Expected at least one runtime field');
  }
  const readString = (name: string, value: unknown): string => {
    if (typeof value !== 'string') throw new TypeError(`Expected ${name} to be a string`);
    return value;
  };
  let provider: string | undefined;
  if (hasProvider) {
    provider = readString('provider', record.provider);
    if (!provider || provider !== provider.trim()) {
      throw new TypeError('Expected provider to be a non-empty string');
    }
  }
  let model: string | undefined;
  if (hasModel) {
    model = readString('model', record.model);
    if (!model || model !== model.trim()) {
      throw new TypeError('Expected model to be a non-empty string');
    }
  }
  const effort = hasEffort ? readString('effort', record.effort) : undefined;
  const speed = hasSpeed ? readString('speed', record.speed) : undefined;
  return { hasProvider, hasModel, hasEffort, hasSpeed, provider, model, effort, speed };
}

/** Per workspace: exposes public runtime state, atomic updates, and picker slot overrides. */
export class ExtensionRuntimeController {
  readonly pickerMounts = signal<RuntimePickerMount[]>([]);
  private nextPickerKey = 0;
  private setSeq = 0;
  private activeDiscoveryAbort: AbortController | null = null;

  constructor(private readonly store: AppStore) {
    store.serverEventCoordinator.signal.addEventListener(
      'abort',
      () => {
        this.activeDiscoveryAbort?.abort();
        this.activeDiscoveryAbort = null;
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
      preferredSpeedTier: store.runtime.preferredSpeedTier.peek(),
      runActive: store.runActive.peek(),
      activeResponseId:
        store.activeProjection.peek()?.run.responseId ||
        store.activeSession.peek()?.activeResponseId ||
        '',
    };
  }

  private isSuperseded(seq: number, initial: GuardSnapshot, activation?: AbortSignal): boolean {
    const { store } = this;
    if (seq !== this.setSeq || store.services.isDisposed || activation?.aborted) return true;
    if (
      store.selectionStore.generation !== initial.generation ||
      store.activeSessionId.peek() !== initial.activeSessionId ||
      store.draftActive.peek() !== initial.draftActive ||
      store.composer.runtimeDraftId() !== initial.draftId
    )
      return true;
    if (
      store.selectedProvider.peek() !== initial.selectedProvider ||
      store.selectedModel.peek() !== initial.selectedModel ||
      store.selectedEffort.peek() !== initial.selectedEffort ||
      store.runtime.preferredSpeedTier.peek() !== initial.preferredSpeedTier
    )
      return true;
    return false;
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
    const parsed = parsePatch(partial);
    const current = untracked(() => this.store.effectiveRuntime());
    if (parsed.hasProvider && !parsed.hasModel && parsed.provider !== current.providerID) {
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
        parsed,
        current.providerID,
        current.selection.model,
        activation,
      );
    }
    return this.setWhenIdle(parsed, current, activation);
  }

  private async setDuringActiveRun(
    parsed: ParsedPatch,
    effectiveProvider: string,
    effectiveModel: string,
    activation?: AbortSignal,
  ): Promise<RuntimeSnapshot> {
    if (parsed.hasProvider || parsed.hasModel || parsed.hasSpeed || !parsed.hasEffort) {
      throw new ExtensionRuntimeError(
        'locked',
        'Only reasoning effort can be changed while a response is running',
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

    let modelInfo: RuntimeOption | undefined = runningSelection.info;
    let discovered: DiscoveredModels | undefined;
    if (!runtime.modelCatalogs.peek()[runningProvider] && !modelInfo && runningProviderInfo) {
      discovered = await this.discoverForSet(runningProvider, seq, initial, activation);
      modelInfo = discovered.models.find((entry) => entry.id === runningSelection.model);
    }

    const efforts = supportedEfforts(modelInfo);
    if (!efforts.includes(parsed.effort!)) {
      throw new ExtensionRuntimeError(
        'unavailable',
        `Reasoning effort "${parsed.effort}" is not supported for ${runningSelection.model}`,
      );
    }

    this.assertActiveRunStillCurrent(seq, initial, effectiveProvider, effectiveModel, activation);
    if (store.networkState.peek() === 'offline') {
      throw new ExtensionRuntimeError(
        'unavailable',
        'Cannot change reasoning effort while offline during an active run',
      );
    }

    try {
      await store.endpoints.runtime(
        session.id,
        'effort',
        {
          model: runningSelection.model,
          provider: runningProvider,
          reasoning_effort: parsed.effort!,
        },
        { policy: 'mutation', retries: 0 },
      );
    } catch (error) {
      if (this.isSuperseded(seq, initial, activation) || this.activeRunChanged(initial)) {
        throw new ExtensionRuntimeError('superseded', 'Runtime update was superseded');
      }
      throw new ExtensionRuntimeError('unavailable', errorMessage(error), { cause: error });
    }

    this.assertActiveRunStillCurrent(seq, initial, effectiveProvider, effectiveModel, activation);
    const catalogToCommit =
      discovered && runtime.catalogFingerprint(runningProvider) === initialFingerprint
        ? discovered
        : undefined;
    batch(() => {
      runtime.commitSelection({
        effort: parsed.effort!,
        ...(catalogToCommit
          ? { catalog: catalogToCommit, activeCatalogProvider: runningProvider }
          : {}),
      });
      store.sessionStore.patch(session.id, {
        activeEffort: parsed.effort!,
        confirmedEffort: parsed.effort!,
      });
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
    parsed: ParsedPatch,
    current: ReturnType<AppStore['effectiveRuntime']>,
    activation?: AbortSignal,
  ): Promise<RuntimeSnapshot> {
    const { store } = this;
    const { runtime } = store;
    const seq = this.beginRequest();
    const initial = this.captureGuard();
    const targetProvider = parsed.hasProvider ? parsed.provider! : current.providerID;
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
    const targetModel = parsed.hasModel ? parsed.model! : current.selection.model;

    let catalog = runtime.modelCatalogs.peek()[targetProvider];
    let discovered: DiscoveredModels | undefined;
    let modelInfo: RuntimeOption | undefined;

    if (parsed.hasProvider || parsed.hasModel) {
      if (targetModel) {
        modelInfo = catalog?.find((entry) => entry.id === targetModel);
        if (!catalog || !modelInfo) {
          discovered = await this.discoverForSet(targetProvider, seq, initial, activation);
          catalog = discovered.models;
          modelInfo = catalog.find((entry) => entry.id === targetModel);
        }
        if (!modelInfo) {
          throw new ExtensionRuntimeError(
            'unavailable',
            `Model "${targetModel}" is unavailable for provider "${targetProvider}"`,
          );
        }
      } else if (!catalog) {
        discovered = await this.discoverForSet(targetProvider, seq, initial, activation);
      }
    } else {
      modelInfo = targetModel ? runtime.modelFor(targetProvider, targetModel) : undefined;
      if (!catalog && targetModel && !modelInfo) {
        discovered = await this.discoverForSet(targetProvider, seq, initial, activation);
        catalog = discovered.models;
        modelInfo = catalog.find((entry) => entry.id === targetModel);
      }
    }

    if (parsed.hasEffort) {
      const efforts = supportedEfforts(modelInfo);
      if (!efforts.includes(parsed.effort!)) {
        throw new ExtensionRuntimeError(
          'unavailable',
          `Reasoning effort "${parsed.effort}" is not supported`,
        );
      }
    }

    if (parsed.hasSpeed) {
      const chatGPT = isChatGPTProvider(providerInfo, targetProvider);
      const speedState = resolveRuntimeSpeed(
        {
          model: targetModel,
          effort: '',
          info: modelInfo,
          suffixTier:
            !parsed.hasProvider && !parsed.hasModel ? current.selection.suffixTier : undefined,
        },
        providerInfo,
        chatGPT,
        undefined,
      );
      if (speedState.fixedTier) {
        throw new ExtensionRuntimeError('unavailable', 'Speed is fixed by the provider');
      }
      if (parsed.speed !== '' && !speedState.tiers.some((tier) => tier.id === parsed.speed)) {
        throw new ExtensionRuntimeError(
          'unavailable',
          `Speed tier "${parsed.speed}" is not available`,
        );
      }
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

    runtime.commitSelection({
      ...(parsed.hasProvider ? { provider: targetProvider } : {}),
      ...(parsed.hasModel ? { model: targetModel } : {}),
      ...(parsed.hasEffort ? { effort: parsed.effort } : {}),
      ...(parsed.hasSpeed ? { speed: parsed.speed } : {}),
      ...(discovered ? { catalog: discovered } : {}),
      ...(parsed.hasProvider || parsed.hasModel || discovered
        ? { activeCatalogProvider: targetProvider }
        : {}),
    });
    return this.current();
  }
}
