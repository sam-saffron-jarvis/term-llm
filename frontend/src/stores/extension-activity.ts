import { effect, untracked } from '@preact/signals';
import { rushActive } from '../domain/steering';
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

/**
 * Reports the open chat's phase now and on every change, as frozen snapshots.
 * This is what the page shows, not a history: a result is reported once, and
 * only for a response this page watched working.
 */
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

  const { runEngine, liveStore } = store;
  const locallyStopped = (id?: string) => runEngine.locallyStoppedResponses.has(id || '');
  let active = true;
  let observedRunId = '';
  let latest: ExtensionActivity;
  let last: ExtensionActivity | undefined;

  const publish = () => {
    if (!active || (latest.sessionId === last?.sessionId && latest.phase === last.phase)) return;
    last = latest;
    untracked(() => {
      try {
        callback(latest);
      } catch (error) {
        reportExtensionError(extensionId, error);
      }
    });
  };

  const unsubscribe = effect(() => {
    const sessionId = store.activeSessionId.value;
    const session = store.activeSession.value;
    const run = store.activeProjection.value?.run;
    const runId = run?.responseId || '';
    const status = run?.status;
    const ended = status === 'completed' || status === 'cancelled' || status === 'failed';
    const network = store.networkState.value;
    const stop = runEngine.stops.value[sessionId];
    // Until the send is accepted there is nothing to stop, so work continues.
    const stopping = Boolean(stop && stop.phase !== 'waiting') || locallyStopped(runId);
    const stopped = stopping || status === 'cancelled';

    // Forget a stopped run, so one that finished before Stop arrived is not a
    // success. If the server refuses the stop, the live run is observed again.
    if (stopped || sessionId !== last?.sessionId) observedRunId = '';
    if (runId && !ended && !stopped) observedRunId = runId;

    const offline =
      network === 'offline' ||
      network === 'retrying' ||
      store.workspaceNotice.value === 'offline' ||
      store.runLivenessUnknown.value;
    // Only the current response can be waiting. Prompts and the server's flag
    // for an earlier one can linger here until the next status read.
    const waiting =
      !stopped &&
      !ended &&
      ((session?.interactionRequired &&
        (!runId || session.interactionResponseId === runId) &&
        !locallyStopped(session.interactionResponseId)) ||
        Object.values(store.interactions.value).some(
          (entry) => runId && entry.responseId === runId && PENDING.has(entry.state),
        ));
    // A response that ended on page tools continues once they have run. It is
    // never a result, even if this page gives up on them.
    const handoff = status === 'completed' && Boolean(run?.pendingToolCalls?.length);
    const working =
      (!stopping && (store.runActive.value || rushActive(store.activeRush.value))) ||
      store.sendPending.value ||
      (liveStore.sessionId.value === sessionId && liveStore.working.value) ||
      (handoff && !stopped && runEngine.clientTools.offers(runId));

    let phase: ExtensionActivityPhase = 'idle';
    if (offline) phase = 'offline';
    else if (waiting) phase = 'waiting';
    else if (runEngine.compacting.value) phase = 'compacting';
    else if (working) phase = 'working';
    else if (runId === observedRunId && !handoff && (status === 'completed' || status === 'failed'))
      phase = status;

    // Whatever follows a reported result, do not announce that result again.
    if (last && last.phase === status && phase !== status) observedRunId = '';
    latest = Object.freeze({ sessionId, phase });
    // One step can update several stores in turn: a new chat getting its saved
    // ID, page-tool results starting the next response, steering replacing an
    // interrupted run. Let the step finish before reporting that work stopped.
    if (phase === 'idle' && sessionId === last?.sessionId) queueMicrotask(publish);
    else publish();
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
