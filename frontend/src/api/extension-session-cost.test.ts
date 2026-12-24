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
  read = vi.fn(async (id: string) => report(id, 5));
  store.endpoints.sessionCost = read as never;
  interest = vi.spyOn(store.serverEventCoordinator, 'updateUsageInterest') as never;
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
    const stopSecond = extensionHost(store, 'other').onSessionCostChanged(second);
    await settle();
    expect(read).toHaveBeenCalledOnce();
    expect(interest).toHaveBeenLastCalledWith('s1');
    expect(first).toHaveBeenLastCalledWith({
      sessionId: 's1',
      total: {
        spend: { usd: null, reportedUsd: 0, estimatedUsd: 0, partial: true },
        apiValue: { usd: 5, partial: false },
      },
      own: {
        spend: { usd: 0, reportedUsd: 0, estimatedUsd: 0, partial: false },
        apiValue: { usd: 1, partial: false },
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
    expect(interest).toHaveBeenLastCalledWith('');
    store.activeSessionId.value = 's2';
    await settle();
    expect(read).toHaveBeenCalledTimes(2);
  });

  it('never shows one session the cost of another', async () => {
    const slow = deferred<SessioncostReport>();
    read.mockReturnValueOnce(slow.promise);
    const listener = vi.fn();
    store.activeSessionId.value = 's1';
    extensionHost(store, 'meter').onSessionCostChanged(listener);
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
