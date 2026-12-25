import { describe, expect, it } from 'vitest';
import { matchesDictationHandover, modelSupportsVoiceHandover } from './voice-handover';

describe('matchesDictationHandover', () => {
  it('accepts exact untouched transcript and additions outside the span', () => {
    expect(matchesDictationHandover('book lunch', 'book lunch')).toBe(true);
    expect(matchesDictationHandover('@notes.md book lunch please', 'book lunch')).toBe(true);
    expect(matchesDictationHandover('  book lunch  ', 'book lunch')).toBe(true);
  });

  it('rejects partial deletion so deleted speech is never submitted', () => {
    expect(matchesDictationHandover('book lunch', 'book lunch, my PIN is 1234')).toBe(false);
    expect(matchesDictationHandover('my PIN is 1234', 'book lunch, my PIN is 1234')).toBe(false);
  });

  it('rejects interior edits, full deletion, and empty text', () => {
    expect(matchesDictationHandover('book dinner', 'book lunch')).toBe(false);
    expect(matchesDictationHandover('fix the paser', 'fix the parser')).toBe(false);
    expect(matchesDictationHandover('', 'book lunch')).toBe(false);
    expect(matchesDictationHandover('   ', 'book lunch')).toBe(false);
  });
});

describe('modelSupportsVoiceHandover', () => {
  it('returns true only when the server advertised voice_handover: true', () => {
    expect(
      modelSupportsVoiceHandover({ id: 'gpt-6.3-astra', name: 'Astra', voice_handover: true }),
    ).toBe(true);
    expect(modelSupportsVoiceHandover({ id: 'gpt-5.4', name: 'GPT-5.4' })).toBe(false);
    expect(modelSupportsVoiceHandover(undefined)).toBe(false);
  });
});
