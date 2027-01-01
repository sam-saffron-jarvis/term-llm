import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/preact';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as boards from '../api/activity-swarm-board';
import { APIError } from '../api/client';
import type { ActivitySnapshot } from '../api/endpoints';
import type { SwarmBoardDetail, SwarmBoardSummary } from '../api/generated/types';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import { deferred, testConfig, testSession } from '../stores/store-test-fixtures';
import { activityCell, activitySnapshot } from '../test/activity-fixtures';
import { ActivitySheet } from './ActivitySheet';

const board: SwarmBoardSummary = {
  id: 'inspect-board',
  label: 'Implement /inspect tool definitions',
  workers: 16,
  post_count: 2,
  started_at: 1_750_000_000_000,
};
const posts = [
  {
    id: 1,
    from: 'integrator',
    agent: 'developer',
    message: 'I’ll own discovery.\nUse the shared <strong>definition index</strong>.',
    created_at: board.started_at + 1000,
  },
  {
    id: 2,
    from: 'w02',
    agent: 'codebase',
    message: 'The index is ready.',
    created_at: board.started_at + 2000,
  },
] satisfies SwarmBoardDetail['posts'];

let store: AppStore;
afterEach(() => {
  store?.dispose();
  vi.restoreAllMocks();
});

function mount(snapshot: ActivitySnapshot) {
  store = new AppStore(testConfig);
  store.sessions.value = [testSession({ id: 'parent', agent: 'developer' })];
  store.activeSessionId.value = 'parent';
  store.draftActive.value = false;
  store.childSessionStore.activitySessionId.value = 'parent';
  store.childSessionStore.activity.value = snapshot;
  render(
    <StoreContext.Provider value={store}>
      <ActivitySheet onClose={vi.fn()} />
    </StoreContext.Provider>,
  );
  return within(screen.getByRole('dialog', { name: 'Activity' }));
}

function boardRow(dialog: ReturnType<typeof within>, label = board.label) {
  return within(dialog.getByRole('region', { name: 'Swarm boards' })).getByRole('button', {
    name: (name) => name.includes(label),
  });
}

function expectBefore(first: HTMLElement, second: HTMLElement) {
  expect(first.compareDocumentPosition(second) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
}

describe('ActivitySheet swarm boards', () => {
  it('places the optional board section between the conversation root and the unchanged agent and script rows', async () => {
    const dialog = mount(activitySnapshot());
    const agents = dialog.getByRole('region', { name: 'Subagents' });
    expect(agents).toHaveTextContent('Fix navigation');
    expect(dialog.queryByRole('region', { name: 'Swarm boards' })).toBeNull();

    const cells = [activityCell({ cell_id: 's3k9x', label: 'Check transfer' })];
    const scripts = vi
      .spyOn(store.endpoints, 'scriptCells')
      .mockResolvedValue({ cells, pending_approvals: [] });
    act(() => {
      store.childSessionStore.activity.value = activitySnapshot({ swarm_boards: [board], cells });
    });

    const row = boardRow(dialog);
    expect(row).toHaveTextContent('16 workers · 2 posts');
    expect(row).toHaveAccessibleName(/Running/);
    expectBefore(dialog.getByText('this chat'), row);
    expectBefore(row, dialog.getByRole('button', { name: /Fix navigation/ }));
    const script = dialog.getByRole('heading', { name: 'Check transfer' });
    expect(script).toBeVisible();
    expectBefore(row, script);
    await waitFor(() => expect(scripts).toHaveBeenCalledWith('parent'));
  });

  it('shows who the parent addressed', async () => {
    const dialog = mount(activitySnapshot({ agents: [], swarm_boards: [board] }));
    const post = { ...posts[0], from: 'parent', agent: '', to: ['err1', 'w02'] };
    vi.spyOn(boards, 'sessionActivityBoard').mockResolvedValueOnce({ ...board, posts: [post] });
    fireEvent.click(boardRow(dialog));
    const list = await dialog.findByRole('list', { name: 'Board posts' });
    expect(within(list).getByText('parent')).toBeVisible();
    expect(within(list).getByText('to err1, w02')).toBeVisible();
  });

  it('loads scoped board posts as chronological plain text and refreshes them with Activity', async () => {
    const dialog = mount(activitySnapshot({ agents: [], swarm_boards: [board] }));
    const detail = vi
      .spyOn(boards, 'sessionActivityBoard')
      .mockResolvedValueOnce({ ...board, posts });
    expect(dialog.queryByText(/No related activity/)).toBeNull();
    fireEvent.click(boardRow(dialog));
    const list = await dialog.findByRole('list', { name: 'Board posts' });
    const items = within(list).getAllByRole('listitem');
    expect(items).toHaveLength(posts.length);
    for (const [index, post] of posts.entries()) {
      const item = items[index];
      const worker = within(item).getByText(post.from);
      expect(worker).toBeVisible();
      expect(worker.dataset.tone).toMatch(/^[0-3]$/);
      expect(within(item).getByText(post.agent)).toBeVisible();
      expect(item.querySelector('time')).toHaveAttribute(
        'datetime',
        new Date(post.created_at).toISOString(),
      );
    }
    const first = within(items[0]).getByText(/definition index/);
    expect(first.textContent).toBe(posts[0].message);
    expect(first.querySelector('strong')).toBeNull();
    expect(within(items[1]).getByText(posts[1].message)).toBeVisible();
    expect(dialog.queryByRole('textbox')).toBeNull();
    expect(detail).toHaveBeenCalledWith(store.api, 'parent', board.id, expect.any(AbortSignal));

    const finished = { ...board, ended_at: board.started_at + 4000, post_count: 3 };
    const last = {
      ...posts[1],
      id: 3,
      message: 'Final update.',
      created_at: board.started_at + 3000,
    };
    detail.mockResolvedValue({ ...finished, posts: [...posts, last] });
    const refresh = vi
      .spyOn(store.endpoints, 'sessionActivity')
      .mockResolvedValue(activitySnapshot({ agents: [], swarm_boards: [finished] }));
    await act(async () => store.childSessionStore.refreshActivity());
    expect(refresh).toHaveBeenCalledOnce();
    expect(await dialog.findByText(last.message)).toBeVisible();
    expect(detail).toHaveBeenCalledTimes(2);
    fireEvent.click(dialog.getByRole('button', { name: 'Back to activity' }));
    const row = boardRow(dialog);
    expect(row).toHaveFocus();
    expect(row).toHaveTextContent('16 workers · 3 posts');
    expect(row).toHaveAccessibleName(/Finished/);
  });

  it('distinguishes an empty board, a retained suffix and loss of access', async () => {
    const snapshot = (post_count: number) =>
      activitySnapshot({ agents: [], swarm_boards: [{ ...board, post_count }] });
    const dialog = mount(snapshot(0));
    vi.spyOn(boards, 'sessionActivityBoard')
      .mockResolvedValueOnce({ ...board, post_count: 0, posts: [] })
      .mockResolvedValueOnce({ ...board, post_count: 202, posts })
      .mockRejectedValueOnce(new APIError('Forbidden', 403));
    fireEvent.click(boardRow(dialog));
    expect(await dialog.findByText('No posts yet.')).toBeVisible();
    act(() => {
      store.childSessionStore.activity.value = snapshot(202);
    });
    expect(await dialog.findByText('Showing last 2 of 202 posts.')).toBeVisible();
    expect(dialog.getByText(posts[1].message)).toBeVisible();
    act(() => {
      store.childSessionStore.activity.value = snapshot(203);
    });
    expect(await dialog.findByText('Swarm board is no longer available.')).toBeVisible();
    expect(dialog.queryByText(posts[1].message)).toBeNull();
  });

  it('keeps Back available after removal and ignores a late detail from a different session', async () => {
    const dialog = mount(activitySnapshot({ agents: [], swarm_boards: [board] }));
    const retained = deferred<SwarmBoardDetail>();
    const oldScope = deferred<SwarmBoardDetail>();
    const detail = vi
      .spyOn(boards, 'sessionActivityBoard')
      .mockReturnValueOnce(retained.promise)
      .mockReturnValueOnce(oldScope.promise);
    fireEvent.click(boardRow(dialog));
    await waitFor(() => expect(detail).toHaveBeenCalledTimes(1));
    act(() => {
      store.childSessionStore.activity.value = activitySnapshot({ agents: [] });
    });
    await act(async () => retained.resolve({ ...board, posts }));
    expect(dialog.getByText('Swarm board is no longer available.')).toBeVisible();
    expect(dialog.queryByText(posts[1].message)).toBeNull();
    fireEvent.click(dialog.getByRole('button', { name: 'Back to activity' }));
    expect(dialog.queryByRole('region', { name: 'Swarm boards' })).toBeNull();
    expect(dialog.getByText(/No related activity/)).toBeVisible();

    act(() => {
      store.childSessionStore.activity.value = activitySnapshot({ swarm_boards: [board] });
    });
    fireEvent.click(boardRow(dialog));
    await waitFor(() => expect(detail).toHaveBeenCalledTimes(2));
    act(() => {
      store.childSessionStore.activitySessionId.value = 'other';
    });
    await act(async () => oldScope.resolve({ ...board, posts }));
    expect(dialog.queryByRole('region', { name: 'Swarm boards' })).toBeNull();
    expect(dialog.queryByRole('button', { name: 'Back to activity' })).toBeNull();
    expect(dialog.queryByText(posts[1].message)).toBeNull();

    const other = { ...board, label: 'Other conversation board', post_count: 1 };
    const message = 'Only visible in the other conversation.';
    detail.mockResolvedValue({ ...other, posts: [{ ...posts[0], message }] });
    act(() => {
      store.childSessionStore.activity.value = activitySnapshot({
        session_id: 'other',
        agents: [],
        swarm_boards: [other],
      });
    });
    fireEvent.click(boardRow(dialog, other.label));
    expect(await dialog.findByText(message)).toBeVisible();
    expect(detail).toHaveBeenLastCalledWith(store.api, 'other', other.id, expect.any(AbortSignal));
    expect(dialog.queryByText(posts[1].message)).toBeNull();
  });
});
