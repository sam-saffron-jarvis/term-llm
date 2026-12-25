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
const MAX_SEGMENT_DURATION_MS = Math.min(120_000, VOICE_HANDOVER_MAX_DURATION_MS);
const MAX_SEGMENT_BYTES = Math.min(6 * 1024 * 1024, VOICE_HANDOVER_MAX_BYTES);
const RECENT_SPEECH_GUARD_MS = 500;
const FINALIZE_TIMEOUT_MS = 900;
const MAX_PINNED_DELEGATIONS = 8;

export type LiveHandoverEnergyMonitor = MicEnergyMonitor;

export interface LiveMicHandoverOptions {
  now?: () => number;
  selectMime?: () => string;
  createRecorder?: (stream: MediaStream, mimeType: string) => MediaRecorder;
  createEnergyMonitor?: () => LiveHandoverEnergyMonitor;
  idleRotateMs?: number;
  speechSilenceFinalizeMs?: number;
  staleUtteranceMs?: number;
  maxSegmentDurationMs?: number;
  maxSegmentBytes?: number;
}

interface CompletedUtterance extends VoiceHandoverClip {
  lastSpeechAt: number;
}

interface PinnedEntry {
  sessionId: string;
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
 * - Rotates silent idle segments so memory stays bounded and silent clips are
 *   never produced.
 * - Keeps an active speech segment open across natural thinking pauses so words
 *   are not lost, while pinning atomically on `live.delegation` queued and
 *   clearing stale/post-assistant/typed-input buffers so old commands never leak.
 */
export class LiveMicHandoverCapture {
  private readonly now: () => number;
  private readonly selectMime: () => string;
  private readonly createRecorder: (stream: MediaStream, mimeType: string) => MediaRecorder;
  private readonly energyMonitor: LiveHandoverEnergyMonitor;
  private readonly idleRotateMs: number;
  private readonly speechSilenceFinalizeMs: number;
  private readonly staleUtteranceMs: number;
  private readonly maxSegmentDurationMs: number;
  private readonly maxSegmentBytes: number;

  private stream: MediaStream | null = null;
  private mimeType = '';
  private recorder: MediaRecorder | null = null;
  private chunks: Blob[] = [];
  private segmentBytes = 0;
  private segmentStartedAt = 0;
  private speechDetected = false;
  private activeSpeechMs = 0;
  private lastSpeechAt = 0;
  private lastEnergyAt = 0;
  private completedUtterance: CompletedUtterance | null = null;
  private readonly pinned = new Map<string, PinnedEntry>();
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
    this.maxSegmentDurationMs = options.maxSegmentDurationMs ?? MAX_SEGMENT_DURATION_MS;
    this.maxSegmentBytes = options.maxSegmentBytes ?? MAX_SEGMENT_BYTES;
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
    if (this.stopped) return;
    const now = this.now();
    const dt = Math.max(0, Math.min(250, now - this.lastEnergyAt || MIC_ENERGY_POLL_MS));
    this.lastEnergyAt = now;
    if (rms >= MIC_SPEECH_RMS_THRESHOLD) {
      this.activeSpeechMs += dt;
      this.lastSpeechAt = now;
      if (this.activeSpeechMs >= MIC_MIN_ACTIVE_SPEECH_MS) {
        if (!this.speechDetected) {
          this.speechDetected = true;
          // New spoken utterance supersedes any earlier unpinned utterance.
          this.completedUtterance = null;
        }
      }
    }
  }

  /**
   * Pins the user's current or most recent non-stale utterance to `delegationId`
   * for `sessionId`, then immediately rotates to a fresh idle segment so the
   * next command starts clean.
   */
  pinForDelegation(delegationId: string, sessionId: string): void {
    if (this.stopped || !delegationId || !sessionId) return;
    if (this.pinned.has(delegationId)) return;

    const clipPromise = this.extractCurrentUtterance();
    this.pinned.set(delegationId, { sessionId, clip: clipPromise });
    while (this.pinned.size > MAX_PINNED_DELEGATIONS) {
      const oldest = this.pinned.keys().next().value;
      if (oldest) this.pinned.delete(oldest);
      else break;
    }
  }

  /**
   * Atomically consumes the pinned clip for `(delegationId, sessionId)`. If
   * `live.audio_handover_requested` arrived before `live.delegation` queued,
   * pins on demand once.
   */
  takePinned(delegationId: string, sessionId: string): Promise<VoiceHandoverClip | null> {
    if (this.stopped || !delegationId || !sessionId) return Promise.resolve(null);
    let entry = this.pinned.get(delegationId);
    if (!entry) {
      this.pinForDelegation(delegationId, sessionId);
      entry = this.pinned.get(delegationId);
    }
    this.pinned.delete(delegationId);
    if (!entry || entry.sessionId !== sessionId) return Promise.resolve(null);
    return entry.clip;
  }

  releaseDelegation(delegationId: string): void {
    if (!delegationId) return;
    this.pinned.delete(delegationId);
  }

  clearSession(sessionId: string): void {
    if (!sessionId) return;
    for (const [id, entry] of this.pinned.entries()) {
      if (entry.sessionId === sessionId) this.pinned.delete(id);
    }
  }

  /**
   * Discards any buffered or in-progress speech when the user sends typed text
   * during Live, so typed turns never inherit an earlier spoken clip.
   */
  clearForTypedInput(): void {
    this.completedUtterance = null;
    this.discardActiveSegment();
    if (!this.stopped && this.stream) this.startSegment();
  }

  /**
   * Drops completed chatty user audio after the assistant finishes speaking
   * without a delegation, unless the user just barged in.
   */
  noteAssistantTurnComplete(): void {
    if (this.stopped) return;
    const now = this.now();
    if (this.speechDetected && now - this.lastSpeechAt <= RECENT_SPEECH_GUARD_MS) return;
    this.completedUtterance = null;
    if (this.speechDetected) {
      this.discardActiveSegment();
      if (this.stream) this.startSegment();
    }
  }

  stop(): void {
    if (this.stopped) return;
    this.stopped = true;
    if (this.maintenanceTimer) window.clearInterval(this.maintenanceTimer);
    this.maintenanceTimer = 0;
    this.energyMonitor.stop();
    this.discardActiveSegment();
    this.completedUtterance = null;
    this.pinned.clear();
    this.stream = null;
  }

  private maintain(): void {
    if (this.stopped || !this.stream) return;
    const now = this.now();
    if (
      this.completedUtterance &&
      now - this.completedUtterance.lastSpeechAt > this.staleUtteranceMs
    )
      this.completedUtterance = null;

    if (!this.recorder || this.recorder.state !== 'recording') return;
    const elapsed = now - this.segmentStartedAt;

    if (!this.speechDetected) {
      if (elapsed >= this.idleRotateMs || this.segmentBytes >= this.maxSegmentBytes) {
        this.discardActiveSegment();
        this.startSegment();
      }
      return;
    }

    const silenceMs = now - this.lastSpeechAt;
    if (
      silenceMs >= this.speechSilenceFinalizeMs ||
      elapsed >= this.maxSegmentDurationMs ||
      this.segmentBytes >= this.maxSegmentBytes
    ) {
      const lastSpeechAt = this.lastSpeechAt;
      const finalizing = this.finalizeActiveSegment();
      this.startSegment();
      void finalizing.then((clip) => {
        if (!this.stopped && clip && !this.speechDetected) {
          this.completedUtterance = { ...clip, lastSpeechAt };
        }
      });
    }
  }

  private extractCurrentUtterance(): Promise<VoiceHandoverClip | null> {
    if (this.speechDetected && this.recorder) {
      const clip = this.finalizeActiveSegment();
      if (!this.stopped && this.stream) this.startSegment();
      return clip;
    }
    const completed = this.completedUtterance;
    this.completedUtterance = null;
    if (completed && this.now() - completed.lastSpeechAt <= this.staleUtteranceMs) {
      return Promise.resolve({
        blob: completed.blob,
        mediaType: completed.mediaType,
        durationMs: completed.durationMs,
      });
    }
    return Promise.resolve(null);
  }

  private startSegment(): void {
    if (this.stopped || !this.stream) return;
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
            const lastSpeechAt = this.lastSpeechAt;
            const finalizing = this.finalizeActiveSegment();
            this.startSegment();
            void finalizing.then((clip) => {
              if (!this.stopped && clip && !this.speechDetected) {
                this.completedUtterance = { ...clip, lastSpeechAt };
              }
            });
          } else {
            this.discardActiveSegment();
            this.startSegment();
          }
        }
      };
      recorder.start(TIMESLICE_MS);
    } catch {
      this.recorder = null;
    }
  }

  private finalizeActiveSegment(): Promise<VoiceHandoverClip | null> {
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

    if (!recorder || !hasSpeech) return Promise.resolve(null);

    return new Promise((resolve) => {
      let settled = false;
      const finish = () => {
        if (settled) return;
        settled = true;
        window.clearTimeout(timer);
        const type = recorder.mimeType || mimeType || chunks[0]?.type || 'audio/webm';
        const blob = new Blob(chunks, { type });
        const durationMs = Math.max(1, this.now() - startedAt);
        if (
          blob.size === 0 ||
          blob.size > VOICE_HANDOVER_MAX_BYTES ||
          durationMs > VOICE_HANDOVER_MAX_DURATION_MS
        ) {
          resolve(null);
          return;
        }
        resolve({ blob, mediaType: type, durationMs });
      };
      const timer = window.setTimeout(finish, FINALIZE_TIMEOUT_MS);
      recorder.ondataavailable = (event: BlobEvent) => {
        if (event.data && event.data.size > 0) chunks.push(event.data);
      };
      recorder.onstop = finish;
      recorder.onerror = () => {
        if (settled) return;
        settled = true;
        window.clearTimeout(timer);
        resolve(null);
      };
      try {
        if (recorder.state !== 'inactive') recorder.stop();
        else finish();
      } catch {
        finish();
      }
    });
  }

  private discardActiveSegment(): void {
    const recorder = this.recorder;
    this.recorder = null;
    this.chunks = [];
    this.segmentBytes = 0;
    this.speechDetected = false;
    this.activeSpeechMs = 0;
    this.lastSpeechAt = 0;
    if (!recorder) return;
    recorder.ondataavailable = null;
    recorder.onstop = null;
    recorder.onerror = null;
    try {
      if (recorder.state !== 'inactive') recorder.stop();
    } catch {
      // Ignore recorder teardown errors.
    }
  }
}
