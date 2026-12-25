import { describe, expect, it } from 'vitest';
import { activityCell, activityChild, activitySnapshot } from '../test/activity-fixtures';
import {
  activityRows,
  chatActivityTime,
  groupActivityRows,
  relativeEnd,
  tokenTotal,
  agentName,
  statePresentation,
  taskSummary,
} from './session-activity';

describe('native session activity presentation', () => {
  it('uses short task summaries, never injected prompt dumps or personal model aliases', () => {
    expect(taskSummary(activityChild())).toBe('Fix navigation');
    expect(
      taskSummary(
        activityChild({
          title: '@reviewer: Your Mission: do not edit any code',
          task_summary: 'You are a worker. Read all files.',
        }),
      ),
    ).toBe('');
    expect(
      taskSummary(
        activityChild({
          title: 'Your Mission: do not edit code',
          task_summary: 'Read frontend/src/main.tsx before continuing',
        }),
      ),
    ).toBe('Read frontend/src/main.tsx before continuing');
    expect(activityRows(activitySnapshot())[0].subtitle).toContain('provider:real-model');
  });

  it('names each agent row by its configured agent, separate from the task', () => {
    expect(agentName(activityChild({ agent: 'codebase' }))).toBe('codebase');
    expect(agentName(activityChild({ agent: '', title: '@reviewer: Check diff' }))).toBe(
      'reviewer',
    );
    const [row] = activityRows(
      activitySnapshot({
        agents: [activityChild({ agent: 'codebase', model: '', title: 'You are a worker' })],
      }),
    );
    expect(row).toMatchObject({ agent: 'codebase', title: '' });
    expect(row.subtitle).not.toMatch(/codebase|Codebase/);
  });

  it('adds only the four disjoint usage counters', () => {
    expect(tokenTotal(activityChild())).toBe('1k tokens');
    expect(tokenTotal(activityChild({ input_tokens: NaN }))).toBe('');
  });

  it.each([
    ['active', true, 'Running', true],
    ['active', false, 'Status unknown', false],
    ['waiting_for_user', true, 'Waiting', true],
    ['cancel_requested', true, 'Stopping', true],
    ['queued', false, 'Queued', true],
    ['turn_limit', false, 'Turn limit reached', false],
    ['error', true, 'Failed', false],
    ['interrupted', false, 'Interrupted', false],
    ['timed_out', false, 'Timed out', false],
    ['complete', false, 'Completed', false],
  ])('presents lifecycle %s (%s) accurately', (code, live, label, active) => {
    expect(statePresentation(code, live)).toMatchObject({ label, active });
  });

  it('keeps exact job runs, active-first ordering and only trusted session links', () => {
    const rows = activityRows(
      activitySnapshot({
        agents: [
          activityChild({ live: false, state: 'complete' }),
          activityChild({ session_id: 'waiting', pending_asks: 1 }),
        ],
        jobs: [
          {
            job_id: 'j1',
            run_id: 'r1',
            title: 'Remote run',
            status: 'running',
            model: 'actual-job-model',
          },
          {
            job_id: 'j1',
            run_id: 'r2',
            title: 'Local run',
            status: 'complete',
            session_id: 'trusted-local',
          },
        ],
      }),
    );
    expect(rows.map((row) => row.key)).toEqual([
      'agent:waiting',
      'job:j1:r1',
      'agent:child',
      'job:j1:r2',
    ]);
    expect(rows[0].state.label).toBe('Waiting');
    expect(rows[1].sessionId).toBeUndefined();
    expect(rows[1].subtitle).toBe('actual-job-model · Job');
    expect(rows[1].subtitle).not.toContain('tokens');
    expect(rows[3].sessionId).toBe('trusted-local');
  });
});

describe('authoritative execution counting', () => {
  it('counts only live agents and jobs, deduplicates local sessions, and ignores scripts and durable state handoffs', async () => {
    const { activeExecutionCount } = await import('./session-activity-summary');
    const snapshot = activitySnapshot({
      agents: [
        activityChild({ state: 'complete', live: true }),
        activityChild({ session_id: 'queued', state: 'queued', live: false }),
        activityChild({ session_id: 'skill', kind: 'skill_run', live: true }),
      ],
      jobs: [
        {
          job_id: 'j',
          run_id: 'r',
          title: 'Same execution',
          status: 'running',
          session_id: 'child',
        },
        { job_id: 'j', run_id: 'r2', title: 'Remote execution', status: 'queued' },
      ],
    });
    snapshot.cells = [activityCell()];
    expect(activeExecutionCount(snapshot)).toBe(2);
    expect(activityRows(snapshot).find((row) => row.key === 'agent:child')?.active).toBe(true);
    expect(activityRows(snapshot).find((row) => row.key === 'agent:queued')?.active).toBe(false);
    expect(activityRows(snapshot).find((row) => row.key === 'agent:skill')).toBeUndefined();
  });
});

const now = Date.UTC(2026, 10, 30, 5, 0);
const minute = 60_000;
const active = {
  total_ms: 300_000,
  turns: 2,
  turn_base_ms: 300_000,
  turn_started_at: now - 10 * minute,
};
const live = { active_ms: 236_000, active_as_of: now - 4_000, blocked: false };

function agentTime(patch: Parameters<typeof activityChild>[0]) {
  return activityRows(activitySnapshot({ agents: [activityChild(patch)] }), now)[0];
}

describe('Activity time columns', () => {
  it('shows time worked this turn and total, then freezes on user input', () => {
    expect(chatActivityTime({ ...active, live }, now)).toEqual({
      duration: '4m 0s',
      context: '9m 0s total',
      spoken: '4 minutes of work this turn, 9 minutes total.',
      advancing: true,
      tone: 'running',
    });
    const paused = { ...active, live: { ...live, blocked: true } };
    expect(chatActivityTime(paused, now + minute)).toEqual({
      duration: '3m 56s',
      context: 'waiting for you',
      spoken: '4 minutes of work this turn, waiting for you.',
      advancing: false,
      tone: 'waiting',
    });
  });

  it.each([
    { priorMs: 0, context: '', label: 'identical durations' },
    { priorMs: 500, context: '', label: 'identical formatted durations' },
    { priorMs: 3_000, context: '40s total', label: 'identical spoken durations only' },
  ])('does not repeat $label', ({ priorMs, context }) => {
    const firstTurn = {
      total_ms: priorMs,
      turns: 1,
      turn_base_ms: priorMs,
      turn_started_at: now - minute,
      live: { active_ms: 37_000, active_as_of: now, blocked: false },
    };
    expect(chatActivityTime(firstTurn, now)).toMatchObject({
      duration: '37s',
      context,
      spoken: '1 minute of work this turn.',
    });
    const paused = { ...firstTurn, live: { ...firstTurn.live, blocked: true } };
    expect(chatActivityTime(paused, now)).toMatchObject({
      duration: '37s',
      context: 'waiting for you',
      spoken: '1 minute of work this turn, waiting for you.',
    });
  });

  it.each([
    {
      blocked: false,
      duration: '9m 0s',
      context: 'total',
      spoken: '9 minutes of work total.',
      tone: 'running',
    },
    {
      blocked: true,
      duration: '8m 56s',
      context: 'waiting for you',
      spoken: '9 minutes of work total, waiting for you.',
      tone: 'waiting',
    },
  ])('shows a live total without a turn anchor (blocked: $blocked)', ({ blocked, ...expected }) => {
    const wake = {
      total_ms: active.total_ms,
      turns: 0,
      turn_base_ms: 0,
      live: { ...live, blocked },
    };
    expect(chatActivityTime(wake, now)).toMatchObject({ ...expected, advancing: !blocked });
  });

  it.each([
    { blocked: false, duration: '9m 0s', advancing: true },
    { blocked: true, duration: '8m 56s', advancing: false },
  ])(
    'keeps pre-turn work in the chat total (blocked: $blocked)',
    ({ blocked, duration, advancing }) => {
      const timing = {
        ...active,
        turn_started_at: now - 1_000,
        live: { ...live, before_turn: true, blocked },
      };
      const time = chatActivityTime(timing, now);
      expect(time).toMatchObject({ duration, context: 'total · 2 turns', advancing });
      expect(time.tone).toBeUndefined();
      expect(time.spoken).toBe('9 minutes of work total across 2 turns.');
      expect(chatActivityTime(timing, now + minute).duration).toBe(blocked ? duration : '10m 0s');
    },
  );

  it('shows credited idle totals', () => {
    expect(chatActivityTime(active, now)).toMatchObject({
      duration: '5m 0s',
      context: 'total · 2 turns',
    });
  });

  it.each([0, -1])('does not show a turn count for %i timed turns', (turns) => {
    expect(chatActivityTime({ ...active, turns }, now)).toMatchObject({
      duration: '5m 0s',
      context: 'total',
      spoken: '5 minutes of work total.',
    });
    expect(chatActivityTime({ total_ms: 0, turns, turn_base_ms: 0 }, now)).toMatchObject({
      duration: '0s',
      context: 'total',
      spoken: '0 seconds of work total.',
    });
  });

  it.each([
    { credited: 300_000, total: '8m 56s total' },
    { credited: 0, total: '' },
  ])(
    'retains sampled time under browser clock lag with $credited ms of prior work',
    ({ credited, total }) => {
      const timing = {
        total_ms: credited,
        turns: 1,
        turn_base_ms: credited,
        turn_started_at: active.turn_started_at,
        live: { ...live, active_as_of: now + 600_000 },
      };
      expect(chatActivityTime(timing, now)).toMatchObject({ duration: '3m 56s', context: total });
    },
  );

  it('shows a resumed subagent’s cumulative work and current run start', () => {
    const row = agentTime({ active: { ...active, live }, started_at: now - 10 * minute });
    expect(row.subtitle).toBe('provider:real-model · 1k tokens');
    expect(row.time).toMatchObject({
      duration: '9m 0s',
      context: expect.stringMatching(/^since \d{2}:\d{2}$/),
      tone: 'running',
    });
    expect(row.time?.spoken).toMatch(/^9 minutes of work, since /);
  });

  it('identifies approvals from attention and preserves older delegated questions', () => {
    const blocked = { ...active, live: { ...live, blocked: true } };
    expect(agentTime({ active: blocked, attention: true })).toMatchObject({
      state: { label: 'Needs approval' },
      time: { duration: '8m 56s', context: 'needs approval', tone: 'waiting' },
    });
    expect(agentTime({ active: blocked, attention: true, pending_asks: 1 })).toMatchObject({
      state: { label: 'Waiting' },
      time: { context: 'waiting' },
    });
  });

  it.each([true, false])(
    'shows a background child approval when child attention is %s and the parent is idle',
    (attention) => {
      const [blocked, running] = activityRows(
        activitySnapshot({
          active,
          agents: [
            activityChild({ attention, active: { ...active, live: { ...live, blocked: true } } }),
            activityChild({ session_id: 'unblocked', active: { ...active, live } }),
          ],
        }),
        now,
      );
      expect(blocked).toMatchObject({
        state: { label: 'Needs approval' },
        time: { duration: '8m 56s', context: 'needs approval', tone: 'waiting' },
      });
      expect(running).toMatchObject({
        state: { label: 'Running' },
        time: { duration: '9m 0s', tone: 'running' },
      });
    },
  );

  it('shows approval from child attention even when the server omits its live sample', () => {
    expect(agentTime({ active, attention: true })).toMatchObject({
      state: { label: 'Needs approval' },
      time: { duration: '5m 0s', context: 'needs approval', tone: 'waiting' },
    });
  });

  it.each(['complete', 'error'])(
    'shows the subagent active total and relative end for %s',
    (state) => {
      expect(
        agentTime({
          live: false,
          state,
          attention: true,
          active,
          started_at: now - 10 * minute,
          ended_at: now - minute,
        }).time,
      ).toEqual({
        duration: '5m 0s',
        context: '1m ago',
        spoken: '5 minutes of work, 1 minute ago.',
        advancing: false,
        tone: undefined,
      });
    },
  );

  it('uses only credited time for a finished child even if a live sample is present', () => {
    const row = activityChild({
      live: false,
      state: 'complete',
      active: { ...active, live },
      ended_at: now - minute,
    });
    const snapshot = activitySnapshot({ agents: [row] });
    const time = activityRows(snapshot, now)[0].time;
    expect(time).toMatchObject({
      duration: '5m 0s',
      context: '1m ago',
      spoken: '5 minutes of work, 1 minute ago.',
      advancing: false,
      tone: undefined,
    });
    expect(activityRows(snapshot, now + 1000)[0].time).toEqual(time);
  });

  it('uses exact or approximate wall time only when a subagent is untimed', () => {
    const history = { live: false, state: 'complete', started_at: now - 65_000, ended_at: now };
    expect(agentTime(history).time).toMatchObject({ duration: '1m 5s', context: 'just now' });
    expect(agentTime({ ...history, approximate_times: true }).time).toMatchObject({
      duration: '~1m 5s',
      spoken: 'About 1 minute 5 seconds elapsed, just now.',
    });
    expect(
      agentTime({
        ...history,
        approximate_times: true,
        active: { total_ms: 0, turns: 0, turn_base_ms: 0 },
      }).time,
    ).toMatchObject({ duration: '0s' });
  });

  it('uses live wall time for jobs even when the chat is blocked, and shows their relative end once done', () => {
    const [running, done] = activityRows(
      activitySnapshot({
        active: { ...active, live: { ...live, blocked: true } },
        agents: [],
        jobs: [
          {
            job_id: 'j',
            run_id: 'a',
            status: 'running',
            title: 'Running',
            started_at: now - 85_000,
          },
          {
            job_id: 'j',
            run_id: 'b',
            status: 'complete',
            title: 'Done',
            started_at: now - 2 * minute,
            ended_at: now - minute,
          },
        ],
      }),
      now,
    );
    expect(running.time).toMatchObject({
      duration: '1m 25s',
      context: '',
      spoken: '1 minute elapsed.',
      tone: 'running',
    });
    expect(done.time).toMatchObject({
      duration: '1m 0s',
      context: '1m ago',
      spoken: '1 minute elapsed, 1 minute ago.',
    });
  });

  it('formats relative ends in seconds or milliseconds with a date from 24 hours', () => {
    expect(relativeEnd(undefined, now)).toBe('');
    expect(relativeEnd(now + 5000, now)).toBe('just now');
    expect(relativeEnd((now - minute) / 1000, now)).toBe('1m ago');
    expect(relativeEnd(now - 23 * 60 * minute, now)).toBe('23h ago');
    const yesterday = now - 24 * 60 * minute;
    expect(relativeEnd(yesterday, now)).toBe(
      new Intl.DateTimeFormat(undefined, { dateStyle: 'medium' }).format(yesterday),
    );
  });

  it('uses the same inclusive end boundary and live override for agents and jobs; no anchor keeps all rows together', () => {
    const anchor = now - 4 * minute;
    const rows = activityRows(
      activitySnapshot({
        agents: [
          activityChild({ session_id: 'live', ended_at: anchor - 1 }),
          activityChild({ session_id: 'boundary', live: false, ended_at: anchor }),
          activityChild({ session_id: 'old', live: false, ended_at: anchor - 1 }),
        ],
        jobs: [
          {
            job_id: 'j',
            run_id: 'current',
            title: 'Current',
            status: 'complete',
            ended_at: anchor,
          },
          { job_id: 'j', run_id: 'old', title: 'Old', status: 'complete', ended_at: anchor - 1 },
        ],
      }),
      now,
    );
    const { turn, earlier } = groupActivityRows(rows, anchor);
    expect(turn.map(({ key }) => key)).toEqual(['agent:live', 'agent:boundary', 'job:j:current']);
    expect(earlier.map(({ key }) => key)).toEqual(['agent:old', 'job:j:old']);
    expect(groupActivityRows(rows, undefined)).toEqual({ turn: rows, earlier: [] });
  });
});
