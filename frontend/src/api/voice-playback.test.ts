import { describe, expect, it, vi } from 'vitest';
import { readInjectedConfig } from '../app/config';
import { APIClient } from './client';
import { voicePlaybackURL } from './voice-playback';

const VALID_ID = '0123456789abcdef'.repeat(4);

function makeAPI(prefix: string, token = 'secret-token') {
  const config = readInjectedConfig({ TERM_LLM_UI_PREFIX: prefix } as Window);
  return new APIClient(config, {
    getToken: () => token,
    onAuthRequired: vi.fn(),
  });
}

describe('voicePlaybackURL', () => {
  it('builds a local authenticated session voice URL under default, custom, and Hub prefixes without tokens in query', () => {
    expect(voicePlaybackURL(makeAPI('/ui'), 'sess-1', VALID_ID)).toBe(
      `/ui/v1/sessions/sess-1/voice/${VALID_ID}`,
    );
    expect(voicePlaybackURL(makeAPI('/custom/chat'), 'sess-1', VALID_ID)).toBe(
      `/custom/chat/v1/sessions/sess-1/voice/${VALID_ID}`,
    );
    expect(voicePlaybackURL(makeAPI('/hub/nodes/alpha/ui'), 'sess-1', VALID_ID)).toBe(
      `/hub/nodes/alpha/ui/v1/sessions/sess-1/voice/${VALID_ID}`,
    );
    expect(voicePlaybackURL(makeAPI('/ui', 'super-secret'), 'sess-1', VALID_ID)).not.toContain(
      'super-secret',
    );
  });

  it('encodes session IDs and respects registered numeric session routes', () => {
    const api = makeAPI('/ui');
    expect(voicePlaybackURL(api, 'sess with space', VALID_ID)).toBe(
      `/ui/v1/sessions/sess%20with%20space/voice/${VALID_ID}`,
    );
    api.registerSession({ id: 'legacy/session', number: 42 });
    expect(voicePlaybackURL(api, 'legacy/session', VALID_ID)).toBe(
      `/ui/v1/sessions/42/voice/${VALID_ID}`,
    );
  });

  it('rejects missing session IDs and invalid or arbitrary playback IDs', () => {
    const api = makeAPI('/ui');
    expect(voicePlaybackURL(api, '', VALID_ID)).toBe('');
    expect(voicePlaybackURL(api, 'sess-1', '')).toBe('');
    expect(voicePlaybackURL(api, 'sess-1', 'a'.repeat(32))).toBe('');
    expect(voicePlaybackURL(api, 'sess-1', 'A'.repeat(64))).toBe('');
    expect(voicePlaybackURL(api, 'sess-1', `${VALID_ID}?token=x`)).toBe('');
    expect(voicePlaybackURL(api, 'sess-1', `https://evil.example/${VALID_ID}`)).toBe('');
  });
});
