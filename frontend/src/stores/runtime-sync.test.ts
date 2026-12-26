import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AppConfig } from '../app/config';
import { initialProjection } from '../domain/response';
import type { Session } from '../domain/types';
import { AppStore } from './app-store';

const config: AppConfig = {
  prefix: '/ui',
  version: 'v1',
  sidebarCategories: ['all'],
  agentName: '',
  agentNames: [],
  title: '',
  locationSharing: true,
  worktrees: true,
  hub: null,
  vapidKey: '',
};

function makeSession(overrides: Partial<Session> = {}): Session {
  return {
    id: 's1',
    title: 'Shared Session',
    name: '',
    mode: 'chat',
    origin: 'web',
    archived: false,
    pinned: false,
    created: 1,
    lastMessageAt: 1,
    messages: [],
    activeProvider: 'provider-a',
    activeModel: 'model-a',
    activeEffort: 'high',
    confirmedEffort: 'high',
    activeRun: false,
    activeResponseId: null,
    lastResponseId: 'resp_prev',
    ...overrides,
  };
}

function setupFollower(sessionOverrides: Partial<Session> = {}) {
  const store = new AppStore(config);
  const session = makeSession(sessionOverrides);
  store.sessions.value = [session];
  store.activeSessionId.value = session.id;
  store.draftActive.value = false;
  store.providers.value = [
    { id: 'provider-a', name: 'Provider A', models: [{ id: 'model-a', name: 'Model A' }] },
    { id: 'provider-b', name: 'Provider B', models: [{ id: 'model-b', name: 'Model B' }] },
    { id: 'provider-c', name: 'Provider C', models: [{ id: 'model-c', name: 'Model C' }] },
  ];
  store.endpoints.models = vi.fn(async (provider) => ({
    object: 'list',
    data: [{ id: provider === 'provider-b' ? 'model-b' : 'model-a', name: provider }],
  }));
  store.composer.syncRuntimeFromSession(session);
  return store;
}

function attachActiveRun(store: AppStore, sessionId = 's1', responseId = 'r1') {
  store.sessionStore.patch(sessionId, { activeRun: true, activeResponseId: responseId });
  store.runs.value = {
    ...store.runs.peek(),
    [sessionId]: initialProjection({
      responseId,
      sessionId,
      epoch: 1,
      status: 'streaming',
      lastSequence: 0,
      startedRev: 1,
      reconnects: 0,
    }),
  };
}

beforeEach(() => localStorage.clear());

describe('cross-window committed runtime sync', () => {
  it('follows cross-provider handover from real response.created -> complete -> completed and sends without model_swap', async () => {
    const store = setupFollower();
    attachActiveRun(store);
    const sendRequests: Array<Record<string, unknown>> = [];
    store.endpoints.createResponse = vi.fn(async (body) => {
      sendRequests.push(body);
      throw new Error('stop after capturing request');
    });
    try {
      // Server sends provisional target runtime in response.created before handover commits.
      store.applyResponseEvent('s1', {
        type: 'response.created',
        response_id: 'r1',
        run_epoch: 1,
        sequence_number: 1,
        response: {
          id: 'r1',
          provider: 'provider-b',
          model: 'model-b',
          reasoning_effort: '',
        },
      });
      // Follower stays on committed runtime until handover commits.
      expect(store.selectedProvider.value).toBe('provider-a');
      expect(store.selectedModel.value).toBe('model-a');
      expect(store.selectedEffort.value).toBe('high');

      store.applyResponseEvent('s1', {
        type: 'response.model_swap.progress',
        response_id: 'r1',
        run_epoch: 1,
        sequence_number: 2,
        stage: 'complete',
        message: 'Switched to provider-b / model-b',
        previous_provider: 'provider-a',
        previous_model: 'model-a',
        previous_effort: 'high',
        target_provider: 'provider-b',
        target_model: 'model-b',
        target_effort: '',
      });

      expect(store.selectedProvider.value).toBe('provider-b');
      expect(store.selectedModel.value).toBe('model-b');
      expect(store.selectedEffort.value).toBe('');
      expect(store.endpoints.models).toHaveBeenCalledWith('provider-b', expect.any(AbortSignal));

      store.applyResponseEvent('s1', {
        type: 'response.completed',
        response_id: 'r1',
        run_epoch: 1,
        sequence_number: 3,
        response: {
          id: 'r1',
          provider: 'provider-b',
          model: 'model-b',
          reasoning_effort: '',
        },
      });
      store.sessionStore.patch('s1', { activeRun: false, activeResponseId: null });
      store.runs.value = {};

      store.prompt.value = 'follow-up from window 2';
      await store.send({ fromComposer: true });

      expect(sendRequests).toHaveLength(1);
      expect(sendRequests[0].provider).toBe('provider-b');
      expect(sendRequests[0].model).toBe('model-b');
      expect(sendRequests[0].reasoning_effort).toBeUndefined();
      expect(sendRequests[0].model_swap).toBeUndefined();
    } finally {
      store.dispose();
    }
  });

  it('keeps a follower on provider-a when response.created is followed by a failed handover rollback', () => {
    const store = setupFollower();
    attachActiveRun(store);
    try {
      store.applyResponseEvent('s1', {
        type: 'response.created',
        response_id: 'r1',
        run_epoch: 1,
        sequence_number: 1,
        response: {
          id: 'r1',
          provider: 'provider-b',
          model: 'model-b',
          reasoning_effort: 'low',
        },
      });
      store.applyResponseEvent('s1', {
        type: 'response.model_swap.progress',
        response_id: 'r1',
        run_epoch: 1,
        sequence_number: 2,
        stage: 'failed',
        message: 'Handover failed',
        previous_provider: 'provider-a',
        previous_model: 'model-a',
        previous_effort: 'high',
        target_provider: 'provider-b',
        target_model: 'model-b',
        target_effort: 'low',
      });

      expect(store.activeSession.value).toMatchObject({
        activeProvider: 'provider-a',
        activeModel: 'model-a',
        activeEffort: 'high',
      });
      expect(store.selectedProvider.value).toBe('provider-a');
      expect(store.selectedModel.value).toBe('model-a');
      expect(store.selectedEffort.value).toBe('high');
    } finally {
      store.dispose();
    }
  });

  it('preserves the initiating window retry target across failed live frames, snapshot recovery, and loadSession', async () => {
    const store = setupFollower();
    // Initiator picked provider-b / model-b / low before submitting.
    store.setPreference('provider', 'provider-b');
    store.setPreference('model', 'model-b');
    store.setPreference('effort', 'low');
    attachActiveRun(store);
    const internals = store as unknown as {
      streamResponse(responseId: string, sessionId: string, after: number): Promise<void>;
    };
    internals.streamResponse = vi.fn(async () => undefined);
    store.endpoints.sessionState = vi.fn(async () => ({
      provider: 'provider-b',
      model: 'model-b',
      reasoning_effort: '',
    }));
    store.endpoints.selectedSession = vi.fn(async () => ({
      selected_session: { id: 's1', provider: 'provider-b', model: 'model-b', transcript_rev: 2 },
      selected_transcript: { bodies: { rev: 2, messages: [] } },
    }));
    store.endpoints.response = vi.fn(async () => ({
      id: 'r1',
      status: 'failed',
      provider: 'provider-a',
      model: 'model-a',
      reasoning_effort: 'high',
      last_sequence_number: 5,
      recovery: {},
    }));
    store.endpoints.sessionState = vi.fn(async () => ({
      provider: 'provider-a',
      model: 'model-a',
      reasoning_effort: 'high',
      last_response_id: 'resp_prev',
    }));
    store.endpoints.selectedSession = vi.fn(async () => ({
      selected_session: {
        id: 's1',
        provider: 'provider-a',
        model: 'model-a',
        transcript_rev: 2,
      },
      selected_transcript: { bodies: { rev: 2, messages: [] } },
    }));
    try {
      // Provisional response.created puts target on session, then window misses live failed frame
      // and recovers a terminal failed snapshot naming provider-a.
      store.applyResponseEvent('s1', {
        type: 'response.created',
        response_id: 'r1',
        run_epoch: 1,
        sequence_number: 1,
        response: {
          id: 'r1',
          provider: 'provider-b',
          model: 'model-b',
          reasoning_effort: 'low',
        },
      });
      await store.runEngine.resumeResponse('s1', 'r1');
      await store.loadSession('s1');

      expect(store.activeSession.value).toMatchObject({
        activeProvider: 'provider-a',
        activeModel: 'model-a',
        activeEffort: 'high',
      });
      expect(store.selectedProvider.value).toBe('provider-b');
      expect(store.selectedModel.value).toBe('model-b');
      expect(store.selectedEffort.value).toBe('low');
    } finally {
      store.dispose();
    }
  });

  it('follows subsequent remote handovers in a window that previously initiated a successful swap', () => {
    const store = setupFollower();
    // Window 1 initiates A -> B.
    store.setPreference('provider', 'provider-b');
    store.setPreference('model', 'model-b');
    store.setPreference('effort', 'low');
    attachActiveRun(store, 's1', 'r1');
    try {
      store.applyResponseEvent('s1', {
        type: 'response.completed',
        response_id: 'r1',
        run_epoch: 1,
        sequence_number: 1,
        response: {
          id: 'r1',
          provider: 'provider-b',
          model: 'model-b',
          reasoning_effort: 'low',
        },
      });
      // Later, Window 2 hands over B -> C.
      attachActiveRun(store, 's1', 'r2');
      store.applyResponseEvent('s1', {
        type: 'response.model_swap.progress',
        response_id: 'r2',
        run_epoch: 1,
        sequence_number: 1,
        stage: 'complete',
        message: 'Switched to provider-c / model-c',
        previous_provider: 'provider-b',
        previous_model: 'model-b',
        previous_effort: 'low',
        target_provider: 'provider-c',
        target_model: 'model-c',
        target_effort: '',
      });

      expect(store.selectedProvider.value).toBe('provider-c');
      expect(store.selectedModel.value).toBe('model-c');
      expect(store.selectedEffort.value).toBe('');
    } finally {
      store.dispose();
    }
  });

  it('follows same-provider model switches over live SSE', () => {
    const store = setupFollower();
    attachActiveRun(store);
    try {
      store.applyResponseEvent('s1', {
        type: 'response.model_switch',
        response_id: 'r1',
        run_epoch: 1,
        sequence_number: 1,
        from_provider: 'provider-a',
        from_model: 'model-a',
        from_reasoning_effort: 'high',
        to_model: 'model-a-2',
        to_reasoning_effort: 'medium',
        boundary_id: 'r1:model-switch:1',
      });

      expect(store.selectedProvider.value).toBe('provider-a');
      expect(store.selectedModel.value).toBe('model-a-2');
      expect(store.selectedEffort.value).toBe('medium');
    } finally {
      store.dispose();
    }
  });

  it('follows committed runtime when an unattached window catches up via loadSession even with unsent draft text', async () => {
    const store = setupFollower();
    // Typing unsent text stamps the draft with the old effort; remote model swap must still update effort.
    store.prompt.value = 'half-written reply in window 2';
    store.composer.persist();
    store.endpoints.sessionState = vi.fn(async () => ({
      provider: 'provider-b',
      model: 'model-b',
      reasoning_effort: '',
      last_response_id: 'resp_after',
    }));
    store.endpoints.selectedSession = vi.fn(async () => ({
      selected_session: {
        id: 's1',
        provider: 'provider-b',
        model: 'model-b',
        transcript_rev: 3,
      },
      selected_transcript: { bodies: { rev: 3, messages: [] } },
    }));
    try {
      await store.loadSession('s1');
      expect(store.selectedProvider.value).toBe('provider-b');
      expect(store.selectedModel.value).toBe('model-b');
      expect(store.selectedEffort.value).toBe('');
    } finally {
      store.dispose();
    }
  });

  it('clears stale effort on catalog refresh before loadSession and then adopts confirmedEffort', async () => {
    const store = setupFollower();
    store.endpoints.sessions = vi.fn(async () => ({
      data: [
        {
          id: 's1',
          provider: 'provider-b',
          model: 'model-b',
          transcript_rev: 3,
        },
      ],
    }));
    store.endpoints.sessionState = vi.fn(async () => ({
      provider: 'provider-b',
      model: 'model-b',
      reasoning_effort: 'medium',
      last_response_id: 'resp_after',
    }));
    store.endpoints.selectedSession = vi.fn(async () => ({
      selected_session: {
        id: 's1',
        provider: 'provider-b',
        model: 'model-b',
        transcript_rev: 3,
      },
      selected_transcript: { bodies: { rev: 3, messages: [] } },
    }));
    try {
      await store.refreshSidebar();
      expect(store.selectedProvider.value).toBe('provider-b');
      expect(store.selectedModel.value).toBe('model-b');
      expect(store.selectedEffort.value).toBe('');

      await store.loadSession('s1');
      expect(store.selectedEffort.value).toBe('medium');
    } finally {
      store.dispose();
    }
  });

  it('follows committed runtime when refreshSessionMessages lands first', async () => {
    const store = setupFollower();
    store.endpoints.sessionState = vi.fn(async () => ({
      provider: 'provider-b',
      model: 'model-b',
      reasoning_effort: 'low',
      last_response_id: 'resp_after',
    }));
    store.endpoints.selectedSession = vi.fn(async () => ({
      selected_session: {
        id: 's1',
        provider: 'provider-b',
        model: 'model-b',
        transcript_rev: 4,
      },
      selected_transcript: { bodies: { rev: 4, messages: [] } },
    }));
    try {
      await store.runEngine.refreshSessionMessages('s1');
      expect(store.selectedProvider.value).toBe('provider-b');
      expect(store.selectedModel.value).toBe('model-b');
      expect(store.selectedEffort.value).toBe('low');
    } finally {
      store.dispose();
    }
  });

  it('follows committed runtime on terminal snapshot recovery but not on provisional in_progress snapshots', async () => {
    const store = setupFollower();
    attachActiveRun(store);
    const internals = store as unknown as {
      streamResponse(responseId: string, sessionId: string, after: number): Promise<void>;
    };
    internals.streamResponse = vi.fn(async () => undefined);
    store.endpoints.response = vi
      .fn()
      .mockResolvedValueOnce({
        id: 'r1',
        status: 'in_progress',
        provider: 'provider-b',
        model: 'model-b',
        reasoning_effort: '',
        last_sequence_number: 5,
        recovery: {},
      })
      .mockResolvedValueOnce({
        id: 'r1',
        status: 'completed',
        provider: 'provider-b',
        model: 'model-b',
        reasoning_effort: '',
        last_sequence_number: 6,
        recovery: {},
      });
    try {
      await store.runEngine.resumeResponse('s1', 'r1');
      expect(store.selectedProvider.value).toBe('provider-a');
      expect(store.selectedModel.value).toBe('model-a');

      await store.runEngine.resumeResponse('s1', 'r1');
      expect(store.selectedProvider.value).toBe('provider-b');
      expect(store.selectedModel.value).toBe('model-b');
      expect(store.selectedEffort.value).toBe('');
    } finally {
      store.dispose();
    }
  });

  it('preserves a deliberate local model override in an idle window when remote runtime changes', async () => {
    const store = setupFollower();
    store.setPreference('provider', 'provider-c');
    store.setPreference('model', 'model-c');
    store.endpoints.sessionState = vi.fn(async () => ({
      provider: 'provider-b',
      model: 'model-b',
      reasoning_effort: 'low',
      last_response_id: 'resp_after',
    }));
    store.endpoints.selectedSession = vi.fn(async () => ({
      selected_session: {
        id: 's1',
        provider: 'provider-b',
        model: 'model-b',
        transcript_rev: 3,
      },
      selected_transcript: { bodies: { rev: 3, messages: [] } },
    }));
    try {
      await store.loadSession('s1');
      expect(store.selectedProvider.value).toBe('provider-c');
      expect(store.selectedModel.value).toBe('model-c');
      expect(store.selectedEffort.value).toBe('high');
    } finally {
      store.dispose();
    }
  });

  it('does not pin an Auto picker to a concrete default model on first completion', () => {
    const store = new AppStore(config);
    const session = makeSession({
      activeProvider: '',
      activeModel: '',
      activeEffort: '',
      confirmedEffort: undefined,
    });
    store.sessions.value = [session];
    store.activeSessionId.value = 's1';
    store.draftActive.value = false;
    attachActiveRun(store);
    try {
      store.applyResponseEvent('s1', {
        type: 'response.completed',
        response_id: 'r1',
        run_epoch: 1,
        sequence_number: 1,
        response: {
          id: 'r1',
          provider: 'provider-a',
          model: 'model-a',
          reasoning_effort: '',
        },
      });
      expect(store.selectedProvider.value).toBe('');
      expect(store.selectedModel.value).toBe('');
    } finally {
      store.dispose();
    }
  });

  it('follows remote handovers even when the session stored a suffixed model id migrated in the picker', () => {
    const store = setupFollower({
      activeProvider: 'provider-a',
      activeModel: 'gpt-5-high',
      activeEffort: '',
      confirmedEffort: undefined,
    });
    // Simulate RuntimeStore.applyModels splitting gpt-5-high -> gpt-5 + high.
    store.setPreference('model', 'gpt-5', false);
    store.setPreference('effort', 'high', false);
    attachActiveRun(store);
    try {
      store.applyResponseEvent('s1', {
        type: 'response.completed',
        response_id: 'r1',
        run_epoch: 1,
        sequence_number: 1,
        response: {
          id: 'r1',
          provider: 'provider-b',
          model: 'model-b',
          reasoning_effort: 'low',
        },
      });
      expect(store.selectedProvider.value).toBe('provider-b');
      expect(store.selectedModel.value).toBe('model-b');
      expect(store.selectedEffort.value).toBe('low');
    } finally {
      store.dispose();
    }
  });

  it('never updates the global picker when a background session changes runtime', () => {
    const store = setupFollower();
    const other = makeSession({
      id: 's2',
      title: 'Background',
      activeProvider: 'provider-a',
      activeModel: 'model-a',
    });
    store.sessions.value = [...store.sessions.peek(), other];
    attachActiveRun(store, 's2', 'r2');
    try {
      store.applyResponseEvent('s2', {
        type: 'response.model_swap.progress',
        response_id: 'r2',
        run_epoch: 1,
        sequence_number: 1,
        stage: 'complete',
        message: 'Switched background session',
        previous_provider: 'provider-a',
        previous_model: 'model-a',
        previous_effort: 'high',
        target_provider: 'provider-b',
        target_model: 'model-b',
        target_effort: '',
      });

      expect(store.selectedProvider.value).toBe('provider-a');
      expect(store.selectedModel.value).toBe('model-a');
      expect(store.selectedEffort.value).toBe('high');
    } finally {
      store.dispose();
    }
  });
});
