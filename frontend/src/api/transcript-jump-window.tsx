import { useCallback, useEffect, useMemo, useRef } from 'preact/hooks';
import { APIError } from './client';
import type { AppStore } from '../stores/app-store';
import type { TranscriptJumpEdgeProps, TranscriptJumpWindow } from '../stores/selection-store';
import type { Message, Session } from '../domain/types';
import { windowTranscript } from '../domain/transcript';
import { thinkingTranscript } from '../domain/thinking-transcript';
import { listFrom } from '../stores/store-utils';
import type { TranscriptJumpOptions, TranscriptJumpResult } from './extension-transcript';

export const JUMP_INITIAL_BEFORE_TURNS = 4;
export const JUMP_INITIAL_AFTER_TURNS = 6;
export const JUMP_EDGE_BATCH_TURNS = 6;
export const JUMP_MAX_RESIDENT_TURNS = 36;
export const JUMP_HARD_MAX_RESIDENT_TURNS = 48;
export const JUMP_MAX_RESIDENT_MESSAGES = 180;
export const JUMP_MIN_RESIDENT_TURNS = 10;
export const JUMP_MAX_RESIDENT_BYTES = 8 * 1024 * 1024;
export const JUMP_HARD_MAX_RESIDENT_BYTES = 16 * 1024 * 1024;
export const JUMP_MIN_HEAVY_RESIDENT_TURNS = 3;
export const JUMP_EDGE_PRELOAD_PX = 240;
export const JUMP_INITIAL_AUTOFILL_MAX_STEPS = 3;

let nextJumpWindowId = 0;

export type JumpEdgeErrorKind = 'retry' | 'too_large' | 'stale';

export interface JumpWindowTurn {
  readonly key: string;
  readonly startId: number;
  readonly endId: number;
  readonly startSeq: number;
  readonly endSeq: number;
  readonly estimatedBytes: number;
  readonly rowIds: readonly number[];
  readonly rawRows: readonly Record<string, unknown>[];
}

export interface InternalTranscriptJumpWindow extends TranscriptJumpWindow {
  readonly windowId: number;
  readonly turns: readonly JumpWindowTurn[];
}

function isPosInt(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

function isNonNegInt(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function isAbortError(error: unknown): boolean {
  return Boolean(
    error && typeof error === 'object' && (error as { name?: string }).name === 'AbortError',
  );
}

function sessionRev(session: Session | null | undefined): number {
  if (!session) return 0;
  const rev = session.messageBodiesRev ?? session.transcriptRev ?? 0;
  return Number.isSafeInteger(rev) && rev >= 0 ? rev : 0;
}

export function messageHasDurableId(message: Message, id: number): boolean {
  if (message.durableRowId === id) return true;
  const sources = message.durableSourceRowIds as Array<string | number> | undefined;
  return Boolean(sources?.some((source) => Number(source) === id));
}

export function collectDurableIds(messages: readonly Message[]): Set<number> {
  const ids = new Set<number>();
  for (const message of messages) {
    if (isPosInt(message.durableRowId)) ids.add(message.durableRowId);
    const sources = message.durableSourceRowIds as Array<string | number> | undefined;
    if (sources) {
      for (const source of sources) {
        const numeric = Number(source);
        if (isPosInt(numeric)) ids.add(numeric);
      }
    }
  }
  return ids;
}

function rowElementDurableIds(el: HTMLElement): number[] {
  const out: number[] = [];
  const primary = Number(el.dataset.durableId);
  if (isPosInt(primary)) out.push(primary);
  if (el.dataset.durableIds) {
    for (const part of el.dataset.durableIds.split(' ')) {
      const numeric = Number(part);
      if (isPosInt(numeric)) out.push(numeric);
    }
  }
  return out;
}

function isTurnStartRow(row: Record<string, unknown>): boolean {
  if (row.compaction_tail || row.compactionTail) return false;
  const role = String(row.role || '');
  return role === 'user' || role === 'compaction' || role === 'job-notice';
}

function rowOrder(
  row: Record<string, unknown>,
  fallbackIndex: number,
): { seq: number; id: number } {
  const seq = Number(row.sequence ?? row.seq);
  const id = Number(row.id);
  return {
    seq: Number.isFinite(seq) ? seq : fallbackIndex,
    id: isPosInt(id) ? id : 0,
  };
}

/** Zero-serialization structural byte estimate for bounding resident heavy-turn memory. */
function estimateValueBytes(value: unknown, depth = 0): number {
  if (typeof value === 'string') return value.length * 2;
  if (!value || typeof value !== 'object' || depth >= 4) return 0;
  let bytes = 0;
  if (Array.isArray(value)) {
    for (const item of value) bytes += estimateValueBytes(item, depth + 1);
    return bytes;
  }
  for (const entry of Object.values(value as Record<string, unknown>)) {
    bytes += estimateValueBytes(entry, depth + 1);
  }
  return bytes;
}

/** Splits server rows (ordered by sequence ASC, id ASC) into turn units preserving DB boundaries. */
export function splitRawRowsIntoTurns(
  rows: readonly Record<string, unknown>[],
): readonly JumpWindowTurn[] {
  if (!rows.length) return Object.freeze([]);
  const groups: Record<string, unknown>[][] = [];
  let current: Record<string, unknown>[] | null = null;
  for (const row of rows) {
    if (!current || (isTurnStartRow(row) && current.length > 0)) {
      current = [row];
      groups.push(current);
    } else {
      current.push(row);
    }
  }
  return Object.freeze(
    groups.map((group, groupIndex) => {
      const first = rowOrder(group[0], groupIndex);
      const last = rowOrder(group[group.length - 1], groupIndex);
      const rowIds: number[] = [];
      let estimatedBytes = 0;
      for (const item of group) {
        const id = Number(item.id);
        if (isPosInt(id)) rowIds.push(id);
        estimatedBytes += estimateValueBytes(item);
      }
      return Object.freeze({
        key: `${first.seq}:${first.id}`,
        startId: first.id,
        endId: last.id,
        startSeq: first.seq,
        endSeq: last.seq,
        estimatedBytes,
        rowIds: Object.freeze(rowIds),
        rawRows: Object.freeze(group),
      });
    }),
  );
}

export interface MergeJumpTurnsInput {
  readonly existingTurns: readonly JumpWindowTurn[];
  readonly incomingRows: readonly Record<string, unknown>[];
  readonly direction: 'before' | 'after';
  readonly hasMoreBefore: boolean;
  readonly hasMoreAfter: boolean;
  readonly nextBefore: number | null;
  readonly nextAfter: number | null;
  readonly protectedIds?: ReadonlySet<number>;
  readonly maxResidentTurns?: number;
  readonly hardMaxResidentTurns?: number;
  readonly maxResidentMessages?: number;
  readonly maxResidentBytes?: number;
  readonly hardMaxResidentBytes?: number;
}

export interface MergeJumpTurnsResult {
  readonly turns: readonly JumpWindowTurn[];
  readonly hasMoreBefore: boolean;
  readonly hasMoreAfter: boolean;
  readonly nextBefore: number | null;
  readonly nextAfter: number | null;
  readonly trimmedBefore: number;
  readonly trimmedAfter: number;
}

function turnTouchesProtected(turn: JumpWindowTurn, protectedIds?: ReadonlySet<number>): boolean {
  if (!protectedIds?.size) return false;
  return turn.rowIds.some((id) => protectedIds.has(id));
}

/**
 * Deduplicates incoming rows against resident turns, orders strictly by (seq, id),
 * and trims the opposite edge to keep turn count and estimated bytes bounded while
 * protecting visible turns.
 */
export function mergeAndTrimJumpTurns(input: MergeJumpTurnsInput): MergeJumpTurnsResult {
  const maxTurns = input.maxResidentTurns ?? JUMP_MAX_RESIDENT_TURNS;
  const hardMaxTurns = Math.max(
    maxTurns,
    input.hardMaxResidentTurns ?? JUMP_HARD_MAX_RESIDENT_TURNS,
  );
  const maxMessages = input.maxResidentMessages ?? JUMP_MAX_RESIDENT_MESSAGES;
  const maxBytes = input.maxResidentBytes ?? JUMP_MAX_RESIDENT_BYTES;
  const hardMaxBytes = Math.max(
    maxBytes,
    input.hardMaxResidentBytes ?? JUMP_HARD_MAX_RESIDENT_BYTES,
  );

  const existingRowIds = new Set<number>();
  for (const turn of input.existingTurns) {
    for (const id of turn.rowIds) existingRowIds.add(id);
  }
  const freshRows = input.incomingRows.filter((row) => {
    const id = Number(row.id);
    if (!isPosInt(id)) return true;
    if (existingRowIds.has(id)) return false;
    existingRowIds.add(id);
    return true;
  });
  const incomingTurns = splitRawRowsIntoTurns(freshRows);

  const merged = [...input.existingTurns, ...incomingTurns].sort((a, b) =>
    a.startSeq !== b.startSeq ? a.startSeq - b.startSeq : a.startId - b.startId,
  );

  let hasMoreBefore = input.hasMoreBefore;
  let hasMoreAfter = input.hasMoreAfter;
  let nextBefore = input.nextBefore;
  let nextAfter = input.nextAfter;
  let trimmedBefore = 0;
  let trimmedAfter = 0;

  let start = 0;
  let end = merged.length;
  let totalRows = 0;
  let totalBytes = 0;
  for (const turn of merged) {
    totalRows += turn.rawRows.length;
    totalBytes += turn.estimatedBytes;
  }

  const needsSoftTrim = () =>
    end - start > maxTurns ||
    (end - start > JUMP_MIN_RESIDENT_TURNS && totalRows > maxMessages) ||
    (end - start > JUMP_MIN_HEAVY_RESIDENT_TURNS && totalBytes > maxBytes);
  const needsHardTrim = () =>
    end - start > hardMaxTurns || (end - start > 2 && totalBytes > hardMaxBytes);

  const dropLeading = () => {
    totalRows -= merged[start].rawRows.length;
    totalBytes -= merged[start].estimatedBytes;
    start += 1;
    trimmedBefore += 1;
  };
  const dropTrailing = () => {
    end -= 1;
    totalRows -= merged[end].rawRows.length;
    totalBytes -= merged[end].estimatedBytes;
    trimmedAfter += 1;
  };

  if (input.direction === 'after') {
    let earliestProtected = end;
    for (let i = start; i < end; i += 1) {
      if (turnTouchesProtected(merged[i], input.protectedIds)) {
        earliestProtected = i;
        break;
      }
    }
    const softFloor = Math.max(start, earliestProtected - 2);
    while (needsSoftTrim() && start < softFloor) dropLeading();
    while (needsHardTrim() && start < end - 1) dropLeading();
  } else {
    let latestProtected = -1;
    for (let i = end - 1; i >= start; i -= 1) {
      if (turnTouchesProtected(merged[i], input.protectedIds)) {
        latestProtected = i;
        break;
      }
    }
    const softCeiling = Math.min(end, latestProtected >= 0 ? latestProtected + 3 : start);
    while (needsSoftTrim() && end > softCeiling) dropTrailing();
    while (needsHardTrim() && end > start + 1) dropTrailing();
  }

  const kept = Object.freeze(merged.slice(start, end));
  if (trimmedBefore > 0 && kept.length > 0) {
    hasMoreBefore = true;
    nextBefore = kept[0].startId || nextBefore;
  }
  if (trimmedAfter > 0 && kept.length > 0) {
    hasMoreAfter = true;
    nextAfter = kept[kept.length - 1].endId || nextAfter;
  }

  return {
    turns: kept,
    hasMoreBefore,
    hasMoreAfter,
    nextBefore: hasMoreBefore ? nextBefore : null,
    nextAfter: hasMoreAfter ? nextAfter : null,
    trimmedBefore,
    trimmedAfter,
  };
}

function flattenTurnRows(turns: readonly JumpWindowTurn[]): Record<string, unknown>[] {
  const out: Record<string, unknown>[] = [];
  for (const turn of turns) {
    for (const row of turn.rawRows) out.push(row);
  }
  return out;
}

function captureJumpVisibleState(
  element: HTMLElement | null,
  captureAnchor: (row?: HTMLElement | null) => void,
): { protectedIds: Set<number> } {
  const protectedIds = new Set<number>();
  if (!element) return { protectedIds };
  const scrollRect = element.getBoundingClientRect();
  const banner = element.querySelector<HTMLElement>('.transcript-jump-banner');
  const bannerHeight = banner ? banner.getBoundingClientRect().height : 0;
  const effectiveTop =
    bannerHeight > 0 && bannerHeight < scrollRect.height / 2
      ? scrollRect.top + bannerHeight
      : scrollRect.top;
  const rows = [...element.querySelectorAll<HTMLElement>('[data-message-id]')];
  let anchorRow: HTMLElement | null = null;
  for (const row of rows) {
    const rect = row.getBoundingClientRect();
    if (rect.bottom < scrollRect.top || rect.top > scrollRect.bottom) continue;
    if (!anchorRow && rect.bottom >= effectiveTop + 1) anchorRow = row;
    for (const id of rowElementDurableIds(row)) protectedIds.add(id);
  }
  if (!anchorRow) {
    anchorRow = rows.find((row) => row.getBoundingClientRect().bottom >= scrollRect.top) || null;
  }
  captureAnchor(anchorRow);
  return { protectedIds };
}

function renderJumpEdgeButton(
  direction: 'before' | 'after',
  jumpWindow: TranscriptJumpWindow,
  onLoad: () => void,
  onReturnToLatest: () => void,
) {
  const loading = jumpWindow.loadingEdge === direction;
  const hasError = jumpWindow.errorEdge === direction;
  const errorKind = hasError ? (jumpWindow.errorKind ?? 'retry') : null;
  const terminalTooLarge = errorKind === 'too_large';
  const terminalStale = errorKind === 'stale';
  const defaultLabel = direction === 'before' ? 'Load earlier messages' : 'Load later messages';
  const loadingLabel =
    direction === 'before' ? 'Loading earlier messages…' : 'Loading later messages…';
  const retryLabel =
    direction === 'before'
      ? 'Couldn’t load earlier messages. Retry'
      : 'Couldn’t load later messages. Retry';

  return (
    <button
      type="button"
      class="transcript-gap"
      style={{ height: '72px' }}
      disabled={loading || terminalTooLarge}
      onClick={terminalStale ? onReturnToLatest : onLoad}
    >
      {loading ? loadingLabel : hasError ? jumpWindow.errorMessage || retryLabel : defaultLabel}
    </button>
  );
}

function createJumpEdgeComponents(store: AppStore) {
  function TopEdge(props: TranscriptJumpEdgeProps) {
    const {
      scrollRef,
      jumpWindow,
      turnLimit,
      captureAnchor,
      anchorAdjustedRef,
      stickToTailRef,
      programmaticScrollTopsRef,
      setNearTail,
    } = props;
    const internal = jumpWindow as InternalTranscriptJumpWindow;
    const pendingScroll = store.selectionStore.transcriptScrollRequest.value;
    const scrollPending = Boolean(
      pendingScroll && pendingScroll.sessionId === jumpWindow.sessionId,
    );
    const canonicalVisible = store.visibleMessages.value;
    const thinkingPolicy = store.thinking.policy.value;
    const canonicalIds = useMemo(() => {
      const canonical = thinkingTranscript(canonicalVisible, thinkingPolicy);
      const runs = windowTranscript(canonical, turnLimit);
      const mounted: Message[] = [];
      for (const run of runs) {
        if (run.type === 'messages' && run.messages) mounted.push(...run.messages);
      }
      return collectDurableIds(mounted);
    }, [canonicalVisible, thinkingPolicy, turnLimit]);

    const overlapsCanonical = useMemo(() => {
      if (!canonicalIds.size) return false;
      for (const message of jumpWindow.messages) {
        if (isPosInt(message.durableRowId) && canonicalIds.has(message.durableRowId)) return true;
        const sources = message.durableSourceRowIds as Array<string | number> | undefined;
        if (sources?.some((source) => canonicalIds.has(Number(source)))) return true;
      }
      return false;
    }, [canonicalIds, jumpWindow.messages]);

    const lastScrollTopRef = useRef<number | null>(null);
    const hasScrolledDownRef = useRef(false);
    const autoFillStepsRef = useRef(0);
    const refreshedRevRef = useRef(0);
    const jumpIdentityRef = useRef('');

    const identity = `${internal.windowId}:${jumpWindow.sessionId}:${jumpWindow.targetId}`;
    if (jumpIdentityRef.current !== identity) {
      jumpIdentityRef.current = identity;
      lastScrollTopRef.current = null;
      hasScrolledDownRef.current = false;
      autoFillStepsRef.current = 0;
      refreshedRevRef.current = 0;
    }

    const collectVisibleState = useCallback(
      () => captureJumpVisibleState(scrollRef.current, captureAnchor),
      [captureAnchor, scrollRef],
    );

    const triggerEdge = useCallback(
      (direction: 'before' | 'after') => {
        if (!jumpWindow.loadEdge) return;
        void jumpWindow.loadEdge(direction, { beforeCommit: collectVisibleState });
      },
      [collectVisibleState, jumpWindow],
    );

    const tryCanonicalHandoff = useCallback((): boolean => {
      const element = scrollRef.current;
      if (!element) return false;
      const currentPending = store.selectionStore.transcriptScrollRequest.peek();
      if (currentPending && currentPending.sessionId === jumpWindow.sessionId) return false;

      const distanceToBottom = element.scrollHeight - element.scrollTop - element.clientHeight;
      const nearEnd =
        !jumpWindow.hasMoreAfter && element.clientHeight > 0 && distanceToBottom <= 24;

      if (!overlapsCanonical) {
        if (
          nearEnd &&
          hasScrolledDownRef.current &&
          jumpWindow.rev > sessionRev(store.activeSession.peek()) &&
          refreshedRevRef.current < jumpWindow.rev
        ) {
          refreshedRevRef.current = jumpWindow.rev;
          void store.runEngine.refreshSessionMessages(jumpWindow.sessionId, jumpWindow.rev);
        }
        return false;
      }

      const scrollRect = element.getBoundingClientRect();
      const banner = element.querySelector<HTMLElement>('.transcript-jump-banner');
      const bannerHeight = banner ? banner.getBoundingClientRect().height : 0;
      const effectiveTop =
        bannerHeight > 0 && bannerHeight < scrollRect.height / 2
          ? scrollRect.top + bannerHeight
          : scrollRect.top;
      const rows = [...element.querySelectorAll<HTMLElement>('[data-message-id]')];
      const topVisible =
        rows.find((row) => row.getBoundingClientRect().bottom >= effectiveTop + 1) ||
        rows.find((row) => row.getBoundingClientRect().bottom >= scrollRect.top) ||
        null;

      if (topVisible && rowElementDurableIds(topVisible).some((id) => canonicalIds.has(id))) {
        captureAnchor(topVisible);
        stickToTailRef.current = false;
        programmaticScrollTopsRef.current = [];
        setNearTail(distanceToBottom < 96);
        store.selectionStore.clearTranscriptJump(false);
        return true;
      }

      if (nearEnd && hasScrolledDownRef.current) {
        const firstVisibleCanonical =
          rows.find((row) => {
            const rect = row.getBoundingClientRect();
            return (
              rect.bottom >= scrollRect.top &&
              rect.top <= scrollRect.bottom &&
              rowElementDurableIds(row).some((id) => canonicalIds.has(id))
            );
          }) || null;
        if (firstVisibleCanonical) {
          captureAnchor(firstVisibleCanonical);
        }
        const atVeryBottom = distanceToBottom <= 1;
        stickToTailRef.current = atVeryBottom;
        programmaticScrollTopsRef.current = [];
        setNearTail(true);
        store.selectionStore.clearTranscriptJump(false);
        return true;
      }
      return false;
    }, [
      canonicalIds,
      captureAnchor,
      jumpWindow,
      overlapsCanonical,
      programmaticScrollTopsRef,
      scrollRef,
      setNearTail,
      stickToTailRef,
    ]);

    // Sync scroll baseline after initial durable jump scroll settles and after
    // parent layout anchor restoration, then check post-load canonical handoff.
    useEffect(() => {
      const element = scrollRef.current;
      if (!element || scrollPending) return;
      if (anchorAdjustedRef.current !== null) {
        lastScrollTopRef.current = element.scrollTop;
      } else if (lastScrollTopRef.current === null) {
        lastScrollTopRef.current = element.scrollTop;
      }
      if (hasScrolledDownRef.current) {
        tryCanonicalHandoff();
      }
    }, [anchorAdjustedRef, jumpWindow, scrollPending, scrollRef, tryCanonicalHandoff]);

    // Bounded viewport fill for short turns so the container does not strand the
    // user without a scrollbar, while strictly capping automatic fetches.
    useEffect(() => {
      const element = scrollRef.current;
      if (!element || element.clientHeight <= 0 || scrollPending) return;
      if (jumpWindow.loadingEdge) return;
      if (autoFillStepsRef.current >= JUMP_INITIAL_AUTOFILL_MAX_STEPS) return;
      if ((internal.turns?.length ?? 0) >= JUMP_MAX_RESIDENT_TURNS) return;
      if (element.scrollHeight > element.clientHeight + JUMP_EDGE_PRELOAD_PX) return;

      if (jumpWindow.hasMoreAfter && jumpWindow.errorEdge !== 'after') {
        autoFillStepsRef.current += 1;
        triggerEdge('after');
      } else if (jumpWindow.hasMoreBefore && jumpWindow.errorEdge !== 'before') {
        autoFillStepsRef.current += 1;
        triggerEdge('before');
      }
    }, [internal.turns?.length, jumpWindow, scrollPending, scrollRef, triggerEdge]);

    // Native passive scroll listener: direction-gated edge loading + live-tail handoff.
    useEffect(() => {
      const element = scrollRef.current;
      if (!element) return;
      const onScroll = () => {
        const currentPending = store.selectionStore.transcriptScrollRequest.peek();
        if (currentPending && currentPending.sessionId === jumpWindow.sessionId) return;

        if (anchorAdjustedRef.current !== null) {
          const expected = anchorAdjustedRef.current;
          anchorAdjustedRef.current = null;
          if (Math.abs(element.scrollTop - expected) <= 2) {
            lastScrollTopRef.current = element.scrollTop;
            return;
          }
        }

        const prev = lastScrollTopRef.current ?? element.scrollTop;
        const next = element.scrollTop;
        const delta = next - prev;
        lastScrollTopRef.current = next;

        if (delta > 0) hasScrolledDownRef.current = true;
        if (delta >= 0 && tryCanonicalHandoff()) return;
        if (jumpWindow.loadingEdge) return;

        if (delta > 0) {
          const distanceToBottom = element.scrollHeight - next - element.clientHeight;
          if (
            jumpWindow.hasMoreAfter &&
            jumpWindow.errorEdge !== 'after' &&
            distanceToBottom <= JUMP_EDGE_PRELOAD_PX
          ) {
            triggerEdge('after');
          }
        } else if (delta < 0) {
          if (
            jumpWindow.hasMoreBefore &&
            jumpWindow.errorEdge !== 'before' &&
            next <= JUMP_EDGE_PRELOAD_PX
          ) {
            triggerEdge('before');
          }
        }
      };
      element.addEventListener('scroll', onScroll, { passive: true });
      return () => element.removeEventListener('scroll', onScroll);
    }, [anchorAdjustedRef, jumpWindow, scrollRef, triggerEdge, tryCanonicalHandoff]);

    const returnToLatest = () => store.selectionStore.clearTranscriptJump(true);
    return (
      <>
        <nav class="delegated-presence transcript-jump-banner" aria-label="Transcript navigation">
          <span>
            {store.streaming.value
              ? 'Viewing earlier turn · Response streaming'
              : 'Viewing earlier turn'}
          </span>
          <button type="button" class="text-action" onClick={returnToLatest}>
            Back to latest
          </button>
        </nav>
        {jumpWindow.hasMoreBefore &&
          renderJumpEdgeButton('before', jumpWindow, () => triggerEdge('before'), returnToLatest)}
      </>
    );
  }

  function BottomEdge(props: TranscriptJumpEdgeProps) {
    const { scrollRef, jumpWindow, captureAnchor } = props;
    const loadLater = useCallback(() => {
      if (!jumpWindow.loadEdge) return;
      void jumpWindow.loadEdge('after', {
        beforeCommit: () => captureJumpVisibleState(scrollRef.current, captureAnchor),
      });
    }, [captureAnchor, jumpWindow, scrollRef]);

    if (!jumpWindow.hasMoreAfter) return null;
    return renderJumpEdgeButton('after', jumpWindow, loadLater, () =>
      store.selectionStore.clearTranscriptJump(true),
    );
  }

  return { TopEdge, BottomEdge };
}

function classifyEdgeError(
  direction: 'before' | 'after',
  error: unknown,
): { kind: JumpEdgeErrorKind; message: string } {
  if (error instanceof APIError) {
    if (error.status === 413) {
      return { kind: 'too_large', message: 'Adjacent turn exceeds inline size limit.' };
    }
    if (error.status === 409) {
      return { kind: 'stale', message: 'Transcript changed — Back to latest' };
    }
  }
  return {
    kind: 'retry',
    message:
      direction === 'before'
        ? 'Couldn’t load earlier messages. Retry'
        : 'Couldn’t load later messages. Retry',
  };
}

/**
 * Opens a bounded continuous-scroll jump window centered around `targetId`
 * using the seeked `/transcript/window` endpoint (never full snapshot scans).
 */
export async function openTranscriptJumpWindow(
  store: AppStore,
  sessionId: string,
  epoch: number,
  targetId: number,
  options: TranscriptJumpOptions,
  controller: AbortController,
): Promise<TranscriptJumpResult> {
  try {
    const raw = await store.endpoints.transcriptWindow(
      sessionId,
      {
        anchor: targetId,
        before_turns: JUMP_INITIAL_BEFORE_TURNS,
        after_turns: JUMP_INITIAL_AFTER_TURNS,
      },
      controller.signal,
    );
    if (
      !store.selectionStore.finishTranscriptJumpRequest(controller) ||
      store.selectionStore.generation !== epoch ||
      store.activeSessionId.peek() !== sessionId
    ) {
      return Object.freeze({ ok: false, sessionId, targetId, mode: 'aborted' as const });
    }
    const bodyRev = Number(raw.rev);
    if (!isNonNegInt(bodyRev)) {
      throw new Error('Transcript window response missing revision');
    }
    const minAcceptableRev = Math.max(options.rev ?? 0, sessionRev(store.activeSession.peek()));
    if (bodyRev < minAcceptableRev) {
      return Object.freeze({
        ok: false,
        sessionId,
        targetId,
        mode: 'stale' as const,
        rev: bodyRev,
      });
    }
    const rows = listFrom(raw, 'messages', 'items');
    const turns = splitRawRowsIntoTurns(rows);
    const converted = store.sessionStore.sessionFrom({
      id: sessionId,
      messages: flattenTurnRows(turns),
    }).messages;
    if (!converted.some((message) => messageHasDurableId(message, targetId))) {
      return Object.freeze({
        ok: false,
        sessionId,
        targetId,
        mode: 'not_found' as const,
        rev: bodyRev,
      });
    }

    const windowId = ++nextJumpWindowId;
    const { TopEdge, BottomEdge } = createJumpEdgeComponents(store);

    interface JumpWindowState {
      rev: number;
      turns: readonly JumpWindowTurn[];
      messages: readonly Message[];
      hasMoreBefore: boolean;
      hasMoreAfter: boolean;
      nextBefore: number | null;
      nextAfter: number | null;
      loadingEdge: 'before' | 'after' | null;
      errorEdge: 'before' | 'after' | null;
      errorKind: JumpEdgeErrorKind | null;
      errorMessage: string;
    }

    const makeWindow = (state: JumpWindowState): InternalTranscriptJumpWindow =>
      Object.freeze({
        windowId,
        sessionId,
        targetId,
        ...state,
        messages: Object.freeze(state.messages),
        loadEdge,
        TopEdge,
        BottomEdge,
      });

    const patchWindow = (
      base: InternalTranscriptJumpWindow,
      patch: Partial<JumpWindowState>,
    ): InternalTranscriptJumpWindow =>
      Object.freeze({
        ...base,
        ...patch,
        messages: patch.messages ? Object.freeze(patch.messages) : base.messages,
      });

    const currentOwnedWindow = (): InternalTranscriptJumpWindow | null => {
      if (store.selectionStore.generation !== epoch || store.activeSessionId.peek() !== sessionId) {
        return null;
      }
      const latest =
        store.selectionStore.transcriptJump.peek() as InternalTranscriptJumpWindow | null;
      return latest && latest.windowId === windowId && latest.sessionId === sessionId
        ? latest
        : null;
    };

    let activeEdgeToken = 0;

    async function loadEdge(
      direction: 'before' | 'after',
      edgeOptions?: {
        beforeCommit?: () => { protectedIds?: ReadonlySet<number> } | void;
      },
    ): Promise<'loaded' | 'empty' | 'stale' | 'aborted' | 'error'> {
      const current = currentOwnedWindow();
      if (!current || current.loadingEdge !== null) return 'aborted';
      const cursor = direction === 'before' ? current.nextBefore : current.nextAfter;
      const hasMore = direction === 'before' ? current.hasMoreBefore : current.hasMoreAfter;
      if (!hasMore || !isPosInt(cursor)) return 'empty';

      const edgeToken = ++activeEdgeToken;
      const edgeController = store.selectionStore.beginTranscriptJumpEdgeRequest();
      let edgeReleased = false;
      let edgeOwned = false;
      const releaseEdge = (): boolean => {
        if (!edgeReleased) {
          edgeReleased = true;
          edgeOwned = store.selectionStore.finishTranscriptJumpEdgeRequest(edgeController);
        }
        return edgeOwned;
      };
      const clearLoading = (patch: Partial<JumpWindowState> = {}) => {
        if (edgeToken !== activeEdgeToken) return;
        const latest = currentOwnedWindow();
        if (latest && latest.loadingEdge === direction) {
          store.selectionStore.updateTranscriptJump(
            patchWindow(latest, { loadingEdge: null, ...patch }),
          );
        }
      };
      const onEdgeAbort = () => clearLoading();
      edgeController.signal.addEventListener('abort', onEdgeAbort, { once: true });

      store.selectionStore.updateTranscriptJump(
        patchWindow(current, {
          loadingEdge: direction,
          ...(current.errorEdge === direction
            ? { errorEdge: null, errorKind: null, errorMessage: '' }
            : {}),
        }),
      );

      try {
        const edgeRaw = await store.endpoints.transcriptWindow(
          sessionId,
          direction === 'before'
            ? { before: cursor, turns: JUMP_EDGE_BATCH_TURNS }
            : { after: cursor, turns: JUMP_EDGE_BATCH_TURNS },
          edgeController.signal,
        );
        const owned = releaseEdge();
        const latest = currentOwnedWindow();
        if (!owned || !latest || edgeController.signal.aborted) {
          clearLoading();
          return 'aborted';
        }

        const edgeRev = Number(edgeRaw.rev);
        if (!isNonNegInt(edgeRev)) {
          throw new Error('Transcript window response missing revision');
        }
        if (edgeRev < latest.rev) {
          store.selectionStore.updateTranscriptJump(
            patchWindow(latest, {
              loadingEdge: null,
              errorEdge: direction,
              errorKind: 'stale',
              errorMessage: 'Transcript changed — Back to latest',
            }),
          );
          return 'stale';
        }

        const incomingRows = listFrom(edgeRaw, 'messages', 'items');
        const nextHasMoreBefore =
          direction === 'before' ? Boolean(edgeRaw.has_more_before) : Boolean(latest.hasMoreBefore);
        const nextHasMoreAfter =
          direction === 'after' ? Boolean(edgeRaw.has_more_after) : Boolean(latest.hasMoreAfter);
        const nextBeforeCursor =
          direction === 'before'
            ? isPosInt(edgeRaw.next_before)
              ? edgeRaw.next_before
              : null
            : (latest.nextBefore ?? null);
        const nextAfterCursor =
          direction === 'after'
            ? isPosInt(edgeRaw.next_after)
              ? edgeRaw.next_after
              : null
            : (latest.nextAfter ?? null);

        const captured = edgeOptions?.beforeCommit?.();
        const merged = mergeAndTrimJumpTurns({
          existingTurns: latest.turns,
          incomingRows,
          direction,
          hasMoreBefore: nextHasMoreBefore,
          hasMoreAfter: nextHasMoreAfter,
          nextBefore: nextBeforeCursor,
          nextAfter: nextAfterCursor,
          protectedIds: captured?.protectedIds,
        });

        const nextMessages =
          incomingRows.length > 0 || merged.trimmedBefore > 0 || merged.trimmedAfter > 0
            ? store.sessionStore.sessionFrom({
                id: sessionId,
                messages: flattenTurnRows(merged.turns),
              }).messages
            : latest.messages;

        const stillCurrent = currentOwnedWindow();
        if (!stillCurrent) return 'aborted';
        store.selectionStore.updateTranscriptJump(
          patchWindow(stillCurrent, {
            rev: Math.max(stillCurrent.rev, edgeRev),
            turns: merged.turns,
            messages: nextMessages,
            hasMoreBefore: merged.hasMoreBefore,
            hasMoreAfter: merged.hasMoreAfter,
            nextBefore: merged.nextBefore,
            nextAfter: merged.nextAfter,
            loadingEdge: null,
            errorEdge: null,
            errorKind: null,
            errorMessage: '',
          }),
        );
        return incomingRows.length > 0 ? 'loaded' : 'empty';
      } catch (error) {
        const owned = releaseEdge();
        if (!owned || edgeController.signal.aborted || isAbortError(error)) {
          clearLoading();
          return 'aborted';
        }
        const classified = classifyEdgeError(direction, error);
        clearLoading({
          errorEdge: direction,
          errorKind: classified.kind,
          errorMessage: classified.message,
        });
        return 'error';
      } finally {
        edgeController.signal.removeEventListener('abort', onEdgeAbort);
      }
    }

    const hasMoreBefore = Boolean(raw.has_more_before);
    const hasMoreAfter = Boolean(raw.has_more_after);
    const initialWindow = makeWindow({
      rev: bodyRev,
      turns,
      messages: converted,
      hasMoreBefore,
      hasMoreAfter,
      nextBefore: hasMoreBefore
        ? isPosInt(raw.next_before)
          ? raw.next_before
          : (turns[0]?.startId ?? null)
        : null,
      nextAfter: hasMoreAfter
        ? isPosInt(raw.next_after)
          ? raw.next_after
          : (turns[turns.length - 1]?.endId ?? null)
        : null,
      loadingEdge: null,
      errorEdge: null,
      errorKind: null,
      errorMessage: '',
    });

    store.selectionStore.setTranscriptJump(initialWindow);
    return Object.freeze({
      ok: true,
      sessionId,
      targetId,
      mode: 'window' as const,
      rev: bodyRev,
    });
  } catch (error) {
    store.selectionStore.finishTranscriptJumpRequest(controller);
    if (controller.signal.aborted || isAbortError(error)) {
      return Object.freeze({ ok: false, sessionId, targetId, mode: 'aborted' as const });
    }
    if (error instanceof APIError) {
      if (error.status === 409) {
        return Object.freeze({ ok: false, sessionId, targetId, mode: 'stale' as const });
      }
      if (error.status === 404) {
        return Object.freeze({ ok: false, sessionId, targetId, mode: 'not_found' as const });
      }
      if (error.status === 413) {
        return Object.freeze({ ok: false, sessionId, targetId, mode: 'too_large' as const });
      }
      if (error.status === 501) {
        return Object.freeze({ ok: false, sessionId, targetId, mode: 'unsupported' as const });
      }
    }
    throw error;
  }
}
