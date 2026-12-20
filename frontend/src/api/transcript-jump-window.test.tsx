import { act, fireEvent, render, screen } from '@testing-library/preact';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { Transcript } from '../components/Transcript';
import { readInjectedConfig } from '../app/config';
import { APIError } from './client';
import { AppStore } from '../stores/app-store';
import { extensionHost } from '../stores/extension-host';
import { testSession } from '../stores/store-test-fixtures';
import {
  JUMP_HARD_MAX_RESIDENT_TURNS,
  JUMP_INITIAL_AUTOFILL_MAX_STEPS,
  JUMP_MAX_RESIDENT_TURNS,
  mergeAndTrimJumpTurns,
  splitRawRowsIntoTurns,
} from './transcript-jump-window';

const stores: AppStore[] = [];

interface RawTurnRow {
  [key: string]: unknown;
  id: number;
  sequence: number;
  role: 'user' | 'assistant';
  parts: Array<{ type: 'text'; text: string }>;
}

function makeRawTurn(turnNumber: number): [RawTurnRow, RawTurnRow] {
  const userId = turnNumber * 2 - 1;
  const asstId = turnNumber * 2;
  return [
    {
      id: userId,
      sequence: userId - 1,
      role: 'user',
      parts: [{ type: 'text', text: `Question #${turnNumber}` }],
    },
    {
      id: asstId,
      sequence: asstId - 1,
      role: 'assistant',
      parts: [{ type: 'text', text: `Answer #${turnNumber}` }],
    },
  ];
}

function makeCanonicalTurn(turnNumber: number) {
  const userId = turnNumber * 2 - 1;
  const asstId = turnNumber * 2;
  return [
    {
      id: `srv_seq_${userId - 1}`,
      durableRowId: userId,
      serverSeq: userId - 1,
      role: 'user' as const,
      content: `Question #${turnNumber}`,
      created: turnNumber * 10,
    },
    {
      id: `srv_seq_${asstId - 1}`,
      durableRowId: asstId,
      serverSeq: asstId - 1,
      role: 'assistant' as const,
      content: `Answer #${turnNumber}`,
      created: turnNumber * 10 + 1,
    },
  ];
}

/**
 * Simulates the real seeked `/transcript/window` server over `totalTurns` turns
 * without ever scanning or returning the full transcript at once.
 */
function createWindowServerMock(totalTurns: number, rev = 7) {
  const calls: Array<Record<string, unknown>> = [];
  const fn = vi.fn(
    async (
      _sessionId: string,
      options:
        | { anchor: number; before_turns: number; after_turns: number }
        | { before: number; turns: number }
        | { after: number; turns: number },
    ) => {
      calls.push({ ...options });
      let startTurn: number;
      let endTurn: number;
      if ('anchor' in options) {
        const anchorTurn = Math.ceil(options.anchor / 2);
        const before = options.before_turns ?? 4;
        const after = options.after_turns ?? 6;
        startTurn = Math.max(1, anchorTurn - before);
        const unusedBefore = before - (anchorTurn - startTurn);
        endTurn = Math.min(totalTurns, anchorTurn + after + unusedBefore);
      } else if ('before' in options) {
        const cursorTurn = Math.ceil(options.before / 2);
        const turns = options.turns ?? 6;
        endTurn = cursorTurn - 1;
        startTurn = Math.max(1, endTurn - turns + 1);
      } else {
        const cursorTurn = Math.ceil(options.after / 2);
        const turns = options.turns ?? 6;
        startTurn = cursorTurn + 1;
        endTurn = Math.min(totalTurns, startTurn + turns - 1);
      }

      const messages: RawTurnRow[] = [];
      for (let t = startTurn; t <= endTurn; t += 1) {
        if (t >= 1 && t <= totalTurns) messages.push(...makeRawTurn(t));
      }
      const hasMoreBefore = startTurn > 1;
      const hasMoreAfter = endTurn < totalTurns;
      return {
        rev,
        messages,
        has_more_before: hasMoreBefore,
        has_more_after: hasMoreAfter,
        next_before: hasMoreBefore && messages.length ? messages[0].id : null,
        next_after: hasMoreAfter && messages.length ? messages[messages.length - 1].id : null,
      };
    },
  );
  return { fn, calls };
}

/**
 * Installs deterministic virtual layout geometry on `#chatScroll` and every
 * `[data-message-id]` row so `getBoundingClientRect()`, `scrollHeight`, and
 * `clientHeight` reflect actual DOM order and `scrollTop` live during tests.
 */
function installVirtualScrollGeometry(
  scrollEl: HTMLElement,
  {
    clientHeight,
    rowHeight,
    viewportTop = 100,
    bannerHeight = 36,
    gapHeight = 72,
  }: {
    clientHeight: number;
    rowHeight: number;
    viewportTop?: number;
    bannerHeight?: number;
    gapHeight?: number;
  },
) {
  let scrollTopValue = 0;

  const contentHeight = () => {
    const messagesEl = scrollEl.querySelector<HTMLElement>('#messages');
    if (!messagesEl) return 0;
    let height = 0;
    for (const child of [...messagesEl.children] as HTMLElement[]) {
      if (child.classList.contains('transcript-jump-banner')) height += bannerHeight;
      else if (child.classList.contains('transcript-gap')) height += gapHeight;
      else height += rowHeight;
    }
    return height;
  };

  Object.defineProperties(scrollEl, {
    clientHeight: { configurable: true, get: () => clientHeight },
    scrollHeight: { configurable: true, get: () => contentHeight() },
    scrollTop: {
      configurable: true,
      get: () => scrollTopValue,
      set: (value: number) => {
        const maxScroll = Math.max(0, contentHeight() - clientHeight);
        scrollTopValue = Math.max(0, Math.min(maxScroll, Number(value) || 0));
      },
    },
  });

  const origRect = HTMLElement.prototype.getBoundingClientRect;
  const spy = vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (
    this: HTMLElement,
  ) {
    if (this === scrollEl) {
      return {
        top: viewportTop,
        bottom: viewportTop + clientHeight,
        height: clientHeight,
        left: 0,
        right: 800,
        width: 800,
        x: 0,
        y: viewportTop,
        toJSON: () => ({}),
      } as DOMRect;
    }
    if (this.classList.contains('transcript-jump-banner')) {
      return {
        top: viewportTop,
        bottom: viewportTop + bannerHeight,
        height: bannerHeight,
        left: 0,
        right: 800,
        width: 800,
        x: 0,
        y: viewportTop,
        toJSON: () => ({}),
      } as DOMRect;
    }
    if (this.dataset.messageId) {
      const messagesEl = scrollEl.querySelector<HTMLElement>('#messages');
      if (messagesEl) {
        let offset = 0;
        for (const child of [...messagesEl.children] as HTMLElement[]) {
          if (child === this) {
            const top = viewportTop + offset - scrollTopValue;
            return {
              top,
              bottom: top + rowHeight,
              height: rowHeight,
              left: 0,
              right: 800,
              width: 800,
              x: 0,
              y: top,
              toJSON: () => ({}),
            } as DOMRect;
          }
          if (child.classList.contains('transcript-jump-banner')) offset += bannerHeight;
          else if (child.classList.contains('transcript-gap')) offset += gapHeight;
          else offset += rowHeight;
        }
      }
    }
    return origRect.call(this);
  });

  return {
    spy,
    getScrollTop: () => scrollTopValue,
    scrollTo: (nextTop: number) => {
      scrollEl.scrollTop = nextTop;
      fireEvent.scroll(scrollEl);
    },
  };
}

function createStoreWithTail(totalTurns: number, tailTurns = 9) {
  const store = new AppStore(readInjectedConfig());
  stores.push(store);
  const firstTailTurn = Math.max(1, totalTurns - tailTurns + 1);
  const tailMessages = [];
  for (let t = firstTailTurn; t <= totalTurns; t += 1) {
    tailMessages.push(...makeCanonicalTurn(t));
  }
  const olderAnchors: number[] = [];
  for (let t = 1; t < firstTailTurn; t += 1) {
    olderAnchors.push(t * 2 - 1);
  }
  const session = testSession({
    id: 's1',
    transcriptRev: 7,
    messageBodiesRev: 7,
    olderTranscriptAnchors: olderAnchors,
    messages: tailMessages,
  });
  store.sessions.value = [session];
  store.activeSessionId.value = session.id;
  store.draftActive.value = false;
  return { store, host: extensionHost(store, 'prompt-nav-continuous') };
}

function mountTranscript(store: AppStore) {
  return render(
    <StoreContext.Provider value={store}>
      <Transcript />
    </StoreContext.Provider>,
  );
}

beforeEach(() => {
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
});

afterEach(() => {
  stores.splice(0).forEach((store) => store.dispose());
  vi.restoreAllMocks();
});

describe('continuous transcript jump window', () => {
  it('loads a bounded initial window around prompt #1 of 182 and continuously loads later and earlier turns with exact pixel anchoring and no ping-pong', async () => {
    const { store, host } = createStoreWithTail(182, 9);
    const server = createWindowServerMock(182);
    store.endpoints.transcriptWindow = server.fn;
    const view = mountTranscript(store);
    const scrollEl = view.container.querySelector<HTMLElement>('#chatScroll')!;
    const geo = installVirtualScrollGeometry(scrollEl, {
      clientHeight: 600,
      rowHeight: 120,
    });

    // Jump to prompt #1 of 182: should immediately load turns 1..11 (bounded, NOT 1 turn and NOT 182).
    await act(async () => {
      const result = await host.transcript.jumpTo(1, { rev: 7 });
      expect(result).toEqual({ ok: true, sessionId: 's1', targetId: 1, mode: 'window', rev: 7 });
    });

    expect(server.calls).toEqual([{ anchor: 1, before_turns: 4, after_turns: 6 }]);
    expect(screen.getByText('Question #1')).toBeInTheDocument();
    expect(screen.getByText('Question #11')).toBeInTheDocument();
    expect(screen.queryByText('Question #12')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Load earlier messages' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Load later messages' })).toBeInTheDocument();

    // Scroll down near the bottom edge -> loads turns 12..17 without skipping or duplicating rows.
    await act(async () => {
      geo.scrollTo(scrollEl.scrollHeight - scrollEl.clientHeight - 100);
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(server.calls).toHaveLength(2);
    expect(server.calls[1]).toEqual({ after: 22, turns: 6 });
    expect(screen.getByText('Question #12')).toBeInTheDocument();
    expect(screen.getByText('Question #17')).toBeInTheDocument();

    // Keep scrolling down past JUMP_MAX_RESIDENT_TURNS (36) to trigger top trimming,
    // verifying the visible anchor row AT THE MOMENT OF EDGE LOAD keeps the exact same
    // viewport pixel `top` across append + top trim (0px shift) and causes zero ping-pong.
    for (let step = 0; step < 5; step += 1) {
      let anchorId = '';
      let anchorTopAtTrigger = 0;

      await act(async () => {
        geo.scrollTo(scrollEl.scrollHeight - scrollEl.clientHeight - 80);
        const topRowAtTrigger = [
          ...scrollEl.querySelectorAll<HTMLElement>('[data-message-id]'),
        ].find((row) => row.getBoundingClientRect().bottom >= 137)!;
        anchorId = topRowAtTrigger.dataset.messageId!;
        anchorTopAtTrigger = topRowAtTrigger.getBoundingClientRect().top;
        await new Promise((resolve) => setTimeout(resolve, 0));
      });

      const callsAfter = server.calls.length;
      // Re-dispatch scroll at the restored scrollTop to simulate Chromium's async scroll event
      // after programmatic anchor adjustment: must NOT trigger a ping-pong reverse fetch.
      await act(async () => {
        fireEvent.scroll(scrollEl);
        await new Promise((resolve) => setTimeout(resolve, 0));
      });
      expect(server.calls).toHaveLength(callsAfter);

      const anchorAfter = scrollEl.querySelector<HTMLElement>(`[data-message-id="${anchorId}"]`)!;
      expect(anchorAfter).toBeTruthy();
      expect(
        Math.abs(anchorAfter.getBoundingClientRect().top - anchorTopAtTrigger),
      ).toBeLessThanOrEqual(2);
    }

    // Resident turns must have been trimmed from the top, restoring "Load earlier messages".
    expect(screen.getByRole('button', { name: 'Load earlier messages' })).toBeInTheDocument();
    expect(screen.queryByText('Question #1')).not.toBeInTheDocument();

    // Verify no duplicate message IDs exist in the DOM.
    const domIds = [...scrollEl.querySelectorAll<HTMLElement>('[data-message-id]')].map(
      (el) => el.dataset.messageId,
    );
    expect(new Set(domIds).size).toBe(domIds.length);

    // Now scroll UP to the top edge -> loads adjacent earlier turns and preserves exact pixel offset!
    let topAnchorId = '';
    let topAnchorTopAtTrigger = 0;
    await act(async () => {
      geo.scrollTo(40);
      const topAnchorRow = [...scrollEl.querySelectorAll<HTMLElement>('[data-message-id]')].find(
        (row) => row.getBoundingClientRect().bottom >= 137,
      )!;
      topAnchorId = topAnchorRow.dataset.messageId!;
      topAnchorTopAtTrigger = topAnchorRow.getBoundingClientRect().top;
      await new Promise((resolve) => setTimeout(resolve, 0));
    });

    const topAnchorAfter = scrollEl.querySelector<HTMLElement>(
      `[data-message-id="${topAnchorId}"]`,
    )!;
    expect(topAnchorAfter).toBeTruthy();
    expect(
      Math.abs(topAnchorAfter.getBoundingClientRect().top - topAnchorTopAtTrigger),
    ).toBeLessThanOrEqual(2);
    expect(server.calls.some((call) => 'before' in call)).toBe(true);
  });

  it('fills short turns enough to avoid stranding without auto-loading the entire 182-turn transcript', async () => {
    const { store, host } = createStoreWithTail(182, 9);
    const server = createWindowServerMock(182);
    store.endpoints.transcriptWindow = server.fn;
    const view = mountTranscript(store);
    const scrollEl = view.container.querySelector<HTMLElement>('#chatScroll')!;
    // Ultra-short 16px rows in a tall 1200px viewport: even 29 turns (58 rows) = 928px < 1200px.
    installVirtualScrollGeometry(scrollEl, {
      clientHeight: 1200,
      rowHeight: 16,
    });

    await act(async () => {
      await host.transcript.jumpTo(1, { rev: 7 });
    });
    for (let i = 0; i < 6; i += 1) {
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 0));
      });
    }

    // Must perform initial jump + at most JUMP_INITIAL_AUTOFILL_MAX_STEPS bounded fill fetches,
    // NEVER cascading through all 182 turns!
    expect(server.calls.length).toBeLessThanOrEqual(1 + JUMP_INITIAL_AUTOFILL_MAX_STEPS);
    expect(server.calls.length).toBeGreaterThan(1);
    expect(screen.getByText('Question #1')).toBeInTheDocument();
    expect(screen.queryByText('Question #182')).not.toBeInTheDocument();
    // Explicit button remains clickable so the user is never stranded even in a giant viewport.
    expect(screen.getByRole('button', { name: 'Load later messages' })).toBeInTheDocument();
  });

  it('automatically hands off to canonical live tail when scrolled into canonical overlap without premature handoff or jumping to bottom', async () => {
    const { store, host } = createStoreWithTail(182, 9); // canonical holds turns 174..182
    // Add an active live streaming reply on the canonical tail.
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
            content: 'Live streaming response at tail',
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
    const server = createWindowServerMock(182);
    store.endpoints.transcriptWindow = server.fn;
    const events: Array<{ jumped: boolean }> = [];
    const unsubscribe = host.transcript.onChanged((event) => events.push({ jumped: event.jumped }));

    const view = mountTranscript(store);
    const scrollEl = view.container.querySelector<HTMLElement>('#chatScroll')!;
    const geo = installVirtualScrollGeometry(scrollEl, {
      clientHeight: 500,
      rowHeight: 120,
    });

    // Jump to turn 170 (4 turns before canonical start 174).
    // Initial window returns turns 166..176 -> ALREADY overlaps canonical (174..176),
    // yet viewport is positioned at turn 170 so it must NOT hand off prematurely!
    await act(async () => {
      await host.transcript.jumpTo(170 * 2 - 1, { rev: 7 });
      await Promise.resolve();
    });

    expect(store.selectionStore.transcriptJump.value).not.toBeNull();
    expect(screen.getByText('Question #170')).toBeInTheDocument();
    expect(screen.getByText('Viewing earlier turn · Response streaming')).toBeInTheDocument();
    expect(screen.queryByText('Live streaming response at tail')).not.toBeInTheDocument();

    // Now scroll down until turn 174 (first canonical turn) is the top visible row below banner.
    const turn174Row = scrollEl.querySelector<HTMLElement>(`[data-durable-id="${174 * 2 - 1}"]`)!;
    expect(turn174Row).toBeTruthy();
    const targetScrollTop = geo.getScrollTop() + (turn174Row.getBoundingClientRect().top - 136);
    const expectedViewportTop = 136;

    await act(async () => {
      geo.scrollTo(targetScrollTop);
      await Promise.resolve();
    });

    // Automatically handed off to canonical live tail!
    expect(store.selectionStore.transcriptJump.value).toBeNull();
    expect(screen.queryByText('Viewing earlier turn · Response streaming')).not.toBeInTheDocument();
    expect(screen.getByText('Live streaming response at tail')).toBeInTheDocument();
    expect(events.at(-1)).toEqual({ jumped: false });

    // Crucial: turn 174 stays at the EXACT same pixel offset — did NOT jump to bottom!
    const canonicalTurn174 = scrollEl.querySelector<HTMLElement>(
      `[data-durable-id="${174 * 2 - 1}"]`,
    )!;
    expect(canonicalTurn174).toBeTruthy();
    expect(
      Math.abs(canonicalTurn174.getBoundingClientRect().top - expectedViewportTop),
    ).toBeLessThanOrEqual(2);
    expect(geo.getScrollTop()).toBeLessThan(scrollEl.scrollHeight - scrollEl.clientHeight - 100);

    unsubscribe();
  });

  it('does not trigger an unwanted upward /transcript/bodies load on handoff while scrolling down, but allows scrolling back up or clicking Load earlier', async () => {
    const observers: Array<{ cb: IntersectionObserverCallback; el?: Element }> = [];
    const origIO = globalThis.IntersectionObserver;
    globalThis.IntersectionObserver = class MockIO {
      private cb: IntersectionObserverCallback;
      constructor(cb: IntersectionObserverCallback) {
        this.cb = cb;
      }
      observe(el: Element) {
        observers.push({ cb: this.cb, el });
        // Immediately report sentinel intersecting (just like Chromium when historySentinel mounts near top).
        this.cb(
          [{ isIntersecting: true, target: el } as IntersectionObserverEntry],
          this as unknown as IntersectionObserver,
        );
      }
      disconnect() {}
      unobserve() {}
      takeRecords() {
        return [];
      }
      readonly root = null;
      readonly rootMargin = '';
      readonly thresholds = [];
    } as unknown as typeof IntersectionObserver;

    try {
      const { store, host } = createStoreWithTail(40, 9); // canonical holds turns 32..40
      const server = createWindowServerMock(40);
      store.endpoints.transcriptWindow = server.fn;
      const bodiesSpy = vi.fn(async () => ({
        rev: 7,
        messages: Array.from({ length: 9 }, (_, i) => makeRawTurn(23 + i)).flat(),
      }));
      store.endpoints.transcriptBodies = bodiesSpy;

      const view = mountTranscript(store);
      const scrollEl = view.container.querySelector<HTMLElement>('#chatScroll')!;
      const geo = installVirtualScrollGeometry(scrollEl, {
        clientHeight: 500,
        rowHeight: 120,
      });

      // Jump to turn 28 -> returns turns 24..34 (overlapping canonical at 32..34).
      await act(async () => {
        await host.transcript.jumpTo(28 * 2 - 1, { rev: 7 });
        await Promise.resolve();
      });

      // Scroll down to turn 32 -> triggers handoff to canonical while historySentinel sits right above turn 32.
      const turn32Row = scrollEl.querySelector<HTMLElement>(`[data-durable-id="${32 * 2 - 1}"]`)!;
      const handoffTop = geo.getScrollTop() + (turn32Row.getBoundingClientRect().top - 136);
      await act(async () => {
        geo.scrollTo(handoffTop);
        await Promise.resolve();
        await Promise.resolve();
      });

      expect(store.selectionStore.transcriptJump.value).toBeNull();
      // Neither IntersectionObserver mount nor continued downward scrolling may trigger /transcript/bodies!
      expect(bodiesSpy).not.toHaveBeenCalled();

      await act(async () => {
        fireEvent.wheel(scrollEl, { deltaY: 120 });
        geo.scrollTo(geo.getScrollTop() + 40);
        await Promise.resolve();
      });
      expect(bodiesSpy).not.toHaveBeenCalled();

      // Scrolling back UP explicitly re-enables canonical loadEarlier cleanly.
      await act(async () => {
        fireEvent.wheel(scrollEl, { deltaY: -120 });
        geo.scrollTo(Math.max(0, geo.getScrollTop() - 30));
        await Promise.resolve();
        await Promise.resolve();
      });
      expect(bodiesSpy).toHaveBeenCalled();
    } finally {
      globalThis.IntersectionObserver = origIO;
    }
  });

  it('rejoins canonical tail when scrolling to the bottom of a short canonical tail', async () => {
    const { store, host } = createStoreWithTail(20, 2); // canonical has only 2 short turns (19..20)
    const server = createWindowServerMock(20);
    store.endpoints.transcriptWindow = server.fn;
    const view = mountTranscript(store);
    const scrollEl = view.container.querySelector<HTMLElement>('#chatScroll')!;
    const geo = installVirtualScrollGeometry(scrollEl, {
      clientHeight: 700,
      rowHeight: 60,
    });

    // Jump to turn 14 -> returns turns 10..20 (has_more_after=false).
    await act(async () => {
      await host.transcript.jumpTo(14 * 2 - 1, { rev: 7 });
      await Promise.resolve();
    });
    expect(store.selectionStore.transcriptJump.value).not.toBeNull();

    // Scroll all the way to the bottom -> even though top visible row is before turn 19,
    // reaching the end of the transcript automatically rejoins canonical live tail!
    await act(async () => {
      geo.scrollTo(scrollEl.scrollHeight - scrollEl.clientHeight);
      await Promise.resolve();
    });

    expect(store.selectionStore.transcriptJump.value).toBeNull();
    expect(screen.getByText('Question #20')).toBeInTheDocument();
    expect(screen.queryByText('Viewing earlier turn')).not.toBeInTheDocument();
  });

  it('distinguishes transient retryable errors from terminal 413 (disabled) and 409 (Back to latest), and aborts in-flight edge loads on Back to latest', async () => {
    const { store, host } = createStoreWithTail(182, 9);
    const server = createWindowServerMock(182);
    let mode: 'transient' | '413' | '409' | 'ok' = 'transient';
    store.endpoints.transcriptWindow = vi.fn(async (id, options) => {
      if ('after' in options) {
        if (mode === 'transient') {
          mode = 'ok';
          throw new Error('temporary network drop');
        }
        if (mode === '413') throw new APIError('too large', 413);
        if (mode === '409') throw new APIError('stale cursor', 409);
      }
      return server.fn(id, options);
    });

    const view = mountTranscript(store);
    const scrollEl = view.container.querySelector<HTMLElement>('#chatScroll')!;
    const geo = installVirtualScrollGeometry(scrollEl, { clientHeight: 600, rowHeight: 120 });

    await act(async () => {
      await host.transcript.jumpTo(1, { rev: 7 });
    });

    // 1) Transient error -> retryable button, no auto-retry on further scroll, clicking retries and succeeds.
    await act(async () => {
      geo.scrollTo(scrollEl.scrollHeight - scrollEl.clientHeight - 50);
      await Promise.resolve();
      await Promise.resolve();
    });
    const callsAfterTransient = (store.endpoints.transcriptWindow as ReturnType<typeof vi.fn>).mock
      .calls.length;
    const retryBtn = screen.getByRole('button', {
      name: 'Couldn’t load later messages. Retry',
    }) as HTMLButtonElement;
    expect(retryBtn.disabled).toBe(false);

    await act(async () => {
      geo.scrollTo(scrollEl.scrollHeight - scrollEl.clientHeight - 10);
      await Promise.resolve();
    });
    expect(store.endpoints.transcriptWindow).toHaveBeenCalledTimes(callsAfterTransient);

    await act(async () => {
      fireEvent.click(retryBtn);
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(screen.getByText('Question #12')).toBeInTheDocument();

    // 2) Terminal 413 -> disabled button, does NOT masquerade as retryable or issue another fetch.
    mode = '413';
    await act(async () => {
      await store.selectionStore.transcriptJump.value!.loadEdge!('after');
    });
    const tooLargeBtn = screen.getByRole('button', {
      name: 'Adjacent turn exceeds inline size limit.',
    }) as HTMLButtonElement;
    expect(tooLargeBtn.disabled).toBe(true);
    const callsAfter413 = (store.endpoints.transcriptWindow as ReturnType<typeof vi.fn>).mock.calls
      .length;
    tooLargeBtn.click();
    expect(store.endpoints.transcriptWindow).toHaveBeenCalledTimes(callsAfter413);

    // 3) Terminal 409 -> actionable button that returns to latest instead of retrying a dead cursor.
    mode = '409';
    await act(async () => {
      await store.selectionStore.transcriptJump.value!.loadEdge!('after');
    });
    const staleBtn = screen.getByRole('button', {
      name: 'Transcript changed — Back to latest',
    }) as HTMLButtonElement;
    expect(staleBtn.disabled).toBe(false);
    const callsAfter409 = (store.endpoints.transcriptWindow as ReturnType<typeof vi.fn>).mock.calls
      .length;
    await act(async () => {
      fireEvent.click(staleBtn);
    });
    expect(store.endpoints.transcriptWindow).toHaveBeenCalledTimes(callsAfter409);
    expect(store.selectionStore.transcriptJump.value).toBeNull();

    // 4) Re-enter jump window, start an in-flight edge load, then click Back to latest -> aborts cleanly.
    mode = 'ok';
    await act(async () => {
      await host.transcript.jumpTo(1, { rev: 7 });
    });
    let edgeSignal: AbortSignal | undefined;
    let resolveEdge!: (value: Record<string, unknown>) => void;
    store.endpoints.transcriptWindow = vi.fn((_id, _opts, signal) => {
      edgeSignal = signal;
      return new Promise<Record<string, unknown>>((resolve) => {
        resolveEdge = resolve;
      });
    });

    const edgePromise = store.selectionStore.transcriptJump.value!.loadEdge!('after');
    expect(edgeSignal?.aborted).toBe(false);
    fireEvent.click(screen.getByRole('button', { name: 'Back to latest' }));
    expect(edgeSignal?.aborted).toBe(true);
    resolveEdge({ rev: 7, messages: [] });
    expect(await edgePromise).toBe('aborted');
    expect(store.selectionStore.transcriptJump.value).toBeNull();
  });

  it('keeps current jump window usable when a replacement jump fails, aborts, or returns stale mid-edge load, and prevents old edge responses clobbering a new window or wedging on invalid responses', async () => {
    const { store, host } = createStoreWithTail(182, 9);
    const server = createWindowServerMock(182);
    store.endpoints.transcriptWindow = server.fn;
    mountTranscript(store);

    await act(async () => {
      await host.transcript.jumpTo(1, { rev: 7 });
    });
    expect(store.selectionStore.transcriptJump.value?.targetId).toBe(1);

    // Start an in-flight edge load on window A (turns 1..11), then fire replacement jumps that
    // fail (404), return stale (rev 6 < 7), and abort. Window A must clear loadingEdge and stay usable.
    for (const replacementKind of ['not_found', 'stale', 'aborted'] as const) {
      let resolveOldEdge!: (value: Record<string, unknown>) => void;
      let oldEdgeSignal: AbortSignal | undefined;
      store.endpoints.transcriptWindow = vi.fn((id, options, signal) => {
        if ('after' in options) {
          oldEdgeSignal = signal;
          return new Promise<Record<string, unknown>>((resolve) => {
            resolveOldEdge = resolve;
          });
        }
        if (replacementKind === 'not_found') return Promise.reject(new APIError('missing', 404));
        if (replacementKind === 'stale') {
          return Promise.resolve({
            rev: 6,
            messages: makeRawTurn(50),
            has_more_before: true,
            has_more_after: true,
          });
        }
        return server.fn(id, options);
      });

      const oldEdge = store.selectionStore.transcriptJump.value!.loadEdge!('after');
      expect(store.selectionStore.transcriptJump.value?.loadingEdge).toBe('after');
      expect(oldEdgeSignal?.aborted).toBe(false);

      const abortController = new AbortController();
      if (replacementKind === 'aborted') {
        const jumpPromise = host.transcript.jumpTo(50 * 2 - 1, { signal: abortController.signal });
        abortController.abort();
        expect((await jumpPromise).mode).toBe('aborted');
      } else {
        const res = await host.transcript.jumpTo(50 * 2 - 1);
        expect(res.ok).toBe(false);
        expect(res.mode).toBe(replacementKind);
      }

      expect(oldEdgeSignal?.aborted).toBe(true);
      // Even BEFORE the aborted old-edge promise settles, loadingEdge is already cleared!
      expect(store.selectionStore.transcriptJump.value?.loadingEdge).toBeNull();

      // Resolve the old edge late (simulating a transport that ignores AbortSignal) -> still aborted.
      resolveOldEdge({ rev: 7, messages: makeRawTurn(12), has_more_after: true, next_after: 24 });
      expect(await oldEdge).toBe('aborted');
      expect(store.selectionStore.transcriptJump.value?.loadingEdge).toBeNull();
      expect(store.selectionStore.transcriptJump.value?.targetId).toBe(1);
    }

    // Window A must now be able to page forward cleanly!
    store.endpoints.transcriptWindow = server.fn;
    await act(async () => {
      const outcome = await store.selectionStore.transcriptJump.value!.loadEdge!('after');
      expect(outcome).toBe('loaded');
    });
    expect(screen.getByText('Question #12')).toBeInTheDocument();
    expect(store.selectionStore.transcriptJump.value?.loadingEdge).toBeNull();

    // Validation error (missing rev) after releaseEdge must also clear loadingEdge, never wedge!
    store.endpoints.transcriptWindow = vi.fn(async () => ({ messages: [] }));
    await act(async () => {
      const outcome = await store.selectionStore.transcriptJump.value!.loadEdge!('after');
      expect(outcome).toBe('error');
    });
    expect(store.selectionStore.transcriptJump.value?.loadingEdge).toBeNull();
    expect(store.selectionStore.transcriptJump.value?.errorKind).toBe('retry');

    // Successful replacement Window B must NOT be clobbered when Window A's old edge resolves late.
    let resolveStaleAEdge!: (value: Record<string, unknown>) => void;
    store.endpoints.transcriptWindow = vi.fn((id, options) => {
      if ('after' in options) {
        return new Promise<Record<string, unknown>>((resolve) => {
          resolveStaleAEdge = resolve;
        });
      }
      return server.fn(id, options);
    });
    const staleAEdge = store.selectionStore.transcriptJump.value!.loadEdge!('after');
    await act(async () => {
      const res = await host.transcript.jumpTo(80 * 2 - 1, { rev: 7 });
      expect(res.ok).toBe(true);
    });
    expect(store.selectionStore.transcriptJump.value?.targetId).toBe(80 * 2 - 1);

    resolveStaleAEdge({
      rev: 7,
      messages: makeRawTurn(18),
      has_more_after: true,
      next_after: 36,
    });
    expect(await staleAEdge).toBe('aborted');
    expect(store.selectionStore.transcriptJump.value?.targetId).toBe(80 * 2 - 1);
    expect(store.selectionStore.transcriptJump.value?.loadingEdge).toBeNull();
    expect(screen.getByText('Question #80')).toBeInTheDocument();
  });

  it('trims heavy turns by resident byte soft-cap even well below the turn-count limit', () => {
    const makeHeavyTurn = (turnNumber: number, chars: number): [RawTurnRow, RawTurnRow] => {
      const userId = turnNumber * 2 - 1;
      const asstId = turnNumber * 2;
      return [
        {
          id: userId,
          sequence: userId - 1,
          role: 'user',
          parts: [{ type: 'text', text: `Heavy #${turnNumber}` }],
        },
        {
          id: asstId,
          sequence: asstId - 1,
          role: 'assistant',
          parts: [{ type: 'text', text: 'x'.repeat(chars) }],
        },
      ];
    };

    // 8 turns × ~100 KiB each (~200 KiB UTF-16 estimate/turn = ~1.6 MiB) under a 600 KiB byte cap:
    // well below 36 turns, yet trims leading turns to keep estimated memory bounded.
    const turns = splitRawRowsIntoTurns(
      Array.from({ length: 4 }, (_, i) => makeHeavyTurn(i + 1, 100_000)).flat(),
    );
    const merged = mergeAndTrimJumpTurns({
      existingTurns: turns,
      incomingRows: Array.from({ length: 4 }, (_, i) => makeHeavyTurn(i + 5, 100_000)).flat(),
      direction: 'after',
      hasMoreBefore: false,
      hasMoreAfter: true,
      nextBefore: null,
      nextAfter: 16,
      protectedIds: new Set([15, 16]),
      maxResidentBytes: 650_000,
      hardMaxResidentBytes: 900_000,
    });

    expect(merged.trimmedBefore).toBeGreaterThan(0);
    expect(merged.turns.length).toBeLessThan(8);
    expect(merged.hasMoreBefore).toBe(true);
    expect(merged.nextBefore).toBe(merged.turns[0].startId);
    const totalEstimated = merged.turns.reduce((sum, t) => sum + t.estimatedBytes, 0);
    expect(totalEstimated).toBeLessThanOrEqual(900_000);
  });

  it('keeps resident turns strictly bounded with zero skipped or duplicate rows across a simulated 10,000,000-prompt walk', () => {
    const startTurn = 9_999_000;
    let state = {
      turns: splitRawRowsIntoTurns(
        Array.from({ length: 10 }, (_, i) => makeRawTurn(startTurn + i)).flat(),
      ),
      hasMoreBefore: true,
      hasMoreAfter: true,
      nextBefore: startTurn * 2 - 1,
      nextAfter: (startTurn + 9) * 2,
    };

    // Walk forward 120 batches (720 turns) past 9,999,700 -> resident window stays bounded.
    let nextTurn = startTurn + 10;
    for (let step = 0; step < 120; step += 1) {
      const batchRows: RawTurnRow[] = [];
      for (let i = 0; i < 6; i += 1) batchRows.push(...makeRawTurn(nextTurn + i));
      nextTurn += 6;
      const lastTurn = state.turns[state.turns.length - 1];
      const merged = mergeAndTrimJumpTurns({
        existingTurns: state.turns,
        incomingRows: batchRows,
        direction: 'after',
        hasMoreBefore: state.hasMoreBefore,
        hasMoreAfter: nextTurn <= 10_000_000,
        nextBefore: state.nextBefore,
        nextAfter: batchRows[batchRows.length - 1].id,
        protectedIds: new Set(lastTurn.rowIds),
      });
      state = {
        turns: merged.turns,
        hasMoreBefore: merged.hasMoreBefore,
        hasMoreAfter: merged.hasMoreAfter,
        nextBefore: merged.nextBefore ?? 0,
        nextAfter: merged.nextAfter ?? 0,
      };
      expect(state.turns.length).toBeLessThanOrEqual(JUMP_MAX_RESIDENT_TURNS);
      expect(state.turns.length).toBeLessThanOrEqual(JUMP_HARD_MAX_RESIDENT_TURNS);
      // Verify strict contiguous sequence with zero gaps and zero duplicates.
      for (let i = 1; i < state.turns.length; i += 1) {
        expect(state.turns[i].startSeq).toBe(state.turns[i - 1].endSeq + 1);
      }
      expect(state.hasMoreBefore).toBe(true);
      expect(state.nextBefore).toBe(state.turns[0].startId);
    }

    // Reverse and walk backward 40 batches: trims bottom, keeps window bounded and contiguous!
    for (let step = 0; step < 40; step += 1) {
      const firstTurnNum = Math.ceil(state.nextBefore / 2);
      const batchRows: RawTurnRow[] = [];
      for (let t = firstTurnNum - 6; t < firstTurnNum; t += 1) {
        batchRows.push(...makeRawTurn(t));
      }
      const merged = mergeAndTrimJumpTurns({
        existingTurns: state.turns,
        incomingRows: batchRows,
        direction: 'before',
        hasMoreBefore: true,
        hasMoreAfter: state.hasMoreAfter,
        nextBefore: batchRows[0].id,
        nextAfter: state.nextAfter,
        protectedIds: new Set(state.turns[0].rowIds),
      });
      state = {
        turns: merged.turns,
        hasMoreBefore: merged.hasMoreBefore,
        hasMoreAfter: merged.hasMoreAfter,
        nextBefore: merged.nextBefore ?? 0,
        nextAfter: merged.nextAfter ?? 0,
      };
      expect(state.turns.length).toBeLessThanOrEqual(JUMP_MAX_RESIDENT_TURNS);
      for (let i = 1; i < state.turns.length; i += 1) {
        expect(state.turns[i].startSeq).toBe(state.turns[i - 1].endSeq + 1);
      }
      expect(state.hasMoreAfter).toBe(true);
      expect(state.nextAfter).toBe(state.turns[state.turns.length - 1].endId);
    }
  });

  it('preserves ordinary non-jump transcript history loading unchanged', async () => {
    const { store } = createStoreWithTail(20, 9);
    store.endpoints.transcriptBodies = vi.fn(async () => ({
      rev: 7,
      messages: Array.from({ length: 9 }, (_, i) => makeRawTurn(3 + i)).flat(),
    }));

    mountTranscript(store);
    expect(screen.getByText('Question #12')).toBeInTheDocument();
    expect(screen.queryByText('Question #3')).not.toBeInTheDocument();

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Load earlier messages' }));
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(store.endpoints.transcriptBodies).toHaveBeenCalledTimes(1);
    expect(screen.getByText('Question #3')).toBeInTheDocument();
    expect(store.selectionStore.transcriptJump.value).toBeNull();
  });
});
