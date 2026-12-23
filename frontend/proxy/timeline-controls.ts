import type { ChartGroup, ChartRange } from '../src/api/proxy-timeline';
import { calendarIcon, openCalendar } from './timeline-calendar';
import type { CalendarContext } from './timeline-calendar-data';
import {
  dateISO,
  isoDay,
  localDay,
  mappedPreset,
  presetDays,
  rangeLabel,
  validDates,
  type DayRange,
} from './timeline-dates';
import { button, el, select } from './dom';
import type { Metric, TimelinePrefs } from './timeline-prefs';

export const groupingLabels: Record<ChartGroup, string> = {
  total: 'Total',
  client: 'By client',
  provider: 'By provider',
  model: 'By model',
};
export const periodLabels: Record<ChartRange, string> = {
  today: 'Today',
  custom: 'Custom',
  '7d': '7 days',
  '30d': '30 days',
};

function segmented<T extends string>(
  label: string,
  options: [T, string][],
  choose: (value: T) => void,
) {
  const items = options.map(([value, text]) => [value, button(text, () => choose(value))] as const);
  const view = el('div', ...items.map(([, control]) => control));
  view.className = 'timeline-seg';
  view.role = 'group';
  view.setAttribute('aria-label', label);
  return {
    view,
    update: (selected: T) => {
      for (const [value, control] of items)
        control.setAttribute('aria-pressed', String(value === selected));
    },
    focus: (selected: T) => items.find(([value]) => value === selected)?.[1].focus(),
  };
}

function pick(caption: string, name: string, control: HTMLSelectElement): HTMLLabelElement {
  const text = el('span', caption);
  text.setAttribute('aria-hidden', 'true');
  control.setAttribute('aria-label', name);
  const view = el('label', text, control);
  view.className = 'timeline-pick';
  return view;
}

function rangeSelection(span: DayRange, today: number) {
  const range = mappedPreset(span, today);
  return {
    range,
    from: range === 'custom' ? dateISO(span.from) : undefined,
    to: range === 'custom' ? dateISO(span.to) : undefined,
  };
}

export function timelineControls(
  change: (prefs: Partial<TimelinePrefs>) => void,
  resetView: () => void,
  calendar: () => CalendarContext,
  localTimezone: string,
) {
  const metric = segmented<Metric>(
    'Metric',
    [
      ['cost', 'Cost'],
      ['tokens', 'Tokens'],
    ],
    (metric) => change({ metric }),
  );
  const range = segmented<ChartRange>(
    'Range',
    [
      ['today', 'Today'],
      ['7d', '7d'],
      ['30d', '30d'],
    ],
    (range) => change({ range, from: undefined, to: undefined }),
  );
  let settings: TimelinePrefs;
  function chooseTimezone(choice: 'local' | 'UTC') {
    const timezone = choice === 'UTC' ? choice : undefined;
    if (timezone === settings.timezone) return;
    if (settings.range !== 'custom') return change({ timezone });
    // A date that's already started locally can still be tomorrow in UTC (or vice versa).
    const today = localDay(new Date(), timezone ?? localTimezone);
    const from = Math.min(isoDay(settings.from) ?? today, today);
    const to = Math.min(isoDay(settings.to) ?? today, today);
    change({ timezone, ...rangeSelection({ from, to }, today) });
  }
  const zones = ['UTC', 'Etc/UTC', 'GMT', 'Etc/GMT'].includes(localTimezone)
    ? undefined
    : segmented(
        'Chart timezone',
        [
          ['local', localTimezone],
          ['UTC', 'UTC'],
        ],
        chooseTimezone,
      );
  const timezone = zones?.view ?? el('span', `Times in ${localTimezone}`);
  if (zones) timezone.prepend('Times in ');
  timezone.className = 'timeline-timezone';
  let dismiss: (() => void) | undefined;
  const rangeText = el('span', 'Custom');
  const custom = button('');
  custom.addEventListener('click', (event) => {
    if (custom.getAttribute('aria-expanded') === 'true') {
      dismiss?.();
      return;
    }
    const context = calendar();
    const selection =
      settings.range === 'custom'
        ? (validDates(settings, context.today) ?? presetDays('30d', context.today))
        : presetDays(settings.range, context.today);
    dismiss = openCalendar(
      custom,
      context,
      selection,
      (span) => change(rangeSelection(span, context.today)),
      'pointerType' in event && event.pointerType === 'touch',
    );
  });
  custom.className = 'timeline-custom';
  custom.setAttribute('aria-haspopup', 'dialog');
  custom.setAttribute('aria-expanded', 'false');
  custom.append(calendarIcon(), rangeText);
  const clear = button('×', () => {
    dismiss?.();
    custom.focus();
    change({ range: '30d', from: undefined, to: undefined });
  });
  clear.className = 'timeline-custom-clear';
  clear.setAttribute('aria-label', 'Clear custom range');
  clear.title = 'Clear custom range';
  range.view.append(el('div', custom, clear));
  const group = select([
    ['total', 'Total'],
    ['client', 'Client'],
    ['provider', 'Provider'],
    ['model', 'Model'],
  ]);
  const currency = select([]);
  const currencyPick = pick('Currency', 'Currency', currency);
  const reset = button('Reset view', resetView);
  reset.className = 'timeline-reset';
  const view = el(
    'div',
    reset,
    metric.view,
    range.view,
    pick('Split by', 'Grouping', group),
    currencyPick,
  );
  view.className = 'timeline-controls';
  group.addEventListener('change', () => change({ group: group.value as ChartGroup }));
  currency.addEventListener('change', () => change({ currency: currency.value }));
  return {
    view,
    timezone,
    closeCalendar: () => dismiss?.(),
    update(
      prefs: TimelinePrefs,
      currencies: string[],
      currentCurrency: string,
      isDefault: boolean,
    ) {
      settings = prefs;
      const isCustom = prefs.range === 'custom';
      custom.setAttribute('aria-pressed', String(isCustom));
      rangeText.textContent = isCustom ? rangeLabel(prefs) : 'Custom';
      clear.hidden = !isCustom;
      if (isDefault && document.activeElement === reset) range.focus(prefs.range);
      reset.hidden = isDefault;
      metric.update(prefs.metric);
      range.update(prefs.range);
      zones?.update(prefs.timezone ?? 'local');
      group.value = prefs.group;
      if (
        currency.options.length !== currencies.length ||
        currencies.some((code, i) => currency.options[i]?.value !== code)
      ) {
        currency.replaceChildren(
          ...currencies.map((code) => {
            const option = el('option', code);
            option.value = code;
            return option;
          }),
        );
      }
      currency.value = currentCurrency;
      currencyPick.hidden = prefs.metric !== 'cost' || currencies.length < 2;
    },
  };
}
