import type {
  ChartGroup,
  ChartRange,
  MoneyTimeline,
  TimelineDates,
  TimelineScope,
} from '../src/api/proxy-timeline';
import { dateISO, isoDay, localDay, maxRangeDays, type DayRange } from './timeline-dates';

export type TimelineLoad = (
  range: ChartRange,
  group: ChartGroup,
  timezone: string,
  scope?: TimelineScope,
  dates?: TimelineDates,
  signal?: AbortSignal,
) => Promise<MoneyTimeline>;

export interface CalendarContext {
  today: number;
  earliest: number;
  covered: boolean;
  partialHistoryDay: boolean;
  currency: string;
  format: (micros: number) => string;
  load?: () => Promise<MoneyTimeline>;
}

export function calendarContext(
  chart: MoneyTimeline,
  currency: string,
  format: CalendarContext['format'],
  load: TimelineLoad,
  scope?: TimelineScope,
): CalendarContext {
  const today = localDay(new Date(), chart.timezone);
  const history = chart.history_start
    ? localDay(new Date(chart.history_start), chart.timezone)
    : undefined;
  const historicalClock = chart.history_start?.slice(11, 23);
  const covered = history !== undefined && history <= today;
  const earliest = covered ? Math.max(history, today - maxRangeDays + 1) : today;
  return {
    today,
    earliest,
    covered,
    partialHistoryDay: history === earliest && !historicalClock?.startsWith('00:00:00'),
    currency,
    format,
    load: covered ? () => dailyHistory(load, chart.timezone, scope, earliest, today) : undefined,
  };
}

// Shared by Home remounts, never persisted. Timestamp settled responses, not
// requests; an in-flight request can be reused until refresh invalidates it.
const spendTTL = 60_000;
const dailyCache = new Map<string, { chart: Promise<MoneyTimeline>; fetchedAt?: number }>();

export function invalidateCalendarSpend() {
  dailyCache.clear();
}

function dailyHistory(
  load: TimelineLoad,
  zone: string,
  scope: TimelineScope | undefined,
  first: number,
  last: number,
) {
  const key = JSON.stringify([zone, scope?.client, scope?.provider, scope?.model, first, last]);
  const cached = dailyCache.get(key);
  if (cached && (cached.fetchedAt === undefined || Date.now() - cached.fetchedAt < spendTTL))
    return cached.chart;
  const entry: NonNullable<typeof cached> = {
    chart: load('custom', 'total', zone, scope, {
      from: dateISO(first),
      to: dateISO(last),
      grain: 'day',
    }),
  };
  dailyCache.delete(key);
  dailyCache.set(key, entry);
  void entry.chart.then(
    () => {
      entry.fetchedAt = Date.now();
    },
    () => {
      if (dailyCache.get(key) === entry) dailyCache.delete(key);
    },
  );
  // Drill paths can have high cardinality; keep this session cache bounded.
  if (dailyCache.size > 32) dailyCache.delete(dailyCache.keys().next().value!);
  return entry.chart;
}

type Spend = { micros?: number; unknown: boolean; estimated: boolean; activity: boolean };
export function dailySpend(chart: MoneyTimeline, currency: string): Map<number, Spend> {
  return new Map(
    chart.buckets.map((bucket) => {
      const total = bucket.series[0];
      const cost = total?.costs.find((entry) => entry.currency === currency);
      const unknown = Boolean(total?.unknown_cost);
      return [
        isoDay(bucket.label) ?? localDay(new Date(bucket.start), chart.timezone),
        {
          micros: cost?.micros ?? (unknown ? undefined : 0),
          unknown,
          estimated: Boolean(cost?.estimated),
          activity: Boolean(total),
        },
      ];
    }),
  );
}
export function spendSummary(days: Map<number, Spend>, range: DayRange) {
  const series: number[] = [];
  let unknown = false,
    estimated = false,
    amount = 0,
    measured = false;
  for (let day = range.from; day <= range.to; day++) {
    const evidence = days.get(day);
    const value = evidence?.micros ?? 0;
    series.push(value);
    amount += value;
    measured ||= evidence?.micros !== undefined;
    unknown ||= !evidence || evidence.unknown;
    estimated ||= evidence?.estimated ?? false;
  }
  return {
    series,
    unknown,
    estimated,
    amount: Number.isSafeInteger(amount) && measured ? amount : undefined,
  };
}
