import type { ChartGroup, ChartRange } from '../src/api/proxy-timeline';
import { localDay, mappedPreset, validDates } from './timeline-dates';

export type Metric = 'cost' | 'tokens';
export type DetailTab = 'explain' | 'trace';
export interface TimelinePrefs {
  metric: Metric;
  range: ChartRange;
  from?: string;
  to?: string;
  group: ChartGroup;
  /** Omit for browser-local time; don't persist the browser's IANA zone. */
  timezone?: 'UTC';
  /** Preferred currency; ignored when the data has none of it. */
  currency?: string;
  /** Tab that interval details open on, unless it is the default. */
  detail?: Exclude<DetailTab, 'explain'>;
}
export const defaultTimelinePrefs: TimelinePrefs = { metric: 'cost', range: '30d', group: 'model' };
/** Home-only query parameters; other tabs drop them. */
export const timelineQueryKeys = [
  'metric',
  'range',
  'group',
  'timezone',
  'currency',
  'from',
  'to',
  'detail',
] as const;
const storageKey = 'term-llm-proxy-home-view';
const metrics: Metric[] = ['cost', 'tokens'];
const ranges: ChartRange[] = ['today', '7d', '30d'];
const groups: ChartGroup[] = ['total', 'client', 'provider', 'model'];

function pick<T extends string>(allowed: T[], value: unknown, fallback: T): T {
  return allowed.includes(value as T) ? (value as T) : fallback;
}
function parse(source: Record<string, unknown>): TimelinePrefs {
  const prefs: TimelinePrefs = {
    metric: pick(metrics, source.metric, defaultTimelinePrefs.metric),
    range: pick(ranges, source.range, defaultTimelinePrefs.range),
    group: pick(groups, source.group, defaultTimelinePrefs.group),
  };
  if (source.timezone === 'UTC') prefs.timezone = 'UTC';
  if (source.range === 'custom') {
    const today = localDay(new Date(), prefs.timezone);
    const from = typeof source.from === 'string' ? source.from : undefined;
    const to = typeof source.to === 'string' ? source.to : undefined;
    const span = validDates({ from, to }, today);
    if (span) {
      prefs.range = mappedPreset(span, today);
      if (prefs.range === 'custom') {
        prefs.from = from;
        prefs.to = to;
      }
    }
  }
  if (typeof source.currency === 'string' && /^[A-Z]{3}$/.test(source.currency))
    prefs.currency = source.currency;
  if (source.detail === 'trace') prefs.detail = source.detail;
  return prefs;
}
/**
 * The query string wins so reloads and shared links are exact; a bare Home URL
 * falls back to the last view chosen in this browser.
 */
export function readTimelinePrefs(): TimelinePrefs {
  const params = new URL(window.location.href).searchParams;
  if (timelineQueryKeys.some((key) => params.has(key)))
    return parse(Object.fromEntries(params.entries()));
  try {
    const saved: unknown = JSON.parse(window.localStorage.getItem(storageKey) ?? 'null');
    if (saved && typeof saved === 'object') return parse(saved as Record<string, unknown>);
  } catch {
    // A corrupt saved view is just the default view.
  }
  return { ...defaultTimelinePrefs };
}

/** Mirror the view into the current history entry without adding navigation steps. */
export function writeTimelinePrefs(prefs: TimelinePrefs): void {
  const url = new URL(window.location.href);
  for (const key of timelineQueryKeys) {
    const value = prefs[key];
    if (value === undefined) url.searchParams.delete(key);
    else url.searchParams.set(key, value);
  }
  if (url.href !== window.location.href) window.history.replaceState(window.history.state, '', url);
  try {
    window.localStorage.setItem(storageKey, JSON.stringify(prefs));
  } catch {
    // Private modes may refuse storage; the query string still carries the view.
  }
}
