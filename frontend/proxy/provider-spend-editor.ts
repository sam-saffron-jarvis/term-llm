import {
  ProxyAPIError,
  type ProxyCaller,
  type ProxyClient,
  type ProxySpendLimitPeriod,
  type ProxySpendLimitPreview,
  type ProxyState,
} from '../src/api/proxy-client';
import { actions, button, el, field, input, select, type Child, type UIContext } from './dom';
import { providerName, type ProviderGroup } from './provider-groups';
import {
  affectedClientsPhrase,
  clockBadge,
  styled,
  unpricedCountText,
  formatPairUSD,
  formatResetSchedule,
  formatUSD,
  parseSpendLimitInput,
  periodUnit,
  periodWhen,
} from './provider-spend-format';

export interface SpendLimitEditorState {
  draftPeriod: ProxySpendLimitPeriod;
  draftAmount: string;
  touched: boolean;
  previewCache: Map<ProxySpendLimitPeriod, ProxySpendLimitPreview>;
  previewLoading?: ProxySpendLimitPeriod;
  previewError?: ProxySpendLimitPeriod;
}

export interface SpendLimitEditorDeps {
  group: ProviderGroup;
  state: ProxyState;
  getRevision: () => number;
  api: ProxyClient;
  context: UIContext;
  granted: ProxyCaller[];
  labelFor: (caller: ProxyCaller) => string;
  tokenGuard: (message: string) => boolean;
  mutate: <T>(operation: () => Promise<T>) => Promise<T>;
  focusKey: string;
  editorState: SpendLimitEditorState;
  knownStatusFor: (period: ProxySpendLimitPeriod) => ProxySpendLimitPreview | undefined;
  fetchPreview: (period: ProxySpendLimitPeriod, onUpdate: () => void) => void;
  abortPreview: () => void;
  onClose: () => void;
  onConfirmRemove: () => void;
}

let statusSeq = 0;

export function renderSpendRemoveConfirm(
  deps: Pick<
    SpendLimitEditorDeps,
    'group' | 'getRevision' | 'api' | 'context' | 'tokenGuard' | 'mutate' | 'focusKey'
  > & { onKeep: () => void },
): HTMLElement {
  const { group, getRevision, api, context, tokenGuard, mutate, focusKey, onKeep } = deps;
  const form = styled('div', 'spend-limit-editor');
  form.setAttribute('role', 'group');
  form.setAttribute('aria-label', 'Remove spending limit');
  const periodText = group.spend_limit?.period === 'month' ? 'monthly' : 'daily';

  const confirmRemove = button('Remove limit', () => {
    if (
      tokenGuard(
        'Save or dismiss the open one-time client token before removing the spending limit.',
      )
    ) {
      return;
    }
    void context.run(async () => {
      await mutate(() => api.updateProviderSpendLimit(getRevision(), group.id, null));
      await context.refresh(focusKey);
      const msg = `Spending limit removed for ${providerName(group)}.`;
      context.toast(msg, 'success');
    }, form);
  });
  confirmRemove.className = 'danger spend-final-remove';

  const keep = button('Keep limit', onKeep);
  form.addEventListener('keydown', (event) => {
    if (event.key === 'Escape' && form.getAttribute('aria-busy') !== 'true') {
      event.preventDefault();
      keep.click();
    }
  });

  form.append(
    el('h3', 'Remove spending limit?'),
    el(
      'p',
      `Remove the ${periodText} spending limit for ${providerName(group)}? New requests will no longer be blocked by spending.`,
    ),
    actions(confirmRemove, keep),
  );
  return form;
}

export function renderSpendLimitEditor(deps: SpendLimitEditorDeps): HTMLElement {
  const {
    group,
    state,
    getRevision,
    api,
    context,
    granted,
    labelFor,
    tokenGuard,
    mutate,
    focusKey,
    editorState,
    knownStatusFor,
    fetchPreview,
    abortPreview,
    onClose,
    onConfirmRemove,
  } = deps;
  const limit = group.spend_limit;
  const title = 'Shared spending limit';

  const amount = input(editorState.draftAmount);
  amount.className = 'spend-edit-amount';
  amount.inputMode = 'decimal';
  amount.placeholder = '10.00';
  amount.maxLength = 24;
  amount.autocomplete = 'off';

  const period = select(
    [
      ['day', 'Daily'],
      ['month', 'Monthly'],
    ],
    editorState.draftPeriod,
  );

  const head = styled('div', 'spend-limit-head', el('h3', title));
  if (limit) {
    const remove = button('Remove limit', () => {
      abortPreview();
      onConfirmRemove();
    });
    remove.className = 'spend-remove-limit';
    head.append(remove);
  }

  const save = button('Save limit');
  save.type = 'submit';
  save.className = 'primary';
  const cancel = button('Cancel', onClose);

  const amountField = field('Amount (USD)', amount);
  amountField.classList.add('spend-dollars');
  const fieldsRow = styled(
    'div',
    'spend-limit-fields',
    amountField,
    field('Reset', period),
    actions(save, cancel),
  );

  const status = styled('div', 'spend-editor-status');
  status.id = `spend-limit-status-${++statusSeq}`;
  status.setAttribute('aria-live', 'polite');
  amount.setAttribute('aria-describedby', status.id);

  const form = styled('form', 'spend-limit-editor', head, fieldsRow, status);
  form.noValidate = true;
  form.setAttribute('aria-label', title);

  function updateStatus() {
    const selectedPeriod = period.value as ProxySpendLimitPeriod;
    editorState.draftPeriod = selectedPeriod;
    editorState.draftAmount = amount.value;

    const parsed = parseSpendLimitInput(amount.value);
    const preview = knownStatusFor(selectedPeriod);
    const isLoading = editorState.previewLoading === selectedPeriod;
    const errForPeriod = editorState.previewError === selectedPeriod;

    const showInvalid = Boolean(parsed.error) || (editorState.touched && Boolean(parsed.empty));
    save.disabled = parsed.micros === undefined;
    amount.setAttribute('aria-invalid', String(showInvalid));
    status.setAttribute('aria-busy', String(isLoading));

    let warn = false;
    const children: Child[] = [];
    let showSchedule = !showInvalid;

    if (showInvalid) {
      children.push(el('span', parsed.error || 'Enter a positive USD amount.'));
    } else if (isLoading) {
      children.push(el('span', `Checking earlier spending for ${periodWhen(selectedPeriod)}…`));
    } else if (errForPeriod) {
      warn = true;
      const retry = button('Retry', () => fetchPreview(selectedPeriod, updateStatus));
      retry.className = 'spend-preview-retry';
      children.push(
        el(
          'span',
          `Couldn’t load earlier spending for ${periodWhen(selectedPeriod)}.${parsed.micros !== undefined ? ' You can still save the limit.' : ''}`,
        ),
        retry,
      );
      showSchedule = false;
    } else if (preview?.unavailable) {
      warn = true;
      children.push(
        el(
          'span',
          limit
            ? 'Spending totals couldn’t be verified. Save again to retry.'
            : 'Earlier spending totals couldn’t be verified. Saving will pause new requests until totals are available.',
        ),
      );
    } else if (preview && (preview.unpriced ?? 0) > 0) {
      warn = true;
      children.push(
        el(
          'span',
          `${unpricedCountText(preview.unpriced!)} ${limit ? 'Raising the limit won’t clear the pause.' : 'Saving will pause new requests until reset or removal.'}`,
        ),
      );
    } else if (preview) {
      const spent = preview.spent_micros;
      if (parsed.micros === undefined) {
        children.push(
          el(
            'span',
            `${formatUSD(spent)} already spent ${periodWhen(selectedPeriod)}. Enter a USD limit to save.`,
          ),
        );
      } else {
        const pair = formatPairUSD(spent, parsed.micros);
        const clientsPhrase = affectedClientsPhrase(granted, labelFor);
        if (spent >= parsed.micros) {
          warn = true;
          children.push(
            el(
              'span',
              `${pair.spent} already spent ${periodWhen(selectedPeriod)}. ${
                granted.length === 0
                  ? 'Saving will block new requests now.'
                  : `Saving will block ${clientsPhrase.lower} now.`
              }`,
            ),
          );
        } else {
          const left = formatUSD(parsed.micros - spent);
          const shareCopy =
            granted.length === 0
              ? `${left} remaining for ${providerName(group)}.`
              : granted.length === 1
                ? `${clientsPhrase.subject} has ${left} remaining.`
                : `${clientsPhrase.subject} share the remaining ${left}.`;
          children.push(
            el('span', `${pair.spent} already spent ${periodWhen(selectedPeriod)}. ${shareCopy}`),
          );
        }
      }
    } else {
      children.push(el('span', 'Enter a positive USD amount.'));
    }

    status.classList.toggle('warn', warn);
    status.classList.toggle('invalid', showInvalid);
    status.replaceChildren(...children);

    if (showSchedule) {
      const tz = preview?.timezone || limit?.timezone || state.money?.timezone || 'UTC';
      const schedule = formatResetSchedule(selectedPeriod, preview?.resets_at, tz);
      status.append(clockBadge(schedule.editorText, schedule.tooltip));
    }
  }

  amount.addEventListener('input', () => {
    editorState.touched = true;
    updateStatus();
  });

  period.addEventListener('change', () => {
    const nextPeriod = period.value as ProxySpendLimitPeriod;
    editorState.draftPeriod = nextPeriod;
    if (!knownStatusFor(nextPeriod)) {
      fetchPreview(nextPeriod, updateStatus);
    } else {
      abortPreview();
      editorState.previewError = undefined;
      updateStatus();
    }
  });

  form.addEventListener('keydown', (event) => {
    if (event.key === 'Escape' && form.getAttribute('aria-busy') !== 'true') {
      event.preventDefault();
      onClose();
    }
  });

  form.addEventListener('submit', (event) => {
    event.preventDefault();
    editorState.touched = true;
    const parsed = parseSpendLimitInput(amount.value);
    if (parsed.micros === undefined) {
      updateStatus();
      amount.focus();
      return;
    }
    if (
      tokenGuard('Save or dismiss the open one-time client token before saving the spending limit.')
    ) {
      return;
    }
    const nextPeriod = period.value as ProxySpendLimitPeriod;
    const nextMicros = parsed.micros;
    abortPreview();
    void context.run(async () => {
      await mutate(() =>
        api.updateProviderSpendLimit(getRevision(), group.id, {
          period: nextPeriod,
          limit_micros: nextMicros,
        }),
      );
      await context.refresh(focusKey);
      const amountLabel = formatUSD(nextMicros, nextMicros % 10_000 !== 0);
      const msg = `${amountLabel} per ${periodUnit(nextPeriod)} saved for ${providerName(group)}.`;
      context.toast(msg, 'success');
    }, form);
  });

  if (!knownStatusFor(editorState.draftPeriod)) fetchPreview(editorState.draftPeriod, updateStatus);
  else updateStatus();

  return form;
}

export function isAuthFailure(error: unknown): error is ProxyAPIError {
  return error instanceof ProxyAPIError && error.status === 401;
}
