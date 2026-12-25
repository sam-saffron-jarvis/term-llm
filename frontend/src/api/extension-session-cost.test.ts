import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppStore } from '../stores/app-store';
import { extensionHost } from '../stores/extension-host';
import { extensionRuntime } from '../stores/extension-runtime';
import { deferred, testConfig } from '../stores/store-test-fixtures';
import type { ExtensionSessionCost } from './extension-session-cost';
import type { SessioncostCost, SessioncostReport } from './generated/types';

let store: AppStore;
let read: ReturnType<typeof vi.fn>;
let interest: ReturnType<typeof vi.fn>;

const amount = (spend: number | null, value: number): SessioncostCost => ({
  spend: { usd: spend, reported_usd: 0, estimated_usd: spend ?? 0, partial: spend === null },
  api_value: { usd: value, partial: false },
  effective: { usd: value, partial: false },
});
const report = (id: string, value: number): SessioncostReport => ({
  session_id: id,
  total: amount(null, value),
  own: amount(0, 1),
  descendants: amount(null, value - 1),
  agents: [{ session_id: id, depth: 0, own: amount(0, 1), total: amount(null, value) }],
});
const settle = () => vi.advanceTimersByTimeAsync(300);
const values = (listener: ReturnType<typeof vi.fn>) =>
  listener.mock.calls.map(([cost]) => (cost as ExtensionSessionCost | null)?.total.apiValue.usd);

beforeEach(() => {
  vi.useFakeTimers();
  localStorage.clear();
  document.body.innerHTML = '<div id="root"></div><div id="extension-mount"></div>';
  store = new AppStore(testConfig);
  read = vi.fn(async (id: string, _signal: AbortSignal, agents: boolean) => {
    const result = report(id, 5);
    if (!agents) delete result.agents;
    return result;
  });
  store.endpoints.sessionCost = read as never;
  interest = vi.spyOn(store.serverEventCoordinator, 'updateInterest') as never;
});

afterEach(() => {
  store.dispose();
  extensionRuntime.errors.value = [];
  vi.useRealTimers();
});

describe('session cost', () => {
  it('shares one read, refreshes on changes, and stops with the last subscriber', async () => {
    const first = vi.fn();
    const second = vi.fn();
    const ui = extensionHost(store, 'meter');
    store.activeSessionId.value = 's1';
    expect(read).not.toHaveBeenCalled();
    const stopFirst = ui.onSessionCostChanged(first);
    const stopSecond = extensionHost(store, 'other').onSessionCostChanged(second, { agents: true });
    store.serverEventCoordinator.usageChanged!(); // feed ready
    await settle();
    expect(read).toHaveBeenCalledOnce();
    expect(interest).toHaveBeenLastCalledWith('s1', 's1');
    expect(read).toHaveBeenCalledWith('s1', expect.anything(), true);
    expect(first).toHaveBeenLastCalledWith({
      sessionId: 's1',
      total: {
        spend: { usd: null, reportedUsd: 0, estimatedUsd: 0, partial: true },
        apiValue: { usd: 5, partial: false },
        effective: { usd: 5, partial: false },
      },
      own: {
        spend: { usd: 0, reportedUsd: 0, estimatedUsd: 0, partial: false },
        apiValue: { usd: 1, partial: false },
        effective: { usd: 1, partial: false },
      },
      descendants: expect.anything(),
      agents: [expect.objectContaining({ sessionId: 's1', parentSessionId: '', depth: 0 })],
      agentsTruncated: false,
    });

    read.mockResolvedValue(report('s1', 6));
    for (let i = 0; i < 5; i++) store.serverEventCoordinator.usageChanged!();
    await settle();
    expect(read).toHaveBeenCalledTimes(2);
    expect(values(second)).toEqual([undefined, 5, 6]);

    stopFirst();
    stopFirst();
    expect(store.serverEventCoordinator.usageChanged).toBeDefined();
    stopSecond();
    expect(store.serverEventCoordinator.usageChanged).toBeUndefined();
    expect(interest).toHaveBeenLastCalledWith('s1', 's1');
    store.activeSessionId.value = 's2';
    await settle();
    expect(read).toHaveBeenCalledTimes(2);
  });

  it('keeps the receipt-adjusted total distinct from plan spend and retail value', async () => {
    store.activeSessionId.value = 's1';
    const result = report('s1', 10);
    result.total.spend = { usd: 2, reported_usd: 2, estimated_usd: 0, partial: false };
    result.total.effective = { usd: 7, partial: false };
    read.mockResolvedValue(result);
    const listener = vi.fn();
    extensionHost(store, 'meter').onSessionCostChanged(listener);
    await settle();
    const { total } = listener.mock.lastCall![0] as ExtensionSessionCost;
    expect(total.effective).toEqual({ usd: 7, partial: false });
    expect(Object.isFrozen(total.effective)).toBe(true);
  });

  it('requests a breakdown only while someone wants one, without reconnecting', async () => {
    store.activeSessionId.value = 's1';
    const ui = extensionHost(store, 'meter');
    ui.onSessionCostChanged(vi.fn());
    await settle();
    const details = vi.fn();
    const stop = ui.onSessionCostChanged(details, { agents: true });
    expect(details).toHaveBeenCalledExactlyOnceWith(null);
    await settle();
    expect(details).toHaveBeenLastCalledWith(
      expect.objectContaining({ agents: [expect.objectContaining({ sessionId: 's1' })] }),
    );
    stop();
    store.serverEventCoordinator.usageChanged!();
    await settle();
    expect(read.mock.calls.map((args) => args[2])).toEqual([false, true, false]);
    expect(interest).toHaveBeenCalledOnce();
  });

  it('never shows one session the cost of another', async () => {
    const slow = deferred<SessioncostReport>();
    read.mockReturnValueOnce(slow.promise);
    const listener = vi.fn();
    store.activeSessionId.value = 's1';
    extensionHost(store, 'meter').onSessionCostChanged(listener);
    await settle();
    store.activeSessionId.value = 's2';
    slow.resolve(report('s1', 99));
    await settle();
    expect(values(listener)).toEqual([undefined, 5]);
    store.activeSessionId.value = '';
    await settle();
    expect(listener).toHaveBeenLastCalledWith(null);
    expect(read).toHaveBeenCalledTimes(2);
  });

  it('reads again after a change that arrived mid-read, and keeps a figure through failure', async () => {
    const listener = vi.fn();
    store.activeSessionId.value = 's1';
    extensionHost(store, 'meter').onSessionCostChanged(listener);
    await settle();
    const slow = deferred<SessioncostReport>();
    read.mockReturnValueOnce(slow.promise).mockRejectedValueOnce(new Error('offline'));
    store.serverEventCoordinator.usageChanged!();
    await settle();
    store.serverEventCoordinator.usageChanged!();
    await settle();
    expect(read).toHaveBeenCalledTimes(2);
    slow.resolve(report('s1', 7));
    await settle();
    expect(read).toHaveBeenCalledTimes(3);
    expect(values(listener)).toEqual([undefined, 5, 7]);
  });

  it('drops pending reads on disposal and ignores late activation callbacks', async () => {
    const activation = new AbortController();
    const ui = extensionHost(store, 'meter', undefined, activation.signal);
    store.activeSessionId.value = 's1';
    activation.abort();
    ui.onSessionCostChanged(vi.fn());
    expect(interest).not.toHaveBeenCalled();
    extensionHost(store, 'other').onSessionCostChanged(vi.fn());
    store.serverEventCoordinator.dispose();
    await settle();
    expect(read).not.toHaveBeenCalled();
    expect(store.serverEventCoordinator.usageChanged).toBeUndefined();
  });

  it('reports a broken listener without breaking the others, and stops with its activation', async () => {
    const activation = new AbortController();
    const listener = vi.fn();
    store.activeSessionId.value = 's1';
    extensionHost(store, 'broken', undefined, activation.signal).onSessionCostChanged(() => {
      throw new Error('listener');
    });
    const stop = extensionHost(store, 'meter').onSessionCostChanged(listener);
    await settle();
    expect(values(listener)).toEqual([undefined, 5]);
    expect(extensionRuntime.errors.value).toEqual(['broken: Error: listener']);
    stop();
    activation.abort();
    expect(store.serverEventCoordinator.usageChanged).toBeUndefined();
  });
});
