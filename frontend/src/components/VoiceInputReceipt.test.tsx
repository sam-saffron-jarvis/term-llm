import { act, fireEvent, render, screen, waitFor } from '@testing-library/preact';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { CoreVoiceInput } from '../api/generated/types';
import { StoreContext } from '../app/context';
import type { Message } from '../domain/types';
import { AppStore } from '../stores/app-store';
import { testConfig, testSession } from '../stores/store-test-fixtures';
import { Transcript } from './Transcript';

const LIVE_ID = 'a'.repeat(64);
const DICTATION_ID = 'b'.repeat(64);

class FakeAudio {
  static instances: FakeAudio[] = [];
  static nextPlay: () => Promise<void> | undefined = () => Promise.resolve();

  preload = '';
  src = '';
  ended = false;
  paused = true;
  onended: (() => void) | null = null;
  onpause: (() => void) | null = null;
  onerror: (() => void) | null = null;

  play = vi.fn(() => {
    this.paused = false;
    return FakeAudio.nextPlay();
  });

  pause = vi.fn(() => {
    this.paused = true;
  });

  removeAttribute = vi.fn((name: string) => {
    if (name === 'src') this.src = '';
  });

  constructor() {
    FakeAudio.instances.push(this);
  }
}

const stores: AppStore[] = [];

beforeEach(() => {
  FakeAudio.instances = [];
  FakeAudio.nextPlay = () => Promise.resolve();
  vi.stubGlobal('Audio', FakeAudio);
});

afterEach(() => {
  stores.splice(0).forEach((store) => store.dispose());
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function renderTranscript(
  messages: Message[],
  configOverrides: Partial<typeof testConfig> = {},
  sessionId = 's1',
) {
  const store = new AppStore({ ...testConfig, ...configOverrides });
  stores.push(store);
  store.sessions.value = [testSession({ id: sessionId, messages })];
  store.activeSessionId.value = sessionId;
  store.draftActive.value = false;
  const view = render(
    <StoreContext.Provider value={store}>
      <Transcript />
    </StoreContext.Provider>,
  );
  return { ...view, store };
}

function userVoiceMessage(id: string, content: string, voiceInput: CoreVoiceInput): Message {
  return { id, role: 'user', content, created: 1, voiceInput };
}

describe('VoiceInputReceipt in Transcript', () => {
  it('pre-loads on render without eager audio fetch and plays synchronously in the click gesture under Hub/base path', async () => {
    const fetchSpy = vi.fn();
    vi.stubGlobal('fetch', fetchSpy);

    const { container } = renderTranscript(
      [
        userVoiceMessage('u1', 'Check status', {
          source: 'live',
          duration_ms: 4200,
          playback_id: LIVE_ID,
        }),
      ],
      { prefix: '/hub/nodes/alpha/ui', hub: { nodeId: 'alpha', nodeBasePath: '/ui' } },
      'sess-live',
    );

    const button = await screen.findByRole('button', {
      name: 'Play Live · Audio + text · 4.2s',
    });
    expect(button).toHaveClass('voice-input');
    expect(button).toHaveAttribute('aria-pressed', 'false');
    expect(button.querySelector('[data-icon="play"]')).not.toBeNull();
    // No eager Audio creation, no autoplay, no network request before tap.
    expect(FakeAudio.instances).toHaveLength(0);
    expect(container.querySelector('audio')).toBeNull();
    expect(fetchSpy).not.toHaveBeenCalled();

    // Tap must construct Audio, assign the local authenticated URL, and call play()
    // synchronously inside the click handler (iOS user gesture requirement).
    let playedSynchronously = false;
    FakeAudio.nextPlay = () => {
      playedSynchronously = true;
      return Promise.resolve();
    };
    fireEvent.click(button);

    expect(playedSynchronously).toBe(true);
    expect(FakeAudio.instances).toHaveLength(1);
    const clip = FakeAudio.instances[0];
    expect(clip.src).toBe(`/hub/nodes/alpha/ui/v1/sessions/sess-live/voice/${LIVE_ID}`);
    expect(clip.play).toHaveBeenCalledOnce();
    expect(fetchSpy).not.toHaveBeenCalled();

    expect(button).toHaveAttribute('aria-pressed', 'true');
    expect(button).toHaveAttribute('aria-label', 'Stop Live · Audio + text · 4.2s');
    expect(button.querySelector('[data-icon="stop"]')).not.toBeNull();
  });

  it('keeps legacy, invalid playback_id, and text-only receipts non-clickable', async () => {
    const { container } = renderTranscript([
      userVoiceMessage('u1', 'Legacy', { source: 'dictation', duration_ms: 3100 }),
      userVoiceMessage('u2', 'Bad id', {
        source: 'live',
        duration_ms: 2000,
        playback_id: 'not-64-hex',
      }),
      userVoiceMessage('u3', 'Text only', {
        source: 'live',
        reason: 'timeout',
        playback_id: LIVE_ID,
      }),
    ]);

    await waitFor(() => {
      expect(container.querySelectorAll('.voice-input')).toHaveLength(3);
    });
    const receipts = [...container.querySelectorAll('.voice-input')];
    for (const receipt of receipts) {
      expect(receipt.tagName).toBe('SPAN');
      expect(receipt.querySelector('[data-icon="microphone"]')).not.toBeNull();
    }
    expect(screen.queryByRole('button', { name: /Live|Dictation/ })).toBeNull();
    expect(FakeAudio.instances).toHaveLength(0);
  });

  it('handles quick stop and immediate replay without stale play rejections tripping error state', async () => {
    let rejectFirst!: (reason?: unknown) => void;
    FakeAudio.nextPlay = () =>
      new Promise<void>((_resolve, reject) => {
        rejectFirst = reject;
      });

    renderTranscript([
      userVoiceMessage('u1', 'Dictated note', {
        source: 'dictation',
        duration_ms: 8140,
        playback_id: DICTATION_ID,
      }),
    ]);

    const button = await screen.findByRole('button', {
      name: 'Play Dictation · Audio + text · 8.1s',
    });

    // Start first playback.
    fireEvent.click(button);
    const first = FakeAudio.instances[0];
    expect(button).toHaveAttribute('aria-pressed', 'true');

    // Quick stop before first play resolves.
    fireEvent.click(button);
    expect(first.pause).toHaveBeenCalledOnce();
    expect(first.removeAttribute).toHaveBeenCalledWith('src');
    expect(first.src).toBe('');
    expect(button).toHaveAttribute('aria-pressed', 'false');

    // Immediate replay starts a fresh Audio instance.
    FakeAudio.nextPlay = () => Promise.resolve();
    fireEvent.click(button);
    expect(FakeAudio.instances).toHaveLength(2);
    const second = FakeAudio.instances[1];
    expect(second.src).toBe(`/ui/v1/sessions/s1/voice/${DICTATION_ID}`);
    expect(button).toHaveAttribute('aria-pressed', 'true');

    // Stale rejection from first Audio must be ignored.
    await act(async () => {
      rejectFirst(new DOMException('Aborted', 'AbortError'));
      await Promise.resolve();
    });
    expect(button).toHaveAttribute('aria-pressed', 'true');
    expect(button).not.toHaveClass('error');
    expect(second.pause).not.toHaveBeenCalled();

    // Natural end returns cleanly to Play state.
    act(() => {
      second.ended = true;
      second.onended?.();
    });
    expect(button).toHaveAttribute('aria-pressed', 'false');
    expect(second.removeAttribute).toHaveBeenCalledWith('src');
  });

  it('prevents overlapping playback across Live and dictation receipts', async () => {
    renderTranscript([
      userVoiceMessage('u1', 'First', {
        source: 'live',
        duration_ms: 1500,
        playback_id: LIVE_ID,
      }),
      userVoiceMessage('u2', 'Second', {
        source: 'dictation',
        duration_ms: 3000,
        playback_id: DICTATION_ID,
      }),
    ]);

    const firstBtn = await screen.findByRole('button', {
      name: 'Play Live · Audio + text · 1.5s',
    });
    const secondBtn = screen.getByRole('button', {
      name: 'Play Dictation · Audio + text · 3.0s',
    });

    fireEvent.click(firstBtn);
    const firstAudio = FakeAudio.instances[0];
    expect(firstBtn).toHaveAttribute('aria-pressed', 'true');

    fireEvent.click(secondBtn);
    const secondAudio = FakeAudio.instances[1];
    expect(firstAudio.pause).toHaveBeenCalledOnce();
    expect(firstAudio.removeAttribute).toHaveBeenCalledWith('src');
    expect(firstBtn).toHaveAttribute('aria-pressed', 'false');
    expect(secondBtn).toHaveAttribute('aria-pressed', 'true');
    expect(secondAudio.play).toHaveBeenCalledOnce();
  });

  it('surfaces error state on playback failure and allows retry', async () => {
    renderTranscript([
      userVoiceMessage('u1', 'Broken clip', {
        source: 'dictation',
        duration_ms: 2500,
        playback_id: DICTATION_ID,
      }),
    ]);

    const button = await screen.findByRole('button', {
      name: 'Play Dictation · Audio + text · 2.5s',
    });

    fireEvent.click(button);
    const first = FakeAudio.instances[0];
    act(() => {
      first.onerror?.();
    });
    expect(button).toHaveClass('error');
    expect(button).toHaveAttribute('aria-pressed', 'false');
    expect(button).toHaveTextContent('Dictation · Audio + text · 2.5s · Unavailable');
    expect(first.removeAttribute).toHaveBeenCalledWith('src');

    // Retry clears error and plays cleanly.
    fireEvent.click(button);
    expect(FakeAudio.instances).toHaveLength(2);
    expect(button).not.toHaveClass('error');
    expect(button).toHaveAttribute('aria-pressed', 'true');
  });

  it('stops active audio and clears src on chat change and on unmount', async () => {
    const { store, unmount } = renderTranscript([
      userVoiceMessage('u1', 'First chat', {
        source: 'live',
        duration_ms: 2000,
        playback_id: LIVE_ID,
      }),
    ]);
    store.sessions.value = [
      ...store.sessions.value,
      testSession({
        id: 's2',
        messages: [
          userVoiceMessage('u2', 'Second chat', {
            source: 'dictation',
            duration_ms: 4000,
            playback_id: DICTATION_ID,
          }),
        ],
      }),
    ];

    const firstBtn = await screen.findByRole('button', {
      name: 'Play Live · Audio + text · 2.0s',
    });
    fireEvent.click(firstBtn);
    const firstAudio = FakeAudio.instances[0];
    expect(firstAudio.src).toBe(`/ui/v1/sessions/s1/voice/${LIVE_ID}`);

    // Switching chats stops the active clip and clears its src.
    act(() => {
      store.activeSessionId.value = 's2';
    });
    expect(firstAudio.pause).toHaveBeenCalledOnce();
    expect(firstAudio.removeAttribute).toHaveBeenCalledWith('src');

    const secondBtn = await screen.findByRole('button', {
      name: 'Play Dictation · Audio + text · 4.0s',
    });
    fireEvent.click(secondBtn);
    const secondAudio = FakeAudio.instances[1];
    expect(secondAudio.src).toBe(`/ui/v1/sessions/s2/voice/${DICTATION_ID}`);

    // Unmounting stops active playback and clears src even after component teardown.
    unmount();
    expect(secondAudio.pause).toHaveBeenCalledOnce();
    expect(secondAudio.removeAttribute).toHaveBeenCalledWith('src');
    expect(secondAudio.src).toBe('');
  });
});
