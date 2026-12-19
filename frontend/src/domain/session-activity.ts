import type { ActivitySnapshot, StatsChild } from '../api/endpoints';
import type { SessionActivityActiveTime } from '../api/generated/types';
import { displayLabel } from './display-label';

const plain = (value: string | undefined) => (value || '').replace(/\s+/g, ' ').trim();
const short = (value: string, max = 76) =>
  value.length <= max ? value : `${value.slice(0, max - 1).replace(/\s+\S*$/, '')}…`;
const instructional =
  /\b(?:READ[- ]ONLY|PLANNING ONLY|user (?:asks|selected)|Your Mission|you are|parent will|prior .*worker|do not|no code edits|implement request fully|task context)\b/i;

/** The agent's configured name as written (`developer`, `codebase`), or '' when unknown. */
export function agentName(child: StatsChild): string {
  const prefixed = child.title.match(/^\s*@([^:]+):/);
  return plain(child.agent || prefixed?.[1]).replace(/^@/, '');
}

/**
 * Short task summary, or '' when only an injected task/system prompt is
 * available: those are never used as row bodies.
 */
export function taskSummary(child: StatsChild): string {
  const title = plain(child.title).replace(/^@[^:]+:\s*/, '');
  const summary = plain(child.task_summary);
  if (summary && summary.length <= 76 && !instructional.test(summary)) return summary;
  if (title && title.length <= 76 && !instructional.test(title)) return title;
  const file = `${title} ${summary}`.match(
    /\b(?:[\w.-]+\/)+[\w.-]+\.(?:[cm]?[jt]sx?|go|rb|py|rs|html|css|sql)\b/,
  );
  return file ? short(file[0], 60) : '';
}

export function statePresentation(state: string, live = false) {
  const code = plain(state).toLowerCase().replace(/[ -]/g, '_');
  if (/^(?:error|failed|failure|timed_out|timeout)$/.test(code))
    return {
      icon: 'error',
      tone: 'error',
      label: code.includes('time') ? 'Timed out' : 'Failed',
      active: false,
    };
  if (/^(?:waiting.*|pending_approval|awaiting.*|blocked|paused|input_required)$/.test(code))
    return {
      icon: 'waiting',
      tone: 'waiting',
      label: /approval/.test(code) ? 'Needs approval' : 'Waiting',
      active: true,
    };
  if (/^(?:queued|pending|scheduled)$/.test(code))
    return {
      icon: 'queued',
      tone: 'quiet',
      label: code === 'scheduled' ? 'Scheduled' : 'Queued',
      active: true,
    };
  if (/^(?:cancel_requested|cancelling|stopping)$/.test(code))
    return { icon: 'stopped', tone: 'waiting', label: 'Stopping', active: true };
  if (/^(?:complete|completed|succeeded|success|finished|turn_limit)$/.test(code))
    return {
      icon: 'done',
      tone: 'done',
      label: code === 'turn_limit' ? 'Turn limit reached' : 'Completed',
      active: false,
    };
  if (/^(?:interrupted|cancelled|canceled|stopped|skipped)$/.test(code))
    return {
      icon: 'stopped',
      tone: 'quiet',
      label: code === 'interrupted' ? 'Interrupted' : code === 'skipped' ? 'Skipped' : 'Stopped',
      active: false,
    };
  if (/^(?:active|running|starting|claimed|connecting)$/.test(code) && live)
    return {
      icon: 'running',
      tone: 'running',
      label: /^(starting|claimed|connecting)$/.test(code) ? 'Starting' : 'Running',
      active: true,
    };
  return { icon: 'unknown', tone: 'quiet', label: 'Status unknown', active: live };
}

function timestamp(value?: number): number | undefined {
  return value && Number.isFinite(value) ? (value < 1e11 ? value * 1000 : value) : undefined;
}

const minute = 60_000;
const hour = 60 * minute;
const day = 24 * hour;

function formatDuration(ms: number): string {
  const seconds = Math.floor(ms / 1000);
  const hours = Math.floor(seconds / 3600),
    minutes = Math.floor(seconds / 60) % 60;
  return hours
    ? `${hours}h ${minutes}m`
    : seconds >= 60
      ? `${minutes}m ${seconds % 60}s`
      : `${seconds}s`;
}

function plural(value: number, unit: string): string {
  return `${value} ${unit}${value === 1 ? '' : 's'}`;
}

function spokenDuration(ms: number, live: boolean): string {
  const seconds = live ? Math.round(ms / minute) * 60 : Math.floor(ms / 1000);
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor(seconds / 60) % 60;
  const remaining = seconds % 60;
  return (
    [
      hours && plural(hours, 'hour'),
      minutes && plural(minutes, 'minute'),
      !hours && remaining && plural(remaining, 'second'),
    ]
      .filter(Boolean)
      .join(' ') || (live ? '0 minutes' : '0 seconds')
  );
}

export function activeDuration(active: SessionActivityActiveTime, now: number): number {
  const { live } = active;
  if (!live) return active.total_ms;
  const delta = live.blocked ? 0 : Math.max(0, now - live.active_as_of);
  return active.total_ms + live.active_ms + delta;
}

const endDate = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium' });
const startClock = new Intl.DateTimeFormat(undefined, { timeStyle: 'short', hourCycle: 'h23' });

/** End dates in a local, human-readable form, refreshed by the caller on render. */
export function relativeEnd(value: number | undefined, now: number, spoken = false): string {
  const end = timestamp(value);
  if (end === undefined) return '';
  const age = now - end;
  if (age < minute) return 'just now';
  if (age < hour) {
    const minutes = Math.floor(age / minute);
    return `${spoken ? plural(minutes, 'minute') : `${minutes}m`} ago`;
  }
  if (age < day) {
    const hours = Math.floor(age / hour);
    return `${spoken ? plural(hours, 'hour') : `${hours}h`} ago`;
  }
  return endDate.format(end);
}

/** The next time a relative end label changes, or Infinity for a fixed date. */
export function nextRelativeEnd(endedAt: number, now: number): number {
  const age = now - endedAt;
  if (age < minute) return endedAt + minute;
  if (age < hour) return endedAt + (Math.floor(age / minute) + 1) * minute;
  if (age < day) return endedAt + (Math.floor(age / hour) + 1) * hour;
  return Infinity;
}

export interface ActivityTime {
  duration: string;
  context: string;
  spoken: string;
  advancing: boolean;
  tone?: 'running' | 'waiting';
}

export function chatActivityTime(active: SessionActivityActiveTime, now: number): ActivityTime {
  const total = activeDuration(active, now);
  const { live } = active;
  if (!live || live.before_turn) {
    const turns = active.turns > 0 ? plural(active.turns, 'turn') : '';
    return {
      duration: formatDuration(total),
      context: turns ? `total · ${turns}` : 'total',
      spoken: `${spokenDuration(total, Boolean(live))} of work total${turns ? ` across ${turns}` : ''}.`,
      advancing: !!live && !live.blocked,
    };
  }
  const anchored = active.turn_started_at !== undefined;
  const elapsed = anchored ? Math.max(0, total - active.turn_base_ms) : total;
  const duration = formatDuration(elapsed);
  const formattedTotal = formatDuration(total);
  const showTotal = anchored && duration !== formattedTotal;
  const spokenElapsed = spokenDuration(elapsed, true);
  const spokenTotal = showTotal ? spokenDuration(total, true) : '';
  const work = `${spokenElapsed} of work ${anchored ? 'this turn' : 'total'}`;
  const { blocked } = live;
  const wait = 'waiting for you';
  const spokenContext = blocked
    ? `, ${wait}`
    : spokenTotal && spokenTotal !== spokenElapsed
      ? `, ${spokenTotal} total`
      : '';
  return {
    duration,
    context: blocked ? wait : !anchored ? 'total' : showTotal ? `${formattedTotal} total` : '',
    spoken: `${work}${spokenContext}.`,
    advancing: !blocked,
    tone: blocked ? 'waiting' : 'running',
  };
}

function rowTime(
  startedAt: number | undefined,
  endedAt: number | undefined,
  live: boolean,
  now: number,
  options: {
    active?: SessionActivityActiveTime;
    approximate?: boolean;
    waiting?: string;
    job?: boolean;
  },
): ActivityTime | undefined {
  const start = timestamp(startedAt);
  const end = live ? now : timestamp(endedAt);
  const wall =
    start === undefined || end === undefined || (!live && end < start)
      ? undefined
      : Math.max(0, end - start);
  const { active } = options;
  // A finished row displays credited work only, even if its snapshot still includes a live sample.
  const ms = active ? (live ? activeDuration(active, now) : active.total_ms) : wall;
  const liveSample = live ? active?.live : undefined;
  const advancing = active ? !!liveSample && !liveSample.blocked : live && wall !== undefined;
  const approximate = !active && options.approximate;
  const context = live
    ? options.waiting ||
      (!options.job && start !== undefined ? `since ${startClock.format(start)}` : '')
    : relativeEnd(endedAt, now);
  if (ms === undefined && !context) return undefined;
  const duration = ms === undefined ? '' : `${approximate ? '~' : ''}${formatDuration(ms)}`;
  const work =
    ms === undefined
      ? ''
      : `${approximate ? 'About ' : ''}${spokenDuration(ms, live)} ${active ? 'of work' : 'elapsed'}`;
  const spoken = [work, live ? context : relativeEnd(endedAt, now, true)].filter(Boolean);
  return {
    duration,
    context,
    spoken: `${spoken.join(', ')}.`,
    advancing,
    tone: live ? (options.waiting ? 'waiting' : 'running') : undefined,
  };
}

type TokenCounters = Pick<
  StatsChild,
  'input_tokens' | 'output_tokens' | 'cached_input_tokens' | 'cache_write_tokens'
>;

/** Compact token total, e.g. "8.5k tokens"; empty when any counter is unusable. */
export function tokenTotal(metrics: TokenCounters | undefined): string {
  if (!metrics) return '';
  // Core counters are disjoint. Reasoning and provider totals are not added again.
  const counters = [
    metrics.input_tokens,
    metrics.output_tokens,
    metrics.cached_input_tokens,
    metrics.cache_write_tokens,
  ];
  if (!counters.every((value) => Number.isSafeInteger(value) && value >= 0)) return '';
  const total = counters.reduce((a, b) => a + b, 0);
  const compact =
    total >= 1e6
      ? `${Number((total / 1e6).toFixed(1))}M`
      : total >= 1e3
        ? `${Number((total / 1e3).toFixed(1))}k`
        : String(total);
  return `${compact} tokens`;
}

function agentState(child: StatsChild) {
  const state = statePresentation(child.state, child.live);
  if (!child.live || !state.active) return state;
  if (child.pending_asks) return statePresentation('waiting_for_user', true);
  if (child.attention || child.active?.live?.blocked) {
    return statePresentation('pending_approval', true);
  }
  return state;
}

export interface ActivityRow {
  key: string;
  kind: 'agent' | 'job';
  title: string;
  /** Configured agent name for agent rows; shown beside the task summary. */
  agent?: string;
  subtitle: string;
  sessionId?: string;
  runId?: string;
  active: boolean;
  endedAt?: number;
  time?: ActivityTime;
  state: ReturnType<typeof statePresentation>;
}

export { activeExecutionCount, activityUncertain } from './session-activity-summary';

/** An absent anchor leaves all rows together, including untimed history. */
export function groupActivityRows(rows: ActivityRow[], anchor: number | undefined) {
  const turn: ActivityRow[] = [];
  const earlier: ActivityRow[] = [];
  for (const row of rows) {
    const current =
      anchor === undefined || row.active || (row.endedAt !== undefined && row.endedAt >= anchor);
    (current ? turn : earlier).push(row);
  }
  return { turn, earlier };
}

/**
 * The current assignment heads an agent row, then the safe summary. Repeated
 * labels are legal; duplicates gain their summary rather than implying identity.
 */
function agentTitles(children: StatsChild[]): string[] {
  const labels = children.map((child) => displayLabel(child.label));
  return children.map((child, index) => {
    const label = labels[index];
    const summary = taskSummary(child);
    if (!label) return summary;
    const repeated = labels.filter((other) => other === label).length > 1;
    return repeated && summary && summary !== label ? `${label} · ${summary}` : label;
  });
}

export function activityRows(snapshot: ActivitySnapshot | null, now = Date.now()): ActivityRow[] {
  if (!snapshot) return [];
  const children = (snapshot.agents || []).filter((child) => child.kind !== 'skill_run');
  const titles = agentTitles(children);
  const agents: ActivityRow[] = children.map((child, index) => {
    const live = child.live === true;
    const state = agentState(child);
    return {
      key: `agent:${child.session_id}`,
      kind: 'agent',
      title: titles[index],
      agent: agentName(child) || 'agent',
      subtitle: [plain(child.model), tokenTotal(child)].filter(Boolean).join(' · '),
      sessionId: child.session_id,
      state,
      active: live,
      endedAt: timestamp(child.ended_at),
      time: rowTime(child.started_at, child.ended_at, live, now, {
        active: child.active,
        approximate: child.approximate_times,
        waiting: state.icon === 'waiting' ? state.label.toLowerCase() : undefined,
      }),
    };
  });
  const jobs: ActivityRow[] = (snapshot.jobs || []).map((job) => {
    const live = ['queued', 'claimed', 'running', 'cancel_requested'].includes(job.status);
    return {
      key: `job:${job.job_id}:${job.run_id}`,
      kind: 'job',
      title: short(plain(job.title)) || 'Job',
      subtitle: [plain(job.model), 'Job'].filter(Boolean).join(' · '),
      sessionId: job.session_id,
      runId: job.run_id,
      state: statePresentation(job.status, live),
      active: live,
      endedAt: timestamp(job.ended_at),
      time: rowTime(job.started_at, job.ended_at, live, now, { job: true }),
    };
  });
  return [...agents, ...jobs].sort((a, b) => Number(b.active) - Number(a.active));
}
