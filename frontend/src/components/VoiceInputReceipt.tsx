import '../styles/features/voice-input.css';
import { useLayoutEffect, useState } from 'preact/hooks';
import type { CoreVoiceInput } from '../api/generated/types';
import { voicePlaybackURL } from '../api/voice-playback';
import { useStore } from '../app/context';
import { voiceInputLabel } from '../domain/voice-input';
import { Icon } from './Icon';

type PlaybackStatus = 'idle' | 'playing' | 'error';

interface ActivePlayback {
  owner: symbol;
  audio: HTMLAudioElement;
  onStop: (next: 'idle' | 'error') => void;
}

let active: ActivePlayback | null = null;

function stopActive(onlyOwner?: symbol, next: 'idle' | 'error' = 'idle'): void {
  const current = active;
  if (!current || (onlyOwner && current.owner !== onlyOwner)) return;
  active = null;
  current.audio.onended = null;
  current.audio.onpause = null;
  current.audio.onerror = null;
  current.audio.pause();
  current.audio.removeAttribute('src');
  current.onStop(next);
}

export function VoiceInputReceipt({ input }: { input: CoreVoiceInput }) {
  const store = useStore();
  const sessionId = store.activeSessionId.value;
  const url =
    input.duration_ms && input.duration_ms > 0 && input.playback_id
      ? voicePlaybackURL(store.api, sessionId, input.playback_id)
      : '';
  const label = voiceInputLabel(input);
  const [owner] = useState(() => Symbol('voice-input'));
  const [status, setStatus] = useState<PlaybackStatus>('idle');

  useLayoutEffect(() => {
    setStatus('idle');
    return () => stopActive(owner);
  }, [owner, url]);

  if (!url) {
    return (
      <span
        class="voice-input"
        dir="ltr"
        title={
          input.duration_ms
            ? 'Microphone audio attached to this request.'
            : 'No microphone audio attached to this request.'
        }
      >
        <Icon name="microphone" class="glyph-icon" />
        {label}
      </span>
    );
  }

  const toggle = () => {
    if (active?.owner === owner) {
      stopActive(owner);
      return;
    }
    stopActive();
    const audio = new Audio();
    audio.preload = 'none';
    const entry: ActivePlayback = {
      owner,
      audio,
      onStop: setStatus,
    };
    active = entry;
    setStatus('playing');
    const finish = (next: 'idle' | 'error') => {
      // A late play() rejection must not stop a newer tap on the same label.
      if (active === entry) stopActive(owner, next);
    };
    audio.onended = () => finish('idle');
    audio.onpause = () => {
      if (!audio.ended) finish('idle');
    };
    audio.onerror = () => finish('error');
    audio.src = url;
    try {
      void audio.play()?.catch(() => finish('error'));
    } catch {
      finish('error');
    }
  };

  const playing = status === 'playing';
  const errored = status === 'error';
  return (
    <button
      class={`voice-input${playing ? ' playing' : errored ? ' error' : ''}`}
      type="button"
      dir="ltr"
      aria-pressed={playing}
      aria-label={
        playing ? `Stop ${label}` : errored ? `Play ${label} · Unavailable` : `Play ${label}`
      }
      title={
        playing
          ? 'Stop voice clip'
          : errored
            ? 'Voice clip could not be played. Tap to retry.'
            : 'Play voice clip'
      }
      onClick={toggle}
    >
      <Icon name={playing ? 'stop' : 'play'} class="glyph-icon" />
      {label}
      {errored && ' · Unavailable'}
    </button>
  );
}
