import { defaultModel, defaultProvider, splitModelEffort, type ModelOption } from './runtime';

export const VOICE_HANDOVER_MAX_BYTES = 8 * 1024 * 1024;
export const VOICE_HANDOVER_MAX_DURATION_MS = 180_000;
export const VOICE_HANDOVER_UPLOAD_TIMEOUT_MS = 2_500;

/**
 * Ephemeral in-memory compressed speech clip captured from the local microphone.
 * Never persisted to localStorage, IndexedDB, or durable chat transcripts.
 */
export interface VoiceHandoverClip {
  blob: Blob;
  mediaType: string;
  durationMs: number;
}

export interface DictationHandoverState {
  ownerKey: string;
  transcript: string;
  clip: VoiceHandoverClip;
}

export interface VoiceHandoverEligibilityInput {
  capability: unknown;
  providers: ModelOption[];
  selectedProvider: string;
  selectedModel: string;
  modelFor: (provider: string, id: string) => ModelOption | undefined;
  provider?: string;
  model?: string;
}

/**
 * Reports whether a model from `/v1/models` is eligible for automatic native
 * audio handover as determined by the server's central allowlist + capabilities.
 */
export function modelSupportsVoiceHandover(model: ModelOption | undefined): boolean {
  return model?.voice_handover === true;
}

/**
 * Resolves server defaults, cached/fresh model catalogs, and server-advertised
 * eligible providers to decide whether the executing model accepts automatic
 * dictation handover audio.
 */
export function supportsVoiceHandover(input: VoiceHandoverEligibilityInput): boolean {
  const cap =
    input.capability && typeof input.capability === 'object'
      ? (input.capability as Record<string, unknown>)
      : undefined;
  if (cap?.enabled !== true) return false;

  const defaultCapProvider =
    typeof cap.default_provider === 'string' ? cap.default_provider.trim() : '';
  const defaultCapModel = typeof cap.default_model === 'string' ? cap.default_model.trim() : '';
  const rawProviders =
    cap.eligible_providers && typeof cap.eligible_providers === 'object'
      ? (cap.eligible_providers as Record<string, unknown>)
      : undefined;

  const resolvedDefaultProvider = defaultProvider(input.providers);
  const effectiveProvider = (
    input.provider ||
    input.selectedProvider ||
    resolvedDefaultProvider?.id ||
    defaultCapProvider
  ).trim();
  if (!effectiveProvider) return false;

  const providerEntry = input.providers.find((entry) => entry.id === effectiveProvider);
  const rawEligible = rawProviders?.[effectiveProvider];
  const eligibleRecord =
    rawEligible && typeof rawEligible === 'object'
      ? (rawEligible as Record<string, unknown>)
      : undefined;
  const eligibleDefaultModel =
    typeof eligibleRecord?.default_model === 'string' ? eligibleRecord.default_model.trim() : '';
  const effectiveModel = (
    input.model ||
    input.selectedModel ||
    defaultModel(providerEntry) ||
    eligibleDefaultModel ||
    (effectiveProvider === defaultCapProvider ? defaultCapModel : '')
  ).trim();
  if (!effectiveModel) return false;

  const modelInfo = input.modelFor(effectiveProvider, effectiveModel);
  if (modelSupportsVoiceHandover(modelInfo)) return true;
  if (
    Array.isArray(modelInfo?.input_modalities) &&
    modelInfo.input_modalities.length > 0 &&
    !modelInfo.input_modalities.includes('audio')
  )
    return false;

  const eligibleModels = Array.isArray(eligibleRecord?.models)
    ? eligibleRecord.models.map((item) => String(item || '').trim()).filter(Boolean)
    : [];
  if (!eligibleModels.length) return false;
  const withoutFast = effectiveModel.endsWith('-fast')
    ? effectiveModel.slice(0, -'-fast'.length)
    : effectiveModel;
  const baseModel = splitModelEffort(withoutFast).model;
  return (
    eligibleModels.includes(effectiveModel) ||
    eligibleModels.includes(withoutFast) ||
    eligibleModels.includes(baseModel)
  );
}

/**
 * Returns true only when the exact original dictated transcript span still
 * exists untouched in `currentText`. Additions outside the span are allowed;
 * any edit inside or partial/full deletion of the dictated text returns false
 * so deleted speech is never submitted.
 */
export function matchesDictationHandover(currentText: string, transcript: string): boolean {
  const current = currentText.trim();
  const dictated = transcript.trim();
  if (!current || !dictated) return false;
  return current.includes(dictated);
}
