import { afterEach, expect, it, vi } from 'vitest';
import { fireEvent, getByRole, getByText, waitFor } from '@testing-library/preact';
import {
  ProxyAPIError,
  ProxyClient,
  type ProxyState,
  type MoneyPeriod,
  type MoneySummary,
} from '../src/api/proxy-client';
import type { MoneyTimeline, TimelineSeries } from '../src/api/proxy-timeline';
import { homeView, moneyAmount, moneyLabel } from './home';
import { timelineView } from './timeline';
import type { IntervalLoad } from './timeline-detail';
import { timelineInterval } from './timeline-fixtures';
import type { TimelinePrefs } from './timeline-prefs';
import type { UIContext } from './dom';

function series(extra: Partial<TimelineSeries> = {}): TimelineSeries {
  return {
    key: 'client-a',
    label: 'Kitchen Mac',
    costs: [{ currency: 'USD', micros: 1200000, estimated: true }],
    tokens: 1500,
    unknown_cost: 0,
    unknown_tokens: 0,
    plan: 0,
    ...extra,
  };
}
function data(rows = [series()]): MoneyTimeline {
  return {
    timezone: 'Australia/Sydney',
    range: '30d',
    start: '2026-10-18T13:00:00Z',
    end: '2026-11-17T01:00:00Z',
    currencies: ['USD'],
    buckets: [
      {
        start: '2026-11-15T13:00:00Z',
        end: '2026-11-16T13:00:00Z',
        label: '16 Nov 2026 · AEDT',
        series: rows,
      },
      {
        start: '2026-11-16T13:00:00Z',
        end: '2026-11-17T01:00:00Z',
        label: '17 Nov 2026 · AEDT',
        series: [],
      },
    ],
  };
}
function context(): UIContext {
  return {
    run: async (action) => {
      try {
        await action();
        return true;
      } catch {
        return false;
      }
    },
    refresh: vi.fn(),
    announce: vi.fn(),
    toast: vi.fn(),
    navigate: vi.fn(),
    protectToken: vi.fn(),
  };
}
function mount(
  initial = data(),
  load = vi.fn().mockResolvedValue(data()),
  prefs: TimelinePrefs = { metric: 'cost', range: initial.range, group: 'model' },
) {
  const loadInterval = vi.fn<IntervalLoad>().mockResolvedValue(timelineInterval(0));
  const onChange = vi.fn();
  const view = timelineView(initial, load, loadInterval, prefs, onChange);
  document.body.append(view);
  return { view, load, loadInterval, onChange };
}
/** Names and amounts by client or provider in the pinned interval. */
function split(view: HTMLElement): (string | null)[][] {
  return Array.from(view.querySelectorAll('.timeline-detail-split li'), (row) =>
    Array.from(row.childNodes, (node) => node.textContent).slice(1),
  );
}
afterEach(() => {
  document.body.replaceChildren();
  window.history.replaceState(null, '', window.location.pathname);
  vi.restoreAllMocks();
  vi.useRealTimers();
});
it('defaults to a time bar chart, cost and 30 days, with native top controls', () => {
  const { view } = mount();
  expect(getByRole(view, 'button', { name: 'Cost' })).toHaveAttribute('aria-pressed', 'true');
  expect(getByRole(view, 'button', { name: 'Tokens' })).toHaveAttribute('aria-pressed', 'false');
  expect(getByRole(view, 'button', { name: '30d' })).toHaveAttribute('aria-pressed', 'true');
  expect(getByRole(view, 'button', { name: '7d' })).toHaveAttribute('aria-pressed', 'false');
  expect(getByRole(view, 'button', { name: 'Today' })).toHaveAttribute('aria-pressed', 'false');
  expect(getByRole(view, 'combobox', { name: 'Grouping' })).toHaveValue('model');
  expect(view.querySelectorAll('[data-bucket]')).toHaveLength(2);
  expect(view.querySelector('.timeline-total')).toHaveTextContent('≈ US$1.20');
  expect(view.querySelector('details')).toBeNull();
  expect(view.querySelector('.timeline-footer')).toHaveTextContent('Australia/Sydney');
  expect(view.querySelector('table')).toBeNull();
});
it('switches a scoped chart to UTC and keeps that preference on reset', async () => {
  const utc = { ...data(), timezone: 'UTC' };
  const load = vi.fn().mockResolvedValueOnce(data()).mockResolvedValue(utc);
  const { view, onChange } = mount(data(), load);
  const local = getByRole(view, 'button', { name: 'Australia/Sydney', pressed: true });
  const universal = getByRole(view, 'button', { name: 'UTC', pressed: false });
  fireEvent.click(local);
  expect(load).not.toHaveBeenCalled();
  fireEvent.click(getByRole(view, 'button', { name: /^Kitchen Mac:/ }));
  await waitFor(() => expect(view).toHaveAttribute('aria-busy', 'false'));
  fireEvent.click(view.querySelector('[data-bucket="0"]')!);
  fireEvent.click(universal);
  await waitFor(() => expect(view).toHaveAttribute('aria-busy', 'false'));
  expect(load).toHaveBeenLastCalledWith(
    '30d',
    'model',
    'UTC',
    { model: 'client-a' },
    undefined,
    expect.any(AbortSignal),
  );
  expect(view.querySelector('.timeline-detail')).not.toBeVisible();
  expect(view.querySelector('.timeline-plot svg')).toHaveAccessibleName(/over time · UTC/);
  expect(universal).toHaveAttribute('aria-pressed', 'true');
  fireEvent.click(getByRole(view, 'button', { name: 'Reset view' }));
  await waitFor(() => expect(view).toHaveAttribute('aria-busy', 'false'));
  expect(load).toHaveBeenLastCalledWith(
    '30d',
    'model',
    'UTC',
    undefined,
    undefined,
    expect.any(AbortSignal),
  );
  expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ timezone: 'UTC' }));
  expect(universal).toHaveAttribute('aria-pressed', 'true');
});

it('keeps the footer read-only when the browser already uses UTC', () => {
  const { view } = mount({ ...data(), timezone: 'UTC' });
  expect(view.querySelector('.timeline-footer')).toHaveTextContent('Times in UTC');
  expect(view.querySelector('.timeline-footer button')).toBeNull();
});

it('does not request tomorrow when a custom range switches behind local midnight', async () => {
  vi.useFakeTimers({ toFake: ['Date'] });
  vi.setSystemTime(new Date('2026-11-16T15:00:00Z')); // Nov 17 in Sydney, Nov 16 UTC.
  const dates = { from: '2026-11-12', to: '2026-11-17' };
  const initial = { ...data(), ...dates, range: 'custom' } as const;
  const load = vi.fn().mockResolvedValue({ ...initial, timezone: 'UTC', to: '2026-11-16' });
  const { view, onChange } = mount(initial, load, {
    ...dates,
    metric: 'cost',
    group: 'model',
    range: 'custom',
  });
  fireEvent.click(getByRole(view, 'button', { name: 'UTC' }));
  await waitFor(() => expect(view).toHaveAttribute('aria-busy', 'false'));
  expect(load).toHaveBeenCalledWith(
    'custom',
    'model',
    'UTC',
    undefined,
    { from: dates.from, to: '2026-11-16' },
    expect.any(AbortSignal),
  );
  expect(onChange).toHaveBeenCalledWith(
    expect.objectContaining({ from: dates.from, to: '2026-11-16', timezone: 'UTC' }),
  );
});

it('shows a compact empty state with working controls instead of empty chart targets', async () => {
  const { view } = mount(data([]));
  expect(view.querySelector('.timeline-plot')).toHaveTextContent('No proxy activity');
  expect(view.querySelector('[data-bucket]')).toBeNull();
  expect(view.querySelector('.timeline-detail')).toHaveAttribute('hidden');
  expect(view.querySelector('.timeline-peek')).not.toHaveClass('visible');
  fireEvent.click(getByRole(view, 'button', { name: '7d' }));
  await waitFor(() => expect(view.querySelectorAll('[data-bucket]')).toHaveLength(2));
});
it('previews by pointer and pins by tap or keyboard, marking incomplete amounts', () => {
  const { view, loadInterval } = mount(data([series({ unknown_cost: 2 })]));
  const bar = view.querySelector('[data-bucket="0"]')!;
  const peek = view.querySelector('.timeline-peek')!;
  const detail = view.querySelector('.timeline-detail')!;
  fireEvent.pointerMove(bar);
  expect(peek).toHaveClass('visible');
  expect(peek).toHaveAttribute('aria-hidden', 'true');
  expect(peek.querySelector('.timeline-peek-rows')).toHaveTextContent('Kitchen Mac≥ US$1.20');
  expect(bar).toHaveAttribute('aria-pressed', 'false');
  expect(detail).toHaveAttribute('hidden');
  fireEvent.click(bar);
  expect(bar).toHaveAttribute('aria-pressed', 'true');
  expect(detail).not.toHaveAttribute('hidden');
  expect(detail.querySelector('.timeline-detail-total')).toHaveTextContent('≥ US$1.20');
  expect(view.querySelector('.timeline-total')).toHaveTextContent('≥ US$1.20');
  // The times are the server's own, so that the details cover what the bar does.
  expect(loadInterval).toHaveBeenCalledExactlyOnceWith(
    {
      start: '2026-11-15T13:00:00Z',
      end: '2026-11-16T13:00:00Z',
      grain: 'day',
      currency: 'USD',
      scope: undefined,
    },
    expect.any(AbortSignal),
  );
  fireEvent.keyDown(bar, { key: 'ArrowRight' });
  const next = view.querySelector('[data-bucket="1"]')!;
  expect(next).toHaveFocus();
  expect(next).toHaveAttribute('aria-pressed', 'true');
  expect(detail).toHaveTextContent('No activity');
  expect(loadInterval).toHaveBeenCalledTimes(1);
  fireEvent.keyDown(next, { key: 'Enter' });
  expect(next).toHaveAttribute('aria-pressed', 'false');
  expect(detail).toHaveAttribute('hidden');
});
it('explains the pinned interval in the plotted currency and scope, once per change of either', async () => {
  const initial = data([
    series({
      costs: [
        { currency: 'USD', micros: 1000000, estimated: false },
        { currency: 'AUD', micros: 7000000, estimated: false },
      ],
    }),
  ]);
  initial.currencies = ['USD', 'AUD'];
  const { view, loadInterval } = mount(initial, vi.fn().mockResolvedValue(initial));
  const detail = view.querySelector<HTMLElement>('.timeline-detail')!;
  const asked = () => loadInterval.mock.lastCall?.[0];
  fireEvent.click(view.querySelector('[data-bucket="0"]')!);
  await waitFor(() => expect(detail.querySelector('.interval-receipt')).not.toBeNull());
  // The tabs already tell models apart.
  expect(split(view)).toEqual([]);
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(detail.querySelector('.timeline-detail-total')).toHaveTextContent('1,500 tokens');
  expect(detail.querySelector('.interval-receipt')).not.toBeNull();
  fireEvent.click(getByRole(view, 'button', { name: 'Cost' }));
  expect(loadInterval).toHaveBeenCalledTimes(1);
  fireEvent.change(getByRole(view, 'combobox', { name: 'Currency' }), { target: { value: 'AUD' } });
  expect(loadInterval).toHaveBeenCalledTimes(2);
  expect(asked()).toMatchObject({ currency: 'AUD', scope: undefined });
  fireEvent.click(getByRole(view, 'button', { name: /^Kitchen Mac:/ }));
  await waitFor(() => expect(view).toHaveAttribute('aria-busy', 'false'));
  expect(detail).not.toBeVisible();
  fireEvent.click(view.querySelector('[data-bucket="0"]')!);
  expect(asked()).toMatchObject({ currency: 'AUD', scope: { model: 'client-a' } });
});
it('opens details on the last chosen tab, which resetting the chart leaves alone', async () => {
  const prefs = { metric: 'tokens', range: '30d', group: 'model', detail: 'trace' } as const;
  const { view, onChange } = mount(data(), undefined, prefs);
  fireEvent.click(view.querySelector('[data-bucket="0"]')!);
  const trace = await waitFor(() => getByRole(view, 'tab', { name: 'Trace' }));
  expect(trace).toHaveAttribute('aria-selected', 'true');
  fireEvent.click(getByRole(view, 'button', { name: 'Reset view' }));
  expect(onChange).toHaveBeenLastCalledWith({ ...prefs, metric: 'cost' });
  fireEvent.click(getByRole(view, 'tab', { name: 'Explain' }));
  expect(onChange).toHaveBeenLastCalledWith({ ...prefs, metric: 'cost', detail: undefined });
});
it('dismisses pinned details back to the bar without reopening a preview', () => {
  const { view } = mount();
  const first = view.querySelector('[data-bucket="0"]')!;
  const second = view.querySelector('[data-bucket="1"]')!;
  const peek = view.querySelector('.timeline-peek')!;
  const detail = view.querySelector('.timeline-detail')!;
  fireEvent.click(first);
  fireEvent.click(getByRole(view, 'button', { name: 'Dismiss bucket details' }));
  expect(detail).toHaveAttribute('hidden');
  expect(first).toHaveFocus();
  expect(peek).not.toHaveClass('visible');
  // A layout change can dispatch a boundary event without mouse motion.
  fireEvent.pointerEnter(second);
  expect(peek).not.toHaveClass('visible');
  fireEvent.pointerMove(second);
  expect(peek).toHaveClass('visible');
  expect(second).toHaveAttribute('aria-pressed', 'false');
});
it('keeps pinned details while previewing other intervals; Escape closes one layer at a time', () => {
  const { view } = mount();
  const first = view.querySelector('[data-bucket="0"]')!;
  const second = view.querySelector('[data-bucket="1"]')!;
  const peek = view.querySelector('.timeline-peek')!;
  const detail = view.querySelector('.timeline-detail')!;
  fireEvent.click(first);
  fireEvent.pointerMove(second);
  expect(peek.querySelector('.timeline-peek-head')).toHaveTextContent('Nov 17');
  expect(peek.querySelector('.timeline-peek-head')).toHaveTextContent('No activity');
  expect(first).toHaveAttribute('aria-pressed', 'true');
  expect(detail.querySelector('strong')).toHaveTextContent('Nov 16, 2026');
  fireEvent.keyDown(second, { key: 'Escape' });
  expect(detail).toHaveAttribute('hidden');
  expect(peek).toHaveClass('visible');
  fireEvent.keyDown(second, { key: 'Escape' });
  expect(peek).not.toHaveClass('visible');
});
it('spotlights a rail series across the chart', () => {
  const { view } = mount(data([series(), series({ key: 'other', label: 'Studio' })]));
  const plot = view.querySelector('.timeline-plot')!;
  const row = Array.from(view.querySelectorAll<HTMLElement>('[data-series-key]')).find(
    (button) => button.dataset.seriesKey === 'other',
  )!;
  fireEvent.pointerOver(row);
  expect(plot).toHaveClass('timeline-spotlight');
  expect(
    Array.from(
      plot.querySelectorAll<SVGElement>('.timeline-spotlit'),
      (rect) => rect.dataset.series,
    ),
  ).toEqual(['other']);
  fireEvent.pointerLeave(view.querySelector('.timeline-body')!);
  expect(plot).not.toHaveClass('timeline-spotlight');
});
it('ranks an interval’s contributors by the active metric and currency without truncating its total', () => {
  const rows = Array.from({ length: 22 }, (_, i) =>
    series({
      key: `model-${i}`,
      label: `Model ${i}`,
      costs: [
        { currency: 'USD', micros: i * 1_000_000, estimated: false },
        { currency: 'AUD', micros: (i === 7 ? 100 : i) * 1_000_000, estimated: false },
      ],
      tokens: 22 - i,
    }),
  );
  const initial = data(rows);
  initial.currencies = ['USD', 'AUD'];
  initial.buckets[1]!.series = [
    series({ ...rows[0]!, costs: [{ currency: 'USD', micros: 500_000_000, estimated: false }] }),
  ];
  const { view } = mount(initial, undefined, { metric: 'cost', range: '30d', group: 'client' });
  const bar = (i: number) => view.querySelector(`[data-bucket="${i}"]`)!;
  const peek = view.querySelector('.timeline-peek')!;
  const detail = view.querySelector('.timeline-detail')!;
  const names = () => split(view).map(([name]) => name);
  fireEvent.pointerMove(bar(0));
  expect(
    Array.from(peek.querySelectorAll('.timeline-peek-rows > span'), (el) => el.textContent),
  ).toEqual(['Model 21', 'Model 20', 'Model 19', 'Model 18', 'Model 17', '+16 more']);
  expect(peek.querySelector('.timeline-peek-head')).toHaveTextContent('US$231.00');
  fireEvent.click(bar(0));
  // Nothing was spent on Model 0.
  expect(split(view)[0]).toEqual(['Model 21', 'US$21.00']);
  expect(names()).toEqual(
    rows
      .slice(1)
      .reverse()
      .map((row) => row.label),
  );
  expect(detail.querySelector('.timeline-detail-total')).toHaveTextContent('US$231.00');
  fireEvent.click(getByRole(detail as HTMLElement, 'button', { name: 'Next interval' }));
  expect(bar(1)).toHaveAttribute('aria-pressed', 'true');
  expect(split(view)).toEqual([['Model 0', 'US$500.00']]);
  expect(getByRole(detail as HTMLElement, 'button', { name: 'Next interval' })).toBeDisabled();
  fireEvent.click(getByRole(detail as HTMLElement, 'button', { name: 'Previous interval' }));
  fireEvent.change(getByRole(view, 'combobox', { name: 'Currency' }), { target: { value: 'AUD' } });
  expect(names()[0]).toBe('Model 7');
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(names()).toEqual(rows.map((row) => row.label));
});
it('uses actual usage tokens without double counting cache/reasoning client-side', () => {
  const { view } = mount();
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(view.querySelector('.timeline-total')).toHaveTextContent('1,500 tokens');
  fireEvent.click(view.querySelector('[data-bucket="0"]')!);
  expect(view.querySelector('.timeline-detail')).toHaveTextContent('1,500 tokens');
});
it('never fabricates zero for legacy missing tokens or unpriced/plan-only costs', () => {
  const { view } = mount(
    data([series({ costs: [], tokens: undefined, unknown_cost: 1, unknown_tokens: 1, plan: 1 })]),
  );
  expect(view.querySelector('.timeline-total')).toHaveTextContent('Not measured');
  expect(view.querySelector('.timeline-footer')).toHaveTextContent(
    '1 request with incomplete cost data',
  );
  expect(view.querySelector('.timeline-plot svg circle')).toBeNull();
  const slot = view.querySelector('[data-bucket="0"]')!;
  expect(slot.querySelectorAll('rect')).toHaveLength(1); // Only the hit target, not a zero bar.
  fireEvent.focus(slot);
  expect(view.querySelector('.timeline-peek')).toHaveTextContent('Not measured');
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(view.querySelector('.timeline-total')).toHaveTextContent('Not measured');
  expect(view.querySelector('.timeline-footer')).toHaveTextContent(
    '1 request with incomplete token data',
  );
  expect(view.textContent).not.toContain('0 tokens');
});
it('plots plan estimates by default and identifies the plan amount without calling it spending', () => {
  const { view } = mount(
    data([
      series({
        costs: [{ currency: 'USD', micros: 30000, estimated: true, plan_estimate_micros: 20000 }],
        plan: 1,
      }),
    ]),
  );
  expect(getByRole(view, 'heading', { level: 2 })).toHaveTextContent('Cost incl. plan estimates');
  expect(view.querySelector('.timeline-total')).toHaveTextContent('≈ US$0.03');
  expect(view).toHaveTextContent('Plan estimates aren’t charges.');
  fireEvent.click(view.querySelector('[data-bucket="0"]')!);
  expect(view.querySelector('.timeline-detail-total')).toHaveTextContent('≈ US$0.03');
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(getByRole(view, 'heading', { level: 2 })).toHaveTextContent('Tokens');
  expect(view.querySelector('.timeline-heading small')).not.toBeVisible();
});
it('separates currencies explicitly and never sums USD with AUD', () => {
  const initial = data([
    series({
      costs: [
        { currency: 'USD', micros: 1000000, estimated: true },
        { currency: 'AUD', micros: 7000000, estimated: false },
      ],
    }),
  ]);
  initial.currencies = ['USD', 'AUD'];
  const { view } = mount(initial);
  expect(view.querySelector('.timeline-total')).toHaveTextContent('US$1.00');
  fireEvent.change(getByRole(view, 'combobox', { name: 'Currency' }), { target: { value: 'AUD' } });
  expect(view.querySelector('.timeline-total')).toHaveTextContent('A$7.00');
  expect(view.querySelector('.timeline-total')).not.toHaveTextContent('8.00');
});
it('compares the current metric with the previous range when a baseline is available', () => {
  const initial = data([
    series({ costs: [{ currency: 'USD', micros: 1200000, estimated: false }] }),
  ]);
  initial.previous = series({
    costs: [{ currency: 'USD', micros: 1000000, estimated: false }],
    tokens: 2000,
  });
  const { view } = mount(initial);
  const badge = view.querySelector('.timeline-delta');
  expect(badge).toBeVisible();
  expect(badge).toHaveTextContent(/\+20%/);
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(badge).toHaveTextContent(/-25%/);
});
it('omits the previous-period comparison for incomplete costs or a zero token baseline', () => {
  const initial = data([
    series({ costs: [{ currency: 'USD', micros: 1200000, estimated: false }], unknown_cost: 1 }),
  ]);
  initial.previous = series({
    costs: [{ currency: 'USD', micros: 1000000, estimated: false }],
    tokens: 0,
  });
  const { view } = mount(initial);
  const badge = view.querySelector('.timeline-delta');
  expect(badge).not.toBeVisible();
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(badge).not.toBeVisible();
});
it('sorts grouped amounts over all buckets and keeps unknown costs distinct from measured zero', () => {
  const initial = data([
    series({
      key: 'small',
      label: 'Small',
      costs: [
        { currency: 'USD', micros: 1000000, estimated: false },
        { currency: 'AUD', micros: 9000000, estimated: false },
      ],
    }),
    series({ key: 'missing', label: 'Missing', costs: [], unknown_cost: 1 }),
    series({
      key: 'free',
      label: 'Free',
      costs: [{ currency: 'USD', micros: 0, estimated: false }],
    }),
    series({
      key: 'large',
      label: 'Large',
      costs: [{ currency: 'USD', micros: 800000, estimated: false }],
    }),
  ]);
  initial.currencies = ['USD', 'AUD'];
  initial.buckets[1]!.series = [
    series({
      key: 'large',
      label: 'Large',
      costs: [{ currency: 'USD', micros: 2200000, estimated: false }],
    }),
  ];
  const { view } = mount(initial);
  const rows = () =>
    [...view.querySelectorAll('.timeline-breakdown li')].map((row) => ({
      name: row.querySelector('.timeline-breakdown-name')?.textContent,
      amount: row.querySelector('b')?.textContent,
      share: row.querySelector('.timeline-breakdown-share')?.textContent,
    }));
  expect(view.querySelector('.timeline-total')).toHaveTextContent('≥ US$4.00');
  expect(rows()).toEqual([
    { name: 'Large', amount: 'US$3.00', share: '75%' },
    { name: 'Small', amount: 'US$1.00', share: '25%' },
    { name: 'Free', amount: 'US$0.00', share: '0%' },
    { name: 'Missing', amount: 'Not measured', share: '' },
  ]);
  fireEvent.change(getByRole(view, 'combobox', { name: 'Currency' }), { target: { value: 'AUD' } });
  expect(view.querySelector('.timeline-total')).toHaveTextContent('A$9.00');
  expect(rows()[0]).toEqual({ name: 'Small', amount: 'A$9.00', share: '100%' });
  expect(view.querySelector('.timeline-breakdown')).not.toHaveTextContent('US$');
});
it('offers model grouping for both cost and token metrics', async () => {
  const { view, load } = mount(data(), undefined, { metric: 'cost', range: '30d', group: 'total' });
  fireEvent.change(getByRole(view, 'combobox', { name: 'Grouping' }), {
    target: { value: 'model' },
  });
  await waitFor(() =>
    expect(load).toHaveBeenCalledWith(
      '30d',
      'model',
      'Australia/Sydney',
      undefined,
      undefined,
      expect.any(AbortSignal),
    ),
  );
  expect(view.querySelector('.timeline-breakdown')).toHaveTextContent('Kitchen Mac');
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(view.querySelector('.timeline-total')).toHaveTextContent('1,500 tokens');
  expect(view.querySelector('.timeline-breakdown')).toHaveTextContent('Kitchen Mac');
});
it('formats details and accessible bucket label in the returned local timezone', () => {
  const { view } = mount();
  const bar = view.querySelector<SVGGElement>('[data-bucket="0"]')!;
  fireEvent.click(bar);
  expect(view.querySelector('.timeline-detail')).toHaveTextContent('Nov 16, 2026');
  expect(bar.getAttribute('aria-label')).toBe(
    view.querySelector('.timeline-detail strong')?.textContent,
  );
  expect(view.querySelector('.timeline-detail')).not.toHaveTextContent('+0000');
});

it('includes minutes and offset for hourly buckets while keeping axis ticks compact', () => {
  const hourly = data();
  hourly.range = 'today';
  hourly.timezone = 'Australia/Lord_Howe';
  hourly.buckets = [
    {
      start: '2026-10-03T15:30:00Z',
      end: '2026-10-03T16:00:00Z',
      label: 'server label',
      series: [series()],
    },
    {
      start: '2026-10-03T16:00:00Z',
      end: '2026-10-03T16:20:00Z',
      label: 'server label',
      series: [],
    },
  ];
  const { view } = mount(hourly);
  const bar = view.querySelector<SVGGElement>('[data-bucket="0"]')!;
  expect(bar.getAttribute('aria-label')).toContain('2:30 AM GMT+11');
  fireEvent.click(bar);
  expect(view.querySelector('.timeline-detail strong')).toHaveTextContent('2:30 AM GMT+11');
  fireEvent.pointerMove(bar);
  expect(view.querySelector('.timeline-peek-head')).toHaveTextContent('2:30 AM – 3:00 AM');
  fireEvent.pointerMove(view.querySelector('[data-bucket="1"]')!);
  expect(view.querySelector('.timeline-peek-head')).toHaveTextContent('3:00 AM – now');
  const ticks = [...view.querySelectorAll('.timeline-axis')].map((tick) => tick.textContent);
  expect(ticks).toContain('2:30 AM');
  // The final interval ends at the server's response time: it is in progress.
  expect(ticks).toContain('• Now');
  expect(ticks.some((tick) => tick?.includes('GMT'))).toBe(false);
});

it('requests real range/group changes instead of reshaping month summaries', async () => {
  const { view, load } = mount();
  fireEvent.click(getByRole(view, 'button', { name: '7d' }));
  await waitFor(() =>
    expect(load).toHaveBeenCalledWith(
      '7d',
      'model',
      'Australia/Sydney',
      undefined,
      undefined,
      expect.any(AbortSignal),
    ),
  );
  fireEvent.change(getByRole(view, 'combobox', { name: 'Grouping' }), {
    target: { value: 'client' },
  });
  await waitFor(() =>
    expect(load).toHaveBeenCalledWith(
      '7d',
      'client',
      'Australia/Sydney',
      undefined,
      undefined,
      expect.any(AbortSignal),
    ),
  );
});
it('retains stable distinct colours when range/metric changes within the dashboard', async () => {
  const initial = data([series(), series({ key: 'b', label: 'Studio' })]);
  const reversed = data([...initial.buckets[0]!.series].reverse());
  const load = vi.fn().mockResolvedValue({ ...reversed, range: '7d' });
  const { view } = mount(initial, load);
  const colours = () =>
    [...view.querySelectorAll<HTMLElement>('.timeline-breakdown li')].map((row) => [
      row.querySelector('.timeline-breakdown-name')?.textContent,
      row.querySelector<HTMLElement>('.timeline-swatch')?.style.backgroundColor,
    ]);
  const before = colours();
  expect(new Set(before.map(([, colour]) => colour)).size).toBe(2);
  fireEvent.click(getByRole(view, 'button', { name: '7d' }));
  await waitFor(() => expect(view).toHaveAttribute('aria-busy', 'false'));
  expect(load).toHaveBeenCalledWith(
    '7d',
    'model',
    'Australia/Sydney',
    undefined,
    undefined,
    expect.any(AbortSignal),
  );
  expect(colours()).toEqual(before);
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(colours()).toEqual(before);
});
it('hides stale data and exposes unavailable rather than a zero on fetch failure', async () => {
  const { view } = mount(data(), vi.fn().mockRejectedValue(new Error('offline')));
  fireEvent.click(getByRole(view, 'button', { name: '7d' }));
  await waitFor(() =>
    expect(view.querySelector('.timeline-total')).toHaveTextContent('Unavailable'),
  );
  expect(view.querySelector('.timeline-plot svg')).toBeNull();
});
it('ignores superseded timeline responses', async () => {
  let resolve!: (d: MoneyTimeline) => void;
  const load = vi
    .fn()
    .mockImplementationOnce(
      () =>
        new Promise<MoneyTimeline>((r) => {
          resolve = r;
        }),
    )
    .mockResolvedValueOnce(data([series({ tokens: 4000 })]));
  const { view } = mount(data(), load);
  fireEvent.click(getByRole(view, 'button', { name: '7d' }));
  fireEvent.click(getByRole(view, 'button', { name: 'Today' }));
  await waitFor(() => expect(view).toHaveAttribute('aria-busy', 'false'));
  resolve(data([series({ tokens: 99999 })]));
  await Promise.resolve();
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(view.querySelector('.timeline-total')).toHaveTextContent('4,000 tokens');
});
it('Home loads the authenticated timeline, with retry after failure', async () => {
  const api = new ProxyClient(vi.fn());
  vi.spyOn(api, 'summary').mockRejectedValue(new Error('summary unavailable'));
  vi.spyOn(api, 'timeline').mockRejectedValueOnce(new Error('offline')).mockResolvedValue(data());
  vi.spyOn(api, 'timelineInterval').mockResolvedValue(timelineInterval(0));
  const view = homeView({ routes: [], mode: 'file' } as unknown as ProxyState, api, context());
  document.body.append(view);
  await waitFor(() => expect(view.textContent).toContain('Chart unavailable'));
  fireEvent.click(getByRole(view, 'button', { name: 'Retry' }));
  await waitFor(() => expect(view.querySelector('.timeline-plot svg')).not.toBeNull());
  fireEvent.click(view.querySelector('[data-bucket="0"]')!);
  await waitFor(() => expect(getByRole(view, 'tab', { name: 'Explain' })).toBeVisible());
  expect(getByRole(view, 'combobox', { name: 'Grouping' })).toHaveValue('model');
  expect(api.timeline).toHaveBeenCalledWith(
    '30d',
    'model',
    Intl.DateTimeFormat().resolvedOptions().timeZone || undefined,
    undefined,
    undefined,
    expect.any(AbortSignal),
  );
});
it('keeps the Home warming message visible while automatically retrying', async () => {
  vi.useFakeTimers();
  const api = new ProxyClient(vi.fn());
  const load = vi
    .spyOn(api, 'timeline')
    .mockRejectedValueOnce(new ProxyAPIError(503, 'Warming', '5'))
    .mockResolvedValue(data());
  const view = homeView({ routes: [], mode: 'file' } as unknown as ProxyState, api, context());
  document.body.append(view);
  await vi.advanceTimersByTimeAsync(4999);
  expect(view).toHaveTextContent('History is still being indexed');
  expect(getByRole(view, 'button', { name: 'Use 7 days' })).toBeVisible();
  expect(load).toHaveBeenCalledTimes(1);
  await vi.advanceTimersByTimeAsync(1);
  expect(load).toHaveBeenCalledTimes(2);
  expect(view.querySelector('.timeline-plot svg')).not.toBeNull();
});

it('cancels a warming chart retry on range change and then on unmount', async () => {
  vi.useFakeTimers();
  const load = vi.fn().mockRejectedValue(new ProxyAPIError(503, 'Warming', '5'));
  const { view } = mount(data(), load);
  fireEvent.click(getByRole(view, 'button', { name: 'Today' }));
  await vi.advanceTimersByTimeAsync(4000);
  expect(view).toHaveTextContent('History is still being indexed');
  fireEvent.click(getByRole(view, 'button', { name: 'Use 7 days' }));
  await vi.advanceTimersByTimeAsync(1000);
  expect(load.mock.calls.map(([range]) => range)).toEqual(['today', '7d']);
  expect(load.mock.calls[0]![5].aborted).toBe(true);
  view.remove();
  await vi.advanceTimersByTimeAsync(10_000);
  expect(load).toHaveBeenCalledTimes(2);
  expect(load.mock.calls[1]![5].aborted).toBe(true);
});

it('uses the existing authenticated no-store transport for timeline and money settings', async () => {
  const fetcher = vi.fn<typeof fetch>();
  fetcher
    .mockResolvedValueOnce(new Response(JSON.stringify({ csrf: 'session-csrf' })))
    .mockResolvedValueOnce(new Response(JSON.stringify(data())))
    .mockResolvedValueOnce(new Response(JSON.stringify(timelineInterval(0))))
    .mockResolvedValueOnce(new Response(null, { status: 204 }));
  const api = new ProxyClient(fetcher);
  await api.login('admin');
  await api.timeline('7d', 'client', 'Australia/Sydney');
  const { signal } = new AbortController();
  // A present empty key selects unattributed requests.
  const scope = { client: '', model: 'model:a&b' };
  const { start, end } = data().buckets[0]!;
  await api.timelineInterval({ start, end, grain: 'day', currency: 'USD', scope }, signal);
  await api.money({ timezone: 'UTC' });
  const read = { credentials: 'same-origin', cache: 'no-store', redirect: 'error', method: 'GET' };
  expect(fetcher).toHaveBeenNthCalledWith(
    2,
    '/_proxy/api/timeline?range=7d&group=client&timezone=Australia%2FSydney',
    expect.objectContaining(read),
  );
  expect(fetcher).toHaveBeenNthCalledWith(
    3,
    '/_proxy/api/timeline/interval?start=2026-11-15T13%3A00%3A00Z&end=2026-11-16T13%3A00%3A00Z&grain=day&currency=USD&scope_client=&scope_model=model%3Aa%26b',
    expect.objectContaining({ ...read, signal }),
  );
  expect(fetcher).toHaveBeenNthCalledWith(
    4,
    '/_proxy/api/money',
    expect.objectContaining({
      headers: expect.objectContaining({ 'X-CSRF-Token': 'session-csrf' }),
    }),
  );
});
it('keeps exact money/request classification and tiny amounts without inventing missing zeros', () => {
  expect(moneyAmount(1, 'USD')).toBe('US$0.000001');
  expect(moneyAmount(1, '$')).toBe('Amount unavailable');
  expect(moneyAmount(Number.MAX_SAFE_INTEGER + 1, 'USD')).toBe('Amount unavailable');
  expect(moneyLabel({ billing: 'pay_as_you_go', kind: 'estimated' })).toBe('Amount unavailable');
  expect(moneyLabel({ billing: 'plan', kind: 'unmeasured' })).toContain('not fully measured');
  expect(moneyLabel({ billing: 'plan', kind: 'no_charge_expected' })).toContain(
    'Blocked before dispatch',
  );
});

it('keeps missing counts additive exactly once across grouped series', () => {
  const { view } = mount(
    data([series({ unknown_cost: 1 }), series({ key: 'other', label: 'Studio', unknown_cost: 0 })]),
    undefined,
    { metric: 'cost', range: '30d', group: 'provider' },
  );
  const incomplete = '1 request with incomplete cost data';
  expect(view.querySelector('.timeline-footer')).toHaveTextContent(incomplete);
  fireEvent.click(view.querySelector('[data-bucket="0"]')!);
  expect(split(view)).toEqual([
    ['Kitchen Mac', '≥ US$1.20'],
    ['Studio', '≈ US$1.20'],
  ]);
  expect(view.querySelector('.timeline-detail-total')).toHaveTextContent('≥ US$2.40');
});
it('does not restore stale data when metric changes after a failed range request', async () => {
  const { view } = mount(data(), vi.fn().mockRejectedValue(new Error('offline')));
  fireEvent.click(getByRole(view, 'button', { name: '7d' }));
  await waitFor(() =>
    expect(view.querySelector('.timeline-total')).toHaveTextContent('Unavailable'),
  );
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(view.querySelector('.timeline-plot svg')).toBeNull();
});
it('refuses imprecise cross-bucket totals instead of rounding enormous token history', () => {
  const initial = data([series({ tokens: Number.MAX_SAFE_INTEGER })]);
  initial.buckets.push({ ...initial.buckets[0]!, series: [series({ tokens: 1 })] });
  const { view } = mount(initial);
  fireEvent.click(getByRole(view, 'button', { name: 'Tokens' }));
  expect(view.querySelector('.timeline-total')).toHaveTextContent('Amount unavailable');
  expect(view.querySelector('.timeline-plot svg')).toBeNull();
});

it('keeps grouping colour caches independent and all active legend colours distinct', async () => {
  const clientData = data(
    Array.from({ length: 6 }, (_, i) => series({ key: 'c' + i, label: 'Client ' + i })),
  );
  const providerData = data(
    Array.from({ length: 6 }, (_, i) => series({ key: 'p' + i, label: 'Provider ' + i })),
  );
  const load = vi
    .fn()
    .mockResolvedValueOnce(clientData)
    .mockResolvedValueOnce(providerData)
    .mockResolvedValueOnce(clientData);
  const { view } = mount(data(), load);
  const colours = () =>
    [...view.querySelectorAll<HTMLElement>('.timeline-breakdown .timeline-swatch')].map(
      (n) => n.style.backgroundColor,
    );
  fireEvent.change(getByRole(view, 'combobox', { name: 'Grouping' }), {
    target: { value: 'client' },
  });
  await waitFor(() => expect(view).toHaveAttribute('aria-busy', 'false'));
  const before = colours();
  expect(new Set(before).size).toBe(6);
  fireEvent.change(getByRole(view, 'combobox', { name: 'Grouping' }), {
    target: { value: 'provider' },
  });
  await waitFor(() => expect(view).toHaveAttribute('aria-busy', 'false'));
  expect(new Set(colours()).size).toBe(6);
  fireEvent.change(getByRole(view, 'combobox', { name: 'Grouping' }), {
    target: { value: 'client' },
  });
  await waitFor(() => expect(view).toHaveAttribute('aria-busy', 'false'));
  expect(colours()).toEqual(before);
});

function period(extra: Partial<MoneyPeriod> = {}): MoneyPeriod {
  return {
    totals: [],
    requests: 0,
    included: 0,
    plan_unmeasured: 0,
    local: 0,
    unpriced: 0,
    unmeasured: 0,
    unspecified: 0,
    no_charge_expected: 0,
    ...extra,
  };
}
function summary(extra: Partial<MoneySummary> = {}): MoneySummary {
  return {
    asof: '2026-11-17T01:00:00Z',
    timezone: 'Australia/Sydney',
    month_label: 'November 2026',
    month: period(),
    today: period(),
    devices: [],
    apps: [],
    providers: [],
    ...extra,
  };
}
function home(initial: MoneySummary) {
  const api = new ProxyClient(vi.fn());
  vi.spyOn(api, 'timeline').mockResolvedValue(data());
  const loadSummary = vi.spyOn(api, 'summary').mockResolvedValue(initial);
  const view = homeView({ routes: [], mode: 'file' } as unknown as ProxyState, api, context());
  document.body.append(view);
  return { view, loadSummary };
}
async function openEstimates(view: HTMLElement) {
  const label = await waitFor(() => getByText(view, 'Plan estimates at API rates'));
  const panel = label.closest('details')!;
  expect(panel.open).toBe(false);
  fireEvent.click(label);
  expect(panel.open).toBe(true);
  return panel;
}
it('Home loads plan totals and coverage only when requested', async () => {
  const equivalent = {
    currency: 'USD',
    total_micros: 9000000,
    charged_micros: 0,
    estimated_micros: 9000000,
    floor_micros: 0,
    qualifier: 'at_least' as const,
    sources: [{ source: 'Published API card', asof: '2026-11-17', kind: 'estimated' }],
  };
  const { view, loadSummary } = home(
    summary({
      month: period({
        api_equivalent_totals: [equivalent],
        api_equivalent_covered: 2,
        api_equivalent_unpriced: 1,
        totals: [{ ...equivalent, total_micros: 777000000 }],
      }),
      today: period({
        api_equivalent_totals: [
          { ...equivalent, total_micros: 0, qualifier: 'about', sources: [] },
        ],
        api_equivalent_covered: 1,
        api_equivalent_unpriced: 0,
      }),
    }),
  );
  await waitFor(() => expect(view.querySelector('.timeline-plot svg')).not.toBeNull());
  expect(loadSummary).not.toHaveBeenCalled();
  const panel = await openEstimates(view);
  await waitFor(() => expect(panel).toHaveTextContent('November 2026: ≥ US$9.00'));
  expect(panel).toHaveTextContent('Today: ≈ US$0.00');
  expect(panel).toHaveTextContent('2 priced · 1 unpriced');
  expect(panel).not.toHaveTextContent('0 unpriced');
  const pricing = panel.querySelector('details')!;
  expect(pricing.open).toBe(false);
  expect(getByText(pricing, /Published API card · 2026-11-17/)).not.toBeVisible();
  fireEvent.click(getByText(pricing, 'Price details'));
  expect(getByText(pricing, /Published API card · 2026-11-17/)).toBeVisible();
  expect(panel).not.toHaveTextContent('US$777');
  expect(view.querySelector('.timeline-total')).toHaveTextContent('US$1.20');
  expect(loadSummary).toHaveBeenCalledOnce();
});
it('Home preserves unknown and legacy plan equivalence rather than filling in zero or sources', async () => {
  const { view } = home(
    summary({ month: period({ api_equivalent_covered: 0, api_equivalent_unpriced: 3 }) }),
  );
  const panel = await openEstimates(view);
  await waitFor(() => expect(panel).toHaveTextContent('November 2026: No estimate · 3 unpriced'));
  expect(panel).toHaveTextContent('Today: No estimate');
  expect(panel).not.toHaveTextContent('Unknown');
  expect(panel).not.toHaveTextContent('US$0');
  expect(panel.querySelector('details')).toBeNull();
});
it('Home keeps the chart usable when plan totals fail and lets the user retry', async () => {
  const { view, loadSummary } = home(summary());
  loadSummary.mockRejectedValueOnce(new Error('offline'));
  const panel = await openEstimates(view);
  const retry = await waitFor(() => getByRole(panel, 'button', { name: 'Retry plan estimates' }));
  expect(panel).toHaveTextContent('Plan estimates unavailable.');
  expect(view.querySelector('.timeline-plot svg')).not.toBeNull();
  expect(view.querySelector('.timeline-total')).toHaveTextContent('US$1.20');
  fireEvent.click(retry);
  await waitFor(() => expect(panel).toHaveTextContent('Today: No estimate'));
  expect(loadSummary).toHaveBeenCalledTimes(2);
});
