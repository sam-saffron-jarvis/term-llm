import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { LiveMicHandoverCapture } from './live-audio-handover';

class FakeMediaRecorder {
  state: 'inactive' | 'recording' | 'paused' = 'inactive';
  mimeType: string;
  ondataavailable: ((event: BlobEvent) => void) | null = null;
  onstop: (() => void) | null = null;
  onerror: (() => void) | null = null;
  emittedOnStop = true;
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
  const fakeStream = {} as MediaStream;

  beforeEach(() => {
    vi.useFakeTimers();
    now = 1_000;
    recorders = [];
    onEnergy = null;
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

  it('produces no clip for pure silence and rotates idle segments', async () => {
    const capture = createCapture({ idleRotateMs: 2_000 });
    capture.start(fakeStream);
    recorders[0].emitChunk('silent-chunk');
    feedSilence(2_500);
    vi.advanceTimersByTime(600);
    expect(recorders.length).toBeGreaterThanOrEqual(2);

    capture.pinForDelegation('del-silent', 'sess-1');
    const clip = await capture.takePinned('del-silent', 'sess-1');
    expect(clip).toBeNull();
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

  it('clears buffered speech on typed live input, assistant turn completion, and session switch', async () => {
    const capture = createCapture();
    capture.start(fakeStream);

    // Typed input during Live clears in-progress speech.
    feedSpeech(300);
    recorders[0].emitChunk('spoken-before-typing');
    capture.clearForTypedInput();
    capture.pinForDelegation('del-typed', 'sess-1');
    expect(await capture.takePinned('del-typed', 'sess-1')).toBeNull();

    // Completed chatty assistant reply clears prior chatty audio when user is not speaking.
    feedSpeech(300);
    recorders.at(-1)!.emitChunk('how-are-you');
    feedSilence(700);
    capture.noteAssistantTurnComplete();
    capture.pinForDelegation('del-after-chat', 'sess-1');
    expect(await capture.takePinned('del-after-chat', 'sess-1')).toBeNull();

    // Session switch drops pins belonging to the abandoned session.
    feedSpeech(300);
    recorders.at(-1)!.emitChunk('old-session-speech');
    capture.pinForDelegation('del-old-sess', 'sess-old');
    capture.clearSession('sess-old');
    expect(await capture.takePinned('del-old-sess', 'sess-old')).toBeNull();
    capture.stop();
  });
});
