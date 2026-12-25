import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MIC_ENERGY_POLL_MS, MIC_SPEECH_RMS_THRESHOLD, createMicEnergyMonitor } from './mic-energy';

class FakeAnalyserNode {
  fftSize = 512;
  amplitude = 0;

  getFloatTimeDomainData(target: Float32Array): void {
    target.fill(this.amplitude);
  }
}

class FakeAudioContext {
  static instances: FakeAudioContext[] = [];
  state: AudioContextState = 'suspended';
  onstatechange: (() => void) | null = null;
  readonly analyser = new FakeAnalyserNode();
  readonly disconnect = vi.fn();
  readonly resume = vi.fn(async () => undefined);
  readonly close = vi.fn(async () => {
    this.state = 'closed';
  });

  constructor() {
    FakeAudioContext.instances.push(this);
  }

  createMediaStreamSource(_stream: MediaStream): MediaStreamAudioSourceNode {
    return {
      connect: vi.fn(),
      disconnect: this.disconnect,
    } as unknown as MediaStreamAudioSourceNode;
  }

  createAnalyser(): AnalyserNode {
    return this.analyser as unknown as AnalyserNode;
  }

  transitionTo(state: AudioContextState): void {
    this.state = state;
    this.onstatechange?.();
  }
}

describe('createMicEnergyMonitor', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    FakeAudioContext.instances = [];
    vi.stubGlobal('AudioContext', FakeAudioContext);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it('skips emitting fabricated silence while AudioContext is suspended and resumes on statechange', () => {
    const monitor = createMicEnergyMonitor();
    const samples: number[] = [];

    monitor.prepare?.();
    expect(FakeAudioContext.instances).toHaveLength(1);
    const ctx = FakeAudioContext.instances[0];
    expect(ctx.resume).toHaveBeenCalledTimes(1);

    monitor.start({} as MediaStream, (rms) => samples.push(rms));
    // Reuses the prepared context instead of leaking a second AudioContext.
    expect(FakeAudioContext.instances).toHaveLength(1);

    // While suspended, AnalyserNode reads zeros; monitor must NOT emit fake silence samples.
    ctx.analyser.amplitude = 0;
    vi.advanceTimersByTime(MIC_ENERGY_POLL_MS * 3);
    expect(samples).toEqual([]);
    expect(ctx.resume).toHaveBeenCalledTimes(2);

    // Once running, quiet speech (0.008 RMS) is measured above the server-aligned threshold.
    ctx.analyser.amplitude = 0.008;
    ctx.transitionTo('running');
    vi.advanceTimersByTime(MIC_ENERGY_POLL_MS);
    expect(samples).toHaveLength(1);
    expect(samples[0]).toBeCloseTo(0.008, 5);
    expect(samples[0]).toBeGreaterThanOrEqual(MIC_SPEECH_RMS_THRESHOLD);

    // If iOS/Safari suspends the context mid-call, resume is requested again and no zeros leak.
    const resumesBefore = ctx.resume.mock.calls.length;
    ctx.analyser.amplitude = 0;
    ctx.transitionTo('suspended');
    expect(ctx.resume.mock.calls.length).toBeGreaterThan(resumesBefore);
    vi.advanceTimersByTime(MIC_ENERGY_POLL_MS * 2);
    expect(samples).toHaveLength(1);

    monitor.stop();
    expect(ctx.onstatechange).toBeNull();
    expect(ctx.disconnect).toHaveBeenCalledOnce();
    expect(ctx.close).toHaveBeenCalledOnce();
  });
});
