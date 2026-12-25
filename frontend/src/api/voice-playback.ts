import type { APIClient } from './client';
import { VOICE_PLAYBACK_ID } from '../domain/voice-input';

/** Local authenticated WAV URL for a stored voice receipt on the active session. */
export function voicePlaybackURL(
  api: Pick<APIClient, 'url'>,
  sessionId: string,
  playbackId: string,
): string {
  if (!sessionId || !VOICE_PLAYBACK_ID.test(playbackId)) return '';
  return api.url(`/v1/sessions/${encodeURIComponent(sessionId)}/voice/${playbackId}`);
}
