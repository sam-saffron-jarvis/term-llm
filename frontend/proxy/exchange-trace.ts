import type { ProxyExchange, ProxyExchangeStatus } from '../src/api/proxy-client';
import { button, el } from './dom';
import { exchangeGlyph, exchangeIcon } from './exchange-icons';
import {
  DEFAULT_LIFETIME_SECONDS,
  resolvedIssuer,
  type AffectedClientsSummary,
} from './exchange-model';

function traceRow(title: string, detail: string, failed = false): HTMLDivElement {
  const row = el(
    'div',
    exchangeIcon(failed ? 'alert' : 'tick', 17),
    el('div', el('b', title), el('small', detail)),
  );
  row.className = failed ? 'exchange-trace-line exchange-trace-line-failed' : 'exchange-trace-line';
  return row;
}

function issuerSummary(exchange: ProxyExchange, status?: ProxyExchangeStatus): string {
  const issuer = resolvedIssuer(exchange, status);
  return issuer.unresolved && issuer.fromField ? `JSON field ${issuer.fromField}` : issuer.value;
}

export function renderExchangeTestResult(
  exchange: ProxyExchange,
  result: { ok: boolean; error?: string },
  options: { status?: ProxyExchangeStatus; onDismiss?: () => void } = {},
): HTMLDivElement {
  const box = el('div');
  box.className = result.ok
    ? 'exchange-box exchange-trace'
    : 'exchange-box exchange-trace exchange-trace-error';
  box.setAttribute('role', result.ok ? 'status' : 'alert');

  const header = el(
    'div',
    el('strong', result.ok ? 'Exchange test succeeded' : 'Exchange test failed'),
  );
  header.className = 'exchange-flex';
  const dismiss = button('Dismiss', () => {
    box.remove();
    options.onDismiss?.();
  });
  dismiss.className = 'exchange-link-btn';
  header.append(dismiss);

  if (exchange.type === 'oauth2_refresh_token') {
    box.append(
      header,
      result.ok
        ? traceRow('Refresh accepted', 'Test token discarded. API access was not tested.')
        : traceRow('Refresh failed', result.error || 'No token was cached.', true),
    );
    return box;
  }
  const ttl = exchange.assertion_lifetime_seconds ?? DEFAULT_LIFETIME_SECONDS;
  const keyDesc = exchange.signing?.key_field
    ? `${exchange.secret} → ${exchange.signing?.key_field}`
    : `${exchange.secret} · PEM`;

  box.append(header);
  if (result.ok) {
    box.append(
      traceRow('Read signing key', keyDesc),
      traceRow(
        'Signed JWT assertion',
        `RS256 · Valid for ${ttl}s · Issuer: ${issuerSummary(exchange, options.status)}`,
      ),
      traceRow('Token endpoint accepted assertion', `POST ${exchange.token_url}`),
      traceRow(
        'Discarded test token',
        'Test tokens are discarded immediately and never modify the live cache or prove upstream API permissions.',
      ),
    );
  } else {
    box.append(
      traceRow('Signing configuration', `${keyDesc} · RS256 · ${ttl}s`),
      traceRow(
        'Token request failed',
        `${result.error || 'The token endpoint rejected the exchange.'} No token was cached.`,
        true,
      ),
    );
  }
  return box;
}

export function renderLiveExchangeError(
  exchange: ProxyExchange,
  status: ProxyExchangeStatus,
): HTMLDivElement {
  const box = el('div');
  box.className = 'exchange-box exchange-trace exchange-trace-error';
  box.setAttribute('role', 'status');

  const header = el('div', el('strong', 'Last exchange error'));
  header.className = 'exchange-flex';
  const keyDesc = exchange.signing?.key_field
    ? `${exchange.secret} → ${exchange.signing?.key_field}`
    : `${exchange.secret} · PEM`;

  box.append(
    header,
    exchange.type === 'oauth2_refresh_token'
      ? traceRow('Refresh credential', exchange.secret)
      : traceRow('Signing configuration', `${keyDesc} · RS256`),
    traceRow(
      'Token exchange failed',
      `${status.last_error ?? 'Exchange failed.'} No token is cached for client requests.`,
      true,
    ),
  );
  return box;
}

export function confirmAffectedClients(
  host: HTMLElement,
  affected: AffectedClientsSummary,
  trigger: HTMLElement | undefined,
  onConfirm: () => void,
): void {
  const count = affected.uniqueClients.length;
  if (!count) {
    onConfirm();
    return;
  }

  const dialog = el('dialog');
  dialog.className = 'exchange-impact-dialog';
  dialog.setAttribute('aria-label', 'Review access changes');

  let confirmed = false;
  dialog.addEventListener('close', () => {
    dialog.remove();
    if (!confirmed) trigger?.focus();
  });

  const rows = affected.relays.map(({ route, clients }) => {
    const names = clients.map((client) => client.name).join(' · ');
    const src = el(
      'div',
      exchangeGlyph('server'),
      el('div', el('b', route.name), el('small', names)),
    );
    src.className = 'exchange-source';
    const card = el('div', src);
    card.className = 'exchange-box';
    return card;
  });

  const cancel = button('Keep editing', () => dialog.close());
  const proceed = button('Save and pause access', () => {
    confirmed = true;
    dialog.close();
    onConfirm();
  });
  proceed.className = 'primary';

  const foot = el('div', cancel, proceed);
  foot.className = 'exchange-foot';
  const note = el(
    'p',
    'Review these clients under Providers → Access before they can use the new settings.',
  );
  note.className = 'provider-note';

  dialog.append(
    el('h2', 'Save and require reapproval?'),
    el(
      'p',
      `Saving will pause access for ${count} approved ${count === 1 ? 'client' : 'clients'}. Their proxy tokens won’t change.`,
    ),
    ...rows,
    note,
    foot,
  );
  host.append(dialog);
  dialog.showModal();
  cancel.focus();
}
