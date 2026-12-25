import {
  VOICE_HANDOVER_MAX_BYTES,
  VOICE_HANDOVER_MAX_DURATION_MS,
  type VoiceHandoverClip,
} from '../domain/voice-handover';
import {
  MIC_ENERGY_POLL_MS,
  MIC_MIN_ACTIVE_SPEECH_MS,
  MIC_SPEECH_RMS_THRESHOLD,
  createMicEnergyMonitor,
  type MicEnergyMonitor,
} from './mic-energy';
import { selectVoiceMIME } from './voice-operation';

const TIMESLICE_MS = 250;
const IDLE_ROTATE_MS = 4_000;
const SPEECH_SILENCE_FINALIZE_MS = 8_000;
const STALE_UTTERANCE_MS = 20_000;
const ASSISTANT_SPEECH_GRACE_MS = 4_000;
const ASSISTANT_COMPLETE_GRACE_MS = 1_500;
const MAX_SEGMENT_DURATION_MS = Math.min(120_000, VOICE_HANDOVER_MAX_DURATION_MS);
const MAX_SEGMENT_BYTES = Math.min(6 * 1024 * 1024, VOICE_HANDOVER_MAX_BYTES);
const RECENT_SPEECH_GUARD_MS = 500;
const IDLE_ROTATE_ONSET_GUARD_MS = 500;
const FINALIZE_TIMEOUT_MS = 900;
const MAX_PINNED_DELEGATIONS = 8;
const MAX_CONSUMED_DELEGATIONS = 64;

export type LiveHandoverEnergyMonitor = MicEnergyMonitor;

export interface LiveMicHandoverOptions {
  now?: () => number;
  selectMime?: () => string;
  createRecorder?: (stream: MediaStream, mimeType: string) => MediaRecorder;
  createEnergyMonitor?: () => LiveHandoverEnergyMonitor;
  idleRotateMs?: number;
  speechSilenceFinalizeMs?: number;
  staleUtteranceMs?: number;
  assistantSpeechGraceMs?: number;
  assistantCompleteGraceMs?: number;
  maxSegmentDurationMs?: number;
  maxSegmentBytes?: number;
}

interface CompletedUtterance extends VoiceHandoverClip {
  lastSpeechAt: number;
  expiresAt: number;
}

interface PendingCompletedUtterance {
  epoch: number;
  lastSpeechAt: number;
  expiresAt: number;
  promise: Promise<VoiceHandoverClip | null>;
}

interface PinnedEntry {
  sessionId: string;
  sessionEpoch: number;
  revoked: boolean;
  clip: Promise<VoiceHandoverClip | null>;
}

/**
 * Reports whether this browser can record compressed local microphone segments
 * for live audio handover.
 */
export function liveAudioHandoverSupported(): boolean {
  if (typeof MediaRecorder === 'undefined') return false;
  if (
    typeof MediaRecorder.prototype.start !== 'function' ||
    typeof MediaRecorder.prototype.stop !== 'function'
  )
    return false;
  return Boolean(selectVoiceMIME()) || typeof MediaRecorder.isTypeSupported !== 'function';
}

/**
 * Captures compressed local-mic speech utterances during a Live call.
 *
 * - Local mic stream only; never reads remote playback and never stops tracks.
 * - Keeps at most one MediaRecorder active per stream and guards idle rotation
 *   against speech onset so opening syllables are not clipped.
 * - Keeps an active speech segment open across natural thinking pauses, seals
 *   utterances cleanly when assistant speech starts (protecting against cross-turn
 *   chatter leakage on delta-only providers while tolerating AckFiller/early
 *   delegations), and fences async stop/expiry/session switches with epochs so
 *   stale or cross-session audio can never be pinned.
 */
export class LiveMicHandoverCapture {
  private readonly now: () => number;
  private readonly selectMime: () => string;
  private readonly createRecorder: (stream: MediaStream, mimeType: string) => MediaRecorder;
  private readonly energyMonitor: LiveHandoverEnergyMonitor;
  private readonly idleRotateMs: number;
  private readonly speechSilenceFinalizeMs: number;
  private readonly staleUtteranceMs: number;
  private readonly assistantSpeechGraceMs: number;
  private readonly assistantCompleteGraceMs: number;
  private readonly maxSegmentDurationMs: number;
  private readonly maxSegmentBytes: number;

  private stream: MediaStream | null = null;
  private mimeType = '';
  private recorder: MediaRecorder | null = null;
  private stoppingRecorder: MediaRecorder | null = null;
  private stoppingTimer = 0;
  private cancelStoppingFinalize: (() => void) | null = null;
  private chunks: Blob[] = [];
  private segmentBytes = 0;
  private segmentStartedAt = 0;
  private speechDetected = false;
  private activeSpeechMs = 0;
  private lastSpeechAt = 0;
  private lastEnergyAt = 0;
  private captureEpoch = 0;
  private completedUtterance: CompletedUtterance | null = null;
  private pendingCompleted: PendingCompletedUtterance | null = null;
  private readonly pinned = new Map<string, PinnedEntry>();
  private readonly consumedDelegations = new Set<string>();
  private readonly sessionEpochs = new Map<string, number>();
  private maintenanceTimer = 0;
  private stopped = false;

  constructor(options: LiveMicHandoverOptions = {}) {
    this.now = options.now || (() => Date.now());
    this.selectMime = options.selectMime || selectVoiceMIME;
    this.createRecorder =
      options.createRecorder ||
      ((stream, mimeType) =>
        mimeType ? new MediaRecorder(stream, { mimeType }) : new MediaRecorder(stream));
    this.energyMonitor = (options.createEnergyMonitor || createMicEnergyMonitor)();
    this.idleRotateMs = options.idleRotateMs ?? IDLE_ROTATE_MS;
    this.speechSilenceFinalizeMs = options.speechSilenceFinalizeMs ?? SPEECH_SILENCE_FINALIZE_MS;
    this.staleUtteranceMs = options.staleUtteranceMs ?? STALE_UTTERANCE_MS;
    this.assistantSpeechGraceMs = options.assistantSpeechGraceMs ?? ASSISTANT_SPEECH_GRACE_MS;
    this.assistantCompleteGraceMs = options.assistantCompleteGraceMs ?? ASSISTANT_COMPLETE_GRACE_MS;
    this.maxSegmentDurationMs = options.maxSegmentDurationMs ?? MAX_SEGMENT_DURATION_MS;
    this.maxSegmentBytes = options.maxSegmentBytes ?? MAX_SEGMENT_BYTES;
  }

  /**
   * Optional pre-capture hook called inside the Live launch gesture so Safari/iOS
   * can unlock the energy monitor's AudioContext before getUserMedia resolves.
   */
  prepare(): void {
    if (this.stopped) return;
    this.energyMonitor.prepare?.();
  }

  start(stream: MediaStream): void {
    if (this.stopped) return;
    this.stream = stream;
    this.mimeType = this.selectMime();
    this.lastEnergyAt = this.now();
    this.energyMonitor.start(stream, (rms) => this.handleEnergySample(rms));
    this.startSegment();
    this.maintenanceTimer = window.setInterval(() => this.maintain(), 500);
  }

  /**
   * Feeds one RMS energy measurement (used internally by the analyser and
   * directly by deterministic unit tests).
   */
  handleEnergySample(rms: number): void {
    if (this.stopped || !this.recorder) return;
    const now = this.now();
    const dt = Math.max(0, Math.min(250, now - this.lastEnergyAt || MIC_ENERGY_POLL_MS));
    this.lastEnergyAt = now;
    if (rms >= MIC_SPEECH_RMS_THRESHOLD) {
      this.activeSpeechMs += dt;
      this.lastSpeechAt = now;
      if (this.activeSpeechMs >= MIC_MIN_ACTIVE_SPEECH_MS) {
        if (!this.speechDetected) {
          this.speechDetected = true;
          // New spoken utterance supersedes any earlier unpinned or finalizing utterance.
          this.clearUnpinnedUtterances();
        }
      }
    }
  }

  /**
   * Pins the user's current or most recent non-stale utterance to `delegationId`
   * for `sessionId`, then rotates to a fresh idle segment once the active
   * recorder finishes stopping so the next command starts clean.
   */
  pinForDelegation(delegationId: string, sessionId: string): void {
    if (this.stopped || !delegationId || !sessionId) return;
    if (this.pinned.has(delegationId) || this.consumedDelegations.has(delegationId)) return;

    const entry: PinnedEntry = {
      sessionId,
      sessionEpoch: this.sessionEpoch(sessionId),
      revoked: false,
      clip: Promise.resolve(null),
    };
    entry.clip = this.extractCurrentUtterance(entry);
    this.pinned.set(delegationId, entry);
    while (this.pinned.size > MAX_PINNED_DELEGATIONS) {
      const oldest = this.pinned.keys().next().value;
      if (oldest) {
        const evicted = this.pinned.get(oldest);
        if (evicted) evicted.revoked = true;
        this.pinned.delete(oldest);
      } else break;
    }
  }

  /**
   * Atomically consumes the pinned clip for `(delegationId, sessionId)`. If
   * `live.audio_handover_requested` arrived before `live.delegation` queued,
   * pins on demand once and records the delegation as consumed so a later
   * `queued` event cannot re-pin subsequent speech.
   */
  takePinned(delegationId: string, sessionId: string): Promise<VoiceHandoverClip | null> {
    if (this.stopped || !delegationId || !sessionId) return Promise.resolve(null);
    if (this.consumedDelegations.has(delegationId)) return Promise.resolve(null);
    let entry = this.pinned.get(delegationId);
    if (!entry) {
      this.pinForDelegation(delegationId, sessionId);
      entry = this.pinned.get(delegationId);
    }
    this.pinned.delete(delegationId);
    this.markConsumed(delegationId);
    if (
      !entry ||
      entry.revoked ||
      entry.sessionId !== sessionId ||
      this.sessionEpoch(sessionId) !== entry.sessionEpoch
    )
      return Promise.resolve(null);
    return entry.clip;
  }

  releaseDelegation(delegationId: string): void {
    if (!delegationId) return;
    const entry = this.pinned.get(delegationId);
    if (entry) entry.revoked = true;
    this.pinned.delete(delegationId);
    this.markConsumed(delegationId);
  }

  /**
   * Drops all pinned, finalizing, completed, and in-progress audio from a
   * session that the Live call is leaving so pre-switch speech can never leak
   * across sessions, even if an earlier MediaRecorder stop resolves later.
   */
  clearSession(sessionId: string): void {
    if (!sessionId) return;
    this.sessionEpochs.set(sessionId, this.sessionEpoch(sessionId) + 1);
    for (const [id, entry] of this.pinned.entries()) {
      if (entry.sessionId === sessionId) {
        entry.revoked = true;
        this.pinned.delete(id);
      }
    }
    this.clearUnpinnedUtterances();
    this.discardActiveSegment(true);
  }

  /**
   * Discards any buffered, finalizing, or in-progress speech when the user sends
   * typed text during Live, so typed turns never inherit an earlier spoken clip.
   */
  clearForTypedInput(): void {
    this.clearUnpinnedUtterances();
    this.discardActiveSegment(true);
  }

  /**
   * Seals the user's finished utterance when the assistant starts speaking
   * (interim or non-final transcript delta), isolating earlier chatter from
   * future user turns even on delta-only providers (e.g. OpenAI GPT-Live) that
   * never emit `final: true`, while keeping the just-spoken utterance available
   * briefly in case an AckFiller leads directly into a delegation.
   */
  noteAssistantSpeechStart(): void {
    if (this.stopped) return;
    const now = this.now();
    if (this.speechDetected && now - this.lastSpeechAt <= RECENT_SPEECH_GUARD_MS) return;
    const deadline = now + this.assistantSpeechGraceMs;
    if (this.speechDetected && this.recorder) {
      this.sealActiveSegment(this.assistantSpeechGraceMs);
      return;
    }
    this.tightenUnpinnedExpiry(deadline);
  }

  /**
   * Seals any finished user segment and tightens unpinned expiry to a short
   * AckFiller grace window when an assistant turn completes without an active
   * delegation, unless the user just barged in.
   */
  noteAssistantTurnComplete(): void {
    if (this.stopped) return;
    const now = this.now();
    if (this.speechDetected && now - this.lastSpeechAt <= RECENT_SPEECH_GUARD_MS) return;
    if (this.assistantCompleteGraceMs <= 0) {
      this.clearUnpinnedUtterances();
      if (this.speechDetected) this.discardActiveSegment(true);
      return;
    }
    const deadline = now + this.assistantCompleteGraceMs;
    if (this.speechDetected && this.recorder) {
      this.sealActiveSegment(this.assistantCompleteGraceMs);
      return;
    }
    this.tightenUnpinnedExpiry(deadline);
  }

  stop(): void {
    if (this.stopped) return;
    this.stopped = true;
    if (this.maintenanceTimer) window.clearInterval(this.maintenanceTimer);
    this.maintenanceTimer = 0;
    if (this.stoppingTimer) window.clearTimeout(this.stoppingTimer);
    this.stoppingTimer = 0;
    this.energyMonitor.stop();
    this.clearUnpinnedUtterances();
    for (const entry of this.pinned.values()) entry.revoked = true;
    this.pinned.clear();
    this.consumedDelegations.clear();
    this.sessionEpochs.clear();
    const cancelFinalize = this.cancelStoppingFinalize;
    this.cancelStoppingFinalize = null;
    cancelFinalize?.();
    this.detachRecorder(this.stoppingRecorder);
    this.stoppingRecorder = null;
    this.discardActiveSegment(false);
    this.stream = null;
  }

  private sessionEpoch(sessionId: string): number {
    return this.sessionEpochs.get(sessionId) || 0;
  }

  private markConsumed(delegationId: string): void {
    this.consumedDelegations.add(delegationId);
    while (this.consumedDelegations.size > MAX_CONSUMED_DELEGATIONS) {
      const oldest = this.consumedDelegations.values().next().value;
      if (oldest) this.consumedDelegations.delete(oldest);
      else break;
    }
  }

  private clearUnpinnedUtterances(): void {
    this.captureEpoch += 1;
    this.completedUtterance = null;
    this.pendingCompleted = null;
  }

  private isExpired(lastSpeechAt: number, expiresAt: number, now: number): boolean {
    return now > expiresAt || now - lastSpeechAt > this.staleUtteranceMs;
  }

  private tightenUnpinnedExpiry(deadline: number): void {
    const now = this.now();
    if (this.completedUtterance) {
      this.completedUtterance.expiresAt = Math.min(this.completedUtterance.expiresAt, deadline);
      if (
        this.isExpired(this.completedUtterance.lastSpeechAt, this.completedUtterance.expiresAt, now)
      )
        this.completedUtterance = null;
    }
    if (this.pendingCompleted) {
      this.pendingCompleted.expiresAt = Math.min(this.pendingCompleted.expiresAt, deadline);
      if (this.isExpired(this.pendingCompleted.lastSpeechAt, this.pendingCompleted.expiresAt, now))
        this.clearUnpinnedUtterances();
    }
  }

  private maintain(): void {
    if (this.stopped || !this.stream) return;
    const now = this.now();
    if (
      this.completedUtterance &&
      this.isExpired(this.completedUtterance.lastSpeechAt, this.completedUtterance.expiresAt, now)
    )
      this.completedUtterance = null;
    if (
      this.pendingCompleted &&
      this.isExpired(this.pendingCompleted.lastSpeechAt, this.pendingCompleted.expiresAt, now)
    )
      this.clearUnpinnedUtterances();

    if (!this.recorder || this.recorder.state !== 'recording') return;
    const elapsed = now - this.segmentStartedAt;

    if (!this.speechDetected) {
      const onsetActive =
        this.activeSpeechMs > 0 &&
        this.lastSpeechAt > 0 &&
        now - this.lastSpeechAt <= IDLE_ROTATE_ONSET_GUARD_MS;
      if (
        this.segmentBytes >= this.maxSegmentBytes ||
        (elapsed >= this.idleRotateMs && !onsetActive)
      ) {
        this.discardActiveSegment(true);
      }
      return;
    }

    const silenceMs = now - this.lastSpeechAt;
    if (
      silenceMs >= this.speechSilenceFinalizeMs ||
      elapsed >= this.maxSegmentDurationMs ||
      this.segmentBytes >= this.maxSegmentBytes
    ) {
      this.sealActiveSegment(this.staleUtteranceMs);
    }
  }

  private sealActiveSegment(maxAgeMs: number): void {
    const now = this.now();
    const lastSpeechAt = this.lastSpeechAt;
    const expiresAt = Math.min(lastSpeechAt + this.staleUtteranceMs, now + maxAgeMs);
    const epoch = ++this.captureEpoch;
    this.completedUtterance = null;
    const finalizing = this.finalizeActiveSegment(true);
    const pending: PendingCompletedUtterance = {
      epoch,
      lastSpeechAt,
      expiresAt,
      promise: finalizing,
    };
    this.pendingCompleted = pending;
    void finalizing.then((clip) => {
      if (this.stopped || this.pendingCompleted !== pending) return;
      this.pendingCompleted = null;
      const settledNow = this.now();
      if (
        !clip ||
        this.captureEpoch !== epoch ||
        this.speechDetected ||
        this.isExpired(lastSpeechAt, pending.expiresAt, settledNow)
      )
        return;
      this.completedUtterance = { ...clip, lastSpeechAt, expiresAt: pending.expiresAt };
    });
  }

  private guardPinnedClip(
    entry: PinnedEntry,
    clipPromise: Promise<VoiceHandoverClip | null>,
    lastSpeechAt: number,
    expiresAt: number,
  ): Promise<VoiceHandoverClip | null> {
    return clipPromise.then((clip) => {
      if (
        !clip ||
        this.stopped ||
        entry.revoked ||
        this.sessionEpoch(entry.sessionId) !== entry.sessionEpoch
      )
        return null;
      const settledNow = this.now();
      if (this.isExpired(lastSpeechAt, expiresAt, settledNow)) return null;
      return clip;
    });
  }

  private extractCurrentUtterance(entry: PinnedEntry): Promise<VoiceHandoverClip | null> {
    if (this.speechDetected && this.recorder) {
      const lastSpeechAt = this.lastSpeechAt;
      const expiresAt = lastSpeechAt + this.staleUtteranceMs;
      this.clearUnpinnedUtterances();
      const clip = this.finalizeActiveSegment(true);
      return this.guardPinnedClip(entry, clip, lastSpeechAt, expiresAt);
    }
    const pending = this.pendingCompleted;
    if (pending) {
      this.pendingCompleted = null;
      const now = this.now();
      if (
        pending.epoch === this.captureEpoch &&
        !this.isExpired(pending.lastSpeechAt, pending.expiresAt, now)
      ) {
        return this.guardPinnedClip(
          entry,
          pending.promise,
          pending.lastSpeechAt,
          pending.expiresAt,
        );
      }
    }
    const completed = this.completedUtterance;
    this.completedUtterance = null;
    if (completed && !this.isExpired(completed.lastSpeechAt, completed.expiresAt, this.now())) {
      return this.guardPinnedClip(
        entry,
        Promise.resolve({
          blob: completed.blob,
          mediaType: completed.mediaType,
          durationMs: completed.durationMs,
        }),
        completed.lastSpeechAt,
        completed.expiresAt,
      );
    }
    return Promise.resolve(null);
  }

  private startSegment(): void {
    if (this.stopped || !this.stream || this.recorder || this.stoppingRecorder) return;
    try {
      const recorder = this.createRecorder(this.stream, this.mimeType);
      this.recorder = recorder;
      this.chunks = [];
      this.segmentBytes = 0;
      this.segmentStartedAt = this.now();
      this.speechDetected = false;
      this.activeSpeechMs = 0;
      this.lastSpeechAt = 0;
      recorder.ondataavailable = (event: BlobEvent) => {
        if (this.recorder !== recorder || !event.data || event.data.size === 0) return;
        this.chunks.push(event.data);
        this.segmentBytes += event.data.size;
        if (this.segmentBytes > this.maxSegmentBytes) {
          if (this.speechDetected) {
            this.sealActiveSegment(this.staleUtteranceMs);
          } else {
            this.discardActiveSegment(true);
          }
        }
      };
      recorder.start(TIMESLICE_MS);
    } catch {
      this.recorder = null;
    }
  }

  private finalizeActiveSegment(restartAfterStop: boolean): Promise<VoiceHandoverClip | null> {
    const recorder = this.recorder;
    const chunks = this.chunks;
    const startedAt = this.segmentStartedAt;
    const mimeType = recorder?.mimeType || this.mimeType || 'audio/webm';
    const hasSpeech = this.speechDetected && this.activeSpeechMs >= MIC_MIN_ACTIVE_SPEECH_MS;
    this.recorder = null;
    this.chunks = [];
    this.segmentBytes = 0;
    this.speechDetected = false;
    this.activeSpeechMs = 0;
    this.lastSpeechAt = 0;

    if (!recorder || !hasSpeech) {
      this.stopRecorder(recorder, restartAfterStop);
      return Promise.resolve(null);
    }

    this.stoppingRecorder = recorder;
    return new Promise((resolve) => {
      let settled = false;
      const finish = (failed = false) => {
        if (settled) return;
        settled = true;
        window.clearTimeout(timer);
        if (this.cancelStoppingFinalize === cancel) this.cancelStoppingFinalize = null;
        this.detachRecorder(recorder);
        if (this.stoppingRecorder === recorder) this.stoppingRecorder = null;
        if (failed || this.stopped) {
          resolve(null);
        } else {
          const type = recorder.mimeType || mimeType || chunks[0]?.type || 'audio/webm';
          const blob = new Blob(chunks, { type });
          const durationMs = Math.max(1, this.now() - startedAt);
          if (
            blob.size === 0 ||
            blob.size > VOICE_HANDOVER_MAX_BYTES ||
            durationMs > VOICE_HANDOVER_MAX_DURATION_MS
          ) {
            resolve(null);
          } else {
            resolve({ blob, mediaType: type, durationMs });
          }
        }
        if (restartAfterStop) this.startSegment();
      };
      const cancel = () => finish(true);
      this.cancelStoppingFinalize = cancel;
      const timer = window.setTimeout(() => finish(false), FINALIZE_TIMEOUT_MS);
      recorder.ondataavailable = (event: BlobEvent) => {
        if (event.data && event.data.size > 0) chunks.push(event.data);
      };
      recorder.onstop = () => finish(false);
      recorder.onerror = () => finish(true);
      try {
        if (recorder.state !== 'inactive') recorder.stop();
        else finish(false);
      } catch {
        finish(false);
      }
    });
  }

  private discardActiveSegment(restartAfterStop: boolean): void {
    const recorder = this.recorder;
    this.recorder = null;
    this.chunks = [];
    this.segmentBytes = 0;
    this.speechDetected = false;
    this.activeSpeechMs = 0;
    this.lastSpeechAt = 0;
    this.stopRecorder(recorder, restartAfterStop);
  }

  private stopRecorder(recorder: MediaRecorder | null, restartAfterStop: boolean): void {
    if (!recorder || recorder.state === 'inactive') {
      this.detachRecorder(recorder);
      if (restartAfterStop) this.startSegment();
      return;
    }
    this.stoppingRecorder = recorder;
    recorder.ondataavailable = null;
    let doneCalled = false;
    const done = () => {
      if (doneCalled) return;
      doneCalled = true;
      if (this.stoppingTimer) {
        window.clearTimeout(this.stoppingTimer);
        this.stoppingTimer = 0;
      }
      this.detachRecorder(recorder);
      if (this.stoppingRecorder === recorder) this.stoppingRecorder = null;
      if (restartAfterStop) this.startSegment();
    };
    this.stoppingTimer = window.setTimeout(done, FINALIZE_TIMEOUT_MS);
    recorder.onstop = done;
    recorder.onerror = done;
    try {
      recorder.stop();
    } catch {
      done();
    }
  }

  private detachRecorder(recorder: MediaRecorder | null): void {
    if (!recorder) return;
    recorder.ondataavailable = null;
    recorder.onstop = null;
    recorder.onerror = null;
  }
}
