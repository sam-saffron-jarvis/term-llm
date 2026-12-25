import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { voiceCapability } from './voice';
import { VoiceOperation, selectVoiceMIME, voiceFilename } from './voice-operation';

class FakeRecorder extends EventTarget {
  static supported: string[] = [];
  static instances: FakeRecorder[] = [];
  static isTypeSupported(type: string) {
    return this.supported.includes(type);
  }
  state: RecordingState = 'inactive';
  mimeType: string;
  constructor(
    readonly stream: MediaStream,
    options?: MediaRecorderOptions,
  ) {
    super();
    this.mimeType = options?.mimeType || 'audio/webm';
    FakeRecorder.instances.push(this);
  }
  start() {
    this.state = 'recording';
  }
  requestData() {
    const event = new Event('dataavailable') as BlobEvent;
    Object.defineProperty(event, 'data', { value: new Blob(['voice'], { type: this.mimeType }) });
    this.dispatchEvent(event);
  }
  stop() {
    this.state = 'inactive';
    queueMicrotask(() => this.dispatchEvent(new Event('stop')));
  }
}

const track = () => {
  const target = new EventTarget() as MediaStreamTrack;
  Object.defineProperty(target, 'stop', { value: vi.fn() });
  return target;
};

const stream = (mediaTrack = track()) =>
  ({ getTracks: () => [mediaTrack] }) as unknown as MediaStream;

beforeEach(() => {
  FakeRecorder.instances = [];
  FakeRecorder.supported = ['audio/mp4;codecs=mp4a.40.2', 'audio/webm;codecs=opus'];
  Object.defineProperty(globalThis, 'isSecureContext', { configurable: true, value: true });
  Object.defineProperty(window, 'MediaRecorder', { configurable: true, value: FakeRecorder });
  Object.defineProperty(globalThis, 'MediaRecorder', { configurable: true, value: FakeRecorder });
});

afterEach(() => vi.restoreAllMocks());

describe('voice platform operation', () => {
  it('publishes recording and transcription clocks once per displayed second', async () => {
    vi.useFakeTimers();
    Object.defineProperty(navigator, 'mediaDevices', {
      configurable: true,
      value: { getUserMedia: vi.fn(async () => stream()) },
    });
    const operation = new VoiceOperation(() => new Promise(() => {}));
    const listener = vi.fn();
    operation.subscribe(listener);
    try {
      await operation.start('session-one', 0);
      listener.mockClear();
      await vi.advanceTimersByTimeAsync(999);
      expect(listener).not.toHaveBeenCalled();
      await vi.advanceTimersByTimeAsync(1);
      expect(listener).toHaveBeenCalledTimes(1);
      expect(operation.snapshot.durationMs).toBe(1_000);
      operation.stop();
      await vi.advanceTimersByTimeAsync(0);
      expect(operation.snapshot.phase).toBe('transcribing');
      listener.mockClear();
      await vi.advanceTimersByTimeAsync(999);
      expect(listener).not.toHaveBeenCalled();
      await vi.advanceTimersByTimeAsync(1);
      expect(listener).toHaveBeenCalledTimes(1);
      expect(operation.snapshot.elapsedMs).toBe(1_000);
    } finally {
      operation.dispose();
      vi.useRealTimers();
    }
  });

  it('reports capability prerequisites and negotiates Safari-compatible MP4 first', () => {
    Object.defineProperty(navigator, 'mediaDevices', {
      configurable: true,
      value: { getUserMedia: vi.fn() },
    });
    expect(voiceCapability()).toEqual({ supported: true, reason: '' });
    expect(selectVoiceMIME()).toBe('audio/mp4;codecs=mp4a.40.2');
    expect(voiceFilename('audio/mp4;codecs=mp4a.40.2')).toBe('recording.mp4');
    expect(voiceFilename('audio/x-m4a')).toBe('recording.m4a');
    expect(voiceFilename('audio/webm;codecs=opus')).toBe('recording.webm');
    expect(voiceFilename('audio/ogg')).toBe('recording.ogg');
  });

  it('invalidates pending permission and stops a stream that arrives after cancellation', async () => {
    let resolvePermission!: (value: MediaStream) => void;
    const permission = new Promise<MediaStream>((resolve) => {
      resolvePermission = resolve;
    });
    Object.defineProperty(navigator, 'mediaDevices', {
      configurable: true,
      value: { getUserMedia: vi.fn(() => permission) },
    });
    const upload = vi.fn();
    const operation = new VoiceOperation(upload);
    const start = operation.start('draft:one', 0);
    expect(operation.snapshot.phase).toBe('requesting-permission');
    operation.cancel();
    const mediaTrack = track();
    resolvePermission(stream(mediaTrack));
    await start;
    expect(mediaTrack.stop).toHaveBeenCalledOnce();
    expect(operation.snapshot.phase).toBe('cancelled');
    expect(upload).not.toHaveBeenCalled();
  });

  it('uploads a MIME-correct retained blob and completes with a non-empty transcript', async () => {
    Object.defineProperty(navigator, 'mediaDevices', {
      configurable: true,
      value: { getUserMedia: vi.fn(async () => stream()) },
    });
    let uploadedName = '';
    const upload = vi.fn(
      async (form: FormData, controls: { onProgress?: (n: number, t: number) => void }) => {
        const file = form.get('file') as File;
        uploadedName = file.name;
        controls.onProgress?.(file.size, file.size);
        return { text: 'hello from voice' };
      },
    );
    const operation = new VoiceOperation(upload);
    await operation.start('session-one', 3);
    expect(operation.snapshot.phase).toBe('recording');
    operation.stop();
    await vi.waitFor(() => expect(operation.snapshot.phase).toBe('complete'));
    expect(uploadedName).toBe('recording.mp4');
    expect(operation.snapshot.transcript).toBe('hello from voice');
    expect(operation.snapshot.handoverAudio?.blob.size).toBeGreaterThan(0);
    const consumed = operation.consumeHandoverAudio(operation.snapshot.generation);
    expect(consumed?.blob.size).toBeGreaterThan(0);
    expect(operation.snapshot.handoverAudio).toBeUndefined();
    expect(operation.consumeHandoverAudio(operation.snapshot.generation)).toBeUndefined();
    operation.dispose();
  });

  it('uploads recordings regardless of suspended/quiet mics, lets server decide silence, and preserves blob on retry', async () => {
    Object.defineProperty(navigator, 'mediaDevices', {
      configurable: true,
      value: { getUserMedia: vi.fn(async () => stream()) },
    });
    let attempt = 0;
    const upload = vi.fn(async () => {
      attempt += 1;
      if (attempt === 1) return { text: '' }; // Server silence / empty transcript
      if (attempt === 2) throw new Error('Network unavailable');
      return { text: 'quiet speaker succeeded' };
    });
    const operation = new VoiceOperation(upload);
    const snapshots: Array<ReturnType<typeof operation.consumeHandoverAudio>> = [];
    operation.subscribe((snap) => snapshots.push(snap.handoverAudio));

    await operation.start('session-one', 1);
    operation.stop();
    await vi.waitFor(() => expect(operation.snapshot.phase).toBe('failed'));
    expect(upload).toHaveBeenCalledTimes(1);
    expect(operation.snapshot.transcript).toBeUndefined();
    expect(operation.snapshot.retainedBlob).toBe(true);
    expect(operation.snapshot.retryable).toBe(true);

    // Retry re-uploads the retained blob; transient failure still preserves it.
    operation.retry();
    await vi.waitFor(() => expect(upload).toHaveBeenCalledTimes(2));
    await vi.waitFor(() => expect(operation.snapshot.phase).toBe('failed'));
    expect(operation.snapshot.retainedBlob).toBe(true);
    expect(operation.snapshot.retryable).toBe(true);

    // Second retry succeeds with the exact retained blob and exposes handoverAudio.
    operation.retry();
    await vi.waitFor(() => expect(operation.snapshot.phase).toBe('complete'));
    expect(upload).toHaveBeenCalledTimes(3);
    expect(operation.snapshot.transcript).toBe('quiet speaker succeeded');
    expect(operation.snapshot.handoverAudio?.blob.size).toBeGreaterThan(0);

    // Wrong generation does not consume; matching generation consumes and notifies listeners.
    expect(operation.consumeHandoverAudio(operation.snapshot.generation - 1)).toBeUndefined();
    const clip = operation.consumeHandoverAudio(operation.snapshot.generation);
    expect(clip?.blob.size).toBeGreaterThan(0);
    expect(operation.snapshot.handoverAudio).toBeUndefined();
    expect(snapshots.at(-1)).toBeUndefined();
    operation.dispose();
  });
});
