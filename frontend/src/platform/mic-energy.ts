export const MIC_ENERGY_POLL_MS = 40;
// Aligned with server IsSilentWAV (minFrameRMS = 0.006, ~-44 dBFS) so quiet and
// low-gain microphones are not treated as silence while digital silence stays below.
export const MIC_SPEECH_RMS_THRESHOLD = 0.006;
export const MIC_MIN_ACTIVE_SPEECH_MS = 60;

export interface MicEnergyMonitor {
  /** Optional pre-capture hook to create and unlock AudioContext in a user gesture. */
  prepare?(): void;
  start(stream: MediaStream, onSample: (rms: number) => void): void;
  stop(): void;
}

/**
 * Lightweight local-microphone RMS energy monitor using an isolated
 * AudioContext + AnalyserNode. Never touches remote playback and never stops
 * the caller's MediaStream tracks.
 */
export function createMicEnergyMonitor(): MicEnergyMonitor {
  let ctx: AudioContext | null = null;
  let source: MediaStreamAudioSourceNode | null = null;
  let analyser: AnalyserNode | null = null;
  let timer = 0;

  const resumeContext = (context: AudioContext | null): void => {
    if (!context || context.state === 'running' || context.state === 'closed') return;
    if (typeof context.resume === 'function') void context.resume().catch(() => undefined);
  };

  const ensureContext = (): AudioContext | null => {
    if (typeof globalThis.AudioContext !== 'function') return null;
    if (ctx && ctx.state !== 'closed') {
      resumeContext(ctx);
      return ctx;
    }
    const context = new AudioContext();
    ctx = context;
    context.onstatechange = () => {
      if (ctx === context && context.state !== 'running' && context.state !== 'closed') {
        resumeContext(context);
      }
    };
    resumeContext(context);
    return context;
  };

  const clearGraph = (): void => {
    if (timer) window.clearInterval(timer);
    timer = 0;
    try {
      source?.disconnect();
    } catch {
      // Ignore teardown disconnects.
    }
    source = null;
    analyser = null;
  };

  return {
    prepare() {
      try {
        ensureContext();
      } catch {
        this.stop();
      }
    },
    start(stream, onSample) {
      if (typeof globalThis.AudioContext !== 'function') return;
      try {
        clearGraph();
        const context = ensureContext();
        if (!context) return;
        source = context.createMediaStreamSource(stream);
        analyser = context.createAnalyser();
        analyser.fftSize = 512;
        source.connect(analyser);
        const samples = new Float32Array(analyser.fftSize);
        timer = window.setInterval(() => {
          if (!analyser || !ctx) return;
          // Suspended/interrupted contexts return all zeros from AnalyserNode;
          // retry on state change, not every tick (resume can stay pending).
          if (ctx.state !== 'running') return;
          analyser.getFloatTimeDomainData(samples);
          let sumSq = 0;
          for (let i = 0; i < samples.length; i += 1) sumSq += samples[i] * samples[i];
          onSample(Math.sqrt(sumSq / samples.length));
        }, MIC_ENERGY_POLL_MS);
      } catch {
        // Fall back safely if the environment cannot open an analyser context.
        this.stop();
      }
    },
    stop() {
      clearGraph();
      const closing = ctx;
      ctx = null;
      if (closing) {
        closing.onstatechange = null;
        if (closing.state !== 'closed') void closing.close().catch(() => undefined);
      }
    },
  };
}
