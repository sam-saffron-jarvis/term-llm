import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { initialProjection, type ResponseEvent } from '../domain/response';
import type { ActiveRun } from '../domain/types';
import { AppStore } from './app-store';
import type { ExtensionActivity } from './extension-activity';
import { extensionHost } from './extension-host';
import { extensionRuntime } from './extension-runtime';
import { testConfig, testSession } from './store-test-fixtures';

let store: AppStore;
let fetchSpy: ReturnType<typeof vi.spyOn>;

const run = (
  sessionId: string,
  responseId: string,
  status: ActiveRun['status'],
  extra: Partial<ActiveRun> = {},
) =>
  initialProjection({
    responseId,
    sessionId,
    epoch: 1,
    status,
    lastSequence: 0,
    startedRev: 0,
    reconnects: 0,
    ...extra,
  });

const event = (
  responseId: string,
  sequence: number,
  type: string,
  extra: Record<string, unknown> = {},
): ResponseEvent => ({
  type,
  response_id: responseId,
  run_epoch: 1,
  sequence_number: sequence,
  ...extra,
});

const compaction = (
  id: string,
  status: 'running' | 'completed' | 'failed' | 'cancelled',
  revision: number,
  startedAt = 100,
) => ({
  id,
  kind: 'compaction' as const,
  status,
  revision,
  started_at: startedAt,
});

beforeEach(() => {
  localStorage.clear();
  history.replaceState(null, '', '/ui/');
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
  fetchSpy = vi.spyOn(globalThis, 'fetch');
  store = new AppStore(testConfig);
  store.networkState.value = 'online';
  store.connected.value = true;
});

afterEach(() => {
  store.dispose();
  extensionRuntime.errors.value = [];
  fetchSpy.mockRestore();
});

describe('ui.onActivityChanged', () => {
  it('emits synchronously, deduplicates, freezes minimal snapshots, unsubscribes, and adds no traffic', () => {
    store.sessions.value = [testSession({ id: 's1', title: 'Alpha' })];
    store.activeSessionId.value = 's1';
    const ui = extensionHost(store, 'companion');

    expect(() => ui.onActivityChanged(null as never)).toThrow(TypeError);

    const events: ExtensionActivity[] = [];
    const unsubscribe = ui.onActivityChanged((activity) => events.push(activity));

    expect(events).toEqual([{ sessionId: 's1', phase: 'idle' }]);
    expect(Object.isFrozen(events[0])).toBe(true);
    expect(Object.keys(events[0]).sort()).toEqual(['phase', 'sessionId']);

    store.sessionStore.patch('s1', { title: 'Renamed', messageCount: 42 });
    store.prompt.value = 'secret draft text';
    expect(events).toHaveLength(1);

    store.runs.value = {
      s1: run('s1', 'r1', 'streaming', { summary: 'secret summary', error: 'secret error' }),
    };
    store.runs.value = { s1: run('s1', 'r1', 'completed', { summary: 'secret summary' }) };
    expect(events).toEqual([
      { sessionId: 's1', phase: 'idle' },
      { sessionId: 's1', phase: 'working' },
      { sessionId: 's1', phase: 'completed' },
    ]);
    for (const entry of events) {
      expect(Object.isFrozen(entry)).toBe(true);
      expect(Object.keys(entry).sort()).toEqual(['phase', 'sessionId']);
    }

    unsubscribe();
    unsubscribe();
    store.runs.value = { s1: run('s1', 'r2', 'streaming') };
    expect(events).toHaveLength(3);
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('tracks active chat only and ignores background session activity', () => {
    store.sessions.value = [testSession({ id: 's1' }), testSession({ id: 's2' })];
    store.activeSessionId.value = 's1';
    const events: ExtensionActivity[] = [];
    extensionHost(store, 'companion').onActivityChanged((activity) => events.push(activity));

    store.runs.value = { s2: run('s2', 'r-bg', 'streaming') };
    store.interactionStore.present('approval', 's2', 'r-bg', 'ap-bg', {
      sessionId: 's2',
      id: 'ap-bg',
      title: 'Background approval',
    });
    store.sessionStore.activity.observe('s2', compaction('c-bg', 'running', 1));
    store.runs.value = { s2: run('s2', 'r-bg', 'failed', { error: 'boom' }) };

    expect(events).toEqual([{ sessionId: 's1', phase: 'idle' }]);
  });

  it('covers live work, approval/ask-user wait, in-run and manual compaction, completion, and failure', () => {
    store.sessions.value = [testSession({ id: 's1' })];
    store.activeSessionId.value = 's1';
    const events: ExtensionActivity[] = [];
    extensionHost(store, 'companion').onActivityChanged((activity) => events.push(activity));

    store.sendPending.value = true;
    store.runs.value = { s1: run('s1', 'r1', 'connecting') };
    store.sendPending.value = false;
    store.runs.value = { s1: run('s1', 'r1', 'streaming') };
    expect(events.map((e) => e.phase)).toEqual(['idle', 'working']);

    // Human-readable phase text is not compaction lifecycle truth.
    store.runEngine.applyResponseEvent(
      's1',
      event('r1', 1, 'response.phase', { text: 'Compacting: summarize history' }),
    );
    expect(events.at(-1)?.phase).toBe('working');

    // In-run compaction transitions working -> compacting -> working.
    store.runEngine.applyResponseEvent(
      's1',
      event('r1', 2, 'response.activity', { activity: compaction('c1', 'running', 1) }),
    );
    store.runEngine.applyResponseEvent(
      's1',
      event('r1', 3, 'response.activity', { activity: compaction('c1', 'completed', 2) }),
    );
    expect(events.map((e) => e.phase)).toEqual(['idle', 'working', 'compacting', 'working']);

    // Approval and ask-user prompts transition working -> waiting -> working.
    store.interactionStore.present('approval', 's1', 'r1', 'ap1', {
      sessionId: 's1',
      id: 'ap1',
      title: 'Run shell',
    });
    expect(events.at(-1)?.phase).toBe('waiting');
    store.interactionStore.dismiss('approval');
    expect(events.at(-1)?.phase).toBe('waiting');
    store.interactionStore.resolve('approval', 's1', 'r1', 'ap1', 'accepted');
    expect(events.at(-1)?.phase).toBe('working');

    store.interactionStore.present('ask-user', 's1', 'r1', 'ask1', {
      sessionId: 's1',
      callId: 'ask1',
      questions: [{ question: 'Proceed?' }],
    });
    expect(events.at(-1)?.phase).toBe('waiting');
    store.interactionStore.resolve('ask-user', 's1', 'r1', 'ask1', 'answered');
    expect(events.at(-1)?.phase).toBe('working');

    // Foreground run completion and failure.
    store.runs.value = { s1: run('s1', 'r1', 'completed') };
    expect(events.at(-1)?.phase).toBe('completed');

    // Manual compaction transitions to compacting and returns to idle (not completed).
    const token = store.sessionStore.activity.begin('s1');
    store.sessionStore.activity.checking('s1', token);
    store.sessionStore.activity.observe('s1', compaction('m1', 'completed', 1, 200));
    expect(events.slice(-2).map((e) => e.phase)).toEqual(['compacting', 'idle']);

    store.runs.value = { s1: run('s1', 'r2', 'streaming') };
    store.runs.value = { s1: run('s1', 'r2', 'failed', { error: 'provider error' }) };
    expect(events.slice(-2).map((e) => e.phase)).toEqual(['working', 'failed']);
  });

  it('covers server-reported waiting/activeRun, client-tool handoff, and offline/recovery', () => {
    store.sessions.value = [testSession({ id: 's1', activeRun: true, interactionRequired: true })];
    store.activeSessionId.value = 's1';
    const events: ExtensionActivity[] = [];
    extensionHost(store, 'companion').onActivityChanged((activity) => events.push(activity));

    expect(events).toEqual([{ sessionId: 's1', phase: 'waiting' }]);
    store.sessionStore.patch('s1', { interactionRequired: false });
    expect(events.at(-1)?.phase).toBe('working');

    // Without a foreground response projection, attention markers do not invent completed.
    store.sessionStore.patch('s1', {
      activeRun: false,
      attentionSeq: 10,
      attentionOutcome: 'completed',
    });
    expect(events.at(-1)?.phase).toBe('idle');

    // Client-tool handoff keeps working instead of premature completed.
    store.runEngine.clientTools.recordOffer('r-tool');
    store.runs.value = { s1: run('s1', 'r-tool', 'streaming') };
    store.runs.value = {
      s1: run('s1', 'r-tool', 'completed', {
        pendingToolCalls: [{ callId: 'c1', name: 'page_tool', arguments: '{}' }],
      }),
    };
    expect(events.at(-1)?.phase).toBe('working');

    // Connection loss and recovery across working and completed.
    store.runs.value = { s1: run('s1', 'r1', 'streaming') };
    store.networkState.value = 'offline';
    expect(events.at(-1)?.phase).toBe('offline');
    store.networkState.value = 'online';
    expect(events.at(-1)?.phase).toBe('working');

    // Finishing while offline reports completed once connection recovers; a later blip returns idle.
    store.networkState.value = 'retrying';
    store.runs.value = { s1: run('s1', 'r1', 'completed') };
    expect(events.at(-1)?.phase).toBe('offline');
    store.networkState.value = 'online';
    expect(events.at(-1)?.phase).toBe('completed');
    store.networkState.value = 'offline';
    store.networkState.value = 'online';
    expect(events.slice(-2).map((e) => e.phase)).toEqual(['offline', 'idle']);
  });

  it('never emits false success on stop/cancel or stale chats', async () => {
    store.sessions.value = [
      testSession({
        id: 'stale',
        attentionSeq: 5,
        attentionOutcome: 'completed',
        attentionUnseen: true,
      }),
      testSession({ id: 's1', activeRun: true, activeResponseId: 'r1' }),
    ];
    store.runs.value = {
      stale: run('stale', 'old', 'completed'),
      s1: run('s1', 'r1', 'streaming'),
    };
    store.endpoints.cancelResponse = vi.fn(async () => ({ status: 'completed' }));
    store.endpoints.sessionState = vi.fn(async () => ({ active_run: false, stopping: false }));
    store.endpoints.selectedSession = vi.fn(async () => ({}));

    // Stale completed chat reports idle initially.
    store.activeSessionId.value = 'stale';
    const events: ExtensionActivity[] = [];
    extensionHost(store, 'companion').onActivityChanged((activity) => events.push(activity));
    expect(events).toEqual([{ sessionId: 'stale', phase: 'idle' }]);

    // Switching to live chat -> working; waiting on approval -> waiting; Stop -> idle even if cancel races completed.
    store.activeSessionId.value = 's1';
    store.interactionStore.present('approval', 's1', 'r1', 'ap1', {
      sessionId: 's1',
      id: 'ap1',
      title: 'Approve',
    });
    await store.cancel();
    expect(events).toEqual([
      { sessionId: 'stale', phase: 'idle' },
      { sessionId: 's1', phase: 'working' },
      { sessionId: 's1', phase: 'waiting' },
      { sessionId: 's1', phase: 'idle' },
    ]);

    // Switching away from a completed run and back reports idle (stale).
    store.runs.value = { ...store.runs.peek(), s1: run('s1', 'r2', 'streaming') };
    store.runs.value = { ...store.runs.peek(), s1: run('s1', 'r2', 'completed') };
    store.activeSessionId.value = 'stale';
    store.activeSessionId.value = 's1';
    expect(events.slice(-4)).toEqual([
      { sessionId: 's1', phase: 'working' },
      { sessionId: 's1', phase: 'completed' },
      { sessionId: 'stale', phase: 'idle' },
      { sessionId: 's1', phase: 'idle' },
    ]);
  });

  it('isolates broken listeners and stops on activation abort or store disposal', () => {
    store.sessions.value = [testSession({ id: 's1' })];
    store.activeSessionId.value = 's1';
    const activation = new AbortController();
    const healthy: ExtensionActivity[] = [];

    extensionHost(store, 'broken', undefined, activation.signal).onActivityChanged(() => {
      throw new Error('listener boom');
    });
    extensionHost(store, 'healthy', undefined, activation.signal).onActivityChanged((activity) =>
      healthy.push(activity),
    );

    expect(extensionRuntime.errors.value).toEqual(['broken: Error: listener boom']);
    expect(healthy).toEqual([{ sessionId: 's1', phase: 'idle' }]);

    activation.abort();
    store.runs.value = { s1: run('s1', 'r1', 'streaming') };
    expect(healthy).toHaveLength(1);

    const late = vi.fn();
    extensionHost(store, 'late', undefined, activation.signal).onActivityChanged(late);
    expect(late).not.toHaveBeenCalled();

    const afterDispose: ExtensionActivity[] = [];
    extensionHost(store, 'other').onActivityChanged((activity) => afterDispose.push(activity));
    expect(afterDispose).toEqual([{ sessionId: 's1', phase: 'working' }]);
    store.dispose();
    store.runs.value = { s1: run('s1', 'r1', 'completed') };
    expect(afterDispose).toHaveLength(1);
  });
});
