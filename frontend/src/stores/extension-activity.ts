import { effect, untracked } from '@preact/signals';
import type { AppStore } from './app-store';
import { reportExtensionError } from './extension-projects';

export type ExtensionActivityPhase =
  'idle' | 'working' | 'waiting' | 'compacting' | 'offline' | 'completed' | 'failed';

export interface ExtensionActivity {
  readonly sessionId: string;
  readonly phase: ExtensionActivityPhase;
}

export type ActivityListener = (activity: ExtensionActivity) => void;

const PENDING = new Set(['waiting', 'dismissed', 'submitting', 'failed']);

/** Watches current UI state for the active chat and emits immutable, deduped phases. */
export function subscribeExtensionActivity(
  store: AppStore,
  extensionId: string,
  callback: ActivityListener,
  activation?: AbortSignal,
): () => void {
  if (typeof callback !== 'function') throw new TypeError('Expected an activity listener');
  const lifetime = activation
    ? AbortSignal.any([activation, store.serverEventCoordinator.signal])
    : store.serverEventCoordinator.signal;
  if (lifetime.aborted) return () => {};

  let currentSessionId = '';
  let observedRunId = '';
  let stoppedRunId = '';
  let lastSessionId: string | null = null;
  let lastPhase: ExtensionActivityPhase | null = null;

  const unsubscribe = effect(() => {
    const { runEngine } = store;
    const sessionId = store.activeSessionId.value;
    const session = store.activeSession.value;
    const run = store.activeProjection.value?.run;
    const network = store.networkState.value;
    const offline =
      network === 'offline' ||
      network === 'retrying' ||
      store.workspaceNotice.value === 'offline' ||
      store.runLivenessUnknown.value;
    const compacting = runEngine.compacting.value;
    const runActive = store.runActive.value;
    const sendPending = store.sendPending.value;
    const stop = sessionId ? runEngine.stops.value[sessionId] : undefined;
    const interactions = store.interactions.value;
    const order = store.interactionOrder.value;
    const liveWorking = Boolean(
      sessionId && store.liveStore.sessionId.value === sessionId && store.liveStore.working.value,
    );

    if (lastSessionId === null || sessionId !== currentSessionId) {
      currentSessionId = sessionId;
      observedRunId = '';
      stoppedRunId = '';
    }

    const runId = run?.responseId || '';
    const status = run?.status;
    const terminal = status === 'completed' || status === 'cancelled' || status === 'failed';
    const isStopped = (id?: string) =>
      Boolean(id && (id === stoppedRunId || runEngine.isLocallyStopped(id)));
    const stopped = Boolean(
      (stop && stop.phase !== 'waiting') || status === 'cancelled' || isStopped(runId),
    );
    if (stopped && (runId || stop?.responseId)) stoppedRunId = runId || stop?.responseId || '';
    if (runId && !terminal && !stopped) observedRunId = runId;

    const waiting = Boolean(
      sessionId &&
      !stopped &&
      ((session?.interactionRequired && !terminal && !isStopped(session.interactionResponseId)) ||
        order.some((key) => {
          const entry = interactions[key];
          return Boolean(
            entry &&
            entry.sessionId === sessionId &&
            PENDING.has(entry.state) &&
            !isStopped(entry.responseId),
          );
        })),
    );
    const clientToolHandoff = Boolean(
      status === 'completed' &&
      run?.pendingToolCalls?.length &&
      runEngine.clientTools.offers(runId) &&
      !stopped,
    );
    const working = Boolean(
      (!stopped && runActive) || sendPending || liveWorking || clientToolHandoff,
    );
    if (compacting && !working) observedRunId = '';

    let phase: ExtensionActivityPhase = 'idle';
    if (offline) {
      if (lastSessionId === sessionId && (lastPhase === 'completed' || lastPhase === 'failed')) {
        observedRunId = '';
      }
      phase = 'offline';
    } else if (waiting) phase = 'waiting';
    else if (compacting) phase = 'compacting';
    else if (working) phase = 'working';
    else if (
      sessionId &&
      runId === observedRunId &&
      !stopped &&
      (status === 'completed' || status === 'failed')
    ) {
      phase = status;
    }

    if (sessionId === lastSessionId && phase === lastPhase) return;
    lastSessionId = sessionId;
    lastPhase = phase;
    const snapshot = Object.freeze({ sessionId, phase });
    untracked(() => {
      try {
        callback(snapshot);
      } catch (error) {
        reportExtensionError(extensionId, error);
      }
    });
  });

  let active = true;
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
