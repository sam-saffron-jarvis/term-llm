import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppStore } from '../stores/app-store';
import { testConfig } from '../stores/store-test-fixtures';
import { APIError } from './client';
import { extensionAI } from './extension-ai';

let store: AppStore;

beforeEach(() => {
  store = new AppStore(testConfig);
});
afterEach(() => store.dispose());

describe('extension AI generation', () => {
  it('posts one bounded request with a combined abort signal', async () => {
    const result = { text: 'draft', model: 'openai:fast' };
    const request = vi.spyOn(store.api, 'json').mockResolvedValue(result);
    const controller = new AbortController();
    await expect(
      extensionAI(store).generate({
        model: 'fast',
        instructions: 'Draft a skill',
        input: 'lint Go',
        signal: controller.signal,
      }),
    ).resolves.toEqual(result);
    const [path, init, controls] = request.mock.calls[0]!;
    expect(path).toBe('/admin/ai/generate');
    expect(JSON.parse(String(init?.body))).toEqual({
      model: 'fast',
      instructions: 'Draft a skill',
      input: 'lint Go',
    });
    expect(controls).toMatchObject({ policy: 'mutation', auth: 'session', timeoutMs: 150_000 });
    expect(init?.redirect).toBe('error');
    const signal = init!.signal!;
    expect(signal.aborted).toBe(false);
    controller.abort();
    expect(signal.aborted).toBe(true);
  });

  it('never starts a request that was already cancelled', async () => {
    const request = vi.spyOn(store.api, 'json');
    const controller = new AbortController();
    controller.abort();
    await expect(
      extensionAI(store).generate({ instructions: 'x', input: 'y', signal: controller.signal }),
    ).rejects.toMatchObject({ name: 'AbortError' });
    expect(request).not.toHaveBeenCalled();
  });

  it('does not retry a failed generation', async () => {
    const failure = new APIError('generation failed', 502);
    const request = vi.spyOn(store.api, 'json').mockRejectedValue(failure);
    await expect(extensionAI(store).generate({ instructions: 'x', input: 'y' })).rejects.toBe(
      failure,
    );
    expect(request).toHaveBeenCalledOnce();
  });
});
