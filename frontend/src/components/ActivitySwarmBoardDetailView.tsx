import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks';
import { sessionActivityBoard } from '../api/activity-swarm-board';
import { APIError } from '../api/client';
import type { SwarmBoardDetail, SwarmBoardSummary } from '../api/generated/types';
import { useStore } from '../app/context';
import { plural, relativeEnd } from '../domain/session-activity';
import { Icon } from './Icon';

interface BoardResult {
  scope: string;
  id: string;
  detail?: SwarmBoardDetail;
  error?: 'missing' | 'failed';
}

const localClock = new Intl.DateTimeFormat(undefined, { timeStyle: 'medium' });

function workerTone(name: string): number {
  // Keep numbered workers in sequence and give custom names a stable color across refreshes.
  if (/^[a-z]\d+$/i.test(name)) return Number(name.slice(1)) % 4;
  let tone = 0;
  for (const char of name) tone = (tone * 31 + char.charCodeAt(0)) % 4;
  return tone;
}

export function ActivitySwarmBoardDetailView({
  scope,
  board,
  onBack,
}: {
  scope: string;
  board: SwarmBoardSummary | undefined;
  onBack: () => void;
}) {
  const store = useStore();
  const back = useRef<HTMLButtonElement>(null);
  const [result, setResult] = useState<BoardResult>();
  const { id, post_count: postCount, ended_at: endedAt } = board ?? {};
  const current = result && result.scope === scope && result.id === id ? result : undefined;
  useLayoutEffect(() => back.current?.focus(), []);
  useEffect(() => {
    if (id === undefined) return;
    const request = new AbortController();
    // Keep the existing list mounted during refresh so the overlay retains its scroll.
    void sessionActivityBoard(store.api, scope, id, request.signal)
      .then((detail) => {
        if (request.signal.aborted) return;
        if (detail.id !== id) throw new Error('Swarm board mismatch');
        setResult({ scope, id, detail });
      })
      .catch((error: unknown) => {
        if (request.signal.aborted) return;
        if (error instanceof APIError && [401, 403, 404].includes(error.status)) {
          setResult({ scope, id, error: 'missing' });
          return;
        }
        setResult((previous) => ({
          scope,
          id,
          error: 'failed',
          detail: previous?.scope === scope && previous.id === id ? previous.detail : undefined,
        }));
      });
    return () => request.abort(new DOMException('Swarm board closed or replaced', 'AbortError'));
  }, [store, scope, id, postCount, endedAt]);

  const missing = !board || current?.error === 'missing';
  const detail = current?.detail;
  const summary = board && detail && detail.post_count >= board.post_count ? detail : board;
  const end = board?.ended_at ?? detail?.ended_at;
  const status =
    end !== undefined
      ? `Finished ${relativeEnd(end, Date.now())}`
      : summary && `Running · Started ${localClock.format(summary.started_at)}`;

  return (
    <div class="activity-detail swarm-board-detail">
      <button ref={back} type="button" class="activity-back" onClick={onBack}>
        <Icon name="chevron-left" />
        Back to activity
      </button>
      {missing || !summary ? (
        <p class="activity-notice" role="status">
          Swarm board is no longer available.
        </p>
      ) : (
        <>
          <h3>
            <bdi>{summary.label || 'Swarm board'}</bdi>
          </h3>
          <p class="activity-detail-meta">
            {[plural(summary.workers, 'worker'), plural(summary.post_count, 'post'), status]
              .filter(Boolean)
              .join(' · ')}
          </p>
          {current?.error === 'failed' && (
            <p class="activity-notice" role="status">
              Couldn’t load swarm board posts.{detail && ' Showing the last loaded posts.'}
            </p>
          )}
          {!current && (
            <p class="activity-notice" role="status">
              Loading swarm board…
            </p>
          )}
          {detail &&
            (detail.posts?.length ? (
              <>
                {detail.posts.length < detail.post_count && (
                  <p class="activity-notice">
                    Showing last {detail.posts.length} of {plural(detail.post_count, 'post')}.
                  </p>
                )}
                <ol class="swarm-board-posts" role="list" aria-label="Board posts">
                  {detail.posts.map((post) => {
                    const time = new Date(post.created_at);
                    return (
                      <li key={post.id} class="swarm-board-post">
                        <bdi class="swarm-board-worker" data-tone={workerTone(post.from)}>
                          {post.from}
                        </bdi>
                        <bdi class="swarm-board-agent">
                          {post.to?.length ? `to ${post.to.join(', ')}` : post.agent}
                        </bdi>
                        <time dateTime={time.toISOString()} title={time.toLocaleString()}>
                          {localClock.format(time)}
                        </time>
                        <div class="swarm-board-message" dir="auto">
                          {post.message}
                        </div>
                      </li>
                    );
                  })}
                </ol>
              </>
            ) : (
              <p class="activity-notice">{end === undefined ? 'No posts yet.' : 'No posts.'}</p>
            ))}
        </>
      )}
    </div>
  );
}
