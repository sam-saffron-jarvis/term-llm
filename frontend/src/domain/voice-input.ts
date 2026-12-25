import type { CoreVoiceInput } from '../api/generated/types';

export const VOICE_PLAYBACK_ID = /^[0-9a-f]{64}$/;

// Use the same bounded, server-authored attachment receipt on SSE, recovery
// and reload. Never infer it from an upload succeeding or a transcript prefix.
export function voiceInputFrom(raw: unknown): CoreVoiceInput | undefined {
  if (!raw || typeof raw !== 'object') return;
  const { source, duration_ms, reason, playback_id } = raw as Record<string, unknown>;
  if (source !== 'live' && source !== 'dictation') return;
  if (
    typeof duration_ms === 'number' &&
    Number.isSafeInteger(duration_ms) &&
    duration_ms > 0 &&
    duration_ms <= 180000
  )
    return typeof playback_id === 'string' && VOICE_PLAYBACK_ID.test(playback_id)
      ? { source, duration_ms, playback_id }
      : { source, duration_ms };
  return {
    source,
    reason: typeof reason === 'string' && Object.hasOwn(reasons, reason) ? reason : undefined,
  };
}
const reasons: Record<string, string> = {
  edited: 'Edited',
  multiple: 'Multiple clips',
  unsupported: 'Model has no audio',
  unavailable: 'No clip',
  timeout: 'Timed out',
  typed: 'Typed',
};

export function voiceInputLabel(input: CoreVoiceInput): string {
  const source = input.source === 'live' ? 'Live' : 'Dictation';
  if (input.duration_ms)
    return `${source} · Audio + text · ${(input.duration_ms / 1000).toFixed(1)}s`;
  const reason = input.reason && reasons[input.reason];
  return `${source} · Text only${reason ? ' · ' + reason : ''}`;
}
