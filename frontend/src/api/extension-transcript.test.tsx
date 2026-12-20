import { act, fireEvent, render, screen } from '@testing-library/preact';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { Transcript } from '../components/Transcript';
import { readInjectedConfig } from '../app/config';
import { APIError } from './client';
import { AppStore } from '../stores/app-store';
import { extensionHost } from '../stores/extension-host';
import { testSession } from '../stores/store-test-fixtures';

const stores: AppStore[] = [];

beforeEach(() => {
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
});

afterEach(() => {
  stores.splice(0).forEach((store) => store.dispose());
  vi.restoreAllMocks();
});

function createStore(overrides: Parameters<typeof testSession>[0] = {}) {
  const store = new AppStore(readInjectedConfig());
  stores.push(store);
  const session = testSession({
    id: 's1',
    transcriptRev: 7,
    messageBodiesRev: 7,
    olderTranscriptAnchors: [1, 3, 5],
    messages: [
      {
        id: 'srv_seq_398',
        durableRowId: 399,
        serverSeq: 398,
        role: 'user',
        content: 'Latest question #200',
        created: 200,
      },
      {
        id: 'srv_seq_399',
        durableRowId: 400,
        serverSeq: 399,
        role: 'assistant',
        content: 'Latest answer #200',
        created: 201,
      },
    ],
    ...overrides,
  });
  store.sessions.value = [session];
  store.activeSessionId.value = session.id;
  store.draftActive.value = false;
  return { store, host: extensionHost(store, 'prompt-nav-test') };
}

function mountTranscript(store: AppStore) {
  return render(
    <StoreContext.Provider value={store}>
      <Transcript />
    </StoreContext.Provider>,
  );
}

describe('ui.transcript extension API', () => {
  it('returns frozen bounded prompt snapshots for 200 prompts and simulated 10,000,000 prompts without auto-paging', async () => {
    const { store, host } = createStore();
    const prompts200 = Array.from({ length: 200 }, (_, i) => ({
      id: i * 2 + 1,
      seq: i * 2,
      ordinal: i + 1,
      snippet: `Prompt ${i + 1}`,
      created_at: 1000 + i,
    }));
    store.endpoints.transcriptPrompts = vi.fn(async () => ({
      rev: 7,
      prompts: prompts200,
      total: 200,
      total_exact: true,
      omitted: 0,
      has_more: false,
      has_more_before: false,
      has_more_after: false,
      next_before: null,
      next_after: null,
    }));

    const full = await host.transcript.prompts();
    expect(full.total).toBe(200);
    expect(full.totalExact).toBe(true);
    expect(full.omitted).toBe(0);
    expect(full.hasMore).toBe(false);
    expect(full.prompts).toHaveLength(200);
    expect(full.prompts[0]).toMatchObject({ id: 1, ordinal: 1, snippet: 'Prompt 1' });
    expect(Object.isFrozen(full)).toBe(true);
    expect(Object.isFrozen(full.prompts)).toBe(true);
    expect(Object.isFrozen(full.prompts[0])).toBe(true);
    expect(store.endpoints.transcriptPrompts).toHaveBeenCalledTimes(1);

    const extremeItems = Array.from({ length: 200 }, (_, i) => ({
      id: 19_999_601 + i * 2,
      seq: 19_999_600 + i * 2,
      ordinal: 9_999_801 + i,
      snippet: 'x'.repeat(160),
      created_at: 5000 + i,
    }));
    store.endpoints.transcriptPrompts = vi.fn(async () => ({
      rev: 99,
      prompts: extremeItems,
      total: 10_000_000,
      total_exact: true,
      omitted: 9_999_800,
      has_more: true,
      has_more_before: true,
      has_more_after: false,
      next_before: extremeItems[0].id,
      next_after: null,
    }));

    const extreme = await host.transcript.prompts({ limit: 10_000_000 });
    expect(store.endpoints.transcriptPrompts).toHaveBeenCalledTimes(1);
    expect(store.endpoints.transcriptPrompts).toHaveBeenCalledWith('s1', { limit: 250 }, undefined);
    expect(extreme.total).toBe(10_000_000);
    expect(extreme.omitted).toBe(9_999_800);
    expect(extreme.hasMore).toBe(true);
    expect(extreme.nextBefore).toBe(19_999_601);
    expect(extreme.prompts).toHaveLength(200);
    expect(extreme.prompts[0].ordinal).toBe(9_999_801);
    expect(extreme.prompts[199].ordinal).toBe(10_000_000);
    expect([...extreme.prompts[0].snippet]).toHaveLength(120);

    store.endpoints.transcriptPrompts = vi.fn(async () => ({
      rev: 100,
      prompts: [{ id: 500, seq: 500, ordinal: null, snippet: 'latest', created_at: 9000 }],
      total: null,
      total_exact: false,
      omitted: null,
      has_more: true,
      has_more_before: true,
      has_more_after: false,
      next_before: 500,
      next_after: null,
    }));
    const uncounted = await host.transcript.prompts();
    expect(uncounted.totalExact).toBe(false);
    expect(uncounted.total).toBeNull();
    expect(uncounted.omitted).toBeNull();
    expect(uncounted.prompts[0].ordinal).toBeNull();
    expect(uncounted.hasMore).toBe(true);
  });

  it('rejects invalid options and aborts prompts() when active session changes mid-flight', async () => {
    const { store, host } = createStore();
    await expect(host.transcript.prompts({ limit: 0 })).rejects.toThrow(RangeError);
    await expect(host.transcript.prompts({ before: 1, after: 2 })).rejects.toThrow(RangeError);

    let resolveFetch!: (value: Record<string, unknown>) => void;
    store.endpoints.transcriptPrompts = vi.fn(
      () =>
        new Promise<Record<string, unknown>>((resolve) => {
          resolveFetch = resolve;
        }),
    );
    const pending = host.transcript.prompts();
    store.sessions.value = [...store.sessions.value, testSession({ id: 's2' })];
    store.activeSessionId.value = 's2';
    resolveFetch({ rev: 7, prompts: [], total: 0, total_exact: true, omitted: 0, has_more: false });
    await expect(pending).rejects.toMatchObject({ name: 'AbortError' });

    store.draftActive.value = true;
    store.endpoints.transcriptPrompts = vi.fn();
    const empty = await host.transcript.prompts();
    expect(empty.total).toBe(0);
    expect(empty.prompts).toEqual([]);
    expect(store.endpoints.transcriptPrompts).not.toHaveBeenCalled();
  });

  it('jumps to unmounted earlier turn via /transcript/window in an isolated guarded window, then returns to latest', async () => {
    const { store, host } = createStore();
    const canonicalBefore = store.activeSession.value!.messages;
    const anchorsBefore = store.activeSession.value!.olderTranscriptAnchors;
    store.endpoints.transcriptWindow = vi.fn(async () => ({
      rev: 7,
      has_more_before: false,
      has_more_after: true,
      next_before: null,
      next_after: 2,
      messages: [
        { id: 1, sequence: 0, role: 'user', parts: [{ type: 'text', text: 'First question #1' }] },
        {
          id: 2,
          sequence: 1,
          role: 'assistant',
          parts: [{ type: 'text', text: 'First answer #1' }],
        },
      ],
    }));

    const view = mountTranscript(store);
    expect(screen.getByText('Latest question #200')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Load earlier messages' })).toBeInTheDocument();
    // Canonical view exposes branch/share actions.
    expect(screen.getByRole('button', { name: 'Branch from here' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Branch after this message' })).toBeInTheDocument();

    let result!: Awaited<ReturnType<typeof host.transcript.jumpTo>>;
    await act(async () => {
      result = await host.transcript.jumpTo(1, { rev: 7 });
    });
    expect(result).toEqual({ ok: true, sessionId: 's1', targetId: 1, mode: 'window', rev: 7 });
    expect(store.endpoints.transcriptWindow).toHaveBeenCalledTimes(1);
    expect(store.endpoints.transcriptWindow).toHaveBeenCalledWith(
      's1',
      { anchor: 1, before_turns: 4, after_turns: 6 },
      expect.any(AbortSignal),
    );

    // Isolated window shows turn #1 + Back to latest banner; hides stale mutation actions & canonical earlier sentinel.
    expect(screen.getByText('First question #1')).toBeInTheDocument();
    expect(screen.getByText('First answer #1')).toBeInTheDocument();
    expect(screen.queryByText('Latest question #200')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Load earlier messages' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Load later messages' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Branch from here' })).not.toBeInTheDocument();
    expect(
      screen.queryByRole('button', { name: 'Branch after this message' }),
    ).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Share…' })).not.toBeInTheDocument();
    expect(screen.getByText('Viewing earlier turn')).toBeInTheDocument();

    // Canonical session state is completely untouched.
    expect(store.activeSession.value!.messages).toBe(canonicalBefore);
    expect(store.activeSession.value!.olderTranscriptAnchors).toBe(anchorsBefore);

    // Jumping to an already mounted tail message restores canonical view with zero fetches.
    const jumpCalls = (store.endpoints.transcriptWindow as ReturnType<typeof vi.fn>).mock.calls
      .length;
    await act(async () => {
      result = await host.transcript.jumpTo(399);
    });
    expect(result).toEqual({ ok: true, sessionId: 's1', targetId: 399, mode: 'mounted', rev: 7 });
    expect(store.endpoints.transcriptWindow).toHaveBeenCalledTimes(jumpCalls);
    expect(screen.getByText('Latest question #200')).toBeInTheDocument();
    expect(screen.queryByText('Viewing earlier turn')).not.toBeInTheDocument();

    // Jump again, then click "Back to latest" button to restore canonical tail and scroll to bottom.
    await act(async () => {
      await host.transcript.jumpTo(1);
    });
    const scrollEl = view.container.querySelector<HTMLElement>('#chatScroll')!;
    Object.defineProperties(scrollEl, {
      scrollHeight: { configurable: true, value: 1200 },
      clientHeight: { configurable: true, value: 400 },
    });
    scrollEl.scrollTop = 0;
    fireEvent.click(screen.getByRole('button', { name: 'Back to latest' }));
    expect(screen.getByText('Latest question #200')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Load earlier messages' })).toBeInTheDocument();
    expect(scrollEl.scrollTop).toBe(1200);
  });

  it('accepts forward server revisions during append/stream, rejects older snapshots, and checks abort before mounted', async () => {
    const { store, host } = createStore();
    store.endpoints.transcriptWindow = vi.fn();

    // Pre-aborted signal aborts BEFORE checking mounted rows.
    const aborted = new AbortController();
    aborted.abort();
    expect(await host.transcript.jumpTo(399, { signal: aborted.signal })).toEqual({
      ok: false,
      sessionId: 's1',
      targetId: 399,
      mode: 'aborted',
    });
    expect(store.endpoints.transcriptWindow).not.toHaveBeenCalled();

    // Wrong sessionId option short-circuits as stale.
    expect(await host.transcript.jumpTo(1, { sessionId: 'other' })).toEqual({
      ok: false,
      sessionId: 's1',
      targetId: 1,
      mode: 'stale',
    });

    // Forward server rev (e.g. rev 9 > local 7 / requested 7 during stream append) is ACCEPTED when target is present.
    store.endpoints.transcriptWindow = vi.fn(async () => ({
      rev: 9,
      messages: [
        { id: 1, sequence: 0, role: 'user', parts: [{ type: 'text', text: 'Still durable' }] },
      ],
    }));
    expect(await host.transcript.jumpTo(1, { rev: 7 })).toEqual({
      ok: true,
      sessionId: 's1',
      targetId: 1,
      mode: 'window',
      rev: 9,
    });

    // Forward requested rev (prompts() saw rev 9 while local session was still rev 7) does not fail early.
    store.selectionStore.clearTranscriptJump();
    expect(await host.transcript.jumpTo(1, { rev: 9 })).toEqual({
      ok: true,
      sessionId: 's1',
      targetId: 1,
      mode: 'window',
      rev: 9,
    });

    // Snapshot OLDER than local rev (6 < 7) or requested rev (8 < 9) is REJECTED as stale.
    store.selectionStore.clearTranscriptJump();
    store.endpoints.transcriptWindow = vi.fn(async () => ({
      rev: 6,
      messages: [
        { id: 1, sequence: 0, role: 'user', parts: [{ type: 'text', text: 'Old snapshot' }] },
      ],
    }));
    expect(await host.transcript.jumpTo(1)).toEqual({
      ok: false,
      sessionId: 's1',
      targetId: 1,
      mode: 'stale',
      rev: 6,
    });
    expect(store.selectionStore.transcriptJump.value).toBeNull();

    store.endpoints.transcriptWindow = vi.fn(async () => ({
      rev: 8,
      messages: [
        { id: 1, sequence: 0, role: 'user', parts: [{ type: 'text', text: 'Behind req' }] },
      ],
    }));
    expect(await host.transcript.jumpTo(1, { rev: 9 })).toEqual({
      ok: false,
      sessionId: 's1',
      targetId: 1,
      mode: 'stale',
      rev: 8,
    });

    // Compaction-tail / hidden row filtered out by convertServerMessages returns not_found.
    store.endpoints.transcriptWindow = vi.fn(async () => ({
      rev: 7,
      messages: [
        {
          id: 55,
          sequence: 54,
          role: 'user',
          compaction_tail: true,
          parts: [{ type: 'text', text: 'hidden replay' }],
        },
      ],
    }));
    expect(await host.transcript.jumpTo(55)).toEqual({
      ok: false,
      sessionId: 's1',
      targetId: 55,
      mode: 'not_found',
      rev: 7,
    });

    // HTTP status mappings: 409 -> stale, 404 -> not_found, 413 -> too_large, 501 -> unsupported.
    for (const [status, mode] of [
      [409, 'stale'],
      [404, 'not_found'],
      [413, 'too_large'],
      [501, 'unsupported'],
    ] as const) {
      store.endpoints.transcriptWindow = vi.fn(async () => {
        throw new APIError('err', status);
      });
      expect(await host.transcript.jumpTo(1)).toEqual({
        ok: false,
        sessionId: 's1',
        targetId: 1,
        mode,
      });
    }
  });

  it('cancels pending in-flight jump on send and on session switch, and renders large jumped turns without gaps', async () => {
    const { store, host } = createStore();

    // Pending jump is aborted immediately when store.send() runs.
    let resolvePending!: (value: Record<string, unknown>) => void;
    store.endpoints.transcriptWindow = vi.fn(
      () =>
        new Promise<Record<string, unknown>>((resolve) => {
          resolvePending = resolve;
        }),
    );
    const pendingJump = host.transcript.jumpTo(1);
    await Promise.resolve();
    store.composer.prompt.value = '';
    await store.send(); // even an empty/guarded send cancels any pending jump request
    resolvePending?.({
      rev: 7,
      messages: [{ id: 1, sequence: 0, role: 'user', parts: [{ type: 'text', text: 'late' }] }],
    });
    expect(await pendingJump).toEqual({
      ok: false,
      sessionId: 's1',
      targetId: 1,
      mode: 'aborted',
    });
    expect(store.selectionStore.transcriptJump.value).toBeNull();

    // Large single jumped turn (90 messages) still renders the target prompt without localGap hiding it.
    const bigTurnRows = [
      {
        id: 1,
        sequence: 0,
        role: 'user',
        parts: [{ type: 'text', text: 'Target prompt of big turn' }],
      },
      ...Array.from({ length: 90 }, (_, i) => ({
        id: i + 2,
        sequence: i + 1,
        role: 'assistant',
        parts: [{ type: 'text', text: `Assistant chunk ${i}` }],
      })),
    ];
    store.endpoints.transcriptWindow = vi.fn(async () => ({
      rev: 7,
      messages: bigTurnRows,
    }));
    mountTranscript(store);
    await act(async () => {
      await host.transcript.jumpTo(1);
    });
    expect(screen.getByText('Target prompt of big turn')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Load earlier messages' })).not.toBeInTheDocument();

    // Switching sessions aborts in-flight jump cleanly.
    let resolveSwitch!: (value: Record<string, unknown>) => void;
    store.endpoints.transcriptWindow = vi.fn(
      () =>
        new Promise<Record<string, unknown>>((resolve) => {
          resolveSwitch = resolve;
        }),
    );
    const inFlight = host.transcript.jumpTo(5);
    await Promise.resolve();
    store.selectionStore.newChat(true);
    resolveSwitch?.({
      rev: 7,
      messages: [{ id: 5, sequence: 4, role: 'user', parts: [{ type: 'text', text: 'late' }] }],
    });
    expect(await inFlight).toEqual({
      ok: false,
      sessionId: 's1',
      targetId: 5,
      mode: 'aborted',
    });
    expect(store.selectionStore.transcriptJump.value).toBeNull();
  });

  it('preserves undo head identity, live streaming state, durable scroll offset, and onChanged', async () => {
    const { store, host } = createStore();
    const events: Array<ReturnType<typeof Object.freeze>> = [];
    const unsubscribe = host.transcript.onChanged((event) => events.push(event));

    store.runs.value = {
      s1: {
        run: {
          sessionId: 's1',
          responseId: 'resp_live',
          status: 'streaming',
          startedAt: Date.now(),
          epoch: 1,
          lastSequence: 0,
          startedRev: 7,
          reconnects: 0,
        },
        messages: [
          {
            id: 'live_asst',
            role: 'assistant',
            responseId: 'resp_live',
            content: 'Streaming reply in progress',
            created: Date.now(),
          },
        ],
        plan: null,
        askUser: null,
        approval: null,
        usage: null,
        fileChangeRevision: 0,
        pendingGuardian: {},
      },
    };
    store.endpoints.transcriptWindow = vi.fn(async () => ({
      rev: 7,
      messages: [
        { id: 1, sequence: 0, role: 'user', parts: [{ type: 'text', text: 'Earlier ask' }] },
        { id: 2, sequence: 1, role: 'assistant', parts: [{ type: 'text', text: 'Earlier reply' }] },
      ],
    }));

    const view = mountTranscript(store);
    expect(screen.getByText('Streaming reply in progress')).toBeInTheDocument();

    const scrollEl = view.container.querySelector<HTMLElement>('#chatScroll')!;
    scrollEl.scrollTop = 500;
    const origRect = HTMLElement.prototype.getBoundingClientRect;
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (
      this: HTMLElement,
    ) {
      if (this.id === 'chatScroll') return { top: 100, bottom: 500 } as DOMRect;
      if (this.dataset.durableId === '1') return { top: 260, bottom: 300 } as DOMRect;
      return origRect.call(this);
    });

    await act(async () => {
      await host.transcript.jumpTo(1);
    });
    expect(events).toEqual([
      { sessionId: 's1', rev: 7, jumped: false },
      { sessionId: 's1', rev: 7, jumped: true },
    ]);
    expect(Object.isFrozen(events[0])).toBe(true);
    expect(screen.getByText('Viewing earlier turn · Response streaming')).toBeInTheDocument();
    expect(screen.getByText('Earlier ask')).toBeInTheDocument();
    expect(screen.queryByText('Streaming reply in progress')).not.toBeInTheDocument();
    expect(scrollEl.scrollTop).toBe(644);

    // Stop streaming, verify undo sends canonical head ID (400), not jumped ID (2), and exits jump.
    store.runs.value = {};
    store.endpoints.mutateTranscript = vi.fn(async () => ({
      rev: 8,
      user_text: 'Latest question #200',
    }));
    store.endpoints.selectedSession = vi.fn(async () => ({
      selected_session: { id: 's1', transcript_rev: 8 },
      selected_transcript: { bodies: { rev: 8, messages: [] } },
    }));
    store.endpoints.sessionState = vi.fn(async () => ({}));

    await store.selectionStore.mutateTranscript('undo');
    expect(store.endpoints.mutateTranscript).toHaveBeenCalledWith('s1', 'undo', {
      expected_rev: 7,
      expected_head_id: 400,
    });
    expect(store.selectionStore.transcriptJump.value).toBeNull();

    unsubscribe();
  });
});
