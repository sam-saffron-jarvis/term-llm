import type { Endpoints } from '../api/endpoints';
import type { VoiceHandoverClip } from '../domain/voice-handover';

export interface LiveHandoverRequestData {
  delegation_id?: string;
  request_id?: string;
  session_id?: string;
  deadline_ms?: number;
}

export async function fulfillLiveAudioHandover(params: {
  endpoints: Endpoints;
  liveId: string;
  data: LiveHandoverRequestData;
  isCurrent: () => boolean;
  takeAudio: (delegationId: string, sessionId: string) => Promise<VoiceHandoverClip | null>;
  handledRequests: Set<string>;
  aborts: Set<AbortController>;
}): Promise<void> {
  const { endpoints, liveId, data, isCurrent, takeAudio, handledRequests, aborts } = params;
  const delegationId = String(data.delegation_id || '').trim();
  const requestId = String(data.request_id || '').trim();
  const sessionId = String(data.session_id || '').trim();
  if (!liveId || !delegationId || !requestId || !sessionId) return;
  if (handledRequests.has(requestId)) return;
  handledRequests.add(requestId);
  if (handledRequests.size > 64) {
    const oldest = handledRequests.values().next().value;
    if (oldest) handledRequests.delete(oldest);
  }
  if (!isCurrent() || typeof endpoints.liveDelegationAudio !== 'function') return;

  const controller = new AbortController();
  aborts.add(controller);
  const deadlineMs = Number(data.deadline_ms) || 0;
  const remainingMs =
    deadlineMs > 0 ? Math.min(1500, Math.max(100, deadlineMs - Date.now())) : 1500;
  let clipTimer = 0;
  const timer = window.setTimeout(() => controller.abort(), Math.min(5_000, remainingMs + 3500));
  try {
    const clip = await Promise.race([
      takeAudio(delegationId, sessionId),
      new Promise<null>((resolve) => {
        clipTimer = window.setTimeout(() => resolve(null), remainingMs);
      }),
    ]);
    if (!isCurrent() || controller.signal.aborted) return;
    const payload = clip ? { blob: clip.blob, mediaType: clip.mediaType } : null;
    await endpoints.liveDelegationAudio(
      liveId,
      delegationId,
      requestId,
      sessionId,
      payload,
      controller.signal,
    );
  } catch {
    // Best-effort handover: server falls back cleanly to text on failure or timeout.
  } finally {
    window.clearTimeout(timer);
    window.clearTimeout(clipTimer);
    aborts.delete(controller);
  }
}
