export const MIC_ENERGY_POLL_MS = 40;
export const MIC_SPEECH_RMS_THRESHOLD = 0.015;
export const MIC_MIN_ACTIVE_SPEECH_MS = 60;

export interface MicEnergyMonitor {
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

  return {
    start(stream, onSample) {
      if (typeof globalThis.AudioContext !== 'function') return;
      try {
        ctx = new AudioContext();
        source = ctx.createMediaStreamSource(stream);
        analyser = ctx.createAnalyser();
        analyser.fftSize = 512;
        source.connect(analyser);
        const samples = new Float32Array(analyser.fftSize);
        timer = window.setInterval(() => {
          if (!analyser) return;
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
      if (timer) window.clearInterval(timer);
      timer = 0;
      try {
        source?.disconnect();
      } catch {
        // Ignore teardown disconnects.
      }
      source = null;
      analyser = null;
      const closing = ctx;
      ctx = null;
      if (closing && closing.state !== 'closed') void closing.close().catch(() => undefined);
    },
  };
}
