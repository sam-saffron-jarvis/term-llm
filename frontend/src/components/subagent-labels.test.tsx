import { act, render, screen, within } from '@testing-library/preact';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import { AppStore } from '../stores/app-store';
import type { StatsChild } from '../api/endpoints';
import type { ToolCall } from '../domain/types';
import { convertServerMessages } from '../domain/transcript';
import { displayLabel, subagentTargets, subagentTitles } from '../domain/subagent-targets';
import { Transcript } from './Transcript';

const ID_A = '20261219-164233-1a2b3c4df8ac9841';
const ID_B = '20261219-164240-9f9e8d7c6b5a4f3e';

function child(overrides: Partial<StatsChild>): StatsChild {
  return {
    session_id: ID_A,
    parent_session_id: 's1',
    attention: false,
    revision: 1,
    title: '@jarvis: task',
    state: 'active',
    input_tokens: 0,
    output_tokens: 0,
    cached_input_tokens: 0,
    cache_write_tokens: 0,
    tool_calls: 0,
    llm_turns: 0,
    ...overrides,
  };
}

function storeWith(tools: ToolCall[], children: StatsChild[]) {
  const store = new AppStore({
    prefix: '/ui',
    version: 'v1',
    sidebarCategories: ['all'],
    agentName: '',
    agentNames: ['jarvis'],
    title: '',
    locationSharing: true,
    worktrees: true,
    hub: null,
    vapidKey: '',
  });
  store.sessions.value = [
    {
      id: 's1',
      title: 'Test',
      name: '',
      mode: 'chat',
      origin: 'web',
      archived: false,
      pinned: false,
      created: 1,
      lastMessageAt: 1,
      messages: [{ id: 'g', role: 'tool-group', content: '', created: 1, tools }],
    },
  ];
  store.activeSessionId.value = 's1';
  store.draftActive.value = false;
  store.endpoints.diffComments = vi.fn(async () => ({ comments: [], transcript_rev: 0 }));
  store.childSessionStore.children.value = children;
  store.resolveAndSelectSession = vi.fn(async () => null);
  return store;
}

function mount(store: AppStore) {
  return render(
    <StoreContext.Provider value={store}>
      <Transcript />
    </StoreContext.Provider>,
  );
}

describe('subagent assignments', () => {
  it('normalizes labels as untrusted single-line text', () => {
    expect(displayLabel('  Review\n\tcancellation\u001b[31m races ')).toBe(
      'Review cancellation [31m races',
    );
    expect(displayLabel('ping @jarvis')).toBe('');
    expect(displayLabel('x'.repeat(77))).toBe('');
    expect(displayLabel(7)).toBe('');
  });

  it('labels a watch by its targets, resolving in-flight handles for this parent only', async () => {
    const wait: ToolCall = {
      id: 'wait',
      name: 'wait_agent',
      status: 'running',
      arguments: `{"agent_ids":["ak7m4","${ID_B}"],"mode":"watch"}`,
    };
    const store = storeWith(
      [wait, { id: 'other', name: 'shell', status: 'done' }],
      [
        child({ session_id: ID_A, handle: 'ak7m4', label: 'Review cancellation races' }),
        child({ session_id: ID_B, handle: 'ap9x2', label: 'Test wake delivery after restart' }),
        child({ session_id: 'foreign', parent_session_id: 'other', handle: 'ak7m4', label: 'X' }),
      ],
    );
    const { container } = mount(store);
    const card = container.querySelector('.tool-group-card') as HTMLElement;
    expect(card).toHaveTextContent('Waiting for 2 subagents');
    const links = within(card).getAllByRole('button', { name: /^Open subagent: / });
    expect(links.map((link) => link.textContent)).toEqual([
      'Review cancellation races',
      'Test wake delivery after restart',
    ]);
    for (const hidden of ['ak7m4', 'ap9x2', ID_A, ID_B, 'Open subagent 1']) {
      expect(card).not.toHaveTextContent(hidden);
    }
    await userEvent.click(links[0]);
    expect(store.resolveAndSelectSession).toHaveBeenCalledWith(ID_A, false, { prepend: false });
    store.dispose();
  });

  it('keeps each historical call on its own point-in-time assignment after relabeling', () => {
    const messages = convertServerMessages([
      {
        id: 1,
        role: 'assistant',
        parts: [
          {
            type: 'function_call',
            call_id: 'steer',
            name: 'continue_agent',
            arguments: '{"agent_id":"ak7m4","instructions":"focus","label":"Old assignment"}',
          },
        ],
      },
      {
        id: 2,
        role: 'tool',
        parts: [
          {
            type: 'tool_result',
            name: 'continue_agent',
            call_id: 'steer',
            agent_session_ids: [ID_A],
            agent_targets: [
              {
                agent_id: ID_A,
                handle: 'ak7m4',
                label: 'Old assignment',
                intervention_disposition: 'queued',
              },
            ],
          },
        ],
      },
    ] as never);
    const tool = messages.flatMap((message) => message.tools || [])[0];
    const children = [child({ session_id: ID_A, label: 'New assignment', handle: 'ak7m4' })];
    expect(subagentTitles(subagentTargets(tool, children, 's1'))).toEqual(['Old assignment']);
    // Legacy history without a receipt label never borrows the current label.
    const legacy: ToolCall = { ...tool, agentTargets: undefined, status: 'done' };
    expect(subagentTargets(legacy, children, 's1')[0].label).toBe('');
  });

  it('heads spawn rows with the assignment and distinguishes repeated labels', async () => {
    const spawn = (id: string, label: string, sessionId: string): ToolCall => ({
      id,
      name: 'spawn_agent',
      status: 'done',
      arguments: JSON.stringify({ agent_name: 'jarvis', prompt: 'secret instructions', label }),
      subagent: { childSessionId: sessionId, agentName: 'jarvis', label, handle: 'ak7m4' },
    });
    const store = storeWith(
      [spawn('s-a', 'Eric', ID_A), spawn('s-b', 'Eric', ID_B)],
      [
        child({ session_id: ID_A, task_summary: 'Implement durable watches', model: 'sol-high' }),
        child({ session_id: ID_B, task_summary: 'Review cancellation races', model: 'sol-low' }),
      ],
    );
    const { container } = mount(store);
    const titles = [...container.querySelectorAll('.subagent-row-title')].map((n) => n.textContent);
    expect(titles).toEqual(['Eric · sol-high', 'Eric · sol-low']);
    expect(container.querySelector('.subagent-row-meta')).toHaveTextContent('jarvis · sol-high');
    expect(container).not.toHaveTextContent('secret instructions');
    expect(container).not.toHaveTextContent(ID_A);
    const tool = store.sessions.peek()[0].messages[0].tools!;
    const targets = tool.flatMap((t) =>
      subagentTargets(t, store.childSessionStore.children.peek(), 's1'),
    );
    expect(subagentTitles(targets)).toEqual(['Eric · sol-high', 'Eric · sol-low']);
    // Nothing distinguishes the repeats: an ordinal does, never a summary or ID.
    const same = targets.map((target) => ({ ...target, model: '' }));
    expect(subagentTitles(same)).toEqual(['Eric (1)', 'Eric (2)']);
    await userEvent.click(container.querySelector('.tool-group-toggle') as HTMLElement);
    await userEvent.click(
      container.querySelector('.tool-group-details .tool-toggle') as HTMLElement,
    );
    const details = container.querySelector('.subagent-identity') as HTMLElement;
    expect(details).toHaveTextContent('ak7m4');
    expect(details).toHaveTextContent(ID_A);
    store.dispose();
  });

  it('projects cancel_agent history and shows a spawn before its child exists', () => {
    const [cancel] = convertServerMessages([
      {
        id: 1,
        role: 'assistant',
        parts: [{ type: 'function_call', call_id: 'c', name: 'cancel_agent', arguments: '{}' }],
      },
      {
        id: 2,
        role: 'tool',
        parts: [
          {
            type: 'tool_result',
            name: 'cancel_agent',
            call_id: 'c',
            agent_session_ids: [ID_A],
            agent_targets: [{ agent_id: ID_A, label: 'Stopped work' }],
          },
        ],
      },
    ] as never).flatMap((message) => message.tools || []);
    expect(subagentTitles(subagentTargets(cancel, [child({})], 's1'))).toEqual(['Stopped work']);

    const store = storeWith(
      [
        {
          id: 'pending',
          name: 'spawn_agent',
          status: 'running',
          arguments: '{"agent_name":"reviewer","prompt":"p","label":"Audit the queue"}',
        },
      ],
      [],
    );
    const { container } = mount(store);
    expect(container.querySelector('.tool-summary')).toHaveTextContent('Audit the queue');
    expect(container.querySelector('.subagent-row-meta')).toHaveTextContent('reviewer');
    expect(container.querySelector('button[aria-label^="Open subagent"]')).toBeNull();
    expect(container.querySelector('.subagent-identity')).toBeNull();
    store.dispose();
  });

  it('renders hostile labels as plain text', () => {
    const store = storeWith(
      [
        {
          id: 'spawn',
          name: 'spawn_agent',
          status: 'running',
          arguments: '{"agent_name":"jarvis","label":"<img src=x onerror=alert(1)> **bold**"}',
        },
      ],
      [child({ parent_spawn_call_id: 'spawn' })],
    );
    const { container } = mount(store);
    act(() => undefined);
    expect(container.querySelector('img[src="x"]')).toBeNull();
    expect(container.querySelector('strong strong, .subagent-row-title b')).toBeNull();
    expect(screen.getByRole('button', { name: /^Open subagent: <img/ })).toBeInTheDocument();
    store.dispose();
  });
});
