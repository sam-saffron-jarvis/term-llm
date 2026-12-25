import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { LiveMicHandoverCapture } from './live-audio-handover';

class FakeMediaRecorder {
  state: 'inactive' | 'recording' | 'paused' = 'inactive';
  mimeType: string;
  ondataavailable: ((event: BlobEvent) => void) | null = null;
  onstop: (() => void) | null = null;
  onerror: (() => void) | null = null;
  emittedOnStop = true;
  manualStop = false;
  private readonly label: string;

  constructor(_stream: MediaStream, mimeType: string, label: string) {
    this.mimeType = mimeType || 'audio/webm;codecs=opus';
    this.label = label;
  }

  start(): void {
    this.state = 'recording';
  }

  emitChunk(text: string): void {
    if (this.state !== 'recording') return;
    this.ondataavailable?.({ data: new Blob([text], { type: this.mimeType }) } as BlobEvent);
  }

  stop(): void {
    if (this.state === 'inactive') return;
    this.state = 'inactive';
    if (!this.manualStop) this.completeStop();
  }

  completeStop(): void {
    if (this.emittedOnStop) {
      this.ondataavailable?.({
        data: new Blob([`tail:${this.label}`], { type: this.mimeType }),
      } as BlobEvent);
    }
    this.onstop?.();
  }
}

describe('LiveMicHandoverCapture', () => {
  let now = 1_000;
  let recorders: FakeMediaRecorder[] = [];
  let onEnergy: ((rms: number) => void) | null = null;
  let manualStop = false;
  const fakeStream = {} as MediaStream;

  beforeEach(() => {
    vi.useFakeTimers();
    now = 1_000;
    recorders = [];
    onEnergy = null;
    manualStop = false;
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  function createCapture(
    overrides: Partial<ConstructorParameters<typeof LiveMicHandoverCapture>[0]> = {},
  ) {
    let seq = 0;
    return new LiveMicHandoverCapture({
      now: () => now,
      selectMime: () => 'audio/webm;codecs=opus',
      createRecorder: (stream, mime) => {
        const rec = new FakeMediaRecorder(stream, mime, `seg-${++seq}`);
        rec.manualStop = manualStop;
        recorders.push(rec);
        return rec as unknown as MediaRecorder;
      },
      createEnergyMonitor: () => ({
        start: (_stream, cb) => {
          onEnergy = cb;
        },
        stop: () => {
          onEnergy = null;
        },
      }),
      ...overrides,
    });
  }

  function feedSpeech(durationMs: number, rms = 0.08): void {
    const steps = Math.max(1, Math.ceil(durationMs / 40));
    for (let i = 0; i < steps; i += 1) {
      now += 40;
      onEnergy?.(rms);
    }
  }

  function feedSilence(durationMs: number, rms = 0.001): void {
    const steps = Math.max(1, Math.ceil(durationMs / 40));
    for (let i = 0; i < steps; i += 1) {
      now += 40;
      onEnergy?.(rms);
    }
  }

  it('produces no clip for pure silence, detects quiet speech, and guards idle rotation at speech onset', async () => {
    const capture = createCapture({ idleRotateMs: 2_000 });
    capture.start(fakeStream);
    recorders[0].emitChunk('silent-chunk');
    feedSilence(2_500);
    vi.advanceTimersByTime(600);
    expect(recorders.length).toBeGreaterThanOrEqual(2);

    capture.pinForDelegation('del-silent', 'sess-1');
    const clip = await capture.takePinned('del-silent', 'sess-1');
    expect(clip).toBeNull();

    // Start speaking (40ms < 60ms threshold) right at the idleRotateMs boundary:
    // rotation must wait instead of clipping the opening syllable.
    const countBeforeOnset = recorders.length;
    const onsetRec = recorders.at(-1)!;
    feedSilence(1_960);
    now += 40;
    onEnergy?.(0.008); // quiet mic RMS above aligned threshold
    onsetRec.emitChunk('first-syllable-');
    vi.advanceTimersByTime(500);
    expect(recorders.length).toBe(countBeforeOnset);

    // Finish speech and verify the opening syllable stayed intact.
    now += 40;
    onEnergy?.(0.008);
    onsetRec.emitChunk('rest-of-word');
    capture.pinForDelegation('del-quiet', 'sess-1');
    const quietClip = await capture.takePinned('del-quiet', 'sess-1');
    expect(quietClip).not.toBeNull();
    expect(await quietClip!.blob.text()).toContain('first-syllable-rest-of-word');
    capture.stop();
  });

  it('keeps words across natural pauses and pins atomically without re-sending old commands', async () => {
    const capture = createCapture({ speechSilenceFinalizeMs: 8_000 });
    capture.start(fakeStream);

    feedSpeech(300);
    recorders[0].emitChunk('part-one-');
    // Natural 2.5s thinking pause mid-sentence must stay in the SAME segment.
    feedSilence(2_500);
    vi.advanceTimersByTime(500);
    expect(recorders.length).toBe(1);
    feedSpeech(300);
    recorders[0].emitChunk('part-two');

    capture.pinForDelegation('del-1', 'sess-1');
    const clip = await capture.takePinned('del-1', 'sess-1');
    expect(clip).not.toBeNull();
    expect(await clip!.blob.text()).toContain('part-one-part-two');

    // Subsequent delegation during silence must NOT re-send the previous command.
    feedSilence(500);
    capture.pinForDelegation('del-2', 'sess-1');
    expect(await capture.takePinned('del-2', 'sess-1')).toBeNull();
    capture.stop();
  });

  it('drops stale completed utterances beyond the staleness window', async () => {
    const capture = createCapture({ speechSilenceFinalizeMs: 2_000, staleUtteranceMs: 5_000 });
    capture.start(fakeStream);

    feedSpeech(300);
    recorders[0].emitChunk('old-command');
    feedSilence(2_500);
    vi.advanceTimersByTime(600);
    await Promise.resolve();

    // Advance past staleUtteranceMs before any delegation arrives.
    feedSilence(6_000);
    vi.advanceTimersByTime(600);
    capture.pinForDelegation('del-stale', 'sess-1');
    expect(await capture.takePinned('del-stale', 'sess-1')).toBeNull();
    capture.stop();
  });

  it('isolates prior chatter when assistant starts speaking (delta-only providers) while supporting AckFiller', async () => {
    const capture = createCapture({
      speechSilenceFinalizeMs: 8_000,
      assistantSpeechGraceMs: 4_000,
      assistantCompleteGraceMs: 1_500,
    });
    capture.start(fakeStream);

    // 1. Delta-only provider (e.g. OpenAI GPT-Live): private chatter followed by assistant delta,
    // then user speaks a real command 2s later -> private chatter must NOT bleed into the command.
    feedSpeech(300);
    recorders[0].emitChunk('private-hr-chat');
    feedSilence(700);
    capture.noteAssistantSpeechStart();
    await Promise.resolve();
    expect(recorders.length).toBe(2);

    feedSpeech(300);
    recorders[1].emitChunk('check-git-status');
    capture.pinForDelegation('del-work', 'sess-1');
    const workClip = await capture.takePinned('del-work', 'sess-1');
    expect(workClip).not.toBeNull();
    const workText = await workClip!.blob.text();
    expect(workText).toContain('check-git-status');
    expect(workText).not.toContain('private-hr-chat');

    // 2. AckFiller finishes just before delegation.created arrives -> still pins within grace window.
    feedSpeech(300);
    recorders.at(-1)!.emitChunk('refactor-auth');
    feedSilence(700);
    capture.noteAssistantSpeechStart();
    feedSilence(300);
    capture.noteAssistantTurnComplete();
    feedSilence(400); // 400ms <= 1500ms AckFiller grace window
    capture.pinForDelegation('del-ack', 'sess-1');
    const ackClip = await capture.takePinned('del-ack', 'sess-1');
    expect(ackClip).not.toBeNull();
    expect(await ackClip!.blob.text()).toContain('refactor-auth');

    // 3. Chatty assistant reply with NO delegation expires cleanly after the short grace window.
    feedSpeech(300);
    recorders.at(-1)!.emitChunk('how-are-you');
    feedSilence(700);
    capture.noteAssistantTurnComplete();
    feedSilence(1_600); // > 1500ms grace window
    vi.advanceTimersByTime(600);
    capture.pinForDelegation('del-after-chat', 'sess-1');
    expect(await capture.takePinned('del-after-chat', 'sess-1')).toBeNull();

    // 4. Delta-only chatty reply (never receives final:true) expires after assistantSpeechGraceMs.
    feedSpeech(300);
    recorders.at(-1)!.emitChunk('weekend-plans');
    feedSilence(700);
    capture.noteAssistantSpeechStart();
    // Repeated assistant deltas must NOT extend the original expiry deadline.
    feedSilence(2_500);
    capture.noteAssistantSpeechStart();
    feedSilence(2_000);
    vi.advanceTimersByTime(600);
    capture.pinForDelegation('del-delta-expired', 'sess-1');
    expect(await capture.takePinned('del-delta-expired', 'sess-1')).toBeNull();
    capture.stop();
  });

  it('prevents out-of-order early handover requests from double-pinning subsequent speech', async () => {
    const capture = createCapture();
    capture.start(fakeStream);

    feedSpeech(300);
    recorders[0].emitChunk('first-request');
    // live.audio_handover_requested arrives BEFORE live.delegation queued.
    const firstClip = await capture.takePinned('del-early', 'sess-1');
    expect(firstClip).not.toBeNull();
    expect(await firstClip!.blob.text()).toContain('first-request');

    // User immediately starts speaking a second request, then late queued event arrives for del-early.
    feedSpeech(300);
    recorders.at(-1)!.emitChunk('second-request');
    capture.pinForDelegation('del-early', 'sess-1');

    // Second request must still be intact for del-second.
    capture.pinForDelegation('del-second', 'sess-1');
    const secondClip = await capture.takePinned('del-second', 'sess-1');
    expect(secondClip).not.toBeNull();
    expect(await secondClip!.blob.text()).toContain('second-request');
    capture.stop();
  });

  it('fences async MediaRecorder stops against typed clear, session switch, expiry, and recorder overlap', async () => {
    manualStop = true;
    const capture = createCapture({
      assistantSpeechGraceMs: 3_000,
      assistantCompleteGraceMs: 1_000,
    });
    capture.start(fakeStream);

    // 1. Assistant starts speaking -> async recorder stop in flight; no overlapping recorder starts yet.
    feedSpeech(300);
    recorders[0].emitChunk('old-session-secret');
    feedSilence(700);
    capture.noteAssistantSpeechStart();
    expect(recorders).toHaveLength(1);

    // Session switches BEFORE recorders[0].completeStop() resolves.
    capture.clearSession('sess-old');
    recorders[0].completeStop();
    await Promise.resolve();
    // Next recorder starts cleanly only AFTER the previous one stopped.
    expect(recorders).toHaveLength(2);

    // The late-resolving clip from sess-old must NOT be resurrected into sess-new.
    capture.pinForDelegation('del-new-sess', 'sess-new');
    expect(await capture.takePinned('del-new-sess', 'sess-new')).toBeNull();

    // 2. Already-awaited takePinned resolves to null if clearSession runs before async recorder stop finishes.
    feedSpeech(300);
    recorders[1].emitChunk('in-flight-pinned');
    capture.pinForDelegation('del-inflight', 'sess-a');
    const pendingTake = capture.takePinned('del-inflight', 'sess-a');
    capture.clearSession('sess-a');
    recorders[1].completeStop();
    expect(await pendingTake).toBeNull();
    expect(recorders).toHaveLength(3);

    // 3. Async recorder stop that settles past expiry returns null rather than pinning expired audio.
    feedSpeech(300);
    recorders[2].emitChunk('expires-while-stopping');
    feedSilence(700);
    capture.noteAssistantTurnComplete();
    capture.pinForDelegation('del-expiring', 'sess-b');
    const expiringTake = capture.takePinned('del-expiring', 'sess-b');
    now += 1_500; // past assistantCompleteGraceMs (1_000ms) before stop resolves
    recorders[2].completeStop();
    expect(await expiringTake).toBeNull();

    // 4. Typed input during an async finalize invalidates the clip.
    feedSpeech(300);
    recorders[3].emitChunk('spoken-then-typed');
    feedSilence(700);
    capture.noteAssistantSpeechStart();
    capture.clearForTypedInput();
    recorders[3].completeStop();
    await Promise.resolve();
    capture.pinForDelegation('del-typed', 'sess-b');
    expect(await capture.takePinned('del-typed', 'sess-b')).toBeNull();

    capture.stop();
  });

  it('clears active and completed audio on session switch and typed input', async () => {
    const capture = createCapture();
    capture.start(fakeStream);

    // Typed input during Live clears in-progress speech.
    feedSpeech(300);
    recorders[0].emitChunk('spoken-before-typing');
    capture.clearForTypedInput();
    capture.pinForDelegation('del-typed', 'sess-1');
    expect(await capture.takePinned('del-typed', 'sess-1')).toBeNull();

    // Session switch drops both pinned AND unpinned in-progress audio from the abandoned session.
    feedSpeech(300);
    recorders.at(-1)!.emitChunk('old-session-speech');
    capture.clearSession('sess-old');
    capture.pinForDelegation('del-new-sess', 'sess-new');
    expect(await capture.takePinned('del-new-sess', 'sess-new')).toBeNull();
    capture.stop();
  });
});
