import { batch, computed, effect } from '@preact/signals';
import { APIError } from './client';
import type { AppStore } from '../stores/app-store';
import type { Message, Session } from '../domain/types';
import { windowTranscript } from '../domain/transcript';
import { thinkingTranscript } from '../domain/thinking-transcript';
import { listFrom, recordValue } from '../stores/store-utils';

const MAX_PROMPT_PAGE_LIMIT = 250;
const MAX_SNIPPET_CHARS = 120;

export interface TranscriptPromptSummary {
  /** Durable database row ID of the visible user prompt. */
  readonly id: number;
  /** Durable ordering sequence at this revision. */
  readonly seq: number;
  /** 1-based global ordinal among visible user prompts, or null if count budget was exceeded. */
  readonly ordinal: number | null;
  /** Human-visible user snippet, normalized and bounded to at most 120 characters. */
  readonly snippet: string;
  /** Unix timestamp in milliseconds. */
  readonly createdAt: number;
}

export interface TranscriptPromptsOptions {
  /** Maximum prompts to return in this page (default 200, clamped to 250). */
  limit?: number;
  /** Durable row ID cursor: fetch up to `limit` prompts strictly before this ID. */
  before?: number;
  /** Durable row ID cursor: fetch up to `limit` prompts strictly after this ID. */
  after?: number;
  /** Optional AbortSignal to cancel the request. */
  signal?: AbortSignal;
}

export interface TranscriptPromptsSnapshot {
  /** Active session ID this snapshot belongs to. */
  readonly sessionId: string;
  /** Durable transcript revision from the same read transaction. */
  readonly rev: number;
  /** Chronological page of visible user prompts (oldest to newest within the page). */
  readonly prompts: readonly TranscriptPromptSummary[];
  /** True global count of visible user prompts, or null when the server scan budget was hit. */
  readonly total: number | null;
  /** True when `total`, `omitted`, and item `ordinal` values are exact. */
  readonly totalExact: boolean;
  /** Count of visible user prompts outside this page, or null when `totalExact` is false. */
  readonly omitted: number | null;
  /** True when additional prompts exist outside this page (before or after). */
  readonly hasMore: boolean;
  /** True when older prompts or unscanned hidden stretches exist before this page. */
  readonly hasMoreBefore: boolean;
  /** True when newer prompts or unscanned hidden stretches exist after this page. */
  readonly hasMoreAfter: boolean;
  /** Durable ID to pass as `before` to continue paging older entries, or null. */
  readonly nextBefore: number | null;
  /** Durable ID to pass as `after` to continue paging newer entries, or null. */
  readonly nextAfter: number | null;
}

export interface TranscriptJumpOptions {
  /** Expected active session ID; returns `mode: 'stale'` if active session differs. */
  sessionId?: string;
  /**
   * Minimum acceptable transcript revision. Forward revisions (e.g. appended during a live
   * stream) are accepted as long as the target prompt is still durably present; older
   * snapshots than `rev` or the active session's revision return `mode: 'stale'`.
   */
  rev?: number;
  /** Optional AbortSignal to cancel the jump request. */
  signal?: AbortSignal;
}

export interface TranscriptJumpResult {
  readonly ok: boolean;
  readonly sessionId: string;
  readonly targetId: number;
  readonly mode:
    'mounted' | 'window' | 'stale' | 'not_found' | 'too_large' | 'unsupported' | 'aborted';
  readonly rev?: number;
}

export interface TranscriptChangeEvent {
  readonly sessionId: string;
  readonly rev: number;
  readonly jumped: boolean;
}

export interface ExtensionTranscript {
  /**
   * Fetches one hard-bounded, revision-coherent, frozen page of visible user prompts for the
   * active session. Never auto-pages or loads full transcript bodies.
   */
  prompts(options?: TranscriptPromptsOptions): Promise<TranscriptPromptsSnapshot>;
  /**
   * Navigates to a visible user prompt by durable ID. Scrolls directly when already mounted in
   * the canonical transcript; otherwise fetches only that single turn into an isolated read-only
   * jump window with a clear "Back to latest" route and no mutation of canonical session state.
   */
  jumpTo(id: number, options?: TranscriptJumpOptions): Promise<TranscriptJumpResult>;
  /** Clears any active isolated jump window and returns scroll to the live transcript tail. */
  returnToLatest(): void;
  /**
   * Subscribes to active session, transcript revision, and jump-window transitions.
   * Debounce or coalesce `prompts()` refreshes in your listener (e.g. 150–300 ms) rather than
   * issuing a network read on every rapid transition during live turns or session switches.
   */
  onChanged(callback: (event: TranscriptChangeEvent) => void): () => void;
}

function isPosInt(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

function isNonNegInt(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function sessionRev(session: Session | null | undefined): number {
  if (!session) return 0;
  const rev = session.messageBodiesRev ?? session.transcriptRev ?? 0;
  return Number.isSafeInteger(rev) && rev >= 0 ? rev : 0;
}

function clipSnippet(value: string): string {
  const chars = [...value];
  if (chars.length <= MAX_SNIPPET_CHARS) return value;
  return `${chars.slice(0, MAX_SNIPPET_CHARS - 1).join('')}…`;
}

function abortError(message: string): Error {
  const error = new Error(message);
  error.name = 'AbortError';
  return error;
}

function isAbortError(error: unknown): boolean {
  return Boolean(
    error && typeof error === 'object' && (error as { name?: string }).name === 'AbortError',
  );
}

function messageHasDurableId(message: Message, id: number): boolean {
  if (message.durableRowId === id) return true;
  const sources = message.durableSourceRowIds as Array<string | number> | undefined;
  return Boolean(sources?.some((source) => Number(source) === id));
}

function hasMountedDurableDOMRow(targetId: number): boolean | null {
  const scroll = document.getElementById('chatScroll');
  if (!scroll) return null;
  return [...scroll.querySelectorAll<HTMLElement>('[data-durable-id], [data-durable-ids]')].some(
    (candidate) =>
      Number(candidate.dataset.durableId) === targetId ||
      candidate.dataset.durableIds?.split(' ').includes(String(targetId)),
  );
}

function isMountedInCanonicalTranscript(
  store: AppStore,
  sessionId: string,
  targetId: number,
): boolean {
  const activeJump = store.selectionStore.transcriptJump.peek();
  const inJumpView = Boolean(activeJump && activeJump.sessionId === sessionId);
  if (!inJumpView) {
    const domMatch = hasMountedDurableDOMRow(targetId);
    if (domMatch !== null) return domMatch;
  }
  const canonical = thinkingTranscript(store.visibleMessages.peek(), store.thinking.policy.peek());
  const runs = windowTranscript(canonical);
  return runs.some(
    (run) =>
      run.type === 'messages' &&
      Boolean(run.messages?.some((message) => messageHasDurableId(message, targetId))),
  );
}

function freezePromptsSnapshot(
  sessionId: string,
  raw: Record<string, unknown>,
): TranscriptPromptsSnapshot {
  const totalExact = raw.total_exact === true;
  const rawPrompts = Array.isArray(raw.prompts) ? raw.prompts.slice(0, MAX_PROMPT_PAGE_LIMIT) : [];
  const prompts: TranscriptPromptSummary[] = [];
  for (const entry of rawPrompts) {
    const item = recordValue(entry);
    if (!item || !isPosInt(item.id)) continue;
    prompts.push(
      Object.freeze({
        id: item.id,
        seq: isNonNegInt(item.seq) ? item.seq : 0,
        ordinal: totalExact && isPosInt(item.ordinal) ? item.ordinal : null,
        snippet: clipSnippet(typeof item.snippet === 'string' ? item.snippet : ''),
        createdAt: Number.isFinite(Number(item.created_at)) ? Number(item.created_at) : 0,
      }),
    );
  }
  return Object.freeze({
    sessionId,
    rev: isNonNegInt(raw.rev) ? raw.rev : 0,
    prompts: Object.freeze(prompts),
    total: totalExact && isNonNegInt(raw.total) ? raw.total : null,
    totalExact,
    omitted: totalExact && isNonNegInt(raw.omitted) ? raw.omitted : null,
    hasMore: Boolean(raw.has_more),
    hasMoreBefore: Boolean(raw.has_more_before),
    hasMoreAfter: Boolean(raw.has_more_after),
    nextBefore: isPosInt(raw.next_before) ? raw.next_before : null,
    nextAfter: isPosInt(raw.next_after) ? raw.next_after : null,
  });
}

function emptyPromptsSnapshot(): TranscriptPromptsSnapshot {
  return Object.freeze({
    sessionId: '',
    rev: 0,
    prompts: Object.freeze([]),
    total: 0,
    totalExact: true,
    omitted: 0,
    hasMore: false,
    hasMoreBefore: false,
    hasMoreAfter: false,
    nextBefore: null,
    nextAfter: null,
  });
}

/** Bounded, revision-coherent prompt navigation surface for UI extensions. */
export function extensionTranscript(store: AppStore): ExtensionTranscript {
  const changeState = computed(() => {
    const sessionId = store.activeSessionId.value;
    const rev = sessionRev(store.activeSession.value);
    const jump = store.selectionStore.transcriptJump.value;
    const jumped = Boolean(jump && jump.sessionId === sessionId);
    return `${sessionId}\0${rev}\0${jumped ? 1 : 0}`;
  });

  async function prompts(
    options: TranscriptPromptsOptions = {},
  ): Promise<TranscriptPromptsSnapshot> {
    if (options.limit !== undefined && !isPosInt(options.limit)) {
      throw new RangeError('limit must be a positive integer');
    }
    if (options.before !== undefined && !isPosInt(options.before)) {
      throw new RangeError('before must be a positive integer');
    }
    if (options.after !== undefined && !isPosInt(options.after)) {
      throw new RangeError('after must be a positive integer');
    }
    if (options.before !== undefined && options.after !== undefined) {
      throw new RangeError('before and after cannot be combined');
    }

    const sessionId = store.activeSessionId.peek();
    const epoch = store.selectionStore.generation;
    if (!sessionId || store.draftActive.peek()) return emptyPromptsSnapshot();

    const query: { limit?: number; before?: number; after?: number } = {};
    if (options.limit !== undefined) query.limit = Math.min(options.limit, MAX_PROMPT_PAGE_LIMIT);
    if (options.before !== undefined) query.before = options.before;
    if (options.after !== undefined) query.after = options.after;

    const raw = await store.endpoints.transcriptPrompts(sessionId, query, options.signal);
    if (store.activeSessionId.peek() !== sessionId || store.selectionStore.generation !== epoch) {
      throw abortError('Active session changed while loading transcript prompts');
    }
    return freezePromptsSnapshot(sessionId, raw);
  }

  async function jumpTo(
    id: number,
    options: TranscriptJumpOptions = {},
  ): Promise<TranscriptJumpResult> {
    if (!isPosInt(id)) throw new RangeError('Prompt ID must be a positive integer');
    if (options.rev !== undefined && !isNonNegInt(options.rev)) {
      throw new RangeError('rev must be a non-negative integer');
    }

    const sessionId = store.activeSessionId.peek();
    const epoch = store.selectionStore.generation;
    const currentRev = sessionRev(store.activeSession.peek());
    if (options.signal?.aborted) {
      return Object.freeze({ ok: false, sessionId, targetId: id, mode: 'aborted' as const });
    }
    if (
      !sessionId ||
      store.draftActive.peek() ||
      (options.sessionId && options.sessionId !== sessionId)
    ) {
      return Object.freeze({ ok: false, sessionId, targetId: id, mode: 'stale' as const });
    }
    if (
      (options.rev === undefined || currentRev >= options.rev) &&
      isMountedInCanonicalTranscript(store, sessionId, id)
    ) {
      batch(() => {
        store.selectionStore.clearTranscriptJump(false);
        store.selectionStore.queueTranscriptScroll(sessionId, 'durable', id);
      });
      return Object.freeze({
        ok: true,
        sessionId,
        targetId: id,
        mode: 'mounted' as const,
        rev: currentRev,
      });
    }

    const controller = store.selectionStore.beginTranscriptJumpRequest();
    const onExternalAbort = () => controller.abort();
    options.signal?.addEventListener('abort', onExternalAbort, { once: true });

    try {
      const bodies = await store.endpoints.transcriptPromptTurn(sessionId, id, controller.signal);
      if (
        !store.selectionStore.finishTranscriptJumpRequest(controller) ||
        store.selectionStore.generation !== epoch ||
        store.activeSessionId.peek() !== sessionId
      ) {
        return Object.freeze({ ok: false, sessionId, targetId: id, mode: 'aborted' as const });
      }
      const bodyRev = Number(bodies.rev);
      if (!isNonNegInt(bodyRev)) {
        throw new Error('Transcript bodies response missing revision');
      }
      // Accept forward revisions (e.g. appends during streaming) as long as the
      // target remains durably present; reject snapshots older than requested or current.
      const minAcceptableRev = Math.max(options.rev ?? 0, sessionRev(store.activeSession.peek()));
      if (bodyRev < minAcceptableRev) {
        return Object.freeze({
          ok: false,
          sessionId,
          targetId: id,
          mode: 'stale' as const,
          rev: bodyRev,
        });
      }
      const rows = listFrom(bodies, 'messages', 'items');
      const converted = store.sessionStore.sessionFrom({ id: sessionId, messages: rows }).messages;
      if (!converted.some((message) => messageHasDurableId(message, id))) {
        return Object.freeze({
          ok: false,
          sessionId,
          targetId: id,
          mode: 'not_found' as const,
          rev: bodyRev,
        });
      }
      store.selectionStore.setTranscriptJump(
        Object.freeze({
          sessionId,
          rev: bodyRev,
          targetId: id,
          messages: Object.freeze(converted),
        }),
      );
      return Object.freeze({
        ok: true,
        sessionId,
        targetId: id,
        mode: 'window' as const,
        rev: bodyRev,
      });
    } catch (error) {
      store.selectionStore.finishTranscriptJumpRequest(controller);
      if (controller.signal.aborted || isAbortError(error)) {
        return Object.freeze({ ok: false, sessionId, targetId: id, mode: 'aborted' as const });
      }
      if (error instanceof APIError) {
        if (error.status === 409) {
          return Object.freeze({ ok: false, sessionId, targetId: id, mode: 'stale' as const });
        }
        if (error.status === 404) {
          return Object.freeze({ ok: false, sessionId, targetId: id, mode: 'not_found' as const });
        }
        if (error.status === 413) {
          return Object.freeze({ ok: false, sessionId, targetId: id, mode: 'too_large' as const });
        }
        if (error.status === 501) {
          return Object.freeze({
            ok: false,
            sessionId,
            targetId: id,
            mode: 'unsupported' as const,
          });
        }
      }
      throw error;
    } finally {
      options.signal?.removeEventListener('abort', onExternalAbort);
    }
  }

  return Object.freeze({
    prompts,
    jumpTo,
    returnToLatest: () => {
      store.selectionStore.clearTranscriptJump(true);
    },
    onChanged: (callback: (event: TranscriptChangeEvent) => void) =>
      effect(() => {
        const [sessionId, revStr, jumpedStr] = changeState.value.split('\0');
        callback(Object.freeze({ sessionId, rev: Number(revStr) || 0, jumped: jumpedStr === '1' }));
      }),
  });
}
