import type {
  ChartGroup,
  MoneyTimeline,
  TimelineGrain,
  TimelineSeries,
} from '../src/api/proxy-timeline';
import { button, el } from './dom';
import { moneyAmount } from './home';
import {
  amountNodes,
  breakdownLimit,
  breakdownView,
  shareRows,
  type ShareRow,
} from './timeline-breakdown';
import { calendarContext, type TimelineLoad } from './timeline-calendar-data';
import { dateISO, dayCount, localDay, rangeLabel, validDates } from './timeline-dates';
import { drawChart } from './timeline-chart';
import { groupingLabels, periodLabels, timelineControls } from './timeline-controls';
import { scopeAction, scopeHint, scopeQuery, scopeRoots, type ScopeStep } from './timeline-drill';
import { timelineScopeView } from './timeline-scope';
import { defaultTimelinePrefs, type TimelinePrefs } from './timeline-prefs';
import { timelineDetail, type IntervalLoad } from './timeline-detail';
import { timelinePeek, type PeekRow } from './timeline-peek';
import { isTimelineWarming, retryTimeline, timelineWork } from './timeline-retry';
import { aggregateTokenMix, tokenMixText, tokenMixView } from './timeline-tokens';

const palette = ['#5b5bd6', '#10a37f', '#3b82f6', '#a78bfa', '#d3800f', '#75859b'];
const compactNumber = new Intl.NumberFormat(undefined, {
  notation: 'compact',
  maximumFractionDigits: 1,
});
const comparison = new Intl.NumberFormat(undefined, {
  style: 'percent',
  signDisplay: 'exceptZero',
  maximumFractionDigits: 1,
});
let chartSequence = 0;

function safeAmount(amount: number): boolean {
  return Number.isSafeInteger(amount) && amount >= 0;
}

function summarize<T>(
  items: T[],
  value: (item: T) => number | undefined,
  unknown: (item: T) => number,
  estimated: (item: T) => boolean,
) {
  let amount: number | undefined;
  let unsafe = false;
  let missing = 0;
  let estimate = false;
  for (const item of items) {
    const measured = value(item);
    if (measured !== undefined) {
      amount = (amount ?? 0) + measured;
      unsafe ||= !safeAmount(measured) || !safeAmount(amount);
    }
    missing += unknown(item);
    estimate ||= estimated(item);
  }
  return { amount, unsafe, unknown: missing, estimated: estimate };
}

/** `initial` was loaded with the supplied preferences; standalone callers default to Total. */
export function timelineView(
  initial: MoneyTimeline,
  load: TimelineLoad,
  loadInterval: IntervalLoad,
  prefs?: TimelinePrefs,
  onChange?: (prefs: TimelinePrefs) => void,
  details?: HTMLElement[],
  localTimezone = initial.timezone,
): HTMLElement {
  const defaults = prefs
    ? defaultTimelinePrefs
    : { ...defaultTimelinePrefs, group: 'total' as const };
  let settings = prefs ? { ...prefs } : { ...defaults, range: initial.range };
  let steps: ScopeStep[] = [];
  let returnFocus: { group: ChartGroup; key: string; anchor: HTMLElement } | undefined;
  let scopeBar: HTMLElement | undefined;
  let data = initial;
  let currency = 'USD';
  /** Interval whose details are pinned under the chart. */
  let pinned = -1;
  /** Interval previewed by pointer or keyboard focus. */
  let hovered = -1;
  let leaveTimer: ReturnType<typeof setTimeout> | undefined;
  /** A tap pins details directly; it should not also open the hover preview. */
  let touching = false;
  let enterTimer: ReturnType<typeof setTimeout> | undefined;
  let entered: unknown[] = [];
  let intervalLabel: (index: number) => string = () => '';
  let restoringFocus = false;
  let phase: 'ready' | 'loading' | 'failed' = 'ready';
  let warming = false;
  const uid = `timeline-bars-${++chartSequence}`;
  const colourGroups: Partial<Record<ChartGroup, Map<string, string>>> = {};
  function colour(key: string): string {
    if (settings.group === 'total') return palette[0]!;
    const cache = (colourGroups[settings.group] ??= new Map());
    if (!cache.has(key)) {
      let hash = 0;
      for (const char of key) hash = (hash * 31 + char.charCodeAt(0)) >>> 0;
      if (cache.size >= palette.length) {
        const extra = `hsl(${hash % 360} 57% ${40 + (Math.floor(hash / 360) % 3) * 7}%)`;
        cache.set(key, extra);
        return extra;
      }
      let index = hash % palette.length;
      for (let n = 0; n < palette.length && [...cache.values()].includes(palette[index]!); n++)
        index = (index + 1) % palette.length;
      cache.set(key, palette[index]!);
    }
    return cache.get(key)!;
  }

  const view = el('div');
  view.className = 'timeline';
  const startWork = timelineWork(view);
  const titleText = document.createTextNode('');
  const period = el('span');
  period.className = 'timeline-period';
  // The selected range is already announced by the range controls.
  period.setAttribute('aria-hidden', 'true');
  const title = el('h2', titleText, period);
  title.tabIndex = -1;
  const total = el('p');
  total.className = 'timeline-total';
  const delta = el('span');
  delta.className = 'timeline-delta';
  delta.hidden = true;
  const totalRow = el('div', total, delta);
  totalRow.className = 'timeline-total-row';
  const planNote = el('small', 'Plan estimates aren’t charges.');
  const summary = el('div', title, totalRow, planNote);
  summary.className = 'timeline-summary';
  const controls = timelineControls(
    change,
    reset,
    () => {
      const calendarCurrency = currency;
      return calendarContext(
        { ...data, timezone: settings.timezone ?? localTimezone },
        calendarCurrency,
        (micros) => moneyAmount(micros, calendarCurrency),
        load,
        scopeQuery(steps),
      );
    },
    localTimezone,
  );
  const heading = el('div', summary, controls.view);
  heading.className = 'timeline-heading';
  const plot = el('div');
  plot.className = 'timeline-plot';
  const peek = timelinePeek();
  plot.append(peek.view);
  const detail = timelineDetail(loadInterval, settings.detail ?? 'explain', {
    dismiss: () => dismiss(true),
    step: (delta) => pin(pinned + delta),
    chooseTab: (tab) => {
      settings = { ...settings, detail: tab === 'trace' ? tab : undefined };
      onChange?.({ ...settings });
    },
  });
  const main = el('div', plot, detail.view);
  main.className = 'timeline-main';
  const body = el('div', main);
  body.className = 'timeline-body';
  const status = el('span');
  status.role = 'status';
  status.className = 'timeline-status';
  const disclosures = el('div', ...(details ?? []));
  disclosures.className = 'timeline-details';
  disclosures.hidden = !details?.length;
  const footer = el('div', controls.timezone, status, disclosures);
  footer.className = 'timeline-footer';
  const mixSlot = el('div');
  view.append(heading, mixSlot, body, footer);

  function renderScope(focus: boolean) {
    scopeBar?.remove();
    const first = steps[0];
    const current = steps.at(-1);
    if (!first || !current) {
      scopeBar = undefined;
      return;
    }
    scopeBar = timelineScopeView(
      [
        { label: scopeRoots[first.group], run: () => unwind(0) },
        ...steps.slice(0, -1).map((step, index) => ({
          label: step.label,
          run: () => unwind(index + 1),
        })),
      ],
      {
        label: current.label,
        clearLabel: `Clear ${current.group} filter`,
        clear: () => unwind(steps.length - 1),
      },
    );
    view.prepend(scopeBar);
    if (focus) scopeBar.querySelector<HTMLButtonElement>('.timeline-scope-clear')?.focus();
  }

  function returnToRow(group: ChartGroup, key: string, remaining: ScopeStep[]) {
    steps = remaining;
    renderScope(false);
    title.focus({ preventScroll: true });
    returnFocus = { group, key, anchor: title };
    apply({ ...settings, group }, { reload: true });
  }

  function unwind(index: number) {
    const removed = steps[index];
    if (removed) returnToRow(removed.group, removed.key, steps.slice(0, index));
  }

  function drill(row: ShareRow, group: ChartGroup) {
    if (group === 'total') {
      title.focus({ preventScroll: true });
      apply({ ...settings, group: 'model' });
      return;
    }
    if (steps.some((step) => step.group === group && step.key === row.key)) {
      returnToRow(
        group,
        row.key,
        steps.filter((step) => step.group !== group),
      );
      return;
    }
    steps = [
      ...steps.filter((step) => step.group !== group),
      { group, key: row.key, label: row.label },
    ];
    renderScope(true);
    apply({ ...settings, group: 'model' }, { reload: true });
  }

  function grain(): TimelineGrain {
    return data.grain ?? (data.range === 'today' ? 'hour' : 'day');
  }
  /** The final interval is still in progress. */
  function endsNow(): boolean {
    return data.range !== 'custom' || data.to === dateISO(localDay(new Date(), data.timezone));
  }
  function cost(series: TimelineSeries) {
    return series.costs.find((entry) => entry.currency === currency);
  }
  function value(series: TimelineSeries): number | undefined {
    return settings.metric === 'tokens' ? series.tokens : cost(series)?.micros;
  }
  function unknown(series: TimelineSeries): number {
    return settings.metric === 'cost' ? series.unknown_cost : series.unknown_tokens;
  }
  function estimated(series: TimelineSeries): boolean {
    return settings.metric === 'cost' && !!cost(series)?.estimated;
  }
  function hasPlanEstimate(series: TimelineSeries): boolean {
    return settings.metric === 'cost' && cost(series)?.plan_estimate_micros !== undefined;
  }
  function format(amount: number): string {
    if (!safeAmount(amount)) return 'Amount unavailable';
    return settings.metric === 'cost'
      ? moneyAmount(amount, currency)
      : `${amount.toLocaleString()} tokens`;
  }
  function qualified(amount: number | undefined, missing: number, estimate: boolean): string {
    return amount === undefined
      ? 'Not measured'
      : `${missing ? '≥ ' : estimate ? '≈ ' : ''}${format(amount)}`;
  }
  function incompleteData(count: number): string {
    const measure = settings.metric === 'cost' ? 'cost' : 'token';
    return `${count.toLocaleString()} ${count === 1 ? 'request' : 'requests'} with incomplete ${measure} data`;
  }
  function updateDelta(current: ReturnType<typeof summarize>, includesPlan: boolean) {
    const previous = data.previous;
    const baseline = previous ? value(previous) : undefined;
    delta.hidden = true;
    if (
      !previous ||
      baseline === undefined ||
      !safeAmount(baseline) ||
      baseline === 0 ||
      current.amount === undefined ||
      current.unsafe ||
      current.unknown ||
      current.estimated ||
      includesPlan ||
      unknown(previous) ||
      estimated(previous) ||
      hasPlanEstimate(previous)
    )
      return;
    const change = (current.amount - baseline) / baseline;
    const label = comparison.format(change);
    delta.dataset.direction = change > 0 ? 'up' : change < 0 ? 'down' : 'same';
    const span = validDates(data, localDay(new Date(), data.timezone));
    const prior =
      data.range === 'today'
        ? 'yesterday'
        : `prior ${span ? `${dayCount(span)} days` : periodLabels[data.range]}`;
    delta.textContent = `${label} vs ${prior}`;
    delta.hidden = false;
  }

  let ranks = new Map<string, number>();
  function ordered(series: TimelineSeries[]) {
    return [...series].sort((a, b) => ranks.get(a.key)! - ranks.get(b.key)!);
  }
  function bar(index: number): SVGGElement | null {
    return plot.querySelector<SVGGElement>(`[data-bucket="${index}"]`);
  }
  function mark() {
    for (const slot of plot.querySelectorAll<SVGGElement>('[data-bucket]')) {
      const index = Number(slot.dataset.bucket);
      slot.classList.toggle('hovered', index === hovered);
      slot.classList.toggle('selected', index === pinned);
      slot.setAttribute('aria-pressed', String(index === pinned));
    }
  }
  // Each interval ranks its own contributors, independently of the range-wide stack and rail.
  function rankInterval(series: TimelineSeries[]) {
    return [...series].sort(
      (a, b) =>
        (value(b) ?? -1) - (value(a) ?? -1) ||
        a.label.localeCompare(b.label) ||
        a.key.localeCompare(b.key),
    );
  }
  function intervalTotal(series: TimelineSeries[]): string | undefined {
    const sum = summarize(series, value, unknown, estimated);
    return sum.amount === undefined ? undefined : qualified(sum.amount, sum.unknown, sum.estimated);
  }
  function intervalRows(series: TimelineSeries[]): PeekRow[] {
    return rankInterval(series).flatMap((row) => {
      const amount = value(row);
      return amount !== undefined && amount > 0
        ? [
            {
              key: row.key,
              label: row.label,
              amount: qualified(amount, unknown(row), estimated(row)),
            },
          ]
        : [];
    });
  }
  function hover(index: number) {
    clearTimeout(leaveTimer);
    hovered = index;
    mark();
    const bucket = data.buckets[index];
    const target = bar(index);
    if (!bucket || !target || phase !== 'ready') {
      peek.hide();
      return;
    }
    const total =
      intervalTotal(bucket.series) ?? (bucket.series.length ? 'Not measured' : 'No activity');
    peek.show(plot, target, intervalLabel(index), total, intervalRows(bucket.series), colour);
  }
  function unhover() {
    clearTimeout(leaveTimer);
    hovered = -1;
    mark();
    peek.hide();
  }
  function pin(index: number) {
    const bucket = data.buckets[index];
    const target = bar(index);
    pinned = bucket && target && phase === 'ready' ? index : -1;
    mark();
    if (!bucket || !target || pinned === -1) {
      detail.hide();
      return;
    }
    // The tabs tell models apart, but not clients or providers.
    const split = settings.group === 'client' || settings.group === 'provider';
    detail.show(
      {
        heading: target.getAttribute('aria-label') || bucket.label,
        total: intervalTotal(bucket.series),
        split: split ? intervalRows(bucket.series) : [],
        hasPrevious: index > 0,
        hasNext: index < data.buckets.length - 1,
        timezone: data.timezone,
        open: index === data.buckets.length - 1 && endsNow(),
        query: bucket.series.length
          ? {
              start: bucket.start,
              end: bucket.end,
              grain: grain(),
              currency,
              scope: scopeQuery(steps),
            }
          : undefined,
      },
      colour,
    );
  }
  function focusBar(index: number) {
    restoringFocus = true;
    bar(index)?.focus({ preventScroll: true });
    restoringFocus = false;
  }
  function dismiss(restore: boolean) {
    const index = pinned;
    pin(-1);
    if (restore) focusBar(index);
  }
  plot.addEventListener('pointerleave', (event) => {
    if (event.relatedTarget instanceof Node && plot.contains(event.relatedTarget)) return;
    // A short grace period keeps a sweep across the plot edge from blinking the card.
    clearTimeout(leaveTimer);
    leaveTimer = setTimeout(unhover, 120);
  });
  plot.addEventListener('pointerdown', (event) => {
    touching = event.pointerType === 'touch';
  });
  plot.addEventListener('focusout', (event) => {
    if (!(event.relatedTarget instanceof Node && plot.contains(event.relatedTarget))) unhover();
  });
  view.addEventListener('keydown', (event) => {
    touching = false;
    if (event.key !== 'Escape' || (pinned === -1 && hovered === -1)) return;
    event.preventDefault();
    event.stopPropagation();
    if (pinned === -1) unhover();
    else dismiss(detail.view.contains(document.activeElement));
  });
  // Pointing at or focusing a rail row spotlights that series across the chart.
  function spotlight(key: string | undefined) {
    plot.classList.toggle('timeline-spotlight', key !== undefined);
    for (const segment of plot.querySelectorAll<SVGElement>('.timeline-stack rect'))
      segment.classList.toggle('timeline-spotlit', segment.dataset.series === key);
  }
  function railRow(target: EventTarget | null): HTMLElement | null {
    return target instanceof Element
      ? target.closest<HTMLElement>('.timeline-breakdown [data-series-key]')
      : null;
  }
  body.addEventListener('pointerover', (event) =>
    spotlight(railRow(event.target)?.dataset.seriesKey),
  );
  body.addEventListener('pointerleave', () => spotlight(undefined));
  body.addEventListener('focusin', (event) => spotlight(railRow(event.target)?.dataset.seriesKey));
  body.addEventListener('focusout', (event) => {
    if (!railRow(event.relatedTarget)) spotlight(undefined);
  });

  function replacePlot(content: Element) {
    const current = plot.firstElementChild;
    if (current && current !== peek.view) current.replaceWith(content);
    else plot.prepend(content);
  }
  function draw(resizeOnly = false) {
    const ready = phase === 'ready';
    const currencies = ready ? data.currencies : [];
    const nextCurrency =
      settings.currency && currencies.includes(settings.currency)
        ? settings.currency
        : (currencies[0] ?? 'USD');
    if (nextCurrency !== currency) controls.closeCalendar();
    currency = nextCurrency;
    controls.update(
      settings,
      currencies,
      currency,
      steps.length === 0 &&
        settings.metric === defaults.metric &&
        settings.range === defaults.range &&
        settings.group === defaults.group &&
        settings.currency === undefined,
    );
    const all = ready ? data.buckets.flatMap((bucket) => bucket.series) : [];
    const includesPlan = all.some(hasPlanEstimate);
    titleText.data =
      settings.metric === 'tokens' ? 'Tokens' : includesPlan ? 'Cost incl. plan estimates' : 'Cost';
    const currentRange = ready ? data : settings;
    const periodText =
      currentRange.range === 'custom' ? rangeLabel(currentRange) : periodLabels[currentRange.range];
    period.textContent = ` · ${periodText}`;
    planNote.hidden = !includesPlan;
    const summary = summarize(all, value, unknown, estimated);
    const invalidCurrency = settings.metric === 'cost' && !/^[A-Z]{3}$/.test(currency);
    const unsafe = summary.unsafe || invalidCurrency;
    status.textContent = ready && summary.unknown ? incompleteData(summary.unknown) : '';
    status.hidden = !status.textContent;
    delta.hidden = true;
    mixSlot.replaceChildren();
    if (unsafe || !all.length) {
      total.textContent =
        phase === 'loading'
          ? 'Loading…'
          : phase === 'failed'
            ? 'Unavailable'
            : unsafe
              ? 'Amount unavailable'
              : 'No activity';
      const message = el(
        'p',
        phase === 'loading'
          ? 'Loading chart…'
          : phase === 'failed'
            ? warming
              ? 'History is still being indexed. Try a shorter range or retry shortly.'
              : 'Chart unavailable.'
            : unsafe
              ? 'Amount unavailable'
              : 'No proxy activity in this date range.',
      );
      message.className = 'preview';
      const content =
        phase === 'failed'
          ? el(
              'div',
              message,
              ...(warming
                ? [
                    button('Use 7 days', () =>
                      change({ range: '7d', from: undefined, to: undefined }),
                    ),
                  ]
                : []),
              button('Retry chart', () => void reload()),
            )
          : message;
      replacePlot(content);
      if (body.lastElementChild !== main) body.lastElementChild?.remove();
      pin(-1);
      unhover();
      return;
    }
    total.replaceChildren(
      ...amountNodes(qualified(summary.amount, summary.unknown, summary.estimated)),
    );
    updateDelta(summary, includesPlan);
    const showTokenMix = settings.metric === 'tokens';
    if (showTokenMix) mixSlot.append(tokenMixView(aggregateTokenMix(all)));
    const rows = shareRows(all, value, unknown, estimated);
    ranks = new Map(rows.map((row, index) => [row.key, index]));
    const cache = colourGroups[settings.group];
    if (cache) {
      for (const key of cache.keys()) if (!ranks.has(key)) cache.delete(key);
    }
    // Reserve the most distinct colours for the leaders; retain assignments across metric changes.
    for (const key of ranks.keys()) colour(key);
    const priorRail = body.querySelector('.timeline-breakdown');
    const focusedRow = priorRail?.contains(document.activeElement)
      ? document.activeElement?.getAttribute('data-series-key')
      : null;
    const restore =
      returnFocus?.group === settings.group && document.activeElement === returnFocus.anchor
        ? returnFocus.key
        : focusedRow;
    const rail = breakdownView(
      rows,
      groupingLabels[settings.group],
      periodText,
      colour,
      (row) => qualified(row.amount, row.unknown, row.estimated),
      (returnFocus?.group === settings.group &&
        rows.findIndex((row) => row.key === returnFocus?.key) >= breakdownLimit) ||
        !!body.querySelector('.timeline-breakdown details[open]'),
      showTokenMix ? (row) => tokenMixText(aggregateTokenMix(row.series)) : undefined,
      {
        hint: scopeHint(
          settings.group,
          steps.some((step) => step.group === settings.group),
        ),
        action: (row) => {
          const group = settings.group;
          const selected = steps.some((step) => step.group === group && step.key === row.key);
          return {
            label: scopeAction(group, selected, row),
            selected: selected || undefined,
            run: () => drill(row, group),
          };
        },
      },
    );
    if (priorRail) priorRail.replaceWith(rail);
    else body.append(rail);
    if (restore != null) {
      // A client key can contain NUL, so don't interpolate it into a CSS selector.
      const target = [...rail.querySelectorAll<HTMLButtonElement>('[data-series-key]')].find(
        (row) => row.dataset.seriesKey === restore,
      );
      target?.focus({ preventScroll: returnFocus === undefined });
    }
    returnFocus = undefined;

    const hourly = grain() === 'hour';
    const weekly = grain() === 'week';
    const finalToday = endsNow();
    const date = new Intl.DateTimeFormat(undefined, {
      day: 'numeric',
      month: 'short',
      year: 'numeric',
      ...(hourly ? { hour: 'numeric', minute: '2-digit', timeZoneName: 'shortOffset' } : {}),
      timeZone: data.timezone,
    });
    const axis = new Intl.DateTimeFormat(undefined, {
      ...(hourly ? { hour: 'numeric', minute: '2-digit' } : { day: 'numeric', month: 'short' }),
      timeZone: data.timezone,
    });
    const weekday = new Intl.DateTimeFormat(undefined, {
      weekday: 'short',
      day: 'numeric',
      month: 'short',
      timeZone: data.timezone,
    });
    const last = data.buckets.length - 1;
    // The server ends the final interval at the moment it answered: it is in progress.
    intervalLabel = (index) => {
      const bucket = data.buckets[index];
      if (!bucket) return '';
      if (weekly) return `Week of ${weekday.format(new Date(bucket.start))}`;
      if (!hourly) return weekday.format(new Date(bucket.start));
      const end = index === last && finalToday ? 'now' : axis.format(new Date(bucket.end));
      return `${axis.format(new Date(bucket.start))} – ${end}`;
    };
    const currencyTick = new Intl.NumberFormat(undefined, {
      style: 'currency',
      currency,
      currencyDisplay: 'narrowSymbol',
      notation: 'compact',
      maximumFractionDigits: 6,
    });
    const chart = drawChart({
      data,
      width: Math.max(280, plot.clientWidth || 960),
      ordered,
      value,
      colour,
      tick: (amount) =>
        settings.metric === 'cost'
          ? currencyTick.format(amount / 1_000_000)
          : compactNumber.format(amount),
      ariaLabel: `${settings.metric === 'cost' ? `${currency} cost` : 'Tokens'} over time · ${data.timezone}`,
      bucketLabel: (start) => `${weekly ? 'Week of ' : ''}${date.format(new Date(start))}`,
      axisLabel: (bucket, final) => {
        if (final && hourly && finalToday) return { text: 'Now', current: true };
        const label = axis.format(new Date(bucket.start));
        const today = !weekly && final && finalToday && label === axis.format(new Date(data.end));
        return { text: today ? 'Today' : label, current: today };
      },
      unit: 1,
      uid,
    });
    for (const slot of chart.querySelectorAll<SVGGElement>('[data-bucket]')) {
      const index = Number(slot.dataset.bucket);
      // Layout changes can generate pointerenter without pointer motion, so
      // only actual movement previews an interval. Touch previews by tapping.
      slot.addEventListener('pointermove', (event) => {
        if (event.pointerType === 'touch') return;
        if (index === hovered) clearTimeout(leaveTimer);
        else hover(index);
      });
      slot.addEventListener('focus', () => {
        if (!restoringFocus && !touching) hover(index);
      });
      slot.addEventListener('click', () => pin(index === pinned ? -1 : index));
      slot.addEventListener('keydown', (event) => {
        if (event.key === 'Enter' || event.key === ' ') {
          event.preventDefault();
          pin(index === pinned ? -1 : index);
        } else if (event.key === 'ArrowRight' || event.key === 'ArrowLeft') {
          event.preventDefault();
          const count = data.buckets.length;
          const next = (index + (event.key === 'ArrowRight' ? 1 : -1) + count) % count;
          if (pinned !== -1) pin(next);
          bar(next)?.focus();
        }
      });
    }
    const focused = plot.contains(document.activeElement)
      ? document.activeElement?.getAttribute('data-bucket')
      : null;
    // Animate bars in for new data or a new measure, but not for a resize.
    const shown = [data, settings.metric, currency];
    if (shown.some((part, index) => part !== entered[index])) {
      entered = shown;
      view.classList.add('timeline-enter');
      clearTimeout(enterTimer);
      enterTimer = setTimeout(() => view.classList.remove('timeline-enter'), 1600);
    }
    replacePlot(chart);
    spotlight(undefined);
    unhover();
    if (focused != null) focusBar(Number(focused));
    // unhover already marked the new bars. Keep expanded rows and scroll on resize.
    if (!resizeOnly) pin(pinned);
  }

  async function reload() {
    const { signal, finish } = startWork();
    phase = 'loading';
    warming = false;
    pinned = -1;
    hovered = -1;
    detail.forget();
    view.setAttribute('aria-busy', 'true');
    draw();
    try {
      const { range, group, from, to, timezone } = settings;
      const scope = scopeQuery(steps);
      const dates = range === 'custom' && from && to ? { from, to } : undefined;
      const next = await retryTimeline(
        signal,
        () => load(range, group, timezone ?? localTimezone, scope, dates, signal),
        () => {
          if (!view.isConnected) return;
          warming = true;
          phase = 'failed';
          view.setAttribute('aria-busy', 'false');
          draw();
        },
      );
      if (!view.isConnected) return;
      data = next;
      phase = 'ready';
      draw();
    } catch (error) {
      if (signal.aborted || !view.isConnected) return;
      const stillWarming = isTimelineWarming(error);
      if (warming && stillWarming) return;
      warming = stillWarming;
      phase = 'failed';
      draw();
    } finally {
      if (!signal.aborted) view.setAttribute('aria-busy', 'false');
      finish();
    }
  }
  function apply(next: TimelinePrefs, options: { reload?: boolean; retry?: boolean } = {}) {
    const rangeChanged =
      next.range !== settings.range || next.from !== settings.from || next.to !== settings.to;
    const timezoneChanged = next.timezone !== settings.timezone;
    // A calendar spend series is scoped to the timezone and drill path at open time.
    if (options.reload || timezoneChanged) controls.closeCalendar();
    const queryChanged = rangeChanged || timezoneChanged || next.group !== settings.group;
    if (queryChanged || next.metric !== settings.metric || next.currency !== settings.currency) {
      settings = next;
      onChange?.({ ...settings });
    }
    if (options.reload || queryChanged || (phase === 'failed' && options.retry)) void reload();
    else draw();
  }
  function change(part: Partial<TimelinePrefs>) {
    if (part.range !== undefined || part.group !== undefined) returnFocus = undefined;
    apply({ ...settings, ...part }, { retry: part.range !== undefined });
  }
  function reset() {
    const hadScope = steps.length > 0;
    steps = [];
    returnFocus = undefined;
    renderScope(false);
    apply(
      { ...defaults, detail: settings.detail, timezone: settings.timezone },
      { reload: hadScope, retry: true },
    );
  }
  draw();
  queueMicrotask(() => {
    if (!view.isConnected) return;
    let width = plot.clientWidth;
    if (phase === 'ready') draw();
    const resize = () => {
      if (width === plot.clientWidth) return;
      width = plot.clientWidth;
      if (phase === 'ready') draw(true);
    };
    if (typeof ResizeObserver !== 'undefined') {
      const observer = new ResizeObserver(() => {
        if (view.isConnected) resize();
        else observer.disconnect();
      });
      observer.observe(plot);
    } else {
      const fallback = () => {
        if (view.isConnected) resize();
        else window.removeEventListener('resize', fallback);
      };
      window.addEventListener('resize', fallback);
    }
  });
  return view;
}
