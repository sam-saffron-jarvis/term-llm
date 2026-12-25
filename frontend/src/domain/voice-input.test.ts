import { describe, expect, it } from 'vitest';
import { voiceInputFrom, voiceInputLabel } from './voice-input';

const VALID_ID = 'a'.repeat(64);
const MIXED_HEX_ID = '0123456789abcdef'.repeat(4);

describe('voiceInputFrom', () => {
  it('keeps a valid 64 lowercase hex playback_id for audio-backed Live and dictation receipts', () => {
    expect(
      voiceInputFrom({
        source: 'dictation',
        duration_ms: 8140,
        playback_id: VALID_ID,
        extra: 'ignored',
        url: 'https://evil.example/clip.wav',
      }),
    ).toEqual({
      source: 'dictation',
      duration_ms: 8140,
      playback_id: VALID_ID,
    });

    expect(
      voiceInputFrom({
        source: 'live',
        duration_ms: 2300,
        playback_id: MIXED_HEX_ID,
      }),
    ).toEqual({
      source: 'live',
      duration_ms: 2300,
      playback_id: MIXED_HEX_ID,
    });
  });

  it('omits absent or invalid playback_id values while keeping legacy audio receipts', () => {
    const invalidIds: unknown[] = [
      undefined,
      '',
      'a'.repeat(32),
      'a'.repeat(63),
      'a'.repeat(65),
      'A'.repeat(64),
      `${'a'.repeat(63)}g`,
      `../${'a'.repeat(61)}`,
      `${VALID_ID}?token=secret`,
      `https://evil.example/${VALID_ID}`,
      12345,
      null,
    ];
    for (const playback_id of invalidIds) {
      expect(voiceInputFrom({ source: 'dictation', duration_ms: 4200, playback_id })).toEqual({
        source: 'dictation',
        duration_ms: 4200,
      });
    }
  });

  it('drops playback_id on text-only or invalid-duration receipts', () => {
    expect(voiceInputFrom({ source: 'live', reason: 'timeout', playback_id: VALID_ID })).toEqual({
      source: 'live',
      reason: 'timeout',
    });
    expect(
      voiceInputFrom({
        source: 'dictation',
        duration_ms: 0,
        reason: 'edited',
        playback_id: VALID_ID,
      }),
    ).toEqual({ source: 'dictation', reason: 'edited' });
    expect(voiceInputFrom({ source: 'live', duration_ms: 180001, playback_id: VALID_ID })).toEqual({
      source: 'live',
      reason: undefined,
    });
  });

  it('rejects unknown sources and formats labels consistently', () => {
    expect(
      voiceInputFrom({ source: 'other', duration_ms: 1000, playback_id: VALID_ID }),
    ).toBeUndefined();
    expect(voiceInputLabel({ source: 'live', duration_ms: 2300, playback_id: VALID_ID })).toBe(
      'Live · Audio + text · 2.3s',
    );
    expect(voiceInputLabel({ source: 'dictation', reason: 'unsupported' })).toBe(
      'Dictation · Text only · Model has no audio',
    );
  });
});
