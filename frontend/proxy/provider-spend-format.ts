import type {
  ProxyCaller,
  ProxyProvider,
  ProxySpendLimitPeriod,
  ProxySpendLimitStatus,
} from '../src/api/proxy-client';
import { el, type Child } from './dom';
import { budgetMicros } from './money-settings';

/** Matches the Proxy Home timeline palette; reserves slate for nonvisible "Other" spend. */
const CLIENT_SERIES_PALETTE = [
  '#5b5bd6',
  '#10a37f',
  '#3b82f6',
  '#a78bfa',
  '#d3800f',
  '#0d9488',
  '#e11d48',
  '#ca8a04',
];
const OTHER_SERIES_COLOR = '#8b95a5';

const usdCents = new Intl.NumberFormat('en-US', {
  style: 'currency',
  currency: 'USD',
  minimumFractionDigits: 2,
  maximumFractionDigits: 2,
});
const usdMicros = new Intl.NumberFormat('en-US', {
  style: 'currency',
  currency: 'USD',
  minimumFractionDigits: 2,
  maximumFractionDigits: 6,
});

export const periodLabels: Record<ProxySpendLimitPeriod, string> = {
  day: 'Daily',
  month: 'Monthly',
};

export function periodWhen(period: ProxySpendLimitPeriod): string {
  return period === 'day' ? 'today' : 'this month';
}

export function periodUnit(period: ProxySpendLimitPeriod): string {
  return period === 'day' ? 'day' : 'month';
}

type SpendSubject = Pick<ProxyProvider, 'spend_limit_eligible' | 'spend_limit' | 'family'> & {
  mcp?: unknown;
};

export function isSpendLimitEligible(
  provider: Pick<ProxyProvider, 'spend_limit_eligible' | 'family'> & { mcp?: unknown },
): boolean {
  return provider.spend_limit_eligible === true && !provider.mcp && provider.family !== 'relay';
}

export type SpendLimitDecision = 'off' | 'active' | 'reached' | 'unpriced' | 'unavailable';

export function spendLimitDecision(limit?: ProxySpendLimitStatus): SpendLimitDecision {
  if (!limit) return 'off';
  if (limit.unavailable) return 'unavailable';
  if ((limit.unpriced ?? 0) > 0) return 'unpriced';
  if (limit.spent_micros >= limit.limit_micros) return 'reached';
  return 'active';
}

export interface SpendLimitBadge {
  text: string;
  tone: 'red' | 'orange';
}

/** Persistent provider header badge shown only when requests are blocked or paused by spend limits. */
export function spendLimitHeaderBadge(provider: SpendSubject): SpendLimitBadge | undefined {
  if (!isSpendLimitEligible(provider) || !provider.spend_limit) return undefined;
  const decision = spendLimitDecision(provider.spend_limit);
  if (decision === 'unavailable') return { text: 'Spending paused', tone: 'orange' };
  if (decision === 'unpriced') return { text: 'Cost unknown', tone: 'orange' };
  if (decision === 'reached') return { text: 'Limit reached', tone: 'red' };
  return undefined;
}

export interface SpendLimitSidebarInfo {
  text: string;
  tone: '' | 'red' | 'orange';
  urgent: boolean;
}

/** Compact sidebar note segment for providers with an active spending limit. */
export function spendLimitSidebarInfo(provider: SpendSubject): SpendLimitSidebarInfo | undefined {
  if (!isSpendLimitEligible(provider) || !provider.spend_limit) return undefined;
  const badge = spendLimitHeaderBadge(provider);
  if (badge) return { text: badge.text, tone: badge.tone, urgent: true };
  const limit = provider.spend_limit;
  const pair = formatPairUSD(limit.spent_micros, limit.limit_micros);
  return {
    text: `${pair.spent} of ${pair.limit} ${periodWhen(limit.period)}`,
    tone: '',
    urgent: false,
  };
}

export function formatUSD(micros: number, exact = false): string {
  if (!Number.isSafeInteger(micros)) return 'Amount unavailable';
  const value = micros / 1_000_000;
  return exact || (micros !== 0 && Math.abs(micros) < 10_000)
    ? usdMicros.format(value)
    : usdCents.format(value);
}

export function formatPairUSD(
  spentMicros: number,
  limitMicros: number,
): { spent: string; limit: string } {
  const limit = formatUSD(
    limitMicros,
    Number.isSafeInteger(limitMicros) && limitMicros % 10_000 !== 0,
  );
  const roundedSpent = formatUSD(spentMicros, false);
  const spent =
    spentMicros !== limitMicros && roundedSpent === limit
      ? formatUSD(spentMicros, true)
      : roundedSpent;
  return { spent, limit };
}

export function formatLimitInputValue(micros: number): string {
  if (!Number.isSafeInteger(micros) || micros <= 0) return '';
  const n = BigInt(micros);
  const frac = String(n % 1_000_000n).padStart(6, '0');
  const trimmed = frac.replace(/0+$/, '');
  return `${n / 1_000_000n}.${trimmed.length < 2 ? frac.slice(0, 2) : trimmed}`;
}

export function parseSpendLimitInput(raw: string): {
  micros?: number;
  empty?: boolean;
  error?: string;
} {
  const trimmed = raw.trim();
  if (!trimmed) return { empty: true };
  try {
    const micros = budgetMicros(trimmed);
    if (micros === undefined) return { empty: true };
    if (micros <= 0) return { error: 'Enter a positive USD amount greater than $0.00.' };
    return { micros };
  } catch (error) {
    if (error instanceof RangeError) return { error: 'Limit amount is too large.' };
    return { error: 'Enter a positive USD amount with up to six decimal places.' };
  }
}

function seriesColor(index: number): string {
  return CLIENT_SERIES_PALETTE[index] ?? `hsl(${(index * 137) % 360} 58% 46%)`;
}

export interface SpendSegment {
  key: string;
  label: string;
  spentMicros: number;
  color: string;
}

export interface SpendBreakdown {
  perClient: Map<string, { spentMicros: number; color: string }>;
  segments: SpendSegment[];
  otherMicros: number;
  otherColor: string;
  scale: number;
}

export function computeSpendBreakdown(
  limit: ProxySpendLimitStatus,
  granted: ProxyCaller[],
  labelFor: (caller: ProxyCaller) => string,
): SpendBreakdown {
  const perClient = new Map<string, { spentMicros: number; color: string }>();
  const segments: SpendSegment[] = [];
  let visibleTotal = 0;

  // Client rows sort by last use. Keep colors stable when that order changes.
  const order = [...granted].sort((a, b) => a.id.localeCompare(b.id));
  order.forEach((caller, index) => {
    const raw = limit.clients?.[caller.id];
    const spentMicros = typeof raw === 'number' && Number.isSafeInteger(raw) && raw > 0 ? raw : 0;
    const color = seriesColor(index);
    perClient.set(caller.id, { spentMicros, color });
    if (spentMicros > 0) {
      visibleTotal += spentMicros;
      segments.push({ key: caller.id, label: labelFor(caller), spentMicros, color });
    }
  });

  const recordedTotal =
    Number.isSafeInteger(limit.spent_micros) && limit.spent_micros > 0 ? limit.spent_micros : 0;
  const otherMicros = Math.max(0, recordedTotal - visibleTotal);
  if (otherMicros > 0) {
    segments.push({
      key: 'other',
      label: 'Other',
      spentMicros: otherMicros,
      color: OTHER_SERIES_COLOR,
    });
  }

  const scale = Math.max(limit.limit_micros, recordedTotal, visibleTotal + otherMicros, 1);
  return { perClient, segments, otherMicros, otherColor: OTHER_SERIES_COLOR, scale };
}

export interface ResetSchedule {
  summaryText: string;
  editorText: string;
  exactText: string;
  tooltip: string;
  retryAfterSeconds?: number;
  resumeText: string;
}

function resolveTimeZone(timezone?: string): { iana: string; label: string } {
  const raw = timezone?.trim() || 'UTC';
  try {
    new Intl.DateTimeFormat('en-US', { timeZone: raw });
    return { iana: raw, label: raw };
  } catch {
    return { iana: 'UTC', label: raw };
  }
}

function shortZoneName(date: Date, iana: string, fallback: string): string {
  try {
    const parts = new Intl.DateTimeFormat('en-US', {
      timeZone: iana,
      timeZoneName: 'short',
    }).formatToParts(date);
    return parts.find((part) => part.type === 'timeZoneName')?.value || fallback;
  } catch {
    return fallback;
  }
}

function formatDuration(seconds: number): string {
  if (seconds < 60) return 'under 1 minute';
  const totalMinutes = Math.ceil(seconds / 60);
  const days = Math.floor(totalMinutes / (24 * 60));
  const hours = Math.floor((totalMinutes % (24 * 60)) / 60);
  const minutes = totalMinutes % 60;
  if (days > 0) {
    const dayPart = `${days} ${days === 1 ? 'day' : 'days'}`;
    return hours > 0 ? `${dayPart}, ${hours} ${hours === 1 ? 'hour' : 'hours'}` : dayPart;
  }
  if (hours > 0) {
    const hourPart = `${hours} ${hours === 1 ? 'hour' : 'hours'}`;
    return minutes > 0 ? `${hourPart}, ${minutes} min` : hourPart;
  }
  return `${minutes} min`;
}

export function formatResetSchedule(
  period: ProxySpendLimitPeriod,
  resetsAt: string | undefined,
  timezone: string | undefined,
  now = new Date(),
): ResetSchedule {
  const { iana, label } = resolveTimeZone(timezone);
  const parsedMs = resetsAt ? Date.parse(resetsAt) : Number.NaN;
  if (!Number.isFinite(parsedMs)) {
    const tzShort = shortZoneName(now, iana, label);
    return {
      summaryText:
        period === 'day'
          ? `Resets at midnight ${tzShort}`
          : `Resets 1st of month · 00:00 ${tzShort}`,
      editorText: period === 'day' ? `Midnight ${tzShort}` : `1st of the month · 00:00 ${tzShort}`,
      exactText: period === 'day' ? `midnight ${tzShort}` : `1st of the month, 00:00 ${tzShort}`,
      tooltip: `Billing timezone: ${label}`,
      resumeText: 'Access resumes after reset.',
    };
  }

  const resetDate = new Date(parsedMs);
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: iana,
    day: 'numeric',
    month: 'short',
    hour: '2-digit',
    minute: '2-digit',
    hourCycle: 'h23',
    timeZoneName: 'short',
  }).formatToParts(resetDate);
  const get = (type: Intl.DateTimeFormatPartTypes) =>
    parts.find((part) => part.type === type)?.value ?? '';
  const hh = get('hour').padStart(2, '0') === '24' ? '00' : get('hour').padStart(2, '0');
  const mm = get('minute').padStart(2, '0');
  const tzShort = get('timeZoneName') || shortZoneName(resetDate, iana, label);
  const isMidnight = hh === '00' && mm === '00';
  const exactText = `${get('day')} ${get('month')}, ${hh}:${mm} ${tzShort}`;
  const retryAfterSeconds = Math.max(0, Math.ceil((parsedMs - now.getTime()) / 1000));

  return {
    summaryText:
      period === 'day'
        ? isMidnight
          ? `Resets at midnight ${tzShort}`
          : `Resets at ${hh}:${mm} ${tzShort}`
        : `Resets ${exactText}`,
    editorText:
      period === 'day'
        ? isMidnight
          ? `Midnight ${tzShort}`
          : `${hh}:${mm} ${tzShort}`
        : isMidnight && get('day') === '1'
          ? `1st of the month · 00:00 ${tzShort}`
          : exactText,
    exactText,
    tooltip: `${exactText} · Billing timezone: ${label}`,
    retryAfterSeconds,
    resumeText:
      retryAfterSeconds === 0
        ? `Access resumes at next reset (${exactText}).`
        : `Access resumes in ${formatDuration(retryAfterSeconds)}.`,
  };
}

export function styled<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  className: string,
  ...children: Child[]
): HTMLElementTagNameMap[K] {
  const node = el(tag, ...children);
  if (className) node.className = className;
  return node;
}

export function clockBadge(text: string, tooltip: string): HTMLElement {
  const icon = styled('span', 'spend-clock');
  icon.setAttribute('aria-hidden', 'true');
  const node = styled('span', 'spend-reset-time', icon, text);
  node.title = tooltip;
  return node;
}

export function affectedClientsPhrase(
  granted: ProxyCaller[],
  labelFor: (c: ProxyCaller) => string,
) {
  const n = granted.length;
  if (n === 0) return { lower: 'this provider', subject: 'Approved clients' };
  if (n === 1) return { lower: labelFor(granted[0]!), subject: labelFor(granted[0]!) };
  if (n === 2) return { lower: 'both clients', subject: 'Both clients' };
  return { lower: `all ${n} clients`, subject: `All ${n} clients` };
}

export function unpricedCountText(count: number): string {
  return count === 1
    ? '1 completed billable request has no USD price.'
    : `${count.toLocaleString()} completed billable requests have no USD price.`;
}
