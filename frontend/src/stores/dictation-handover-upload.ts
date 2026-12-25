import type { Endpoints } from '../api/endpoints';
import {
  VOICE_HANDOVER_UPLOAD_TIMEOUT_MS,
  supportsVoiceHandover,
  type VoiceHandoverClip,
  type DictationFields,
} from '../domain/voice-handover';
import type { RuntimeStore } from './runtime-store';

export async function uploadDictationHandoverClip(
  endpoints: Endpoints,
  runtime: RuntimeStore,
  scope: string,
  clientMessageId: string,
  purpose: 'response' | 'steer',
  provider: string | undefined,
  model: string | undefined,
  clip: VoiceHandoverClip,
  parentSignal?: AbortSignal,
): Promise<DictationFields> {
  const unavailable = { dictation_fallback: 'unavailable' } as const;
  if (parentSignal?.aborted || (purpose === 'steer' && (!provider || !model))) return unavailable;
  if (
    !supportsVoiceHandover({
      capability: runtime.voiceHandoverCapability,
      providers: runtime.providers.peek(),
      selectedProvider: runtime.selectedProvider.peek(),
      selectedModel: runtime.selectedModel.peek(),
      modelFor: (p, id) => runtime.modelFor(p, id),
      provider,
      model,
    })
  )
    return { dictation_fallback: 'unsupported' };
  if (typeof endpoints.voiceHandover !== 'function') return unavailable;
  const controller = new AbortController();
  const timer = window.setTimeout(() => controller.abort(), VOICE_HANDOVER_UPLOAD_TIMEOUT_MS);
  const onParentAbort = () => controller.abort();
  parentSignal?.addEventListener('abort', onParentAbort, { once: true });
  try {
    const result = await endpoints.voiceHandover(clip.blob, {
      scope,
      clientMessageId,
      purpose,
      mediaType: clip.mediaType,
      signal: controller.signal,
    });
    const id = typeof result?.handover_id === 'string' ? result.handover_id.trim() : '';
    return id ? { voice_handover_id: id } : unavailable;
  } catch {
    // Ephemeral audio handover is strictly best-effort; never fail or retry a send.
    return unavailable;
  } finally {
    window.clearTimeout(timer);
    parentSignal?.removeEventListener('abort', onParentAbort);
  }
}
