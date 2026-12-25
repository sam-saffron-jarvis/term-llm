import type { LiveCallTools } from './live-call-tools';
import { decodeSSE } from '../api/client';
import type { Endpoints } from '../api/endpoints';
import { delay } from './live-delay';
import { fulfillLiveAudioHandover } from './live-handover-runner';
import type { LiveCallHandle, LiveEventData, LiveDelegation, LiveStore } from './live-store';

function abortError(error: unknown): boolean {
  return error instanceof DOMException
    ? error.name === 'AbortError'
    : (error as { name?: string } | null)?.name === 'AbortError';
}

// Loaded with the call, before recording begins. Keep the replay cursor,
// deduplication and pending microphone uploads scoped to this one connection.
export async function followLiveEvents(params: {
  endpoints: Endpoints;
  liveId: string;
  call: LiveCallHandle;
  signal: AbortSignal;
  store: Pick<LiveStore, 'phase' | 'sessionId' | 'lastError' | 'delegation'>;
  tools: LiveCallTools | null;
  current: () => boolean;
  onEvent: (event: string, data: LiveEventData) => void;
  onEnd: () => Promise<void>;
}): Promise<void> {
  const { endpoints, liveId, call, signal, store, tools, current, onEvent, onEnd } = params;
  const { lastError } = store;
  const active = new Map<string, LiveDelegation>();
  const handledRequests = new Set<string>();
  const aborts = new Set<AbortController>();
  const cancelUploads = () => {
    for (const controller of aborts) controller.abort();
  };
  signal.addEventListener('abort', cancelUploads, { once: true });
  let cursor = 0;
  try {
    let retry = 250;
    while (current() && !signal.aborted) {
      try {
        const response = await endpoints.liveEvents(liveId, cursor, signal);
        if (!current()) {
          await response.body?.cancel();
          return;
        }
        if (!response.ok || !response.body) {
          const body = await response.text();
          if (response.status === 404 || response.status === 410) {
            await onEnd();
            return;
          }
          throw new Error(body || `Live event stream returned ${response.status}`);
        }
        if (lastError.peek() === 'Live updates disconnected. Reconnecting…') lastError.value = '';
        retry = 250;
        for await (const message of decodeSSE(response.body, signal)) {
          if (!current()) return;
          const sequence = Math.max(0, Number(message.id) || 0);
          if (sequence && sequence <= cursor) continue;
          if (sequence) cursor = sequence;
          let data: LiveEventData;
          try {
            data = JSON.parse(message.data || '{}') as LiveEventData;
          } catch {
            continue;
          }
          if (message.event === 'live.ended') {
            await onEnd();
            return;
          }
          if (message.event === 'live.audio_handover_requested') {
            void fulfillLiveAudioHandover({
              endpoints,
              liveId,
              data,
              isCurrent: current,
              takeAudio: (id, session) =>
                call.takeDelegationAudio?.(id, session) ?? Promise.resolve(null),
              handledRequests,
              aborts,
            });
          } else if (message.event === 'live.tool_calls_cancelled') {
            tools?.cancelRound(String(data.request_id || ''));
          } else if (message.event === 'live.tool_calls_requested') {
            tools?.runRound(data);
          } else {
            // Adopt a restored binding before pinning any microphone segment.
            onEvent(message.event, data);
            if (message.event === 'live.delegation') updateDelegations(store, call, active, data);
          }
        }
      } catch (error) {
        if (!current() || signal.aborted || abortError(error)) return;
        lastError.value = 'Live updates disconnected. Reconnecting…';
      }
      if (!current() || signal.aborted) return;
      await delay(retry, signal);
      retry = Math.min(5_000, retry * 2);
    }
  } finally {
    signal.removeEventListener('abort', cancelUploads);
    cancelUploads();
  }
}

// Keep pending work and the corresponding microphone pins scoped to this call.
// Finishing a steering request must not hide its still-running parent.
function updateDelegations(
  store: Pick<LiveStore, 'phase' | 'sessionId' | 'lastError' | 'delegation'>,
  call: LiveCallHandle,
  active: Map<string, LiveDelegation>,
  data: LiveEventData,
) {
  const { delegation_id: delegationId, state, text } = data;
  if (!delegationId || !state) return;
  if (state === 'queued')
    call.pinDelegationAudio?.(delegationId, String(data.session_id || store.sessionId.peek()));
  if (state === 'queued' || state === 'running') {
    const entry = { delegationId, state, ...(text ? { text } : {}) };
    active.set(delegationId, entry);
    store.delegation.value = entry;
    store.phase.value = 'working';
    return;
  }
  call.releaseDelegationAudio?.(delegationId);
  active.delete(delegationId);
  // A refusal is guidance to the voice model, not an error for the panel.
  const failure = state === 'failed' ? text : undefined;
  if (failure) store.lastError.value = failure;
  const current = store.delegation.peek();
  if (current && current.delegationId !== delegationId) return;
  const remaining = [...active.values()].at(-1);
  store.delegation.value = remaining ?? {
    delegationId,
    state,
    ...(failure ? { text: failure } : {}),
  };
  store.phase.value = remaining ? 'working' : 'listening';
}
