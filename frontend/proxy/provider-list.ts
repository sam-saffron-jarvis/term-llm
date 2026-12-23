import type {
  ProxyAdminRoute,
  ProxyMCPServer,
  ProxyProvider,
  ProxyState,
} from '../src/api/proxy-client';
import { lastSeen } from './client-list';
import { button, el, input } from './dom';
import {
  providerApproval,
  providerFamilies,
  providerTitle,
  type ProviderGroup,
} from './provider-groups';
import { spendLimitSidebarInfo } from './provider-spend-format';

/** Lists stay scannable without a filter until they outgrow one screen. */
export const FILTER_THRESHOLD = 8;

export interface ProviderDotInfo {
  state: 'untested' | 'green' | 'orange' | 'red' | 'grey';
  className: string;
  tooltip: string;
  ariaLabel: string;
}

type ProviderStatusSubject = Pick<
  ProxyProvider,
  'status' | 'reason' | 'last_success_ms' | 'last_success_source' | 'last_test_ms' | 'last_test_ok'
> & { routes?: ProxyAdminRoute[]; mcp?: ProxyMCPServer };

/** A provider is disabled only when none of its routes are enabled. */
export function isProviderDisabled(provider: ProviderStatusSubject): boolean {
  if (provider.mcp) return false;
  if (provider.routes) {
    return provider.routes.length === 0 || provider.routes.every((route) => !route.enabled);
  }
  return provider.status === 'grey' && provider.reason === 'Disabled';
}

/**
 * Passive verification and configuration status for a provider dot.
 * The server-authoritative `status` always determines the dot color:
 * grey stays grey even with expired `last_success_ms` or an expired failed test.
 */
export function providerDotStatus(
  provider: ProviderStatusSubject,
  now = new Date(),
): ProviderDotInfo {
  if (provider.status === 'red' || provider.status === 'orange') {
    const fallback = provider.status === 'red' ? 'Needs attention' : 'Warning';
    const tooltip = provider.reason || fallback;
    return {
      state: provider.status,
      className: `provider-dot provider-dot-${provider.status}`,
      tooltip,
      ariaLabel: `Status: ${provider.status}${provider.reason ? `, ${provider.reason}` : ''}`,
    };
  }

  if (isProviderDisabled(provider)) {
    const tooltip = provider.reason || 'Disabled';
    return {
      state: 'grey',
      className: 'provider-dot provider-dot-grey',
      tooltip,
      ariaLabel: `Status: grey, ${tooltip}`,
    };
  }
  if (provider.status === 'green') {
    if (provider.mcp) {
      return {
        state: 'green',
        className: 'provider-dot provider-dot-green',
        tooltip: 'Connected',
        ariaLabel: 'Status: green, Connected',
      };
    }
    const lastSuccess = provider.last_success_ms;
    const lastTest = provider.last_test_ms;
    let tooltip: string;
    if (
      lastSuccess &&
      provider.last_success_source === 'request' &&
      (!lastTest || lastSuccess >= lastTest || provider.last_test_ok !== true)
    ) {
      tooltip = `Last request succeeded · ${lastSeen(lastSuccess, now)}`;
    } else if (provider.last_test_ok === true && lastTest) {
      tooltip = `Last test passed · ${lastSeen(lastTest, now)}`;
    } else if (lastSuccess && provider.last_success_source === 'test') {
      tooltip = `Last test passed · ${lastSeen(lastSuccess, now)}`;
    } else if (lastSuccess) {
      tooltip = `Last verified · ${lastSeen(lastSuccess, now)}`;
    } else if (provider.last_test_ok === true) {
      tooltip = 'Last test passed';
    } else {
      tooltip = 'Verified';
    }
    return {
      state: 'green',
      className: 'provider-dot provider-dot-green',
      tooltip,
      ariaLabel: lastSuccess || provider.last_test_ok !== undefined ? tooltip : 'Status: green',
    };
  }

  let tooltip = 'Not tested';
  if (provider.last_success_ms) {
    tooltip = `Not recently verified · last worked ${lastSeen(provider.last_success_ms, now)}`;
  } else if (provider.last_test_ms) {
    tooltip =
      provider.last_test_ok === false
        ? `Not recently verified · last test failed ${lastSeen(provider.last_test_ms, now)}`
        : `Not recently verified · last tested ${lastSeen(provider.last_test_ms, now)}`;
  }
  return {
    state: 'untested',
    className: 'provider-dot provider-dot-grey',
    tooltip,
    ariaLabel: tooltip,
  };
}

export function applyProviderDot(
  dot: HTMLElement,
  provider: ProviderStatusSubject,
  decorative = false,
): void {
  const info = providerDotStatus(provider);
  dot.className = info.className;
  dot.title = info.tooltip;
  if (decorative) {
    dot.removeAttribute('role');
    dot.removeAttribute('aria-label');
    dot.setAttribute('aria-hidden', 'true');
  } else {
    dot.removeAttribute('aria-hidden');
    dot.setAttribute('role', 'img');
    dot.setAttribute('aria-label', info.ariaLabel);
  }
}

export function providerDot(group: ProviderGroup): HTMLElement {
  const dot = el('span');
  applyProviderDot(dot, group, false);
  return dot;
}

function baseListItemNote(
  group: ProviderGroup,
  partial: number,
): { text: string; tone: string } | undefined {
  if (group.status !== 'green' && group.reason) {
    return { text: group.reason, tone: group.status };
  }
  if (partial) {
    return {
      text: `${partial} ${partial === 1 ? 'client needs' : 'clients need'} approval`,
      tone: 'orange',
    };
  }
  if (group.label !== group.id) {
    return { text: group.label, tone: '' };
  }
  return undefined;
}

function listItemNote(
  group: ProviderGroup,
  partial: number,
): { text: string; tone: string } | undefined {
  const base = baseListItemNote(group, partial);
  const spend = spendLimitSidebarInfo(group);
  if (!spend) return base;
  if (!base) return { text: spend.text, tone: spend.tone };
  if (base.tone && !spend.urgent) return base;
  const tone =
    base.tone === 'red' || spend.tone === 'red'
      ? 'red'
      : base.tone === 'orange' || spend.tone === 'orange'
        ? 'orange'
        : base.tone || spend.tone;
  return { text: `${base.text} · ${spend.text}`, tone };
}

function listItemLabel(group: ProviderGroup, access: number, partial: number): string {
  const spend = spendLimitSidebarInfo(group);
  return [
    providerTitle(group),
    group.reason,
    spend?.text,
    `${clientCount(access)} with access`,
    partial ? `${partial} ${partial === 1 ? 'needs' : 'need'} approval` : '',
  ]
    .filter(Boolean)
    .join(', ');
}

/**
 * Updates the detail header dot/status pill and matching sidebar list row in place
 * so server-authoritative health changes appear immediately without clearing manual test output.
 */
export function syncProviderStatus(
  detail: HTMLElement,
  group: ProviderGroup,
  state: ProxyState,
): void {
  const title = detail.querySelector<HTMLElement>('.provider-detail-title');
  if (title) {
    const detailDot = title.querySelector<HTMLElement>('.provider-dot');
    if (detailDot) applyProviderDot(detailDot, group, false);
    const existingPill = title.querySelector<HTMLElement>(
      '.provider-status:not(.provider-spend-status)',
    );
    if (group.reason) {
      const pill = existingPill ?? el('span');
      pill.textContent = group.reason;
      pill.className = `provider-status provider-status-${group.status}`;
      pill.dataset.statusKind = 'health';
      if (!existingPill) {
        const spendPill = title.querySelector<HTMLElement>('.provider-spend-status');
        if (spendPill) spendPill.before(pill);
        else title.append(pill);
      }
    } else {
      existingPill?.remove();
    }
  }
  const workspace = detail.closest('.provider-workspace');
  if (!workspace) return;
  const { access, partial } = approvalCounts(group, state);
  const note = listItemNote(group, partial);
  const ariaLabel = listItemLabel(group, access, partial);
  for (const item of workspace.querySelectorAll<HTMLElement>('.provider-list-item')) {
    if (item.dataset.provider !== group.id) continue;
    const listDot = item.querySelector<HTMLElement>('.provider-dot');
    if (listDot) applyProviderDot(listDot, group, true);
    const existingNote = item.querySelector<HTMLElement>('.provider-list-note');
    if (note) {
      const sub = existingNote ?? el('span');
      sub.textContent = note.text;
      sub.className = `provider-list-note${note.tone ? ` provider-list-note-${note.tone}` : ''}`;
      if (!existingNote) item.append(sub);
    } else {
      existingNote?.remove();
    }
    item.setAttribute('aria-label', ariaLabel);
  }
}

/** Clients with any access (the Access list) and those awaiting re-approval. */
export function approvalCounts(group: ProviderGroup, state: ProxyState) {
  let access = 0;
  let partial = 0;
  for (const caller of state.callers) {
    const approval = providerApproval(group, caller);
    if (approval !== 'none') access++;
    if (approval === 'partial') partial++;
  }
  return { access, partial };
}

export function clientCount(count: number): string {
  return `${count} ${count === 1 ? 'client' : 'clients'}`;
}

export function matchesFilter(group: ProviderGroup, value: string): boolean {
  const query = value.trim().toLowerCase();
  if (!query) return true;
  const haystack = [
    group.id,
    group.label,
    ...(group.mcp ? [group.mcp.url, group.mcp.client_url] : []),
    ...group.routes.map((route) => route.local_prefix),
  ];
  return haystack.some((entry) => entry.toLowerCase().includes(query));
}

export interface ProviderListOptions {
  groups: ProviderGroup[];
  state: ProxyState;
  selected?: string;
  filter: string;
  detailID: string;
  /** Returns false when another operation must finish first. */
  onSelect: (id: string) => boolean;
  onFilter: (value: string) => void;
}

/** The master list: one compact row per provider, grouped by family. */
export function providerList(options: ProviderListOptions): HTMLElement {
  const { groups, state, detailID } = options;
  const view = el('nav');
  view.className = 'provider-list';
  view.setAttribute('aria-label', 'Providers');
  const items: { group: ProviderGroup; row: HTMLLIElement }[] = [];
  const sections: { section: HTMLElement; rows: HTMLLIElement[] }[] = [];

  for (const [family, label] of providerFamilies) {
    const entries = groups.filter((group) => group.family === family);
    if (!entries.length) continue;
    const heading = el('h3', label);
    heading.className = 'provider-list-family';
    const list = el('ul');
    list.setAttribute('aria-label', label);
    const rows = entries.map((group) => {
      const row = el('li', providerItem(group));
      items.push({ group, row });
      return row;
    });
    list.append(...rows);
    const section = el('div', heading, list);
    sections.push({ section, rows });
  }

  function providerItem(group: ProviderGroup): HTMLButtonElement {
    const { access, partial } = approvalCounts(group, state);
    const name = el('span', group.id);
    name.className = 'provider-list-name';
    const count = el('span', String(access));
    count.className = 'provider-list-count';
    count.title = `${clientCount(access)} with access`;
    const item = button('', () => {
      if (item.getAttribute('aria-current') === 'true') return;
      options.onSelect(group.id);
    });
    item.className = 'provider-list-item';
    item.dataset.provider = group.id;
    item.dataset.routes = group.routes.map((route) => route.name).join(' ');
    item.setAttribute('aria-controls', detailID);
    if (group.id === options.selected) item.setAttribute('aria-current', 'true');
    const dot = el('span');
    applyProviderDot(dot, group, true);
    item.append(dot, name, count);
    const note = listItemNote(group, partial);
    if (note) {
      const sub = el('span', note.text);
      sub.className = `provider-list-note${note.tone ? ` provider-list-note-${note.tone}` : ''}`;
      item.append(sub);
    }
    item.setAttribute('aria-label', listItemLabel(group, access, partial));
    return item;
  }

  const empty = el('p', 'No providers match.');
  empty.className = 'provider-list-empty';
  function applyFilter(value: string) {
    for (const { group, row } of items) row.hidden = !matchesFilter(group, value);
    for (const { section, rows } of sections) section.hidden = rows.every((row) => row.hidden);
    empty.hidden = items.some(({ row }) => !row.hidden);
  }

  if (groups.length >= FILTER_THRESHOLD) {
    const search = input(options.filter, 'search');
    search.className = 'provider-list-filter';
    search.placeholder = 'Filter providers…';
    search.setAttribute('aria-label', 'Filter providers');
    search.addEventListener('input', () => {
      options.onFilter(search.value);
      applyFilter(search.value);
    });
    view.append(search);
  }
  view.append(...sections.map(({ section }) => section), empty);
  applyFilter(groups.length >= FILTER_THRESHOLD ? options.filter : '');
  return view;
}
