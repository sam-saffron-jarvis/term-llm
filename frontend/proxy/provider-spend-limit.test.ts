import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  fireEvent,
  getByLabelText,
  getByRole,
  queryByRole,
  waitFor,
} from '@testing-library/preact';
import {
  ProxyAPIError,
  ProxyClient,
  type ProxyAdminRoute,
  type ProxyCaller,
  type ProxyProvider,
  type ProxySpendLimitPreview,
  type ProxySpendLimitStatus,
  type ProxyState,
} from '../src/api/proxy-client';
import { disposeView, type UIContext } from './dom';
import {
  formatLimitInputValue,
  formatPairUSD,
  formatResetSchedule,
  formatUSD,
  parseSpendLimitInput,
} from './provider-spend-format';
import { openProvider, providerItem } from './provider-test-helpers';
import { routeForm } from './route-form';
import { routesView } from './routes';

const auth = { header: 'Authorization', prefix: 'Bearer ' };

function makeRoute(overrides: Partial<ProxyAdminRoute> & { name: string }): ProxyAdminRoute {
  return {
    serves: [],
    profile: overrides.name,
    provider: overrides.name,
    local_prefix: `/${overrides.name}/`,
    upstream: `https://api.${overrides.name}.test/v1`,
    caller_auth: auth,
    enabled: true,
    allow_insecure_http: false,
    set_headers: { Authorization: { secret: overrides.name, prefix: 'Bearer ' } },
    billing: 'pay_as_you_go',
    usage: 'auto',
    ...overrides,
  };
}

function makeProvider(overrides: Partial<ProxyProvider> & { id: string }): ProxyProvider {
  return {
    label: overrides.id,
    family: 'inference',
    status: 'green',
    reason: '',
    routes: [overrides.id],
    testable: true,
    ...overrides,
  };
}

function makeCaller(overrides: Partial<ProxyCaller> & { id: string; name: string }): ProxyCaller {
  return {
    created: 1,
    revoked: false,
    grants: ['openai'],
    created_by: '',
    external_id: '',
    ...overrides,
  };
}

function makeSpendLimit(overrides: Partial<ProxySpendLimitStatus> = {}): ProxySpendLimitStatus {
  return {
    period: 'day',
    limit_micros: 10_000_000,
    spent_micros: 8_400_000,
    timezone: 'Australia/Sydney',
    resets_at: '2026-12-24T00:00:00+11:00',
    clients: { c_ci: 4_800_000, c_mac: 2_400_000, c_note: 1_200_000 },
    ...overrides,
  };
}

function setup(
  providers: ProxyProvider[],
  overrides: Partial<ProxyState> = {},
  contextOverrides: Partial<UIContext> = {},
) {
  const routes =
    overrides.routes ??
    providers
      .filter((provider) => provider.family !== 'mcp')
      .map((provider) =>
        makeRoute({
          name: provider.id,
          provider: provider.id,
          billing: provider.spend_limit_eligible ? 'pay_as_you_go' : 'plan',
        }),
      );
  const state: ProxyState = {
    defaults: null,
    auth: 'bearer',
    mode: 'ui',
    revision: 7,
    csrf: 'csrf',
    admin_keys: [],
    accounts: [],
    secrets: routes.map((r) => ({ name: r.name, source: 'stored' as const, routes: [r.name] })),
    routes,
    providers,
    callers: [
      makeCaller({ id: 'c_ci', name: 'ci-runner', last_used: 3_000 }),
      makeCaller({ id: 'c_mac', name: 'sam-mac', last_used: 2_000 }),
      makeCaller({ id: 'c_note', name: 'notebook', last_used: 1_000 }),
    ],
    money: { timezone: 'Australia/Sydney' },
    ...overrides,
  };
  const api = new ProxyClient(vi.fn());
  const previewSpy = vi.spyOn(api, 'providerSpendLimit');
  const updateSpy = vi.spyOn(api, 'updateProviderSpendLimit').mockResolvedValue({ revision: 8 });
  const announce = vi.fn();
  const toast = vi.fn();
  const refresh = vi.fn(async () => state as ProxyState | undefined);
  const context: UIContext = {
    run: async (action) => {
      try {
        await action();
        return true;
      } catch (error) {
        announce(error instanceof Error ? error.message : 'failed');
        return false;
      }
    },
    refresh,
    announce,
    toast,
    navigate: vi.fn(),
    protectToken: vi.fn(),
    hasProtectedToken: () => false,
    ...contextOverrides,
  };
  const root = routesView(state, api, context);
  document.body.append(root);
  return { root, api, state, context, previewSpy, updateSpy, announce, toast, refresh };
}

afterEach(() => {
  for (const child of [...document.body.children]) {
    disposeView(child);
    child.remove();
  }
  vi.restoreAllMocks();
});

describe('spend limit formatting and parsing helpers', () => {
  it('parses USD inputs via budgetMicros and rejects zero, negative, invalid, and overflow values', () => {
    expect(parseSpendLimitInput('')).toEqual({ empty: true });
    expect(parseSpendLimitInput('10')).toEqual({ micros: 10_000_000 });
    expect(parseSpendLimitInput('10.25')).toEqual({ micros: 10_250_000 });
    expect(parseSpendLimitInput('0.000001')).toEqual({ micros: 1 });
    expect(parseSpendLimitInput('0').error).toMatch(/positive/i);
    expect(parseSpendLimitInput('0.00').error).toMatch(/positive/i);
    expect(parseSpendLimitInput('-5').error).toMatch(/positive/i);
    expect(parseSpendLimitInput('abc').error).toMatch(/positive/i);
    expect(parseSpendLimitInput('9007199254.740992').error).toMatch(/too large/i);
  });

  it('formats sub-cent boundaries without contradictory rounded totals', () => {
    expect(formatUSD(0)).toBe('$0.00');
    expect(formatUSD(2_500)).toBe('$0.0025');
    expect(formatLimitInputValue(10_000_000)).toBe('10.00');
    expect(formatLimitInputValue(5_000)).toBe('0.005');
    expect(formatPairUSD(9_999_000, 10_000_000)).toEqual({ spent: '$9.999', limit: '$10.00' });
    expect(formatPairUSD(10_001_000, 10_000_000)).toEqual({ spent: '$10.001', limit: '$10.00' });
  });

  it('formats reset schedules in the billing timezone and falls back safely on invalid timezones', () => {
    const now = new Date('2026-12-23T17:00:00+11:00');
    const daily = formatResetSchedule('day', '2026-12-24T00:00:00+11:00', 'Australia/Sydney', now);
    expect(daily.summaryText).toMatch(/^Resets at midnight /);
    expect(daily.tooltip).toContain('Billing timezone: Australia/Sydney');
    expect(daily.retryAfterSeconds).toBe(25_200);
    expect(daily.resumeText).toBe('Access resumes in 7 hours.');

    const monthly = formatResetSchedule(
      'month',
      '2027-01-01T00:00:00+11:00',
      'Australia/Sydney',
      now,
    );
    expect(monthly.summaryText).toMatch(/^Resets 1 Jan, 00:00 /);
    expect(monthly.resumeText).toBe('Access resumes in 8 days, 7 hours.');

    const fallback = formatResetSchedule('day', 'not-a-date', 'Invalid/Zone', now);
    expect(fallback.summaryText).toContain('Resets at midnight');
    expect(fallback.tooltip).toBe('Billing timezone: Invalid/Zone');
  });
});

describe('Shared provider spending limit UI', () => {
  it('omits spend controls on ineligible providers (plans, relays, local-only, MCP)', () => {
    const { root, previewSpy } = setup(
      [
        makeProvider({ id: 'chatgpt', label: 'ChatGPT', spend_limit_eligible: false }),
        makeProvider({ id: 'ollama', label: 'Ollama' }),
        makeProvider({ id: 'forum', label: 'Forum', family: 'relay', spend_limit_eligible: true }),
      ],
      {
        mcp: [
          {
            id: 'docs',
            label: 'Docs',
            url: 'https://docs.example.test/mcp',
            issuer: 'https://auth.example.test',
            authorization_endpoint: 'https://auth.example.test/auth',
            token_endpoint: 'https://auth.example.test/token',
            auth_method: 'client_secret_basic',
            callback: 'https://proxy.test/_proxy/mcp/r/callback',
            client_url: 'https://proxy.test/mcp/docs/',
            client_id: 'cid',
            account: 'Sam',
            scope: 'read',
            status: 'connected',
            paused: false,
            version: 1,
            approved: [],
          },
        ],
      },
    );

    for (const id of ['chatgpt', 'ollama', 'forum']) {
      const detail = openProvider(root, id, 'access');
      expect(detail.querySelector('.spend-limit-slot')).toBeNull();
      expect(detail.querySelector('.provider-spend-status')).toBeNull();
    }
    expect(previewSpy).not.toHaveBeenCalled();
  });

  it('shows No limit + Set limit without routine fetches, previews on demand, validates, and saves', async () => {
    const provider = makeProvider({ id: 'openai', label: 'OpenAI', spend_limit_eligible: true });
    const { root, previewSpy, updateSpy, refresh, toast } = setup([provider]);

    // No extra preview reads on routine visits.
    expect(previewSpy).not.toHaveBeenCalled();
    expect(root.querySelector('.spend-limit-summary')).toHaveTextContent('Shared spending limit');
    expect(root.querySelector('.spend-limit-badge')).toHaveTextContent('Off');
    expect(root.querySelector('.spend-limit-summary')).toHaveTextContent('No limit.');
    expect(root.querySelector('.provider-detail-title .provider-status')).toBeNull();
    expect(root.querySelectorAll('.cost-row')).toHaveLength(0);

    let resolveDay!: (value: ProxySpendLimitPreview) => void;
    previewSpy.mockReturnValueOnce(
      new Promise<ProxySpendLimitPreview>((resolve) => {
        resolveDay = resolve;
      }),
    );

    fireEvent.click(getByRole(root, 'button', { name: 'Set limit' }));
    expect(previewSpy).toHaveBeenCalledWith('openai', 'day', expect.any(AbortSignal));
    expect(root.querySelector('.spend-editor-status')).toHaveTextContent(
      'Checking earlier spending for today…',
    );
    expect(root.querySelector('.spend-editor-status')).not.toHaveTextContent('$0.00');

    const save = getByRole(root, 'button', { name: 'Save limit' }) as HTMLButtonElement;
    expect(save).toBeDisabled();

    resolveDay({
      period: 'day',
      spent_micros: 2_500_000,
      timezone: 'Australia/Sydney',
      resets_at: '2026-12-24T00:00:00+11:00',
    });
    await waitFor(() =>
      expect(root.querySelector('.spend-editor-status')).toHaveTextContent(
        '$2.50 already spent today. Enter a USD limit to save.',
      ),
    );

    const amount = getByLabelText(root, 'Amount (USD)') as HTMLInputElement;
    fireEvent.input(amount, { target: { value: '0' } });
    expect(amount).toHaveAttribute('aria-invalid', 'true');
    expect(save).toBeDisabled();

    fireEvent.input(amount, { target: { value: '2.00' } });
    expect(amount).toHaveAttribute('aria-invalid', 'false');
    expect(save).not.toBeDisabled();
    expect(root.querySelector('.spend-editor-status')).toHaveClass('warn');
    expect(root.querySelector('.spend-editor-status')).toHaveTextContent(
      'Saving will block all 3 clients now.',
    );

    fireEvent.input(amount, { target: { value: '15.50' } });
    expect(root.querySelector('.spend-editor-status')).not.toHaveClass('warn');
    expect(root.querySelector('.spend-editor-status')).toHaveTextContent(
      'All 3 clients share the remaining $13.00.',
    );

    fireEvent.click(save);
    await waitFor(() =>
      expect(updateSpy).toHaveBeenCalledWith(7, 'openai', {
        period: 'day',
        limit_micros: 15_500_000,
      }),
    );
    expect(refresh).toHaveBeenCalledWith('route:openai');
    expect(toast).toHaveBeenCalledWith('$15.50 per day saved for openai.', 'success');
  });

  it('renders segmented bar, matching per-client spend, Other row for nonvisible spend, hover highlights, and caveats', () => {
    const provider = makeProvider({
      id: 'openai',
      label: 'OpenAI',
      spend_limit_eligible: true,
      spend_limit: makeSpendLimit({
        limit_micros: 10_000_000,
        spent_micros: 8_400_000,
        clients: { c_ci: 4_800_000, c_mac: 2_400_000, c_revoked: 1_200_000 },
      }),
    });
    const { root, previewSpy } = setup([provider], {
      callers: [
        makeCaller({ id: 'c_ci', name: 'ci-runner', last_used: 3_000 }),
        makeCaller({ id: 'c_mac', name: 'sam-mac', last_used: 2_000 }),
        makeCaller({ id: 'c_idle', name: 'idle-box', last_used: 1_000 }),
        makeCaller({ id: 'c_revoked', name: 'retired', revoked: true }),
      ],
    });

    expect(previewSpy).not.toHaveBeenCalled();
    expect(root.querySelector('.provider-detail-title .provider-spend-status')).toBeNull();
    expect(providerItem(root, 'openai').querySelector('.provider-list-note')).toHaveTextContent(
      'OpenAI · $8.40 of $10.00 today',
    );
    expect(root.querySelector('.spend-limit-summary')).toHaveTextContent('$8.40 of $10.00');
    expect(root.querySelector('.spend-limit-summary')).toHaveTextContent('$1.60 left');

    // Segmented bar has 3 positive segments: ci-runner, sam-mac, and Other (idle-box has $0.00).
    const parts = [...root.querySelectorAll<HTMLElement>('.spend-bar-part')];
    expect(parts.map((part) => part.dataset.spendSeries)).toEqual(['c_ci', 'c_mac', 'other']);
    expect(parts[0].style.width).toBe('48%');
    expect(parts[1].style.width).toBe('24%');
    expect(parts[2].style.width).toBe('12%');

    // Client rows show matching USD spend; Other row explains nonvisible spend without being a client row.
    const rows = [...root.querySelectorAll<HTMLElement>('.route-access-client.cost-row')];
    expect(rows).toHaveLength(3);
    expect(rows[0]).toHaveTextContent('$4.80 today');
    expect(rows[1]).toHaveTextContent('$2.40 today');
    expect(rows[2]).toHaveTextContent('$0.00 today');
    expect(rows[2].dataset.spendSeries).toBeUndefined();
    const otherRow = root.querySelector<HTMLElement>('.spend-other-row')!;
    expect(otherRow).toHaveTextContent('Other');
    expect(otherRow).toHaveTextContent('$1.20 today');

    // Hovering a bar segment highlights the paired client or Other row.
    fireEvent.mouseEnter(parts[2]);
    expect(parts[2]).toHaveClass('lit');
    expect(otherRow).toHaveClass('lit');
    expect(rows[0]).not.toHaveClass('lit');
    fireEvent.mouseLeave(parts[2]);
    expect(otherRow).not.toHaveClass('lit');

    // Disclosure explains auto metering, billing timezone, and WebSocket caveat.
    const foot = root.querySelector('.spend-limit-foot')!;
    expect(foot).toHaveTextContent('automatic usage metering');
    expect(foot).toHaveTextContent('Australia/Sydney');
    expect(foot).toHaveTextContent('only metered Responses WebSocket turns are supported');
  });

  it('reuses current state when editing same period, fetches on period switch, and confirms removal', async () => {
    const provider = makeProvider({
      id: 'openai',
      label: 'OpenAI',
      spend_limit_eligible: true,
      spend_limit: makeSpendLimit(),
    });
    const { root, previewSpy, updateSpy, refresh, toast } = setup([provider]);
    previewSpy.mockResolvedValue({
      period: 'month',
      spent_micros: 42_600_000,
      timezone: 'Australia/Sydney',
      resets_at: '2027-01-01T00:00:00+11:00',
    });

    fireEvent.click(getByRole(root, 'button', { name: 'Edit limit' }));
    // Editing same period reuses state directly with zero GET requests.
    expect(previewSpy).not.toHaveBeenCalled();
    expect(getByLabelText(root, 'Amount (USD)')).toHaveValue('10.00');
    expect(root.querySelector('.spend-editor-status')).toHaveTextContent(
      '$8.40 already spent today. All 3 clients share the remaining $1.60.',
    );

    // Switching to monthly fetches on-demand preview once and warns immediately if below monthly spend.
    const resetSelect = getByLabelText(root, 'Reset') as HTMLSelectElement;
    fireEvent.change(resetSelect, { target: { value: 'month' } });
    await waitFor(() =>
      expect(previewSpy).toHaveBeenCalledWith('openai', 'month', expect.any(AbortSignal)),
    );
    await waitFor(() =>
      expect(root.querySelector('.spend-editor-status')).toHaveTextContent(
        '$42.60 already spent this month. Saving will block all 3 clients now.',
      ),
    );

    // Switching back to day reuses state, and back to month reuses the cached preview.
    fireEvent.change(resetSelect, { target: { value: 'day' } });
    fireEvent.change(resetSelect, { target: { value: 'month' } });
    expect(previewSpy).toHaveBeenCalledTimes(1);

    // Remove requires confirmation; Keep limit restores the editor; confirming sends spend_limit: null.
    fireEvent.click(getByRole(root, 'button', { name: 'Remove limit' }));
    expect(getByRole(root, 'heading', { name: 'Remove spending limit?' })).toBeVisible();
    fireEvent.click(getByRole(root, 'button', { name: 'Keep limit' }));
    expect(getByLabelText(root, 'Amount (USD)')).toBeVisible();

    fireEvent.click(getByRole(root, 'button', { name: 'Remove limit' }));
    fireEvent.click(getByRole(root, 'button', { name: 'Remove limit' }));
    await waitFor(() => expect(updateSpy).toHaveBeenCalledWith(7, 'openai', null));
    expect(refresh).toHaveBeenCalledWith('route:openai');
    expect(toast).toHaveBeenCalledWith('Spending limit removed for openai.', 'success');
  });

  it('shows blocked/overrun HTTP 429 state with persistent header badge separate from health', async () => {
    const provider = makeProvider({
      id: 'openai',
      label: 'OpenAI',
      status: 'green',
      reason: '',
      spend_limit_eligible: true,
      spend_limit: makeSpendLimit({
        limit_micros: 10_000_000,
        spent_micros: 10_240_000,
        clients: { c_ci: 5_000_000, c_mac: 3_640_000, c_note: 1_600_000 },
      }),
    });
    const { root, api } = setup([provider]);

    // Health dot stays green; spend badge is separate and persists across tabs.
    expect(root.querySelector('.provider-detail-title .provider-dot')).toHaveClass(
      'provider-dot-green',
    );
    expect(root.querySelector('.provider-detail-title .provider-spend-status')).toHaveTextContent(
      'Limit reached',
    );
    expect(providerItem(root, 'openai').querySelector('.provider-list-note-red')).toHaveTextContent(
      'OpenAI · Limit reached',
    );
    expect(root.querySelector('.spend-balance.exhausted')).toHaveTextContent('$0.24 over');
    expect(root.querySelector('.spend-limit-hint')).toHaveTextContent(
      'Spending is above the limit. Raise it to resume before reset.',
    );

    const denial = root.querySelector('.spend-denial')!;
    expect(denial).toHaveAttribute('role', 'status');
    expect(denial).toHaveTextContent('New requests blocked for all 3 clients.');
    expect(denial).toHaveTextContent('HTTP 429');
    expect(denial).toHaveTextContent('Retry-After:');
    expect(denial).toHaveTextContent(
      'openai: spending limit reached; resets at 2026-12-24T00:00:00+11:00',
    );

    // Switching to Test tab keeps the persistent header badge visible, and a health update preserves it.
    const testPanel = openProvider(root, 'openai', 'test');
    expect(root.querySelector('.provider-detail-title .provider-spend-status')).toHaveTextContent(
      'Limit reached',
    );
    vi.spyOn(api, 'testProvider')
      .mockResolvedValueOnce({
        ok: false,
        status: 401,
        message: 'Rejected',
        health: { status: 'red', reason: 'Credentials rejected' },
      })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        message: 'Connected',
        health: { status: 'green', reason: '' },
      });

    fireEvent.click(getByRole(testPanel, 'button', { name: 'Test connection for openai' }));
    await waitFor(() =>
      expect(
        root.querySelector('.provider-detail-title .provider-status[data-status-kind="health"]'),
      ).toHaveTextContent('Credentials rejected'),
    );
    expect(root.querySelector('.provider-detail-title .provider-spend-status')).toHaveTextContent(
      'Limit reached',
    );
    expect(providerItem(root, 'openai').querySelector('.provider-list-note')).toHaveTextContent(
      'Credentials rejected · Limit reached',
    );

    fireEvent.click(getByRole(testPanel, 'button', { name: 'Test connection for openai' }));
    await waitFor(() =>
      expect(
        root.querySelector('.provider-detail-title .provider-status[data-status-kind="health"]'),
      ).toBeNull(),
    );
    expect(root.querySelector('.provider-detail-title .provider-spend-status')).toHaveTextContent(
      'Limit reached',
    );
  });

  it('shows paused 503 states for unpriced requests and unavailable totals without faking zeros', () => {
    const unpricedProvider = makeProvider({
      id: 'openai',
      label: 'OpenAI',
      spend_limit_eligible: true,
      spend_limit: makeSpendLimit({ unpriced: 2 }),
    });
    const unavailableProvider = makeProvider({
      id: 'anthropic',
      label: 'Anthropic',
      spend_limit_eligible: true,
      spend_limit: makeSpendLimit({ spent_micros: 0, unavailable: true, clients: undefined }),
    });
    const { root } = setup([unpricedProvider, unavailableProvider]);

    expect(root.querySelector('.provider-detail-title .provider-spend-status')).toHaveTextContent(
      'Cost unknown',
    );
    expect(root.querySelector('.spend-amount')).toHaveTextContent('≥ $8.40 of $10.00');
    expect(root.querySelector('.spend-balance.uncertain')).toHaveTextContent('Remaining unknown');
    expect(root.querySelector('.spend-denial.uncertain')).toHaveTextContent(
      '2 completed billable requests have no USD price.',
    );
    expect(root.querySelector('.spend-denial.uncertain')).toHaveTextContent('HTTP 503');
    expect(root.querySelector('.spend-denial.uncertain')).toHaveTextContent(
      'openai: spending paused: cannot verify USD costs; resets at 2026-12-24T00:00:00+11:00',
    );

    fireEvent.click(getByRole(root, 'button', { name: 'Edit limit' }));
    expect(root.querySelector('.spend-editor-status')).toHaveTextContent(
      'Raising the limit won’t clear the pause.',
    );

    const anthropicDetail = openProvider(root, 'anthropic', 'access');
    expect(
      anthropicDetail.querySelector('.provider-detail-title .provider-spend-status'),
    ).toHaveTextContent('Spending paused');
    expect(anthropicDetail.querySelector('.spend-amount')).toHaveTextContent(
      'Spend unavailable of $10.00',
    );
    expect(anthropicDetail.querySelector('.spend-bar')).toBeNull();
    expect(anthropicDetail.querySelector('.spend-client-amount')).toBeNull();
    expect(anthropicDetail.querySelector('.spend-denial.uncertain')).toHaveTextContent('HTTP 503');
  });

  it('never treats preview failure as zero, offers Retry, and aborts stale previews on period change or dispose', async () => {
    const provider = makeProvider({ id: 'openai', label: 'OpenAI', spend_limit_eligible: true });
    const { root, previewSpy } = setup([provider]);
    let capturedSignal: AbortSignal | undefined;
    previewSpy
      .mockRejectedValueOnce(new ProxyAPIError(503, 'Ledger unavailable'))
      .mockImplementationOnce((_id, _period, signal) => {
        capturedSignal = signal;
        return new Promise(() => undefined);
      });

    fireEvent.click(getByRole(root, 'button', { name: 'Set limit' }));
    await waitFor(() =>
      expect(root.querySelector('.spend-editor-status')).toHaveTextContent(
        'Couldn’t load earlier spending for today.',
      ),
    );
    expect(root.querySelector('.spend-editor-status')).not.toHaveTextContent('$0.00');

    // User can still enter a valid amount even when preview failed.
    fireEvent.input(getByLabelText(root, 'Amount (USD)'), { target: { value: '12.00' } });
    expect(getByRole(root, 'button', { name: 'Save limit' })).not.toBeDisabled();

    // Retry issues a fresh fetch; disposing aborts it cleanly.
    fireEvent.click(getByRole(root, 'button', { name: 'Retry' }));
    expect(capturedSignal?.aborted).toBe(false);
    disposeView(root);
    expect(capturedSignal?.aborted).toBe(true);
  });

  it('keeps readonly file mode non-editable, enforces protected token guard, and handles 409 conflicts', async () => {
    const provider = makeProvider({
      id: 'openai',
      label: 'OpenAI',
      spend_limit_eligible: true,
      spend_limit: makeSpendLimit(),
    });
    const readonlySetup = setup([provider], { mode: 'file' });
    expect(queryByRole(readonlySetup.root, 'button', { name: 'Edit limit' })).toBeNull();
    expect(queryByRole(readonlySetup.root, 'button', { name: 'Set limit' })).toBeNull();
    expect(readonlySetup.root.querySelector('.spend-limit-summary')).toHaveTextContent(
      '$8.40 of $10.00',
    );
    expect(readonlySetup.root).toHaveTextContent('Routes and spending limits are file-managed.');
    disposeView(readonlySetup.root);
    readonlySetup.root.remove();

    const guarded = setup([provider], {}, { hasProtectedToken: () => true });
    fireEvent.click(getByRole(guarded.root, 'button', { name: 'Edit limit' }));
    expect(guarded.root.querySelector('.spend-limit-editor')).toBeNull();
    expect(guarded.announce).toHaveBeenCalledWith(expect.stringMatching(/one-time client token/i));
    disposeView(guarded.root);
    guarded.root.remove();

    const conflicted = setup([provider]);
    conflicted.updateSpy.mockRejectedValueOnce(new ProxyAPIError(409, 'Stale revision'));
    fireEvent.click(getByRole(conflicted.root, 'button', { name: 'Edit limit' }));
    fireEvent.input(getByLabelText(conflicted.root, 'Amount (USD)'), {
      target: { value: '20.00' },
    });
    fireEvent.click(getByRole(conflicted.root, 'button', { name: 'Save limit' }));
    await waitFor(() => expect(conflicted.refresh).toHaveBeenCalledWith('route:openai'));
    expect(conflicted.announce).toHaveBeenCalledWith('Stale revision');
  });

  it('keeps approval controls working above/below spend limit and closes editor on Escape', () => {
    const provider = makeProvider({
      id: 'openai',
      label: 'OpenAI',
      spend_limit_eligible: true,
      spend_limit: makeSpendLimit(),
    });
    const { root } = setup([provider], {
      callers: [
        makeCaller({ id: 'c_ci', name: 'ci-runner', grants: ['openai'] }),
        makeCaller({ id: 'c_unapproved', name: 'laptop', grants: [] }),
      ],
    });
    const panel = root.querySelector<HTMLElement>('.route-access-panel')!;
    expect(panel.children[0]).toHaveClass('spend-limit-slot');
    expect(panel.children[1]).toHaveClass('route-access-add');
    expect(getByLabelText(panel, 'laptop')).toBeVisible();

    fireEvent.click(getByRole(panel, 'button', { name: 'Edit limit' }));
    const amount = getByLabelText(panel, 'Amount (USD)');
    fireEvent.keyDown(amount, { key: 'Escape' });
    expect(panel.querySelector('.spend-limit-editor')).toBeNull();
    expect(getByRole(panel, 'button', { name: 'Edit limit' })).toHaveFocus();
  });

  it('does not treat volatile spend counters as settings changes in route-form secret diff', async () => {
    const route = makeRoute({ name: 'openai', provider: 'openai' });
    const baseState: ProxyState = {
      defaults: null,
      auth: 'bearer',
      mode: 'ui',
      revision: 10,
      csrf: 'csrf',
      admin_keys: [],
      accounts: [],
      secrets: [{ name: 'openai', source: 'stored', routes: ['openai'] }],
      routes: [route],
      providers: [
        makeProvider({
          id: 'openai',
          label: 'OpenAI',
          spend_limit_eligible: true,
          spend_limit: makeSpendLimit({ spent_micros: 1_000_000, clients: { c_ci: 1_000_000 } }),
        }),
      ],
      callers: [],
    };
    const api = new ProxyClient(vi.fn());
    vi.spyOn(api, 'secret').mockResolvedValue();
    const announce = vi.fn();
    const refresh = vi.fn().mockResolvedValueOnce({
      ...baseState,
      revision: 11,
      secrets: [...baseState.secrets, { name: 'openai-new', source: 'stored', routes: [] }],
      providers: [
        {
          ...baseState.providers[0],
          spend_limit: makeSpendLimit({
            spent_micros: 9_900_000,
            unpriced: 1,
            clients: { c_ci: 9_900_000 },
            resets_at: '2026-12-25T00:00:00+11:00',
          }),
        },
      ],
    });
    const context: UIContext = {
      run: async (action) => {
        await action();
        return true;
      },
      refresh,
      announce,
      toast: vi.fn(),
      navigate: vi.fn(),
      protectToken: vi.fn(),
    };
    const form = routeForm(baseState, api, context, vi.fn(), route);
    document.body.append(form);

    fireEvent.click(getByRole(form, 'button', { name: 'Add API key' }));
    const dialog = form.querySelector<HTMLDialogElement>('dialog')!;
    fireEvent.input(getByLabelText(dialog, 'Secret name'), { target: { value: 'openai-new' } });
    fireEvent.input(getByLabelText(dialog, 'New secret value'), {
      target: { value: 'sk-test-123' },
    });
    fireEvent.click(getByRole(dialog, 'button', { name: 'Store secret' }));
    await waitFor(() =>
      expect(announce).toHaveBeenCalledWith(
        'API key stored and selected. Your route is not saved yet.',
      ),
    );

    // An actual concurrent change to limit_micros/period still counts as a settings change.
    refresh.mockResolvedValueOnce({
      ...baseState,
      revision: 12,
      secrets: [
        ...baseState.secrets,
        { name: 'openai-new', source: 'stored', routes: [] },
        { name: 'openai-newer', source: 'stored', routes: [] },
      ],
      providers: [
        {
          ...baseState.providers[0],
          spend_limit: makeSpendLimit({ limit_micros: 25_000_000, spent_micros: 1_000_000 }),
        },
      ],
    });
    fireEvent.click(getByRole(form, 'button', { name: 'Add API key' }));
    const dialog2 = form.querySelector<HTMLDialogElement>('dialog')!;
    fireEvent.input(getByLabelText(dialog2, 'Secret name'), { target: { value: 'openai-newer' } });
    fireEvent.input(getByLabelText(dialog2, 'New secret value'), {
      target: { value: 'sk-test-456' },
    });
    fireEvent.click(getByRole(dialog2, 'button', { name: 'Store secret' }));
    await waitFor(() =>
      expect(announce).toHaveBeenCalledWith(
        'API key stored. Routes changed elsewhere; refresh before saving this route.',
      ),
    );
  });
});
