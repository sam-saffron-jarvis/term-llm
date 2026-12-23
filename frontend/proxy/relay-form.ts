import type {
  ProxyClient,
  ProxyHeaderRule,
  ProxyProviderCreate,
  ProxyRoute,
  ProxyState,
} from '../src/api/proxy-client';
import {
  actions,
  button,
  check,
  clearPassword,
  el,
  field,
  input,
  select,
  type UIContext,
} from './dom';
import { bindDraftTestEvents, draftTestSection } from './draft-test';
import { exchangeCreator } from './exchange-form';
import { requireProviderName, slugPattern } from './provider-name';
import {
  credentialHeaders,
  headerToken,
  RelayFieldError,
  relaySubmit,
  validHeaderName,
  validHeaderValue,
} from './relay-fields';
import { isStructuredSecret } from './security';

const lines = (text: string) =>
  text
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);

// Inspect the supplied path before URL normalizes dot segments and backslashes.
function safeUpstreamPath(path: string): boolean {
  for (let depth = 0; depth < 4; depth++) {
    if (
      !validHeaderValue(path, 8192) ||
      /[\t\\]/.test(path) ||
      path.split('/').some((part) => part === '.' || part === '..')
    )
      return false;
    if (depth === 0 && /%(?![\da-f]{2})/i.test(path)) return false;
    const decoded = path.replace(/%([\da-f]{2})/gi, (_, byte: string) =>
      String.fromCharCode(parseInt(byte, 16)),
    );
    if (decoded === path) return true;
    path = decoded;
  }
  return false;
}

function validRelayUpstream(value: string): boolean {
  const parts = /^https:\/\/([^/?#]+)([^?#]*)$/.exec(value);
  if (!parts || /[@\\\s]/.test(parts[1]) || !safeUpstreamPath(parts[2])) return false;
  try {
    const url = new URL(value);
    return !!url.hostname && url.port !== '0';
  } catch {
    return false;
  }
}

function httpsOrigin(value: string): string | undefined {
  const trimmed = value.trim();
  if (!validRelayUpstream(trimmed)) return undefined;
  try {
    return new URL(trimmed).origin;
  } catch {
    return undefined;
  }
}

function relayAllow(value: string): string[] {
  const entries = lines(value);
  if (!entries.length) throw new RelayFieldError('Enter at least one allow entry.');
  if (entries.length > 128) throw new RelayFieldError('Enter at most 128 allow entries.');
  const seen = new Set<string>();
  for (const entry of entries) {
    const [method, pattern, ...extra] = entry.split(' ');
    const path = pattern?.startsWith('=') ? pattern.slice(1) : pattern?.replace(/\/\*$/, '/');
    if (method === 'TRACE' || method === 'CONNECT')
      throw new RelayFieldError(`${method} is not allowed on relays.`);
    if (
      !headerToken.test(method) ||
      method !== method.toUpperCase() ||
      method.includes('*') ||
      extra.length ||
      !path?.startsWith('/') ||
      /[%?#* ]/.test(path) ||
      path.includes('//') ||
      !safeUpstreamPath(path) ||
      seen.has(entry)
    ) {
      throw new RelayFieldError(
        'Enter unique allow entries: METHOD /prefix, METHOD =/exact, or METHOD /prefix/*. Use an uppercase method and an unescaped path.',
      );
    }
    seen.add(entry);
  }
  return entries;
}

function group(title: string, ...children: (Node | string)[]): HTMLFieldSetElement {
  const section = el('fieldset', el('legend', title), ...children);
  return section;
}

function grid(...children: Node[]): HTMLElement {
  const box = el('div', ...children);
  box.className = 'route-form-grid';
  return box;
}

function tokenFields(route?: ProxyRoute) {
  const header = input(route?.caller_auth.header || 'Authorization');
  const prefix = input(route?.caller_auth.prefix ?? 'Bearer ');
  const choices: [string, string][] = [
    ['Authorization', 'Authorization (Bearer)'],
    ['Api-Key', 'Api-Key'],
    ['X-Api-Key', 'X-Api-Key'],
    ['custom', 'Custom'],
  ];
  const defaultPrefix = (name: string) => (name === 'Authorization' ? 'Bearer ' : '');
  const known = choices
    .slice(0, -1)
    .find(
      ([name]) =>
        header.value.toLowerCase() === name.toLowerCase() && prefix.value === defaultPrefix(name),
    );
  const choice = select(choices, known?.[0] ?? 'custom');
  const custom = grid(
    field('Custom client token header', header),
    field(
      'Client token prefix',
      prefix,
      'Include any trailing space. Leave blank for a bare token.',
    ),
  );
  custom.hidden = choice.value !== 'custom';
  choice.addEventListener('change', () => {
    custom.hidden = choice.value !== 'custom';
    if (custom.hidden) {
      header.value = choice.value;
      prefix.value = defaultPrefix(choice.value);
    } else header.focus();
  });
  return { header, prefix, choice: field('Client token header', choice), custom };
}

function fixedHeaders(saved: [string, ProxyHeaderRule][], onChange: () => void) {
  const rows = el('div');
  const controls: { header: HTMLInputElement; value: HTMLInputElement }[] = [];
  function add(name = '', value = '', focus = false) {
    const row = { header: input(name), value: input(value) };
    controls.push(row);
    const remove = button('Remove', () => {
      controls.splice(controls.indexOf(row), 1);
      node.remove();
      onChange();
      addButton.focus();
    });
    const node = grid(
      field('Fixed header name', row.header),
      field('Fixed header value', row.value),
      actions(remove),
    );
    rows.append(node);
    if (focus) {
      onChange();
      row.header.focus();
    }
  }
  const addButton = button('Add fixed header', () => add('', '', true));
  for (const [name, rule] of saved) add(name, rule.value);
  return {
    controls,
    fields: group(
      'Fixed headers',
      el('p', 'The proxy sets these literal values for all clients. Do not enter keys here.'),
      rows,
      addButton,
    ),
  };
}

function upstreamKey(
  state: ProxyState,
  saved: [string, ProxyHeaderRule] | undefined,
  token: ReturnType<typeof tokenFields>,
  editing: boolean,
  upstreamInput: HTMLInputElement,
  context: UIContext,
  api: ProxyClient,
) {
  const initialExchange = saved?.[1].exchange ?? '';
  const [name, rule] = saved ?? ['Authorization', { prefix: 'Bearer ' }];
  let selectedExchange = initialExchange;
  const header = input(name);
  const prefix = input(rule.prefix ?? '');
  const custom =
    saved &&
    !initialExchange &&
    (name.toLowerCase() !== token.header.value.toLowerCase() ||
      prefix.value !== token.prefix.value);
  const format = select(
    [
      ['relay', 'Same as client'],
      ['custom', 'Custom'],
    ],
    custom ? 'custom' : 'relay',
  );
  const formatField = field('Upstream key format', format);
  const password = input('', 'password');
  const source = select(
    [
      ...(editing ? [] : [['new', 'Enter a new API key'] as [string, string]]),
      ['existing', 'Use a stored secret'],
      ['exchange', 'Use a credential exchange'],
      ['none', 'No upstream key'],
    ],
    editing ? (initialExchange ? 'exchange' : saved ? 'existing' : 'none') : 'new',
  );
  const plainSecrets = state.secrets.filter((s) => !isStructuredSecret(s));
  const choices = plainSecrets.map(({ name: secretName }): [string, string] => [
    secretName,
    secretName,
  ]);
  if (rule.secret && !choices.some(([secretName]) => secretName === rule.secret))
    choices.push([rule.secret, `${rule.secret} (unavailable)`]);
  const secret = select([['', 'Choose a secret'], ...choices], rule.secret ?? '');
  const secretField = field(
    'Stored secret',
    secret,
    editing
      ? 'Plain text keys only. Add or rotate write-only keys on Credentials → Secrets.'
      : 'Plain text keys only. Signing keys are used through credential exchanges.',
  );
  const exchange = select([['', 'Choose an exchange']]);
  const exchangeField = field(
    'Credential exchange',
    exchange,
    'Mints short-lived Bearer tokens for relays matching the exchange’s allowed origin.',
  );
  const exchangeFeedback = el('div');
  const exchangeNote = el('p', 'Credential exchanges always send Authorization: Bearer.');
  exchangeNote.className = 'secret-format-note';
  const passwordField = field('Upstream key value', password, 'Stored as a write-only secret.');
  const headerFields = grid(
    field('Upstream key header', header),
    field('Upstream key prefix', prefix),
  );

  function createExchange() {
    const origin = httpsOrigin(upstreamInput.value);
    const form = exchange.form;
    if (!origin || !form) return;
    const dialog = el('dialog');
    dialog.className = 'relay-exchange-dialog';
    dialog.setAttribute('aria-label', 'New credential exchange');
    dialog.addEventListener('close', () => dialog.remove());
    dialog.addEventListener('cancel', (event) => {
      if (dialog.querySelector('[aria-busy="true"]')) event.preventDefault();
    });
    const saved = async (name: string) => {
      const next = await context.refresh(undefined, true);
      if (!dialog.isConnected) return;
      dialog.close();
      // Only adopt our own write, never rebase this form over a concurrent edit.
      if (!next?.exchanges?.[name] || next.revision !== state.revision + 1) {
        throw new Error(
          'Exchange saved, but configuration changed. Refresh before saving the relay.',
        );
      }
      state.revision = next.revision;
      state.exchanges = next.exchanges;
      state.exchange_status = next.exchange_status;
      selectedExchange = name;
      syncExchange();
      exchange.dispatchEvent(new Event('change', { bubbles: true }));
      exchange.focus();
      context.announce(`Created exchange ${name}. Save the relay to use it.`);
    };
    dialog.append(exchangeCreator(state, api, context, saved, () => dialog.close(), origin));
    // The creator has its own submit handler; keep the two forms siblings.
    form.after(dialog);
    dialog.showModal();
  }

  function syncExchange() {
    const allExchanges = Object.entries(state.exchanges ?? {}).sort(([a], [b]) =>
      a.localeCompare(b),
    );
    const relayOrigin = httpsOrigin(upstreamInput.value);
    const matching = relayOrigin
      ? allExchanges.filter(([, cfg]) => httpsOrigin(cfg.allowed_origin) === relayOrigin)
      : allExchanges;
    const options: [string, string][] = [
      [
        '',
        relayOrigin && !matching.length ? 'No exchanges match this origin' : 'Choose an exchange',
      ],
      ...matching.map(([exName, cfg]): [string, string] => [
        exName,
        relayOrigin ? exName : `${exName} (${cfg.allowed_origin})`,
      ]),
    ];
    if (selectedExchange && !matching.some(([exName]) => exName === selectedExchange)) {
      const existingCfg = state.exchanges?.[selectedExchange];
      options.push([
        selectedExchange,
        existingCfg
          ? `${selectedExchange} (origin mismatch: ${existingCfg.allowed_origin})`
          : `${selectedExchange} (unavailable)`,
      ]);
    }
    exchange.replaceChildren(...select(options, selectedExchange).options);
    exchange.value = selectedExchange;
    exchangeFeedback.replaceChildren();
    if (source.value !== 'exchange') return;

    const openExchanges = button('Open Exchanges', () => context.navigate('Exchanges'));
    if (relayOrigin && state.mode !== 'file' && state.secrets.some(isStructuredSecret)) {
      exchangeFeedback.append(actions(button('New exchange', createExchange)));
    }
    if (selectedExchange) {
      const cfg = state.exchanges?.[selectedExchange];
      if (!cfg) {
        const msg = el(
          'p',
          `Credential exchange ${selectedExchange} is not configured. Choose another exchange or change the upstream key source.`,
        );
        msg.className = 'relay-exchange-error';
        exchangeFeedback.append(msg, actions(openExchanges));
        return;
      }
      const exOrigin = httpsOrigin(cfg.allowed_origin);
      if (relayOrigin && exOrigin && relayOrigin !== exOrigin) {
        const msg = el(
          'p',
          `Origin mismatch: exchange ${selectedExchange} allows ${cfg.allowed_origin}, not ${relayOrigin}.`,
        );
        msg.className = 'relay-exchange-error';
        exchangeFeedback.append(msg, actions(openExchanges));
        return;
      }
      const status = state.exchange_status?.[selectedExchange];
      const issuerLabel = cfg.type === 'oauth2_refresh_token' ? 'OAuth client ID' : 'Issuer';
      const issuer =
        status?.issuer ||
        cfg.claims?.iss ||
        (cfg.claims?.iss_field ? `field ${cfg.claims?.iss_field}` : '');
      const summary = el(
        'div',
        el(
          'p',
          'Header sent upstream: ',
          el('code', `Authorization: Bearer <exchange: ${selectedExchange}>`),
        ),
        el(
          'p',
          `Allowed origin: ${cfg.allowed_origin}${issuer ? ` · ${issuerLabel}: ${issuer}` : ''}`,
        ),
      );
      summary.className = 'relay-exchange-summary';
      if (status?.last_error) {
        const err = el('p', `Last exchange error: ${status.last_error}`);
        err.className = 'relay-exchange-error';
        summary.append(err);
      }
      summary.append(actions(openExchanges));
      exchangeFeedback.append(summary);
      return;
    }
    if (!allExchanges.length) {
      const msg = el(
        'p',
        'No credential exchanges are configured yet. Create one under Credentials → Exchanges.',
      );
      msg.className = 'secret-format-note';
      exchangeFeedback.append(msg, actions(openExchanges));
    } else if (relayOrigin && !matching.length) {
      const msg = el(
        'p',
        `No credential exchanges match ${relayOrigin}. Create an exchange for this origin under Credentials → Exchanges.`,
      );
      msg.className = 'relay-exchange-error';
      exchangeFeedback.append(msg, actions(openExchanges));
    } else if (!relayOrigin) {
      const msg = el(
        'p',
        'Enter an HTTPS upstream base URL to filter exchanges by allowed origin.',
      );
      msg.className = 'secret-format-note';
      exchangeFeedback.append(msg);
    }
  }

  function sync() {
    const useExchange = source.value === 'exchange';
    formatField.hidden = useExchange || source.value === 'none';
    headerFields.hidden = formatField.hidden || format.value !== 'custom';
    exchangeNote.hidden = !useExchange;
    secretField.hidden = source.value !== 'existing';
    exchangeField.hidden = !useExchange;
    exchangeFeedback.hidden = !useExchange;
    passwordField.hidden = source.value !== 'new';
    if (passwordField.hidden) clearPassword(password);
    syncExchange();
  }
  exchange.addEventListener('change', () => {
    selectedExchange = exchange.value;
    syncExchange();
  });
  upstreamInput.addEventListener('input', syncExchange);
  upstreamInput.addEventListener('change', syncExchange);
  format.addEventListener('change', () => {
    if (format.value === 'custom') {
      header.value = token.header.value;
      prefix.value = token.prefix.value;
    }
    sync();
  });
  source.addEventListener('change', sync);
  sync();
  return {
    source,
    get credentials() {
      return format.value === 'custom' ? { header, prefix } : token;
    },
    password,
    secret,
    exchange,
    fields: group(
      'Authentication',
      grid(token.choice, formatField, field('Upstream key source', source)),
      token.custom,
      headerFields,
      exchangeNote,
      secretField,
      exchangeField,
      exchangeFeedback,
      passwordField,
    ),
  };
}

export function relayForm(
  state: ProxyState,
  api: ProxyClient,
  context: UIContext,
  close: () => void,
  route?: ProxyRoute,
): HTMLFormElement {
  const name = input(route?.provider);
  name.readOnly = !!route;
  name.maxLength = 64;
  name.pattern = slugPattern;
  const label = input();
  const upstream = input(route?.upstream);
  upstream.placeholder = 'https://forum.example.com';
  const mount = input(route?.local_prefix);
  mount.placeholder = '/forum/';
  const [enabledLabel, enabled] = check('Relay enabled', route?.enabled ?? true);
  const token = tokenFields(route);
  const headers = Object.entries(route?.set_headers ?? {});
  const exchangeHeader = headers.find(([, rule]) => !!rule.exchange);
  const secretHeaders = headers.filter(([, rule]) => rule.secret !== undefined);
  const primary = exchangeHeader ?? secretHeaders[0];
  const preserved = exchangeHeader ? secretHeaders : secretHeaders.slice(1);
  const key = upstreamKey(state, primary, token, !!route, upstream, context, api);
  if (preserved.length)
    key.fields.append(
      el(
        'p',
        `Additional secret-backed headers from configuration are kept: ${preserved.map(([name]) => name).join(', ')}.`,
      ),
    );
  const fixed = fixedHeaders(
    headers.filter(([, rule]) => rule.value !== undefined),
    () => draftTest?.invalidate(),
  );
  const slots = el('textarea');
  slots.rows = 3;
  slots.value = route?.client_values?.join('\n') ?? '';
  slots.placeholder = 'Api-Username';
  const allow = el('textarea');
  allow.rows = 4;
  allow.value = route?.allow?.join('\n') ?? '';
  allow.placeholder = 'GET /t/*\nPOST =/posts.json';
  const limit = input(route?.rate_limit_per_minute?.toString(), 'number');
  limit.min = '1';
  limit.max = '100000';
  const form = el(
    'form',
    grid(
      field('Relay name', name, route ? 'To change this, rename the provider under Settings.' : ''),
      ...(route ? [] : [field('Label (optional)', label)]),
    ),
    grid(
      field(
        'Upstream base URL',
        upstream,
        'One HTTPS host, optionally with a base path. No user info, query or fragment.',
      ),
      field('Local prefix', mount, 'Clients use this path on the proxy. Must end with /.'),
    ),
    ...(route ? [enabledLabel] : []),
    key.fields,
    fixed.fields,
    group(
      'Per-client headers',
      field(
        'Per-client header names',
        slots,
        'One per line, up to 8. Set each value when approving a client. The proxy discards client-supplied values for managed headers.',
      ),
    ),
    group(
      'Request policy',
      field(
        'Allow entries',
        allow,
        'One per line: METHOD /prefix, METHOD =/exact, or METHOD /prefix/*. TRACE and CONNECT are not allowed. Unmatched requests are blocked.',
      ),
      field(
        'Rate limit per client per minute',
        limit,
        'Optional, 1–100000 requests. Leave blank for no proxy limit.',
      ),
      el(
        'p',
        'Path rules cannot see request bodies (for example, GraphQL or RPC actions). Endpoints that mint credentials can let clients keep access after you revoke their proxy token.',
      ),
    ),
  );
  if (route)
    form.append(
      el(
        'p',
        'Approved clients keep access when you save. If you add a per-client header, each client is blocked until you set its value under Access.',
      ),
    );
  if (!route)
    name.addEventListener('input', () => {
      mount.placeholder = `/${name.value.trim() || 'forum'}/`;
    });
  function requireHeader(header: string) {
    if (!validHeaderName(header))
      throw new RelayFieldError('Enter a valid, non-reserved HTTP header name.');
  }
  type BuiltRelay =
    | { mode: 'edit'; id: string; route: ProxyRoute }
    | { mode: 'create'; id: string; create: Extract<ProxyProviderCreate, { family: 'relay' }> };
  function buildRelay(): BuiltRelay {
    const id = name.value.trim();
    if (!route) {
      try {
        requireProviderName(id, state);
      } catch (error) {
        if (!(error instanceof Error)) throw error;
        throw new RelayFieldError(error.message);
      }
    }
    if (!validRelayUpstream(upstream.value.trim()))
      throw new RelayFieldError(
        'Enter an HTTPS upstream URL with a safe base path and no user info, query or fragment.',
      );
    const local = mount.value.trim() || (!route ? `/${id}/` : '');
    if (
      local === '/' ||
      !local.startsWith('/') ||
      !local.endsWith('/') ||
      /[%?#\\\s]/.test(local) ||
      local.includes('//') ||
      !safeUpstreamPath(local)
    )
      throw new RelayFieldError('Enter a non-root local prefix ending in /, such as /forum/.');
    const callerAuth = { header: token.header.value.trim(), prefix: token.prefix.value };
    requireHeader(callerAuth.header);
    if (!validHeaderValue(callerAuth.prefix, Infinity))
      throw new RelayFieldError('Enter a valid client token prefix.');
    const allowed = relayAllow(allow.value);
    const slotNames = lines(slots.value);
    const rate = limit.value ? Number(limit.value) : undefined;
    if (
      limit.validity.badInput ||
      (rate !== undefined && (!Number.isInteger(rate) || rate < 1 || rate > 100000))
    )
      throw new RelayFieldError('Enter a whole-number rate limit between 1 and 100000.');
    let value: string | undefined;
    let secret: string | undefined;
    const substitutions = new Map<string, ProxyHeaderRule>(preserved);
    const managed = new Set(preserved.map(([header]) => header.toLowerCase()));
    function setHeader(header: string, rule: ProxyHeaderRule) {
      requireHeader(header);
      const lower = header.toLowerCase();
      if (managed.has(lower)) throw new RelayFieldError(`Header ${header} is already configured.`);
      managed.add(lower);
      substitutions.set(header, rule);
    }
    if (key.source.value === 'exchange') {
      const exchangeName = key.exchange.value;
      if (!exchangeName) throw new RelayFieldError('Choose a credential exchange.');
      const exchangeCfg = state.exchanges?.[exchangeName];
      if (!exchangeCfg) {
        throw new RelayFieldError(`Credential exchange ${exchangeName} is not configured.`);
      }
      const relayOrigin = httpsOrigin(upstream.value.trim());
      const exchangeOrigin = httpsOrigin(exchangeCfg.allowed_origin);
      if (!relayOrigin || !exchangeOrigin || relayOrigin !== exchangeOrigin) {
        throw new RelayFieldError(
          `Origin mismatch: exchange ${exchangeName} allows ${exchangeCfg.allowed_origin}, which does not match ${relayOrigin ?? upstream.value.trim()}.`,
        );
      }
      setHeader('Authorization', { exchange: exchangeName, prefix: 'Bearer ' });
    } else if (key.source.value !== 'none') {
      const { header, prefix } = key.credentials;
      if (key.source.value === 'new') {
        value = key.password.value;
        if (!value.trim() || !validHeaderValue(value + prefix.value, 16384) || /\$[({]/.test(value))
          throw new RelayFieldError(
            'Enter a nonempty single-line API key without shell expansions (maximum 16 KiB with prefix).',
          );
      } else {
        secret = key.secret.value;
        if (!secret) throw new RelayFieldError('Choose a stored secret.');
      }
      if (!validHeaderValue(prefix.value, 16384))
        throw new RelayFieldError('Enter a valid upstream key prefix.');
      setHeader(header.value.trim(), {
        secret: secret ?? id,
        ...(prefix.value ? { prefix: prefix.value } : {}),
      });
    }
    for (const { header, value } of fixed.controls) {
      const name = header.value.trim();
      // Preserve existing literal configuration but do not encourage putting new keys in it.
      if (
        (credentialHeaders.has(name.toLowerCase()) ||
          name.toLowerCase() === callerAuth.header.toLowerCase()) &&
        route?.set_headers[name]?.value !== value.value
      )
        throw new RelayFieldError(
          `Use a stored secret instead of a new literal value for ${name}.`,
        );
      if (!validHeaderValue(value.value, 16384))
        throw new RelayFieldError(`Enter a valid literal value for ${name} (maximum 16 KiB).`);
      setHeader(name, { value: value.value });
    }
    if (slotNames.length > 8)
      throw new RelayFieldError('Enter no more than 8 per-client header names.');
    const reserved = new Set([...managed, ...credentialHeaders, callerAuth.header.toLowerCase()]);
    for (const slot of slotNames) {
      requireHeader(slot);
      const lower = slot.toLowerCase();
      if (reserved.has(lower))
        throw new RelayFieldError(`Per-client header ${slot} is a duplicate or already managed.`);
      reserved.add(lower);
    }
    const connection = {
      upstream: upstream.value.trim(),
      local_prefix: local,
      enabled: enabled.checked,
      caller_auth: callerAuth,
      set_headers: Object.fromEntries(substitutions),
      allow: allowed,
      client_values: slotNames.length ? slotNames : undefined,
      rate_limit_per_minute: rate,
    };
    if (route) {
      return { mode: 'edit', id, route: { ...route, ...connection } };
    }
    return {
      mode: 'create',
      id,
      create: {
        name: id,
        label: label.value.trim() || id,
        family: 'relay',
        route: connection,
        ...(value !== undefined ? { value } : {}),
        ...(secret ? { secret } : {}),
      },
    };
  }
  const draftTest = draftTestSection({
    profile: 'relay',
    api,
    context,
    getRevision: () => state.revision,
    buildDraft: () => {
      const built = buildRelay();
      return built.mode === 'edit'
        ? { route: built.route, replace: route!.name }
        : { create: built.create };
    },
    getAllow: () => lines(allow.value),
    getClientValueSlots: () => lines(slots.value),
  });
  bindDraftTestEvents(form, draftTest, (target) => target === label);
  if (draftTest) form.append(draftTest.view);
  const save = relaySubmit(
    form,
    context,
    async () => {
      draftTest?.invalidate();
      const built = buildRelay();
      if (built.mode === 'edit') {
        await api.config(
          state,
          state.routes.map((candidate) =>
            candidate.name === route!.name ? built.route : candidate,
          ),
        );
      } else {
        await api.createProvider(state.revision, built.create);
        clearPassword(key.password);
      }
      await context.refresh(`route:${route?.name ?? built.id}`);
      context.announce(
        `${route ? 'Saved' : 'Created'} relay ${built.id}. No upstream request was made.`,
      );
    },
    route ? 'Save relay' : 'Create relay',
  );
  // Curated validation/errors appear together below the fields rather than in browser bubbles.
  form.noValidate = true;
  form.append(
    actions(
      save,
      button('Cancel', () => {
        clearPassword(key.password);
        close();
      }),
    ),
  );
  return form;
}
