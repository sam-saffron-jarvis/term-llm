import type { AppStore } from '../stores/app-store';

interface GenerateOptions {
  /** Only the configured fast model is available; omit or pass 'fast'. */
  model?: 'fast';
  instructions: string;
  input: string;
  maxOutputTokens?: number;
  signal?: AbortSignal;
}

export type ExtensionAI = ReturnType<typeof extensionAI>;

/** Owner-only, tool-free text generation. Requests are never retried. */
export function extensionAI(store: AppStore) {
  return Object.freeze({
    generate: async ({ model, instructions, input, maxOutputTokens, signal }: GenerateOptions) => {
      // Never start (or bill) a generation the caller already cancelled.
      signal?.throwIfAborted();
      const session = store.serverEventCoordinator.signal;
      // extensionPost's contract (no redirect, never retried), plus the
      // caller's signal and a timeout past the server's two-minute limit.
      // Kept here so the shared extension transport doesn't grow.
      return store.api.json<{ text: string; model: string }>(
        '/admin/ai/generate',
        {
          method: 'POST',
          redirect: 'error',
          body: JSON.stringify({ model, instructions, input, maxOutputTokens }),
          signal: signal ? AbortSignal.any([session, signal]) : session,
        },
        { policy: 'mutation', auth: 'session', timeoutMs: 150_000 },
      );
    },
  });
}
