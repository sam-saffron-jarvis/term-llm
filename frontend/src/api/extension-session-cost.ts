import { effect, signal, untracked } from '@preact/signals';
import type { AppStore } from '../stores/app-store';
import type { SessioncostCost, SessioncostReport } from './generated/types';

const refreshDelay = 250;

const amounts = ({ spend, api_value, effective }: SessioncostCost) =>
  Object.freeze({
    spend: Object.freeze({
      usd: spend.usd,
      reportedUsd: spend.reported_usd,
      estimatedUsd: spend.estimated_usd,
      partial: spend.partial,
    }),
    apiValue: Object.freeze(api_value),
    effective: Object.freeze(effective),
  });

const project = (cost: SessioncostReport) =>
  Object.freeze({
    sessionId: cost.session_id,
    total: amounts(cost.total),
    own: amounts(cost.own),
    descendants: amounts(cost.descendants),
    agents: Object.freeze(
      (cost.agents ?? []).map((agent) =>
        Object.freeze({
          sessionId: agent.session_id,
          parentSessionId: agent.parent_session_id ?? '',
          depth: agent.depth,
          agent: agent.agent ?? '',
          title: agent.title ?? '',
          model: agent.model ?? '',
          own: amounts(agent.own),
          total: amounts(agent.total),
        }),
      ),
    ),
    agentsTruncated: cost.agents_truncated === true,
  });

export type ExtensionSessionCost = ReturnType<typeof project>;
export type SessionCostListener = (cost: ExtensionSessionCost | null) => void;

/**
 * Follows the open session's recorded cost while anyone subscribes, reading it
 * again only when the server says usage changed.
 */
export class SessionCostWatch {
  private readonly current = signal<ExtensionSessionCost | null>(null);
  private listeners = 0;
  private details = 0;
  private stop = () => {};

  constructor(private readonly store: AppStore) {}

  subscribe(
    listener: SessionCostListener,
    report: (error: unknown) => void,
    agents: boolean,
    activation?: AbortSignal,
  ): () => void {
    if (typeof listener !== 'function') throw new TypeError('Expected a cost listener');
    const events = this.store.serverEventCoordinator;
    const lifetime = activation ? AbortSignal.any([activation, events.signal]) : events.signal;
    if (lifetime.aborted) return () => {};
    if (agents) this.details++;
    if (!this.listeners++) this.stop = this.start();
    else if (agents && this.details === 1) events.usageChanged?.();
    const unsubscribe = effect(() => {
      const cost = this.current.value;
      untracked(() => {
        try {
          // Detail always includes the root. A summary from an earlier
          // subscriber is still loading as far as this listener is concerned.
          listener(agents && cost?.agents.length === 0 ? null : cost);
        } catch (error) {
          report(error);
        }
      });
    });
    let active = true;
    const stop = () => {
      if (!active) return;
      active = false;
      lifetime.removeEventListener('abort', stop);
      unsubscribe();
      if (agents) this.details--;
      if (!--this.listeners) this.stop();
    };
    if (lifetime.aborted) stop();
    else lifetime.addEventListener('abort', stop);
    return stop;
  }

  private start(): () => void {
    const { activeSessionId, endpoints, serverEventCoordinator: events } = this.store;
    let request: AbortController | null = null;
    let timer = 0;
    let dirty = false;

    const load = async (id: string) => {
      const controller = (request = new AbortController());
      dirty = false;
      try {
        const cost = await endpoints.sessionCost(id, controller.signal, this.details > 0);
        if (request === controller) this.current.value = project(cost);
      } catch {
        // Keep the last figure for this session. The next change, or the feed
        // reconnecting, tries again.
      }
      if (request !== controller) return;
      request = null;
      if (dirty) schedule();
    };
    const schedule = () => {
      const id = activeSessionId.peek();
      if (!id || timer || events.signal.aborted) return;
      if (request) dirty = true;
      else
        timer = window.setTimeout(() => {
          timer = 0;
          void load(id);
        }, refreshDelay);
    };
    const reset = () => {
      window.clearTimeout(timer);
      timer = 0;
      request?.abort();
      request = null;
      this.current.value = null;
    };

    events.usageChanged = schedule;
    const unfollow = effect(() => {
      const id = activeSessionId.value;
      untracked(() => {
        reset();
        events.updateInterest(id, id);
        // Fold the ready event and replay into the initial read. Don't wait
        // indefinitely for a slow or unsupported feed.
        schedule();
      });
    });
    return () => {
      unfollow();
      reset();
      events.usageChanged = undefined;
      const id = activeSessionId.peek();
      events.updateInterest(id, id);
    };
  }
}
