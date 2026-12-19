import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/preact';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { ActivitySnapshot } from '../api/endpoints';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import { testConfig, testSession } from '../stores/store-test-fixtures';
import { activityCell, activityChild, activitySnapshot } from '../test/activity-fixtures';
import { ActivityGlyph, ActivityMeter } from './ActivityMeter';
import { ActivitySheet } from './ActivitySheet';

let store: AppStore;
afterEach(() => {
  store?.dispose();
  vi.restoreAllMocks();
});
function setup() {
  store = new AppStore(testConfig);
  store.childSessionStore.activitySessionId.value = 'parent';
  store.childSessionStore.activity.value = activitySnapshot();
}

function mount(children: preact.ComponentChildren) {
  return render(<StoreContext.Provider value={store}>{children}</StoreContext.Provider>);
}

describe('native ActivityMeter', () => {
  it.each([true, false])('keeps script-only activity idle when scripts are live=%s', (live) => {
    setup();
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [],
      cells: [activityCell({ live, status: live ? 'running' : 'completed' })],
    });
    mount(<ActivityMeter />);
    expect(screen.getByRole('button', { name: 'Activity: idle' })).toHaveAttribute(
      'data-state',
      'idle',
    );
  });

  it('stays hidden without a conversation scope', () => {
    setup();
    store.childSessionStore.activitySessionId.value = '';
    mount(<ActivityMeter />);
    expect(screen.queryByRole('button', { name: /^Activity:/ })).toBeNull();
  });

  it('does not count the previous session’s activity after switching scope', () => {
    setup();
    mount(<ActivityMeter />);
    expect(screen.getByRole('button', { name: 'Activity: 1 active' })).toBeVisible();
    act(() => {
      store.childSessionStore.activitySessionId.value = 'other';
    });
    const trigger = screen.getByRole('button', { name: /^Activity: Status unknown/ });
    expect(trigger).toHaveAccessibleName(/incomplete or out of date/);
    expect(trigger.querySelector('.activity-count')).toBeNull();
    act(() => {
      store.childSessionStore.activity.value = activitySnapshot({
        session_id: 'other',
        agents: [],
      });
    });
    expect(trigger).toHaveAccessibleName('Activity: idle');
  });

  it('counts and shows only agents and jobs without fetching script controls', async () => {
    setup();
    const scripts = vi.spyOn(store.endpoints, 'scriptCells');
    store.childSessionStore.activity.value = activitySnapshot({
      cells: [
        activityCell(),
        activityCell({ cell_id: 'cm_done', live: false, status: 'completed' }),
      ],
      jobs: [{ job_id: 'job', run_id: 'run', title: 'Report', status: 'running' }],
    });
    mount(<ActivityMeter />);
    fireEvent.click(screen.getByRole('button', { name: 'Activity: 2 active' }));
    const dialog = await screen.findByRole('dialog', { name: 'Activity' });
    const agents = within(dialog).getByRole('region', { name: 'Subagents' });
    const jobs = within(dialog).getByRole('region', { name: 'Jobs' });
    expect(within(agents).getByRole('heading')).toHaveTextContent(/^Subagents, 1 active$/);
    expect(within(jobs).getByRole('heading')).toHaveTextContent(/^Jobs, 1 active$/);
    expect(within(dialog).queryByRole('region', { name: 'Scripts' })).toBeNull();
    expect(dialog).not.toHaveTextContent('cm_script');
    expect(dialog).not.toHaveTextContent('cm_done');
    expect(dialog).not.toHaveTextContent('Usage & timing');
    expect(dialog).not.toHaveTextContent('Tokens include');
    expect(scripts).not.toHaveBeenCalled();
  });

  it('keeps bounded-history chats idle with a coverage caveat', async () => {
    setup();
    store.childSessionStore.activity.value = activitySnapshot({ agents: [], jobs_partial: true });
    mount(<ActivityMeter />);
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [activityChild({ live: false, state: 'complete' })],
      jobs_partial: true,
    });
    const trigger = await screen.findByRole('button', { name: /^Activity: idle/ });
    expect(trigger).toHaveAttribute('data-state', 'idle');
    expect(trigger).toHaveAccessibleName(/Activity may be incomplete or out of date/);
    fireEvent.click(trigger);
    expect(await screen.findByText(/bounded snapshot/)).toBeVisible();
  });

  it('shows pristine and finished activity as one grey idle head without a zero or partial dot', async () => {
    setup();
    store.sessions.value = [testSession({ id: 'parent', agent: 'developer' })];
    store.activeSessionId.value = 'parent';
    store.draftActive.value = false;
    store.childSessionStore.activity.value = activitySnapshot({ agents: [] });
    const { container } = mount(<ActivityMeter />);
    const expectIdle = () => {
      const button = screen.getByRole('button', { name: 'Activity: idle' });
      expect(button).toHaveAttribute('data-state', 'idle');
      expect(button.style.color).toBe(''); // The eager header stylesheet owns the idle tint.
      expect(button.querySelectorAll('g')).toHaveLength(1);
      expect(button.querySelector('.activity-count')).toBeNull();
      expect(container.querySelector('.activity-stale')).toBeNull();
      return button;
    };
    // Pristine chats still expose the sheet that names this chat's agent.
    fireEvent.click(expectIdle());
    const dialog = await screen.findByRole('dialog', { name: 'Activity' });
    expect(dialog.querySelector('.activity-root')).toHaveTextContent('developer this chat');
    fireEvent.keyDown(dialog, { key: 'Escape' });
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [activityChild({ live: false, state: 'complete' })],
      agents_partial: false,
    });
    await waitFor(expectIdle);
  });

  it.each([
    [0, 1, 'translate(4.04 1.57)'],
    [1, 1, 'translate(4.04 1.57)'],
    [2, 2, 'translate(2.54 0.57)'],
    [3, 3, 'translate(1.04 -0.43)'],
    [9, 3, 'translate(1.04 -0.43)'],
  ])('centres %i active with %i heads', (count, heads, transform) => {
    const { container } = render(<ActivityGlyph count={count as number} />);
    expect(container.querySelectorAll('g')).toHaveLength(heads as number);
    expect(container.querySelector('g:last-child')?.getAttribute('transform')).toBe(
      `${transform} scale(.58)`,
    );
    expect(container.querySelector('svg')).toHaveAttribute('viewBox', '0 0 22 16');
  });

  it('shows one uncapped active count and opens the lazy accessible sheet with focus restoration', async () => {
    setup();
    store.childSessionStore.activity.value = activitySnapshot({
      agents: Array.from({ length: 7 }, (_, i) => activityChild({ session_id: `c${i}` })),
    });
    const { container } = mount(
      <header>
        <ActivityMeter />
      </header>,
    );
    const trigger = screen.getByRole('button', { name: 'Activity: 7 active' });
    expect(trigger.querySelectorAll('g')).toHaveLength(3);
    expect(trigger.querySelectorAll('.activity-count')).toHaveLength(1);
    expect(trigger).toHaveTextContent('7');
    expect(trigger.style.color).toBe(''); // Active foreground inherits the native theme.
    expect(trigger.querySelector('g')).toHaveAttribute('fill', 'var(--bg)');
    trigger.focus();
    fireEvent.click(trigger);
    const dialog = await screen.findByRole('dialog', { name: 'Activity' });
    expect(container.contains(dialog)).toBe(false); // Escape the header stacking context.
    expect(within(dialog).getAllByRole('img', { name: 'Running' })).toHaveLength(7);
    fireEvent.keyDown(dialog, { key: 'Escape' });
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(trigger).toHaveFocus();
  });
});

describe('native ActivitySheet', () => {
  it('shows all active and finished rows, actual models, accessible states and unavailable coverage', () => {
    setup();
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [
        activityChild({ state: 'error', live: false, title: 'Failed work' }),
        activityChild({ session_id: 'waiting', pending_asks: 1, title: 'Review work' }),
      ],
      jobs: [
        {
          job_id: 'j',
          run_id: 'r',
          title: 'Remote report',
          status: 'complete',
          model: 'actual-job-model',
        },
      ],
      jobs_availability: 'unavailable',
      agents_partial: true,
    });
    const { container } = mount(<ActivitySheet onClose={vi.fn()} />);
    expect(
      [...container.querySelectorAll('.activity-label')].map((node) => node.textContent),
    ).toEqual(['Review work', 'Failed work', 'Remote report']);
    expect(screen.getByRole('img', { name: 'Waiting' })).toBeInTheDocument();
    expect(screen.getByRole('img', { name: 'Failed' })).toBeInTheDocument();
    expect(screen.getByText('actual-job-model · Job')).toBeInTheDocument();
    expect(screen.getByText(/Job activity is unavailable/)).toBeInTheDocument();
    expect(screen.getByText(/bounded snapshot/)).toBeInTheDocument();
    expect(container.querySelector('details')).toBeNull();
    expect(screen.getByRole('button', { name: /Remote report/ })).toBeInTheDocument();
    expect(screen.queryByText(/Advanced/)).toBeNull();
  });

  it("heads the list with this chat's agent and counts each section without a summary sentence", () => {
    setup();
    store.sessions.value = [
      testSession({
        id: 'parent',
        agent: 'developer',
        activeProvider: 'claude-bin',
        activeModel: 'opus-max',
      }),
    ];
    store.activeSessionId.value = 'parent';
    store.draftActive.value = false;
    store.childSessionStore.activity.value = activitySnapshot({
      metrics: {
        input_tokens: 1000,
        output_tokens: 200,
        cached_input_tokens: 10000,
        cache_write_tokens: 300,
        tool_calls: 4,
        llm_turns: 2,
      },
      agents: [
        activityChild({ session_id: 'a', agent: 'codebase', title: 'Find the agent' }),
        activityChild({
          session_id: 'b',
          live: false,
          state: 'complete',
          title: 'You are a worker',
        }),
      ],
    });
    const { container } = mount(<ActivitySheet onClose={vi.fn()} />);
    const root = container.querySelector('.activity-root');
    expect(root).toHaveTextContent('developer this chat');
    expect(root).toHaveTextContent('claude-bin:opus-max · 11.5k tokens');
    expect(root?.querySelector('.activity-time')).toBeNull();
    expect(screen.getByRole('heading', { name: /Subagents/ })).toHaveTextContent(
      'Subagents, 1 active · 1 done',
    );
    expect(
      [...container.querySelectorAll('.activity-row .activity-label')].map(
        (node) => node.textContent,
      ),
    ).toEqual(['Find the agent', 'developer']);
    expect(container).not.toHaveTextContent(/All finished|children|Developer task|no summary/);
    expect(
      [...container.querySelectorAll('.activity-meta .activity-agent')].map((n) => n.textContent),
    ).toEqual(['codebase']);
    store.draftActive.value = true;
    return waitFor(() => expect(container.querySelector('.activity-root')).toBeNull());
  });

  it('heads agent rows with the current assignment and separates repeated labels', () => {
    setup();
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [
        activityChild({ session_id: 'a', agent: 'jarvis', label: 'Neon', title: 'Handle review' }),
        activityChild({ session_id: 'b', agent: 'jarvis', label: 'Neon', title: 'Docs pass' }),
        activityChild({
          session_id: 'c',
          agent: 'jarvis',
          label: '<b>Review</b> **races**',
          handle: 'ak7m4',
          model: 'fable-high',
          title: 'Something else',
        }),
      ],
    });
    const { container } = mount(<ActivitySheet onClose={vi.fn()} />);
    expect(
      [...container.querySelectorAll('.activity-row .activity-label')].map((n) => n.textContent),
    ).toEqual(['Neon · Handle review', 'Neon · Docs pass', '<b>Review</b> **races**']);
    expect(container.querySelector('.activity-row b')).toBeNull();
    expect(container).toHaveTextContent('jarvis · fable-high');
    expect(container).not.toHaveTextContent('ak7m4');
    expect(container).not.toHaveTextContent(/\bc\b · /);
  });

  it('uses native selection only for trusted local sessions from job details', async () => {
    setup();
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [],
      jobs: [
        {
          job_id: 'j',
          run_id: 'r',
          title: 'Local report',
          status: 'running',
          session_id: 'trusted',
        },
      ],
    });
    vi.spyOn(store.endpoints, 'sessionActivityRun').mockResolvedValue({
      job_id: 'j',
      run_id: 'r',
      title: 'Local report',
      status: 'running',
      session_id: 'trusted',
      truncated: false,
    });
    const select = vi.spyOn(store, 'resolveAndSelectSession').mockResolvedValue(null);
    const close = vi.fn();
    mount(<ActivitySheet onClose={close} />);
    fireEvent.click(screen.getByRole('button', { name: /Local report/ }));
    fireEvent.click(await screen.findByRole('button', { name: 'Open conversation' }));
    expect(close).toHaveBeenCalledOnce();
    expect(select).toHaveBeenCalledWith('trusted', false, { newChatOnMiss: false });
  });
});

describe('uncertain activity accessibility', () => {
  it('does not claim idle, finished, or no history on a failed first snapshot or incomplete idle snapshot', async () => {
    setup();
    store.childSessionStore.activity.value = null;
    store.childSessionStore.activityStale.value = true;
    mount(<ActivityMeter />);
    const trigger = screen.getByRole('button', {
      name: /Activity: Status unknown.*incomplete or out of date/,
    });
    expect(trigger.querySelector('.activity-count')).toBeNull();
    fireEvent.click(trigger);
    const dialog = await screen.findByRole('dialog', { name: 'Activity' });
    expect(dialog).not.toHaveTextContent('All finished');
    expect(dialog).not.toHaveTextContent('No related activity in this snapshot');
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [activityChild({ live: false, state: 'complete' })],
      jobs_partial: true,
    });
    await waitFor(() => expect(trigger).toHaveAttribute('data-state', 'unknown'));
    expect(trigger).not.toHaveAccessibleName('Activity: idle');
  });
});

describe('scoped job drilldown lifecycle', () => {
  function jobSetup() {
    setup();
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [],
      jobs: [{ job_id: 'j', run_id: 'run', title: 'Report run', status: 'running' }],
    });
  }

  it('loads the exact scoped run, renders output as safe text, and restores row focus on Back without remote navigation', async () => {
    jobSetup();
    const request = vi.spyOn(store.endpoints, 'sessionActivityRun').mockResolvedValue({
      job_id: 'j',
      run_id: 'run',
      title: 'Report run',
      status: 'complete',
      response: '<script>bad()</script>',
      stdout: '<b>plain output</b>',
      stderr: 'stderr output',
      error: 'run error',
      truncated: true,
    });
    const { container } = mount(<ActivitySheet onClose={vi.fn()} />);
    fireEvent.click(screen.getByRole('button', { name: /Report run/ }));
    expect(await screen.findByText('<script>bad()</script>')).toBeInTheDocument();
    expect(request).toHaveBeenCalledWith('parent', 'run', expect.any(AbortSignal));
    expect(container.querySelector('.activity-output script')).toBeNull();
    expect(container.querySelector('.activity-output b')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Open conversation' })).toBeNull();
    expect(screen.getByText(/Output was truncated/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Back to activity' }));
    expect(screen.getByRole('button', { name: /Report run/ })).toHaveFocus();
  });

  it('cancels old detail generations on Back, scope change and close, ignoring late output', async () => {
    jobSetup();
    const pending: Array<{
      signal: AbortSignal;
      resolve: (detail: import('../api/endpoints').ActivityJobDetail) => void;
    }> = [];
    vi.spyOn(store.endpoints, 'sessionActivityRun').mockImplementation(
      (_scope, _run, signal) =>
        new Promise((resolve) => {
          pending.push({ signal: signal!, resolve });
        }),
    );
    const { unmount } = mount(<ActivitySheet onClose={vi.fn()} />);
    fireEvent.click(screen.getByRole('button', { name: /Report run/ }));
    await waitFor(() => expect(pending).toHaveLength(1));
    fireEvent.click(screen.getByRole('button', { name: 'Back to activity' }));
    expect(pending[0].signal.aborted).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: /Report run/ }));
    await waitFor(() => expect(pending).toHaveLength(2));
    pending[0].resolve({
      job_id: 'j',
      run_id: 'run',
      title: 'Report run',
      status: 'complete',
      response: 'Obsolete output',
      truncated: false,
    });
    await Promise.resolve();
    expect(screen.queryByText('Obsolete output')).toBeNull();
    store.childSessionStore.activitySessionId.value = 'other';
    await waitFor(() => expect(pending[1].signal.aborted).toBe(true));
    store.childSessionStore.activity.value = activitySnapshot({
      session_id: 'other',
      agents: [],
      jobs: [{ job_id: 'j', run_id: 'other-run', title: 'New report run', status: 'running' }],
    });
    fireEvent.click(await screen.findByRole('button', { name: /New report run/ }));
    await waitFor(() => expect(pending).toHaveLength(3));
    unmount();
    await waitFor(() => expect(pending[2].signal.aborted).toBe(true));
  });

  it('keeps Back available after a forbidden or missing scoped detail response', async () => {
    jobSetup();
    vi.spyOn(store.endpoints, 'sessionActivityRun').mockRejectedValue(new Error('403'));
    mount(<ActivitySheet onClose={vi.fn()} />);
    fireEvent.click(screen.getByRole('button', { name: /Report run/ }));
    expect(await screen.findByText(/Job details are unavailable/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Back to activity' }));
    expect(screen.getByRole('button', { name: /Report run/ })).toBeInTheDocument();
  });

  it('keeps pristine sessions idle when optional jobs are unsupported', () => {
    setup();
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [],
      jobs: [],
      jobs_availability: 'unavailable',
    });
    mount(<ActivityMeter />);
    expect(screen.getByRole('button', { name: 'Activity: idle' })).toHaveAttribute(
      'data-state',
      'idle',
    );
  });
});

const source = (path: string) => readFileSync(resolve(process.cwd(), 'src', path), 'utf8');

describe('Activity theme contracts', () => {
  it.each(['activity.css', 'ActivityMeter.tsx', 'ActivitySheet.tsx', 'ActivityJobDetailView.tsx'])(
    '%s does not hard-code colours',
    (file) => {
      expect(source(`components/${file}`)).not.toMatch(
        /#(?:[0-9a-f]{3,4}|[0-9a-f]{6}|[0-9a-f]{8})\b|\b(?:rgb|hsl)a?\s*\(/i,
      );
    },
  );

  it('styles the idle robot from the eager header stylesheet', () => {
    expect(source('styles/layout/header.css')).toMatch(
      /\.activity-trigger\[data-state='idle'\][^{]*\{\s*color: var\(--text-muted\);/,
    );
  });
});

describe('ActivitySheet time and turn sections', () => {
  const now = Date.UTC(2026, 10, 30, 5);
  const anchor = now - 240_000;
  const chat = {
    total_ms: 300_000,
    turns: 2,
    turn_base_ms: 300_000,
    turn_started_at: anchor,
    live: { active_ms: 2_000, active_as_of: now, blocked: false },
  };

  it('ticks for the chat alone, keeps the speech stable between rounded minutes, and freezes while blocked', async () => {
    setup();
    store.sessions.value = [testSession({ id: 'parent' })];
    store.activeSessionId.value = 'parent';
    store.draftActive.value = false;
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
    vi.useFakeTimers();
    vi.setSystemTime(now);
    try {
      store.childSessionStore.activity.value = activitySnapshot({
        active: chat,
        agents: [activityChild({ live: false, state: 'complete', ended_at: now - 59_000 })],
      });
      const { container, unmount } = mount(<ActivitySheet onClose={vi.fn()} />);
      try {
        const root = container.querySelector('.activity-root');
        const time = root?.querySelector('.activity-time');
        expect(time).toHaveAttribute('aria-hidden', 'true');
        expect(time).toHaveTextContent('2s5m 2s total');
        expect(root?.querySelector('.visually-hidden')).toHaveTextContent(
          '0 minutes of work this turn, 5 minutes total.',
        );
        expect(screen.getByRole('region', { name: 'This turn' })).toHaveTextContent('just now');
        await act(async () => {
          await vi.advanceTimersByTimeAsync(1_000);
        });
        expect(time).toHaveTextContent('3s5m 3s total');
        expect(root?.querySelector('.visually-hidden')).toHaveTextContent(
          '0 minutes of work this turn, 5 minutes total.',
        );
        expect(screen.getByRole('region', { name: 'This turn' })).toHaveTextContent('1m ago');
        visibility.mockReturnValue('hidden');
        await act(async () => {
          await vi.advanceTimersByTimeAsync(5_000);
        });
        expect(time).toHaveTextContent('3s5m 3s total');
        visibility.mockReturnValue('visible');
        act(() => {
          document.dispatchEvent(new Event('visibilitychange'));
        });
        expect(time).toHaveTextContent('8s5m 8s total');
        act(() => {
          store.childSessionStore.activity.value = activitySnapshot({
            agents: [],
            active: { ...chat, live: { ...chat.live, active_ms: 8_000, blocked: true } },
          });
        });
        await act(async () => {
          await vi.advanceTimersByTimeAsync(60_000);
        });
        expect(time).toHaveTextContent('8swaiting for you');
      } finally {
        unmount();
      }
    } finally {
      vi.useRealTimers();
    }
  });

  it('only schedules a ticker while a displayed clock can advance', () => {
    setup();
    store.sessions.value = [testSession({ id: 'parent' })];
    store.activeSessionId.value = 'parent';
    store.draftActive.value = false;
    // Isolate the ticker from the overlay's deferred opening focus.
    vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] });
    vi.setSystemTime(now);
    const paused = { ...chat, live: { ...chat.live, blocked: true } };
    const child = activityChild({ attention: true, active: paused });
    const queued = { job_id: 'j', run_id: 'queued-job', title: 'Queued report', status: 'queued' };
    const update = (patch: Partial<ActivitySnapshot> = {}) => {
      act(() => {
        store.childSessionStore.activity.value = activitySnapshot({
          active: paused,
          agents: [child],
          jobs: [queued],
          ...patch,
        });
      });
    };
    try {
      update();
      const { unmount } = mount(<ActivitySheet onClose={vi.fn()} />);
      try {
        expect(screen.getByText('needs approval', { exact: true })).toBeVisible();
        expect(vi.getTimerCount()).toBe(0);
        act(() => {
          store.draftActive.value = true;
        });
        update({ active: chat });
        expect(vi.getTimerCount()).toBe(0); // The chat's clock is not shown in a draft.
        act(() => {
          store.draftActive.value = false;
        });
        expect(vi.getTimerCount()).toBe(1);
        update({ agents: [activityChild({ active: { ...chat, live: undefined } })] });
        expect(vi.getTimerCount()).toBe(0); // Live handle, but no uncredited live sample.
        update({ agents: [activityChild({ live: false, state: 'complete', active: chat })] });
        expect(vi.getTimerCount()).toBe(0); // A stale live sample cannot start a finished clock.
        update({ agents: [activityChild({ active: chat })] });
        expect(vi.getTimerCount()).toBe(1);
        update({ jobs: [{ ...queued, status: 'running', started_at: now - 60_000 }] });
        expect(vi.getTimerCount()).toBe(1); // The job's wall clock still advances.
        update({ agents: [activityChild({ started_at: now - 60_000 })] });
        expect(vi.getTimerCount()).toBe(1); // The legacy wall clock still advances.
        update();
        expect(vi.getTimerCount()).toBe(0);
      } finally {
        unmount();
      }
    } finally {
      vi.useRealTimers();
    }
  });

  it.each([false, true])(
    'labels the anchored section Last turn for a pre-turn sample (blocked: %s)',
    (blocked) => {
      setup();
      store.childSessionStore.activity.value = activitySnapshot({
        active: { ...chat, live: { ...chat.live, before_turn: true, blocked } },
        agents: [activityChild({ live: false, state: 'complete', ended_at: anchor })],
      });
      mount(<ActivitySheet onClose={vi.fn()} />);
      expect(screen.getByRole('region', { name: 'Last turn' })).toBeVisible();
      expect(screen.queryByRole('region', { name: 'This turn' })).toBeNull();
    },
  );

  it('groups Earlier independently under Jobs and hands focus to the first revealed row', () => {
    setup();
    store.childSessionStore.activity.value = activitySnapshot({
      active: { ...chat, live: undefined },
      agents: [
        activityChild({
          title: 'Last turn task',
          live: false,
          state: 'complete',
          ended_at: anchor,
        }),
        ...Array.from({ length: 5 }, (_, index) =>
          activityChild({
            session_id: `old-${index}`,
            title: `Old task ${index}`,
            live: false,
            state: 'complete',
            ended_at: anchor - 1000,
          }),
        ),
      ],
      jobs: [
        {
          job_id: 'j',
          run_id: 'new',
          title: 'Current report',
          status: 'running',
          started_at: anchor - 1000,
        },
        ...Array.from({ length: 5 }, (_, index) => ({
          job_id: 'j',
          run_id: `old-job-${index}`,
          title: `Old report ${index}`,
          status: 'complete',
          ended_at: anchor - 1,
        })),
      ],
    });
    mount(<ActivitySheet onClose={vi.fn()} />);
    const jobs = screen.getByRole('region', { name: 'Jobs' });
    expect(screen.getByRole('region', { name: 'Last turn' })).toHaveTextContent('Last turn task');
    expect(screen.getByRole('region', { name: 'Earlier' })).toHaveTextContent('Old task 0');
    expect(within(jobs).getByRole('region', { name: 'Jobs, Last turn' })).toHaveTextContent(
      'Current report',
    );
    expect(within(jobs).getByRole('region', { name: 'Jobs, Earlier' })).toHaveTextContent(
      'Old report 0',
    );
    expect(screen.queryByRole('button', { name: /Old task 3/ })).toBeNull();
    expect(screen.queryByRole('button', { name: /Old report 3/ })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Show 2 more earlier subagents' }));
    expect(screen.getByRole('button', { name: /Old task 3/ })).toHaveFocus();
    expect(screen.getByRole('button', { name: /Old task 4/ })).toBeVisible();
    expect(screen.queryByRole('button', { name: /Old report 3/ })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Show 2 more earlier jobs' }));
    expect(screen.getByRole('button', { name: /Old report 3/ })).toHaveFocus();
    expect(screen.getByRole('button', { name: /Old report 4/ })).toBeVisible();
    expect(screen.queryByRole('button', { name: /Show .* more/ })).toBeNull();
  });

  it('keeps previous rows, timings and coverage notices out of a new scope', () => {
    setup();
    store.childSessionStore.activity.value = activitySnapshot({
      active: chat,
      agents: [activityChild({ title: 'Old scope task' })],
      jobs: [{ job_id: 'old', run_id: 'old', title: 'Old scope report', status: 'running' }],
      agents_availability: 'unavailable',
      jobs_availability: 'unavailable',
      agents_partial: true,
    });
    mount(<ActivitySheet onClose={vi.fn()} />);
    const dialog = screen.getByRole('dialog', { name: 'Activity' });
    expect(dialog).toHaveTextContent('Old scope task');
    expect(dialog).toHaveTextContent('Old scope report');
    expect(dialog).toHaveTextContent('bounded snapshot');
    act(() => {
      store.childSessionStore.activitySessionId.value = 'other';
    });
    expect(dialog).not.toHaveTextContent(/Old scope|bounded snapshot|activity is unavailable/i);
    expect(dialog).toHaveTextContent('Related activity could not be fully determined.');
    act(() => {
      store.childSessionStore.activity.value = activitySnapshot({
        session_id: 'other',
        agents: [activityChild({ title: 'New scope task', parent_session_id: 'other' })],
      });
    });
    expect(dialog).toHaveTextContent('New scope task');
    expect(dialog).not.toHaveTextContent('Old scope');
  });

  it('refreshes idle end labels at their boundaries without polling or an interval', async () => {
    setup();
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
    vi.useFakeTimers({
      toFake: ['Date', 'setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'],
    });
    vi.setSystemTime(now);
    const interval = vi.spyOn(window, 'setInterval');
    const timeoutSpy = vi.spyOn(window, 'setTimeout');
    const clearTimeoutSpy = vi.spyOn(window, 'clearTimeout');
    const hour = 3_600_000;
    const oldEnd = now - 24 * hour + 2_000;
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [
        activityChild({
          title: 'Recent task',
          live: false,
          state: 'complete',
          ended_at: now - 59_000,
        }),
        activityChild({
          session_id: 'old',
          title: 'Old task',
          live: false,
          state: 'complete',
          ended_at: oldEnd,
        }),
      ],
    });
    const advance = async (ms: number) => {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(ms);
      });
    };
    const changeVisibility = (value: DocumentVisibilityState) => {
      visibility.mockReturnValue(value);
      act(() => {
        document.dispatchEvent(new Event('visibilitychange'));
      });
    };
    try {
      const { unmount } = mount(<ActivitySheet onClose={vi.fn()} />);
      try {
        const recent = screen.getByRole('button', { name: /Recent task/ });
        const old = screen.getByRole('button', { name: /Old task/ });
        expect(recent).toHaveTextContent('just now');
        await advance(999);
        expect(recent).toHaveTextContent('just now');
        await advance(1);
        expect(recent).toHaveTextContent('1m ago');
        expect(old).toHaveTextContent('23h ago');
        const boundary = timeoutSpy.mock.calls.map(([, delay]) => delay).lastIndexOf(1000);
        expect(boundary).toBeGreaterThanOrEqual(0);
        const timeout = timeoutSpy.mock.results[boundary].value;
        changeVisibility('hidden');
        expect(clearTimeoutSpy).toHaveBeenCalledWith(timeout);
        await advance(24 * hour);
        expect(old).toHaveTextContent('23h ago');
        changeVisibility('visible');
        expect(old).toHaveTextContent(
          new Intl.DateTimeFormat(undefined, { dateStyle: 'medium' }).format(oldEnd),
        );
        expect(recent).not.toHaveTextContent('1m ago');
        await advance(100); // Drain the renderer's after-paint callback.
        expect(interval).not.toHaveBeenCalledWith(expect.any(Function), 1000);
        expect(vi.getTimerCount()).toBe(0); // Both labels are now absolute dates.
      } finally {
        unmount();
      }
    } finally {
      clearTimeoutSpy.mockRestore();
      timeoutSpy.mockRestore();
      interval.mockRestore();
      vi.useRealTimers();
    }
  });

  it('keeps refreshing end labels when a boundary timer fires before the browser clock gets there', async () => {
    setup();
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
    vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] });
    vi.setSystemTime(now);
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [activityChild({ live: false, state: 'complete', ended_at: now - 59_000 })],
    });
    const advance = async (ms: number) => {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(ms);
      });
    };
    try {
      const { container, unmount } = mount(<ActivitySheet onClose={vi.fn()} />);
      try {
        const context = container.querySelector('.activity-time-context');
        // Timers follow a monotonic clock; a coarse or adjusted wall clock can lag it.
        vi.setSystemTime(now - 50);
        await advance(1000);
        expect(context).toHaveTextContent('just now');
        await advance(50);
        expect(context).toHaveTextContent('1m ago');
      } finally {
        unmount();
      }
    } finally {
      visibility.mockRestore();
      vi.useRealTimers();
    }
  });

  it('refreshes relative times on an idle snapshot render without needing a ticker', () => {
    setup();
    const clock = vi.spyOn(Date, 'now').mockReturnValue(now);
    store.childSessionStore.activity.value = activitySnapshot({
      agents: [activityChild({ live: false, state: 'complete', ended_at: now - 59_000 })],
    });
    const { container } = mount(<ActivitySheet onClose={vi.fn()} />);
    expect(container.querySelector('.activity-time-context')).toHaveTextContent('just now');
    clock.mockReturnValue(now + 2000);
    act(() => {
      store.childSessionStore.activity.value = { ...store.childSessionStore.activity.peek()! };
    });
    expect(container.querySelector('.activity-time-context')).toHaveTextContent('1m ago');
  });
});
