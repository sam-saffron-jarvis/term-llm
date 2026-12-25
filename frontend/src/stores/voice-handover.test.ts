import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { AppConfig } from '../app/config';
import type { Endpoints } from '../api/endpoints';
import { initialProjection } from '../domain/response';
import type { Session } from '../domain/types';
import { supportsVoiceHandover } from '../domain/voice-handover';
import type { LiveSnapshot, LiveStartResponse } from '../platform/live';
import { VoiceOperation } from '../platform/voice-operation';
import { AppStore } from './app-store';
import { LiveStore } from './live-store';

const testConfig: AppConfig = {
  prefix: '/chat',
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

function makeSSEStream() {
  const encoder = new TextEncoder();
  let controller: ReadableStreamDefaultController<Uint8Array> | null = null;
  const stream = new ReadableStream<Uint8Array>({
    start(ctrl) {
      controller = ctrl;
    },
  });
  return {
    response: new Response(stream, {
      status: 200,
      headers: { 'Content-Type': 'text/event-stream' },
    }),
    push(id: number, event: string, data: unknown) {
      controller?.enqueue(
        encoder.encode(`id: ${id}\nevent: ${event}\ndata: ${JSON.stringify(data)}\n\n`),
      );
    },
    close() {
      controller?.close();
    },
  };
}

function makeFakeDictationRecorder(chunks: string[], mimeType = 'audio/webm;codecs=opus') {
  return class FakeDictationRecorder {
    static isTypeSupported = (type: string) => type === mimeType;
    state: 'inactive' | 'recording' = 'inactive';
    mimeType = mimeType;
    private listeners = new Map<string, Array<(event: unknown) => void>>();

    addEventListener(event: string, listener: (ev: unknown) => void): void {
      const list = this.listeners.get(event) || [];
      list.push(listener);
      this.listeners.set(event, list);
    }

    start(): void {
      this.state = 'recording';
    }

    requestData(): void {}

    stop(): void {
      this.state = 'inactive';
      for (const text of chunks) {
        const blob = new Blob([text], { type: this.mimeType });
        for (const fn of this.listeners.get('dataavailable') || []) fn({ data: blob });
      }
      for (const fn of this.listeners.get('stop') || []) fn({});
    }
  };
}

beforeEach(() => {
  localStorage.clear();
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('VoiceOperation silence guard and handover clip', () => {
  it('blocks pure silent dictation before /v1/transcribe so spurious words are never inserted', async () => {
    const origRecorder = globalThis.MediaRecorder;
    const origSecure = globalThis.isSecureContext;
    const origMediaDevices = navigator.mediaDevices;
    Object.defineProperty(globalThis, 'isSecureContext', { value: true, configurable: true });
    Object.defineProperty(navigator, 'mediaDevices', {
      value: {
        getUserMedia: vi.fn(async () => ({
          getTracks: () => [{ stop: vi.fn(), addEventListener: vi.fn() }],
        })),
      },
      configurable: true,
    });
    (globalThis as unknown as { MediaRecorder: unknown }).MediaRecorder = makeFakeDictationRecorder(
      ['silent-bytes'],
    );

    const energySamples: Array<(rms: number) => void> = [];
    const upload = vi.fn(async () => ({ text: 'Thank you.' }));
    try {
      const op = new VoiceOperation(upload, {
        createEnergyMonitor: () => ({
          start: (_stream, cb) => {
            energySamples.push(cb);
          },
          stop: () => {
            energySamples.length = 0;
          },
        }),
      });
      await op.start('draft:new', 0);
      // Emit only silence-level energy samples.
      energySamples[0]?.(0.001);
      energySamples[0]?.(0.002);
      energySamples[0]?.(0.001);
      op.stop();
      await Promise.resolve();

      expect(upload).not.toHaveBeenCalled();
      expect(op.snapshot.phase).toBe('failed');
      expect(op.snapshot.transcript).toBeUndefined();
      expect(op.snapshot.error).toMatch(/No speech detected/i);
      op.dispose();

      // Non-silent recording DOES call /v1/transcribe and exposes in-memory handoverAudio.
      let fakePerfNow = 10_000;
      vi.spyOn(performance, 'now').mockImplementation(() => fakePerfNow);
      const op2 = new VoiceOperation(upload, {
        createEnergyMonitor: () => ({
          start: (_stream, cb) => {
            energySamples.push(cb);
          },
          stop: () => {
            energySamples.length = 0;
          },
        }),
      });
      await op2.start('draft:new', 0);
      fakePerfNow += 40;
      energySamples[0]?.(0.08);
      fakePerfNow += 40;
      energySamples[0]?.(0.09);
      fakePerfNow += 40;
      energySamples[0]?.(0.08);
      op2.stop();
      await vi.waitFor(() => expect(op2.snapshot.phase).toBe('complete'));
      expect(upload).toHaveBeenCalledOnce();
      expect(op2.snapshot.transcript).toBe('Thank you.');
      expect(op2.snapshot.handoverAudio?.blob.size).toBeGreaterThan(0);
      op2.dispose();
    } finally {
      (globalThis as unknown as { MediaRecorder: unknown }).MediaRecorder = origRecorder;
      Object.defineProperty(globalThis, 'isSecureContext', {
        value: origSecure,
        configurable: true,
      });
      Object.defineProperty(navigator, 'mediaDevices', {
        value: origMediaDevices,
        configurable: true,
      });
    }
  });
});

describe('Dictation voice handover defaults, privacy, swaps, and steering', () => {
  function setupAppStoreWithCapabilities(
    voiceHandover: Record<string, unknown> = {
      enabled: true,
      default_provider: 'openai',
      default_model: 'gpt-6.3-astra',
      eligible_providers: {
        openai: { default_model: 'gpt-6.3-astra', models: ['gpt-6.3-astra'] },
        chatgpt: { default_model: 'gpt-6.3-astra', models: ['gpt-6.3-astra'] },
      },
    },
  ) {
    const store = new AppStore(testConfig);
    store.runtime.applyVoiceHandoverCapability(voiceHandover);
    return store;
  }

  it('resolves server defaults on /chat/?new=1 without opening model picker or having a model catalog', async () => {
    const store = setupAppStoreWithCapabilities();
    // Simulate fresh /chat/?new=1: empty selectedProvider/selectedModel, empty modelCatalogs.
    store.selectedProvider.value = '';
    store.selectedModel.value = '';
    store.draftActive.value = true;
    store.activeSessionId.value = '';

    const handoverCalls: Array<{ scope: string; purpose: string; clientMessageId: string }> = [];
    const responseBodies: Array<Record<string, unknown>> = [];
    store.endpoints.voiceHandover = vi.fn(async (_blob, opts) => {
      handoverCalls.push({
        scope: opts.scope,
        purpose: opts.purpose,
        clientMessageId: opts.clientMessageId,
      });
      return { handover_id: 'vh_new_chat', duration_ms: 900 };
    });
    store.endpoints.createResponse = vi.fn(async (body) => {
      responseBodies.push(body as Record<string, unknown>);
      return new Response(
        'event: response.completed\ndata: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}\n\n',
        {
          status: 200,
          headers: { 'Content-Type': 'text/event-stream', 'x-session-id': 'sess_new' },
        },
      );
    });

    const ownerKey = store.composerOwnerKey();
    const expectedDraftScope = store.composer.runtimeDraftId();
    store.prompt.value = 'fix the parser';
    store.composer.recordDictationHandover(ownerKey, 'fix the parser', 'fix the parser', {
      blob: new Blob(['speech'], { type: 'audio/webm;codecs=opus' }),
      mediaType: 'audio/webm;codecs=opus',
      durationMs: 900,
    });

    await store.send({ fromComposer: true });

    expect(handoverCalls).toHaveLength(1);
    expect(handoverCalls[0].scope).toBe(expectedDraftScope);
    expect(handoverCalls[0].purpose).toBe('response');
    expect(responseBodies).toHaveLength(1);
    expect(responseBodies[0].voice_handover_id).toBe('vh_new_chat');
    store.dispose();
  });

  it('works with old cached model catalogs lacking voice_handover and skips unsupported models', () => {
    const store = setupAppStoreWithCapabilities();
    // Simulate an old cached catalog from before voice_handover existed.
    store.runtime.modelCatalogs.value = {
      openai: [
        { id: 'gpt-6.3-astra', name: 'gpt-6.3-astra', provider: 'openai' },
        { id: 'gpt-5.4', name: 'gpt-5.4', provider: 'openai' },
      ],
      chatgpt: [
        {
          id: 'gpt-6.3-astra',
          name: 'gpt-6.3-astra',
          provider: 'chatgpt',
          input_modalities: ['text', 'image'], // Account explicitly lacks audio.
        },
      ],
    };

    const check = (provider: string, model: string) =>
      supportsVoiceHandover({
        capability: store.runtime.voiceHandoverCapability,
        providers: store.runtime.providers.peek(),
        selectedProvider: store.runtime.selectedProvider.peek(),
        selectedModel: store.runtime.selectedModel.peek(),
        modelFor: (p, id) => store.runtime.modelFor(p, id),
        provider,
        model,
      });

    expect(check('openai', 'gpt-6.3-astra')).toBe(true);
    expect(check('openai', 'gpt-6.3-astra-high')).toBe(true);
    expect(check('openai', 'gpt-5.4')).toBe(false);
    expect(check('chatgpt', 'gpt-6.3-astra')).toBe(false);
    store.dispose();
  });

  it('uploads handover on existing session steering and never leaks after partial deletion or draft swap', async () => {
    const store = setupAppStoreWithCapabilities();
    const sess: Session = {
      id: 'sess-existing',
      title: 'Existing',
      name: '',
      mode: 'chat',
      origin: 'web',
      archived: false,
      pinned: false,
      created: 1,
      lastMessageAt: 1,
      messages: [],
      activeProvider: 'openai',
      activeModel: 'gpt-6.3-astra',
    };
    store.sessions.value = [sess];
    store.activeSessionId.value = sess.id;
    store.draftActive.value = false;

    const handoverCalls: Array<{ scope: string; purpose: string }> = [];
    const interruptPayloads: Array<Record<string, unknown>> = [];
    store.endpoints.voiceHandover = vi.fn(async (_blob, opts) => {
      handoverCalls.push({ scope: opts.scope, purpose: opts.purpose });
      return { handover_id: 'vh_existing', duration_ms: 800 };
    });
    store.endpoints.interrupt = vi.fn(async (_id, payload) => {
      interruptPayloads.push(payload as Record<string, unknown>);
      return { ok: true };
    });

    const clip = {
      blob: new Blob(['pin-speech'], { type: 'audio/webm;codecs=opus' }),
      mediaType: 'audio/webm;codecs=opus',
      durationMs: 800,
    };

    // 1. Partial deletion privacy test: deleting sensitive tail permanently clears clip,
    //    even if the text is later retyped verbatim.
    store.prompt.value = 'book lunch, my PIN is 1234';
    store.composer.recordDictationHandover(
      sess.id,
      'book lunch, my PIN is 1234',
      store.prompt.value,
      clip,
    );
    store.prompt.value = 'book lunch';
    store.prompt.value = 'book lunch, my PIN is 1234';
    expect(store.composer.consumeDictationHandover(sess.id, store.prompt.value)).toBeNull();

    // 2. Additions outside the exact span preserve the clip for steering.
    store.runs.value = {
      [sess.id]: initialProjection({
        responseId: 'r1',
        sessionId: sess.id,
        epoch: 1,
        status: 'streaming',
        lastSequence: 1,
        startedRev: 0,
        reconnects: 0,
      }),
    };
    store.runEngine.markResponseTransportActive(sess.id, 'r1');
    store.prompt.value = 'use json output';
    store.composer.recordDictationHandover(sess.id, 'use json output', store.prompt.value, clip);
    store.prompt.value = 'Please use json output instead';

    await store.steer(store.prompt.value);
    expect(handoverCalls).toEqual([{ scope: sess.id, purpose: 'steer' }]);
    expect(interruptPayloads).toHaveLength(1);
    expect(interruptPayloads[0]).toMatchObject({
      voice_handover_id: 'vh_existing',
      delivery: 'steer',
    });

    // 3. Draft swap clears any unconsumed clip so another draft cannot inherit it.
    store.prompt.value = 'old draft text';
    store.composer.recordDictationHandover(sess.id, 'old draft text', store.prompt.value, clip);
    store.composer.beginNewDraft(true, '');
    expect(store.composer.consumeDictationHandover(sess.id, 'old draft text')).toBeNull();

    // 4. Existing session normal send with empty activeProvider/activeModel resolves server defaults,
    //    while a follow-up typed-only message never uploads handover audio.
    const defaultSess: Session = {
      id: 'sess-defaults',
      title: 'Defaults',
      name: '',
      mode: 'chat',
      origin: 'web',
      archived: false,
      pinned: false,
      created: 1,
      lastMessageAt: 1,
      messages: [],
    };
    store.sessions.value = [sess, defaultSess];
    store.activeSessionId.value = defaultSess.id;
    store.draftActive.value = false;
    store.selectedProvider.value = '';
    store.selectedModel.value = '';
    const responseBodies: Array<Record<string, unknown>> = [];
    store.endpoints.createResponse = vi.fn(async (body) => {
      responseBodies.push(body as Record<string, unknown>);
      return new Response(
        'event: response.completed\ndata: {"type":"response.completed","response":{"id":"resp_ex","status":"completed"}}\n\n',
        {
          status: 200,
          headers: { 'Content-Type': 'text/event-stream', 'x-session-id': defaultSess.id },
        },
      );
    });
    handoverCalls.length = 0;
    store.prompt.value = 'check existing session';
    store.composer.recordDictationHandover(
      defaultSess.id,
      'check existing session',
      store.prompt.value,
      clip,
    );
    await store.send({ fromComposer: true });
    expect(handoverCalls).toEqual([{ scope: defaultSess.id, purpose: 'response' }]);
    expect(responseBodies[0].voice_handover_id).toBe('vh_existing');

    // Typed-only follow-up must NOT upload handover audio.
    store.runs.value = {};
    store.pendingIntents.value = {};
    store.prompt.value = 'typed follow up';
    await store.send({ fromComposer: true });
    expect(handoverCalls).toHaveLength(1);
    expect(responseBodies).toHaveLength(2);
    expect(responseBodies[1].voice_handover_id).toBeUndefined();
    store.dispose();
  });
});

describe('LiveStore audio handover lifecycle', () => {
  it('pins on queued delegation, uploads on request, and clears on typed input or session switch', async () => {
    const events = makeSSEStream();
    const audioUploads: Array<{
      liveId: string;
      delegationId: string;
      requestId: string;
      sessionId: string;
      payload: unknown;
    }> = [];
    const endpoints = {
      liveEvents: vi.fn(async () => events.response),
      liveText: vi.fn(async () => ({ ok: true as const })),
      liveDelegationAudio: vi.fn(
        async (
          liveId: string,
          delegationId: string,
          requestId: string,
          sessionId: string,
          payload: { blob: Blob; mediaType: string } | null,
        ) => {
          audioUploads.push({ liveId, delegationId, requestId, sessionId, payload });
          return new Response(JSON.stringify({ ok: true }), { status: 200 });
        },
      ),
    } as unknown as Endpoints;

    const speechClip = {
      blob: new Blob(['live-speech'], { type: 'audio/webm;codecs=opus' }),
      mediaType: 'audio/webm;codecs=opus',
      durationMs: 1_200,
    };
    const pinned = new Map<string, { sessionId: string; clip: typeof speechClip | null }>();
    let availableClip: typeof speechClip | null = speechClip;
    let listener: (snap: LiveSnapshot) => void = () => {};
    let snapshot: LiveSnapshot = {
      phase: 'idle',
      capability: { supported: true, reason: '' },
      generation: 0,
      liveId: '',
      sessionId: '',
    };
    const call = {
      get snapshot() {
        return snapshot;
      },
      subscribe(fn: (snap: LiveSnapshot) => void) {
        listener = fn;
        fn(snapshot);
        return () => {};
      },
      async start(sessionId: string): Promise<LiveStartResponse> {
        snapshot = { ...snapshot, phase: 'listening', liveId: 'live_1', sessionId };
        listener(snapshot);
        return { live_id: 'live_1', session_id: sessionId, audio_handover: true };
      },
      async stop() {},
      dispose() {},
      pinDelegationAudio(delegationId: string, sessionId: string) {
        pinned.set(delegationId, { sessionId, clip: availableClip });
        availableClip = null;
      },
      async takeDelegationAudio(delegationId: string, sessionId: string) {
        const entry = pinned.get(delegationId);
        pinned.delete(delegationId);
        return entry && entry.sessionId === sessionId ? entry.clip : null;
      },
      releaseDelegationAudio(delegationId: string) {
        pinned.delete(delegationId);
      },
      clearHandoverSession(sessionId: string) {
        for (const [id, entry] of pinned.entries()) {
          if (entry.sessionId === sessionId) pinned.delete(id);
        }
      },
      clearHandoverForTypedInput() {
        availableClip = null;
      },
    };

    const store = new LiveStore(endpoints, () => 'sess_live', call);
    store.applyCapability({ enabled: true });
    await expect(store.start()).resolves.toBe(true);

    // 1. Spoken delegation queued -> pinned -> requested -> uploaded with blob.
    events.push(1, 'live.delegation', {
      delegation_id: 'del_1',
      state: 'queued',
      session_id: 'sess_live',
    });
    events.push(2, 'live.audio_handover_requested', {
      delegation_id: 'del_1',
      request_id: 'req_1',
      session_id: 'sess_live',
      deadline_ms: Date.now() + 2_000,
    });
    await vi.waitFor(() => expect(audioUploads).toHaveLength(1));
    expect(audioUploads[0]).toMatchObject({
      liveId: 'live_1',
      delegationId: 'del_1',
      requestId: 'req_1',
      sessionId: 'sess_live',
    });
    expect(audioUploads[0].payload).not.toBeNull();

    // 2. Typed input clears buffered speech -> handover sends null ({available:false}).
    availableClip = speechClip;
    await expect(store.sendText('typed command')).resolves.toBe(true);
    events.push(3, 'live.delegation', {
      delegation_id: 'del_2',
      state: 'queued',
      session_id: 'sess_live',
    });
    events.push(4, 'live.audio_handover_requested', {
      delegation_id: 'del_2',
      request_id: 'req_2',
      session_id: 'sess_live',
      deadline_ms: Date.now() + 2_000,
    });
    await vi.waitFor(() => expect(audioUploads).toHaveLength(2));
    expect(audioUploads[1].payload).toBeNull();

    // 3. Session switch drops old session pin.
    availableClip = speechClip;
    events.push(5, 'live.delegation', {
      delegation_id: 'del_3',
      state: 'queued',
      session_id: 'sess_live',
    });
    events.push(6, 'live.session_changed', {
      session_id: 'sess_other',
      session_number: 2,
      title: 'Other',
    });
    await vi.waitFor(() => expect(store.sessionId.value).toBe('sess_other'));
    expect(pinned.has('del_3')).toBe(false);

    events.close();
    store.dispose();
  });
});
