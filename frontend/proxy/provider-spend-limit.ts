import type {
  ProxyCaller,
  ProxyClient,
  ProxySpendLimitPeriod,
  ProxySpendLimitPreview,
  ProxySpendLimitStatus,
  ProxyState,
} from '../src/api/proxy-client';
import { button, disclosure, el, registerViewCleanup, type UIContext } from './dom';
import { providerName, type ProviderGroup } from './provider-groups';
import {
  isAuthFailure,
  renderSpendLimitEditor,
  renderSpendRemoveConfirm,
  type SpendLimitEditorState,
} from './provider-spend-editor';
import {
  affectedClientsPhrase,
  clockBadge,
  styled,
  unpricedCountText,
  formatLimitInputValue,
  formatPairUSD,
  formatResetSchedule,
  formatUSD,
  periodLabels,
  periodWhen,
  spendLimitDecision,
  type ResetSchedule,
  type SpendBreakdown,
  type SpendLimitDecision,
} from './provider-spend-format';

function segmentedBar(
  breakdown: SpendBreakdown,
  onHighlight?: (seriesKey?: string) => void,
): HTMLElement {
  const bar = styled('div', 'spend-bar');
  bar.setAttribute('aria-hidden', 'true');
  for (const segment of breakdown.segments) {
    const piece = styled('span', 'spend-bar-part');
    piece.dataset.spendSeries = segment.key;
    piece.style.width = `${(100 * segment.spentMicros) / breakdown.scale}%`;
    piece.style.setProperty('--series', segment.color);
    piece.title = `${segment.label} · ${formatUSD(segment.spentMicros)}`;
    if (onHighlight) {
      piece.addEventListener('mouseenter', () => onHighlight(segment.key));
      piece.addEventListener('mouseleave', () => onHighlight(undefined));
    }
    bar.append(piece);
  }
  return bar;
}

function denialBanner(
  group: ProviderGroup,
  limit: ProxySpendLimitStatus,
  decision: Exclude<SpendLimitDecision, 'off' | 'active'>,
  granted: ProxyCaller[],
  labelFor: (caller: ProxyCaller) => string,
  schedule: ResetSchedule,
): HTMLElement {
  const paused = decision === 'unpriced' || decision === 'unavailable';
  const whom = affectedClientsPhrase(granted, labelFor).lower;
  const headline =
    granted.length === 0
      ? `New requests ${paused ? 'paused' : 'blocked'}.`
      : `New requests ${paused ? 'paused' : 'blocked'} for ${whom}.`;
  const why =
    decision === 'unavailable'
      ? 'Spending totals couldn’t be verified. Check the ledger and save the limit again.'
      : decision === 'unpriced'
        ? `${unpricedCountText(limit.unpriced ?? 1)} Wait for the reset or remove the limit to resume.`
        : schedule.resumeText;

  const message = styled('div', 'spend-denial-copy', el('strong', headline), ' ', why);
  const details = disclosure('Client response');
  const code = paused ? '503' : '429';
  const resetSuffix = limit.resets_at ? `; resets at ${limit.resets_at}` : '';
  const retrySeconds =
    schedule.retryAfterSeconds !== undefined ? Math.max(1, schedule.retryAfterSeconds) : undefined;
  const retryLine = retrySeconds !== undefined ? [`Retry-After: ${retrySeconds}`] : [];
  const statusLine = paused ? 'HTTP 503 Service Unavailable' : 'HTTP 429 Too Many Requests';
  const reason = paused ? 'spending paused: cannot verify USD costs' : 'spending limit reached';
  const plainBody = `${providerName(group)}: ${reason}${resetSuffix}`;
  details.append(el('pre', [statusLine, ...retryLine, '', plainBody].join('\n')));

  const summary = details.querySelector('summary');
  if (summary) {
    summary.replaceChildren(styled('span', 'spend-http-code', `HTTP ${code}`), ' Client response');
  }
  const region = styled('div', `spend-denial${paused ? ' uncertain' : ''}`, message, details);
  region.setAttribute('role', 'status');
  return region;
}

/** Compact non-interactive row explaining nonvisible spend (revoked/removed/unattributed clients). */
export function spendOtherRow(
  otherMicros: number,
  period: ProxySpendLimitPeriod,
  color: string,
  onHighlight?: (seriesKey?: string) => void,
): HTMLElement {
  const dot = styled('span', 'spend-series');
  dot.setAttribute('aria-hidden', 'true');
  const title = styled('span', 'route-access-name', dot, el('strong', 'Other'));
  const who = styled(
    'div',
    'spend-client-who',
    title,
    el('small', 'Revoked, removed, or unattributed clients'),
  );
  const amountText = formatUSD(otherMicros);
  const when = periodWhen(period);
  const price = styled(
    'div',
    'spend-client-amount',
    el('b', amountText),
    styled('span', 'spend-when', ` ${when}`),
  );
  price.setAttribute('aria-label', `Other clients: ${amountText} spent ${when}`);

  const row = styled('div', 'spend-other-row', who, price);
  row.dataset.spendSeries = 'other';
  row.style.setProperty('--series', color);
  if (onHighlight) {
    row.addEventListener('mouseenter', () => onHighlight('other'));
    row.addEventListener('mouseleave', () => onHighlight(undefined));
  }
  return row;
}

export function spendLimitFootnote(group: ProviderGroup, state: ProxyState): HTMLElement {
  const active = Boolean(group.spend_limit);
  const tz = group.spend_limit?.timezone || state.money?.timezone || 'UTC';
  const details = disclosure(
    'How limits work',
    el(
      'p',
      `Only pay-as-you-go USD costs with automatic usage metering count, including estimates. Spending follows the request start time in ${tz}, the billing timezone. Changing a limit doesn’t erase earlier spending.`,
    ),
    el(
      'p',
      'Requests already in flight can finish above the limit. If the proxy can’t price a completed billable request or verify totals, it pauses new requests. The proxy refuses unmetered routes and unsupported image, audio and embedding calls. With a limit, only metered Responses WebSocket turns are supported. The monthly alert on Home is separate and never blocks requests.',
    ),
  );
  details.className = 'spend-explanation';
  const caveatText = active
    ? 'Costs are estimates. Requests already running can push spending over the limit.'
    : 'Limits apply to this provider only. Other providers are unaffected.';
  return styled(
    'div',
    'spend-limit-foot',
    styled('span', 'spend-limit-caveat', caveatText),
    details,
  );
}

export interface SpendLimitSectionOptions {
  group: ProviderGroup;
  state: ProxyState;
  getRevision: () => number;
  api: ProxyClient;
  context: UIContext;
  readonly: boolean;
  granted: ProxyCaller[];
  labelFor: (caller: ProxyCaller) => string;
  breakdown?: SpendBreakdown;
  tokenGuard: (message: string) => boolean;
  mutate: <T>(operation: () => Promise<T>) => Promise<T>;
  focusKey: string;
  onHighlight?: (seriesKey?: string) => void;
}

export function createSpendLimitSection(options: SpendLimitSectionOptions): HTMLElement {
  const { group, api, context, readonly, granted, labelFor, breakdown, tokenGuard, onHighlight } =
    options;

  const limit = group.spend_limit;
  const slot = styled('div', 'spend-limit-slot');
  let mode: 'summary' | 'edit' | 'confirm-remove' = 'summary';
  const editorState: SpendLimitEditorState = {
    draftPeriod: limit?.period ?? 'day',
    draftAmount: limit ? formatLimitInputValue(limit.limit_micros) : '',
    touched: false,
    previewCache: new Map<ProxySpendLimitPeriod, ProxySpendLimitPreview>(),
  };

  let previewAbort: AbortController | undefined;
  let disposed = false;

  function abortPreview() {
    previewAbort?.abort();
    previewAbort = undefined;
    editorState.previewLoading = undefined;
  }

  registerViewCleanup(slot, () => {
    disposed = true;
    abortPreview();
  });

  function knownStatusFor(period: ProxySpendLimitPeriod): ProxySpendLimitPreview | undefined {
    // Reuse authoritative state when editing the already-configured period.
    if (limit && limit.period === period) return limit;
    return editorState.previewCache.get(period);
  }

  function fetchPreview(period: ProxySpendLimitPeriod, onUpdate: () => void) {
    if (knownStatusFor(period)) {
      editorState.previewError = undefined;
      return;
    }
    abortPreview();
    const controller = new AbortController();
    previewAbort = controller;
    editorState.previewLoading = period;
    editorState.previewError = undefined;
    onUpdate();

    void api
      .providerSpendLimit(group.id, period, controller.signal)
      .then((preview) => {
        if (disposed || controller.signal.aborted) return;
        previewAbort = undefined;
        editorState.previewLoading = undefined;
        editorState.previewError = undefined;
        editorState.previewCache.set(period, preview);
        onUpdate();
      })
      .catch((error: unknown) => {
        if (disposed || controller.signal.aborted) return;
        previewAbort = undefined;
        editorState.previewLoading = undefined;
        if (isAuthFailure(error)) {
          void context.run(() => Promise.reject(error));
          return;
        }
        editorState.previewError = period;
        onUpdate();
      });
  }

  function closeEditor() {
    abortPreview();
    editorState.previewCache.clear();
    editorState.previewError = undefined;
    editorState.draftPeriod = limit?.period ?? 'day';
    editorState.draftAmount = limit ? formatLimitInputValue(limit.limit_micros) : '';
    editorState.touched = false;
    mode = 'summary';
    render();
    slot.querySelector<HTMLElement>('.spend-limit-toggle')?.focus({ preventScroll: true });
  }

  function openEditor() {
    if (readonly) return;
    if (
      tokenGuard(
        'Save or dismiss the open one-time client token before changing the spending limit.',
      )
    ) {
      return;
    }
    mode = 'edit';
    editorState.touched = false;
    render();
    const amount = slot.querySelector<HTMLInputElement>('.spend-edit-amount');
    amount?.focus({ preventScroll: true });
    if (amount?.value) amount.select();
  }

  function renderSummary(): HTMLElement[] {
    const decision = spendLimitDecision(limit);
    const active = Boolean(limit);
    const panel = styled('div', `spend-limit-summary${active ? '' : ' inactive'}`);
    const heading = el(
      'h3',
      limit ? `${periodLabels[limit.period]} spending limit` : 'Shared spending limit',
    );
    if (!active) heading.append(styled('span', 'spend-limit-badge', 'Off'));

    const head = styled('div', 'spend-limit-head', heading);
    if (!readonly) {
      const toggle = button(active ? 'Edit limit' : 'Set limit', openEditor);
      toggle.className = `spend-limit-toggle${active ? '' : ' primary'}`;
      head.append(toggle);
    }
    panel.append(head);

    if (!limit) {
      panel.append(
        el(
          'p',
          readonly
            ? `No limit. Edit the config file and reload to set a spending limit for ${providerName(group)}.`
            : `No limit. Requests to ${providerName(group)} aren’t capped by spending.`,
        ),
      );
      return [panel];
    }

    const schedule = formatResetSchedule(limit.period, limit.resets_at, limit.timezone);
    const reset = clockBadge(schedule.summaryText, schedule.tooltip);
    const pair = formatPairUSD(limit.spent_micros, limit.limit_micros);
    const amounts = styled('div', 'spend-limit-amounts');
    let hint: string;

    if (decision === 'unavailable') {
      amounts.append(
        styled('span', 'spend-amount', el('strong', 'Spend unavailable'), ` of ${pair.limit}`),
        styled('span', 'spend-balance uncertain', 'Totals unavailable'),
      );
      hint = 'Spending totals can’t be verified right now.';
    } else if (decision === 'unpriced') {
      const used = styled(
        'span',
        'spend-amount',
        el('strong', `≥ ${pair.spent}`),
        ` of ${pair.limit}`,
      );
      used.title = 'Recorded USD cost, including estimates';
      amounts.append(used, styled('span', 'spend-balance uncertain', 'Remaining unknown'));
      hint = 'Spending can’t be verified.';
    } else {
      const used = styled('span', 'spend-amount', el('strong', pair.spent), ` of ${pair.limit}`);
      used.title = 'Recorded USD cost, including estimates';
      const remaining = limit.limit_micros - limit.spent_micros;
      const balanceText =
        remaining < 0 ? `${formatUSD(-remaining)} over` : `${formatUSD(remaining)} left`;
      amounts.append(
        used,
        styled('span', `spend-balance${remaining <= 0 ? ' exhausted' : ''}`, balanceText),
      );
      hint =
        decision === 'reached'
          ? limit.spent_micros > limit.limit_micros
            ? 'Spending is above the limit. Raise it to resume before reset.'
            : 'Raise the limit to resume before reset.'
          : granted.length === 0
            ? `At ${pair.limit}, new requests stop for ${providerName(group)}.`
            : `At ${pair.limit}, new requests stop for ${affectedClientsPhrase(granted, labelFor).lower}.`;
    }

    panel.append(amounts);
    if (decision !== 'unavailable' && breakdown) panel.append(segmentedBar(breakdown, onHighlight));
    panel.append(styled('div', 'spend-limit-sub', styled('span', 'spend-limit-hint', hint), reset));

    return decision === 'reached' || decision === 'unpriced' || decision === 'unavailable'
      ? [panel, denialBanner(group, limit, decision, granted, labelFor, schedule)]
      : [panel];
  }

  function render() {
    if (mode === 'edit') {
      slot.replaceChildren(
        renderSpendLimitEditor({
          ...options,
          editorState,
          knownStatusFor,
          fetchPreview,
          abortPreview,
          onClose: closeEditor,
          onConfirmRemove: () => {
            mode = 'confirm-remove';
            render();
            slot.querySelector<HTMLElement>('.spend-final-remove')?.focus({ preventScroll: true });
          },
        }),
      );
    } else if (mode === 'confirm-remove') {
      slot.replaceChildren(
        renderSpendRemoveConfirm({
          ...options,
          onKeep: () => {
            mode = 'edit';
            render();
            slot.querySelector<HTMLInputElement>('.spend-edit-amount')?.focus({
              preventScroll: true,
            });
          },
        }),
      );
    } else {
      slot.replaceChildren(...renderSummary());
    }
  }

  render();
  return slot;
}
