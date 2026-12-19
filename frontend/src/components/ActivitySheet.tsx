import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks';
import type { ActivitySnapshot } from '../api/endpoints';
import { useStore } from '../app/context';
import {
  activityRows,
  activityUncertain,
  chatActivityTime,
  groupActivityRows,
  nextRelativeEnd,
  tokenTotal,
  type ActivityRow,
  type ActivityTime,
} from '../domain/session-activity';
import type { Session } from '../domain/types';
import { Icon } from './Icon';
import { Overlay } from './Overlay';
import { ActivityJobDetailView } from './ActivityJobDetailView';
import './activity.css';

function LifecycleIcon({ name }: { name: string }) {
  return (
    <svg
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      stroke-width="1.75"
      stroke-linecap="round"
      stroke-linejoin="round"
      aria-hidden="true"
      focusable="false"
    >
      {name === 'running' ? (
        <path d="M19.4 8a8 8 0 1 1-4-3.5" />
      ) : name === 'error' ? (
        <>
          <path d="m10.3 4.9-7 12a2 2 0 0 0 1.7 3h14a2 2 0 0 0 1.7-3l-7-12a2 2 0 0 0-3.4 0Z" />
          <path d="M12 9v4m0 3v.1" />
        </>
      ) : (
        <>
          <circle cx="12" cy="12" r="8" />
          {name === 'queued' ? (
            <path d="M12 7v5l3 2" />
          ) : name === 'waiting' ? (
            <path d="M9.5 9v6m5-6v6" />
          ) : name === 'done' ? (
            <path d="m8.5 12 2.5 2.5 4.5-5" />
          ) : name === 'stopped' ? (
            <rect x="9" y="9" width="6" height="6" rx=".8" />
          ) : (
            <path d="M10 9a2 2 0 1 1 3 1.7c-.8.4-1 1-1 1.8m0 3.5v.1" />
          )}
        </>
      )}
    </svg>
  );
}

function TimeColumn({ time }: { time: ActivityTime }) {
  return (
    <>
      <span class="activity-time" data-tone={time.tone} aria-hidden="true">
        {time.duration && <span class="activity-duration">{time.duration}</span>}
        {time.context && <span class="activity-time-context">{time.context}</span>}
      </span>
      <span class="visually-hidden">{time.spoken}</span>
    </>
  );
}

/** The conversation whose activity is shown: its agent heads the subagent list. */
function ActivityRoot({
  session,
  metrics,
  time,
}: {
  session: Session;
  metrics?: ActivitySnapshot['metrics'];
  time?: ActivityTime;
}) {
  const meta = [
    [session.activeProvider, session.activeModel].filter(Boolean).join(':'),
    tokenTotal(metrics),
  ]
    .filter(Boolean)
    .join(' · ');
  return (
    <div class="activity-root">
      <span class="activity-root-icon" aria-hidden="true">
        <Icon name="bot" />
      </span>
      <span class="activity-copy">
        <span class="activity-label">
          <span class="activity-agent">{session.agent || 'chat'}</span>{' '}
          <span class="activity-root-here">this chat</span>
        </span>
        {meta && <span class="activity-meta">{meta}</span>}
      </span>
      {time && (
        <>
          <TimeColumn time={time} />
          <span class="activity-chevron" aria-hidden="true" />
        </>
      )}
    </div>
  );
}

function RowContent({ row }: { row: ActivityRow }) {
  return (
    <>
      <span
        class="activity-state"
        data-tone={row.state.tone}
        data-icon={row.state.icon}
        role="img"
        aria-label={row.state.label}
      >
        <LifecycleIcon name={row.state.icon} />
      </span>
      <span class="activity-copy">
        <span class="activity-label">
          {row.agent && !row.title ? <span class="activity-agent">{row.agent}</span> : row.title}
        </span>
        {(row.subtitle || (row.agent && row.title)) && (
          <span class="activity-meta">
            {row.agent && row.title && <span class="activity-agent">{row.agent}</span>}
            {row.agent && row.title && row.subtitle && ' · '}
            {row.subtitle}
          </span>
        )}
        <span class="visually-hidden">{row.kind === 'job' ? 'Job run' : 'Agent'}</span>
      </span>
      {row.time && <TimeColumn time={row.time} />}
      <span class="activity-chevron" aria-hidden="true">
        {(row.runId || row.sessionId) && <Icon name="chevron-right" />}
      </span>
    </>
  );
}

function SectionTitle({
  title,
  rows,
  nested = false,
}: {
  title: string;
  rows?: ActivityRow[];
  nested?: boolean;
}) {
  const Heading = nested ? 'h4' : 'h3';
  const active = rows?.filter((row) => row.active).length ?? 0;
  const done = rows ? rows.length - active : 0;
  return (
    <Heading class="activity-section-title">
      <span>{title}</span>
      {(active > 0 || done > 0) && (
        <span class="activity-section-count">
          <span class="visually-hidden">, </span>
          {[active && `${active} active`, done && `${done} done`].filter(Boolean).join(' · ')}
        </span>
      )}
    </Heading>
  );
}

const earlierLimit = 3;

function visibleRows(rows: ActivityRow[], collapsed: boolean): ActivityRow[] {
  return collapsed ? rows.slice(0, earlierLimit) : rows;
}

function ActivityGroup({
  title,
  rows,
  renderRow,
  onReveal,
  jobSubgroup,
  showCount,
}: {
  title: string;
  rows: ActivityRow[];
  renderRow: (row: ActivityRow) => preact.ComponentChild;
  onReveal?: (first: ActivityRow) => void;
  jobSubgroup?: boolean;
  showCount?: boolean;
}) {
  if (!rows.length) return null;
  const remaining = onReveal ? Math.max(0, rows.length - earlierLimit) : 0;
  return (
    <section
      aria-label={jobSubgroup ? `Jobs, ${title}` : title}
      class={title === 'Earlier' ? 'activity-earlier' : undefined}
    >
      <SectionTitle title={title} rows={showCount ? rows : undefined} nested={jobSubgroup} />
      <div class="activity-rows">{visibleRows(rows, Boolean(onReveal)).map(renderRow)}</div>
      {remaining > 0 && (
        <button
          type="button"
          class="activity-more"
          aria-label={`Show ${remaining} more earlier ${jobSubgroup ? 'jobs' : 'subagents'}`}
          onClick={() => onReveal?.(rows[earlierLimit])}
        >
          Show {remaining} more
        </button>
      )}
    </section>
  );
}

function nextEndRefresh(rows: ActivityRow[], now: number): number {
  let next = Infinity;
  for (const row of rows) {
    if (!row.active && row.endedAt !== undefined) {
      next = Math.min(next, nextRelativeEnd(row.endedAt, now));
    }
  }
  return next;
}

export function ActivitySheet({ onClose }: { onClose: () => void }) {
  const store = useStore();
  const childStore = store.childSessionStore;
  const scope = childStore.activitySessionId.value;
  const snapshot = childStore.activity.value;
  const scopedSnapshot = snapshot?.session_id === scope ? snapshot : null;
  const chat = scopedSnapshot?.active;
  const session = store.activeSession.value;
  const showRoot = session?.id === scope && !store.draftActive.value;
  const anchor = chat?.turn_started_at;
  const turnLabel = chat?.live && !chat.live.before_turn ? 'This turn' : 'Last turn';
  const [selectedRun, setSelectedRun] = useState<{
    scope: string;
    runId: string;
    key: string;
  } | null>(null);
  const run = selectedRun?.scope === scope ? selectedRun : null;
  const [expanded, setExpanded] = useState<Partial<Record<ActivityRow['kind'], string>>>({});
  const expansionKey = `${scope}:${anchor}`;
  const focusRows = useRef(new Map<string, HTMLElement>());
  const pendingFocus = useRef('');
  useLayoutEffect(() => {
    if (!run && pendingFocus.current) {
      focusRows.current.get(pendingFocus.current)?.focus();
      pendingFocus.current = '';
    }
  });
  // The tick requests a render; polls and visibility changes also sample the
  // current time, rather than reusing a timestamp from when the sheet opened.
  const [, setNow] = useState(Date.now);
  const now = Date.now();
  const chatTime = showRoot && chat ? chatActivityTime(chat, now) : undefined;
  const rows = activityRows(scopedSnapshot, now);
  const agents = groupActivityRows(
    rows.filter((row) => row.kind === 'agent'),
    anchor,
  );
  const jobs = groupActivityRows(
    rows.filter((row) => row.kind === 'job'),
    anchor,
  );
  const agentsExpanded = expanded.agent === expansionKey;
  const jobsExpanded = expanded.job === expansionKey;
  const displayedAgents = [...agents.turn, ...visibleRows(agents.earlier, !agentsExpanded)];
  const displayedJobs = [...jobs.turn, ...visibleRows(jobs.earlier, !jobsExpanded)];
  const activityStale = childStore.activityStale.value;
  const uncertain = activityUncertain(scopedSnapshot, activityStale);
  const ticking =
    !run &&
    (chatTime?.advancing === true ||
      displayedAgents.some((row) => row.time?.advancing) ||
      displayedJobs.some((row) => row.time?.advancing));
  const refreshAt =
    run || ticking
      ? Infinity
      : Math.min(nextEndRefresh(displayedAgents, now), nextEndRefresh(displayedJobs, now));
  useEffect(() => {
    if (!ticking && refreshAt === Infinity) return;
    let cancelTimer: (() => void) | undefined;
    const tick = () => {
      if (document.visibilityState === 'visible') setNow(Date.now());
    };
    const schedule = () => {
      cancelTimer?.();
      if (document.visibilityState !== 'visible') return;
      if (ticking) {
        const timer = window.setInterval(tick, 1000);
        cancelTimer = () => window.clearInterval(timer);
      } else {
        // Timers are monotonic; a coarse or adjusted wall clock can still be
        // short of the boundary, and an unchanged render would not re-arm.
        const timer = window.setTimeout(
          () => (Date.now() < refreshAt ? schedule() : tick()),
          Math.max(0, refreshAt - Date.now()),
        );
        cancelTimer = () => window.clearTimeout(timer);
      }
    };
    const onVisibility = () => {
      tick();
      schedule();
    };
    schedule();
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      cancelTimer?.();
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, [ticking, refreshAt]);
  const reveal = (row: ActivityRow) => {
    pendingFocus.current = row.key;
    setExpanded((previous) => ({ ...previous, [row.kind]: expansionKey }));
  };
  const openSession = (id: string) => {
    onClose();
    const session = store.sessions.peek().find((entry) => entry.id === id);
    if (session) void store.selectSession(session);
    else void store.resolveAndSelectSession(id, false, { newChatOnMiss: false });
  };
  const renderRow = (row: ActivityRow) => {
    const bind = (element: HTMLElement | null) => {
      if (element) focusRows.current.set(row.key, element);
      else focusRows.current.delete(row.key);
    };
    return row.runId || row.sessionId ? (
      <button
        type="button"
        class="activity-row"
        key={row.key}
        ref={bind}
        onClick={() =>
          row.runId
            ? setSelectedRun({ scope, runId: row.runId, key: row.key })
            : openSession(row.sessionId!)
        }
      >
        <RowContent row={row} />
      </button>
    ) : (
      <div class="activity-row" key={row.key} ref={bind} tabIndex={-1}>
        <RowContent row={row} />
      </div>
    );
  };
  return (
    <Overlay title="Activity" className="activity-panel" onClose={onClose} focusContent={false}>
      {run ? (
        <ActivityJobDetailView
          key={`${scope}:${run.runId}`}
          scope={scope}
          runId={run.runId}
          onBack={() => {
            pendingFocus.current = run.key;
            setSelectedRun(null);
          }}
          openSession={openSession}
        />
      ) : (
        <>
          {showRoot && (
            <ActivityRoot session={session} metrics={scopedSnapshot?.metrics} time={chatTime} />
          )}
          <div class="activity-list">
            <ActivityGroup
              title={anchor === undefined ? 'Subagents' : turnLabel}
              rows={agents.turn}
              renderRow={renderRow}
              showCount={!uncertain}
            />
            <ActivityGroup
              title="Earlier"
              rows={agents.earlier}
              renderRow={renderRow}
              showCount={!uncertain}
              onReveal={agentsExpanded ? undefined : reveal}
            />
            {anchor === undefined ? (
              <ActivityGroup
                title="Jobs"
                rows={jobs.turn}
                renderRow={renderRow}
                showCount={!uncertain}
              />
            ) : (
              (jobs.turn.length > 0 || jobs.earlier.length > 0) && (
                <section aria-label="Jobs">
                  <SectionTitle
                    title="Jobs"
                    rows={uncertain ? undefined : [...jobs.turn, ...jobs.earlier]}
                  />
                  <ActivityGroup
                    title={turnLabel}
                    rows={jobs.turn}
                    renderRow={renderRow}
                    jobSubgroup
                  />
                  <ActivityGroup
                    title="Earlier"
                    rows={jobs.earlier}
                    renderRow={renderRow}
                    jobSubgroup
                    onReveal={jobsExpanded ? undefined : reveal}
                  />
                </section>
              )
            )}
          </div>
          {!rows.length && (
            <p class="activity-notice">
              {uncertain
                ? 'Related activity could not be fully determined.'
                : 'No related activity in this snapshot.'}
            </p>
          )}
          {activityStale && (
            <p class="activity-notice" role="status">
              Activity could not be refreshed.{scopedSnapshot && ' Showing the last snapshot.'}
            </p>
          )}
          {scopedSnapshot?.agents_availability === 'unavailable' && (
            <p class="activity-notice">Agent activity is unavailable.</p>
          )}
          {scopedSnapshot?.jobs_availability === 'unavailable' &&
            Boolean(scopedSnapshot.jobs?.length || scopedSnapshot.jobs_partial) && (
              <p class="activity-notice">
                Job activity is unavailable. Agent activity is still shown.
              </p>
            )}
          {(scopedSnapshot?.agents_partial || scopedSnapshot?.jobs_partial) && (
            <p class="activity-notice">
              This is a bounded snapshot; some related activity may not be included.
            </p>
          )}
        </>
      )}
    </Overlay>
  );
}
