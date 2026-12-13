import { effect, untracked } from '@preact/signals';
import type { AppStore } from '../stores/app-store';

interface TitleSnapshot {
  id: string;
  title: string;
  agent: string;
  projectId: string;
  responseId: string;
}

interface RefreshTitleOptions {
  /** Omit for no time cutoff. An equally long idle gap permits one new turn. */
  lookbackHours?: number;
  /** Context size and cadence are independent; both default to two. */
  maxTurns?: number;
  minNewTurns?: number;
}

/** Only expose saved titles, never a prompt-derived preview or the live session object. */
export function extensionTitles(store: AppStore) {
  return {
    watchTitle(id: string, callback: (snapshot: Readonly<TitleSnapshot> | null) => void) {
      let previous: TitleSnapshot | null | undefined;
      return effect(() => {
        const s = store.sessions.value.find((row) => row.id === id);
        const next =
          s && !s.archived && !s.delegated
            ? Object.freeze({
                id,
                title: s.name || s.generatedShortTitle || '',
                agent: s.agent || '',
                projectId: s.projectId || '',
                responseId:
                  !s.name &&
                  s.generatedShortTitle &&
                  !s.activeRun &&
                  s.attentionOutcome === 'completed'
                    ? s.attentionResponseId || ''
                    : '',
              })
            : null;
        if (
          previous === next ||
          (previous &&
            next &&
            previous.title === next.title &&
            previous.agent === next.agent &&
            previous.projectId === next.projectId &&
            previous.responseId === next.responseId)
        )
          return;
        previous = next;
        untracked(() => callback(next));
      });
    },
    async refreshTitle(
      { id, responseId, agent, projectId }: TitleSnapshot,
      { lookbackHours, maxTurns, minNewTurns }: RefreshTitleOptions = {},
    ) {
      if (!id || !responseId) return false;
      const result = await store.api.json<{ updated: boolean }>(
        `/v1/sessions/${encodeURIComponent(id)}/title/refresh`,
        {
          method: 'POST',
          redirect: 'error',
          body: JSON.stringify({
            response_id: responseId,
            agent,
            project_id: projectId,
            lookback_hours: lookbackHours,
            max_turns: maxTurns,
            min_new_turns: minNewTurns,
          }),
          signal: store.serverEventCoordinator.signal,
        },
        { policy: 'mutation', auth: 'session' },
      );
      return result.updated;
    },
  };
}
