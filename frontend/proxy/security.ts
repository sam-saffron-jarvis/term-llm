import { nativeConnectionDetails, routeNativeProvider, routeAllowsClientApproval } from './native';
import { termLLMConfigSection, tokenCopyRow } from './client-config-snippet';
import {
  clientLabel,
  clientListHeader,
  clientRow,
  duplicateSuffixes,
  providerChips,
  revokedClients,
  setRowExpanded,
  sortCallers,
  type ProviderApprovalState,
} from './client-list';
import type {
  ProxyCaller,
  ProxyClient,
  ProxyRoute,
  ProxySecret,
  ProxyState,
} from '../src/api/proxy-client';
import { selectCopyField } from './clipboard';
import {
  mcpStatusSummary,
  providerApproval,
  providerGroups,
  providerName,
} from './provider-groups';
import { slugPattern } from './provider-name';
import { relayHandoff, relayRoute } from './relay-client';
import { relaySubmit } from './relay-fields';
import { authLabel, joinLocalPrefix, routeRules } from './route-rules';
import {
  actions,
  badge,
  button,
  card,
  clearPassword,
  confirmAction,
  dateTime,
  disclosure,
  el,
  field,
  input,
  keyedCard,
  maskedTextarea,
  select,
  shellQuote,
  submit,
  type UIContext,
} from './dom';

export type SecretFormat = NonNullable<ProxySecret['format']>;

const MAX_STRUCTURED_SECRET_BYTES = 16 * 1024;
const secretFormatLabels: Record<SecretFormat, string> = {
  text: 'Plain text (API key / token)',
  json: 'JSON (service account or OAuth refresh token)',
  pem: 'PEM signing key (RSA private key)',
};
const secretFormatBadges: Record<SecretFormat, string> = {
  text: 'Plain text',
  json: 'JSON credential',
  pem: 'PEM signing key',
};

export function secretFormat(secret: Pick<ProxySecret, 'format'>): SecretFormat {
  return secret.format === 'json' || secret.format === 'pem' ? secret.format : 'text';
}

export { isStructuredSecret } from './exchange-model';

export interface SecretFormOptions {
  existing?: Pick<ProxySecret, 'name' | 'format' | 'routes' | 'exchanges'>;
  name?: string;
  /** Formats allowed for a new secret. Defaults to ['text'] for legacy callers. */
  formats?: readonly SecretFormat[];
  /** Initial format when creating a new secret. */
  defaultFormat?: SecretFormat;
  stored?: (name: string, format: SecretFormat) => Promise<void>;
  cancel: () => void;
}

function formatFileBytes(bytes: number): string {
  return bytes < 1024 ? `${bytes} B` : `${(bytes / 1024).toFixed(1)} KiB`;
}

// Errors deliberately omit pasted/file content and JSON parser exception messages.
function validateStructuredCredential(format: 'json' | 'pem', raw: string): void {
  if (!raw.trim()) throw new Error('Provide a credential before storing.');
  if (raw.includes('\0') || new TextEncoder().encode(raw).length > MAX_STRUCTURED_SECRET_BYTES) {
    throw new Error('Credentials must be 16 KiB or smaller and cannot contain NUL bytes.');
  }
  if (format === 'json') {
    let parsed: unknown;
    try {
      parsed = JSON.parse(raw);
    } catch {
      throw new Error(
        'Expected a valid JSON object containing an RSA signing key or OAuth refresh credential.',
      );
    }
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      throw new Error(
        'Expected a valid JSON object containing an RSA signing key or OAuth refresh credential.',
      );
    }
    const hasKey = Object.values(parsed as Record<string, unknown>).some(
      (entry) => typeof entry === 'string' && entry.includes('-----BEGIN'),
    );
    if (
      'refresh_token' in parsed &&
      'client_id' in parsed &&
      !hasKey &&
      typeof parsed.refresh_token === 'string' &&
      parsed.refresh_token &&
      typeof parsed.client_id === 'string' &&
      parsed.client_id
    ) {
      if (Object.hasOwn(parsed, 'token_url') !== Object.hasOwn(parsed, 'allowed_origin')) {
        throw new Error(
          'Include both token_url and allowed_origin, or omit both for Google Colab.',
        );
      }
      return;
    }
    if (!hasKey) {
      throw new Error(
        'Expected a JSON object containing an unencrypted RSA private key field or both client_id and refresh_token.',
      );
    }
    return;
  }
  const trimmed = raw.trim();
  if (trimmed.includes('ENCRYPTED') || trimmed.includes('Proc-Type:')) {
    throw new Error(
      'Passphrase-encrypted PEM keys are not supported. Provide an unencrypted RSA private key.',
    );
  }
  if (
    !trimmed.startsWith('-----BEGIN ') ||
    !trimmed.includes('-----END ') ||
    !trimmed.includes('PRIVATE KEY-----')
  ) {
    throw new Error('Expected an unencrypted RSA private key in PEM format.');
  }
}

function rotationWarningText(
  existing: Pick<ProxySecret, 'name' | 'format' | 'routes' | 'exchanges'>,
  format: SecretFormat,
): string {
  const exchanges = existing.exchanges ?? [];
  if (exchanges.length) {
    const noun = exchanges.length === 1 ? 'exchange' : 'exchanges';
    const jsonNote =
      format === 'json'
        ? ' Changing public identity fields or OAuth credentials requires fresh client approval on linked relays, and removing referenced fields will be rejected.'
        : '';
    return `Used by ${noun} ${exchanges.join(', ')}. Replacing this secret invalidates cached access tokens immediately; dispatched requests may continue using previous tokens.${jsonNote}`;
  }
  const routes = existing.routes ?? [];
  if (routes.length) {
    return `Used by ${routes.join(', ')}. Same-name rotation keeps client grants; dispatched requests may still use the old value.`;
  }
  return '';
}

function rotationConfirmMessage(
  existing: Pick<ProxySecret, 'name' | 'format' | 'routes' | 'exchanges'>,
  format: SecretFormat,
): string {
  const exchanges = existing.exchanges ?? [];
  if (exchanges.length) {
    const jsonNote =
      format === 'json'
        ? '; identity or OAuth refresh credential changes require client re-approval'
        : '';
    return `Replace secret ${existing.name}? Its old value cannot be recovered. Cached tokens for ${exchanges.join(', ')} will be invalidated${jsonNote}. Dispatched requests may still use previously issued tokens.`;
  }
  return `Replace secret ${existing.name}? Its old value cannot be recovered. Same-name rotation keeps client grants. Dispatched requests may still use the old value.`;
}

export function secretForm(
  state: ProxyState,
  api: ProxyClient,
  context: UIContext,
  options: SecretFormOptions,
): HTMLFormElement {
  const existing = options.existing;
  const existingFormat: SecretFormat | undefined = existing ? secretFormat(existing) : undefined;
  const allowedFormats: readonly SecretFormat[] = existing
    ? [existingFormat!]
    : options.formats?.length
      ? options.formats
      : ['text'];
  const initialFormat: SecretFormat =
    existingFormat ??
    (options.defaultFormat && allowedFormats.includes(options.defaultFormat)
      ? options.defaultFormat
      : allowedFormats[0]);

  const name = input(existing?.name ?? options.name);
  name.required = true;
  name.readOnly = !!existing;
  name.pattern = slugPattern;
  name.maxLength = 64;

  const formatSelect = select(
    allowedFormats.map((fmt) => [fmt, secretFormatLabels[fmt]]),
    initialFormat,
  );
  formatSelect.disabled = !!existing;
  const showFormatPicker = allowedFormats.length > 1 || (!!existing && existingFormat !== 'text');

  const inputMethod = select(
    [
      ['file', 'Private file'],
      ['paste', 'Paste secret'],
    ],
    'file',
  );
  const methodField = field('Input method', inputMethod);

  const textValue = input('', 'password');
  textValue.autofocus = !!options.name && initialFormat === 'text';
  const textField = field(
    'New secret value',
    textValue,
    'Write-only: the stored value cannot be viewed.',
  );

  const fileInput = input('', 'file');
  const fileStatus = el('div');
  fileStatus.className = 'secret-file-status';
  const fileField = field(
    'Key file',
    fileInput,
    'Read locally in your browser up to 16 KiB and sent write-only. Never saved in browser storage.',
  );
  fileField.classList.add('secret-file-picker');
  fileField.append(fileStatus);

  const pasteValue = maskedTextarea(6);
  pasteValue.maxLength = MAX_STRUCTURED_SECRET_BYTES;
  const pasteField = field(
    'Pasted secret',
    pasteValue,
    'Masked by default and write-only. Never saved in browser storage.',
  );

  const formatNote = el('p');
  formatNote.className = 'secret-format-note';

  function currentFormat(): SecretFormat {
    return (formatSelect.value as SecretFormat) || initialFormat;
  }

  function clearFile() {
    fileInput.value = '';
    fileStatus.replaceChildren();
  }

  function clearAllCredentials() {
    clearPassword(textValue);
    clearPassword(pasteValue);
    clearFile();
  }

  fileInput.addEventListener('change', () => {
    const selected = fileInput.files?.[0];
    if (!selected) {
      fileStatus.replaceChildren();
      return;
    }
    const sizeText = formatFileBytes(selected.size);
    const overLimit = selected.size > MAX_STRUCTURED_SECRET_BYTES;
    const summary = el(
      'span',
      overLimit
        ? `${selected.name} · ${sizeText} — exceeds 16 KiB limit`
        : `${selected.name} · ${sizeText} — ready to store write-only`,
    );
    fileStatus.replaceChildren(summary, button('Clear file', clearFile));
  });

  function syncInputs() {
    const format = currentFormat();
    const structured = format !== 'text';
    const useFile = structured && inputMethod.value === 'file';
    const usePaste = structured && inputMethod.value === 'paste';
    methodField.hidden = !structured;
    textField.hidden = structured;
    textValue.required = !structured;
    fileField.hidden = !useFile;
    pasteField.hidden = !usePaste;
    pasteValue.required = usePaste;
    fileInput.accept =
      format === 'json' ? '.json,application/json' : '.pem,.key,application/x-pem-file,text/plain';
    pasteValue.placeholder =
      format === 'json'
        ? '{"type":"service_account","client_email":"...","private_key":"-----BEGIN PRIVATE KEY-----..."}'
        : '-----BEGIN PRIVATE KEY-----\n...\n-----END PRIVATE KEY-----';
    formatNote.hidden = !structured;
    formatNote.textContent =
      format === 'json'
        ? 'JSON secrets are for credential exchanges only and cannot be used directly in route headers. For non-rotating OAuth grants, include client_id, refresh_token, optional client_secret, and both trusted HTTPS destinations (token_url and allowed_origin). Omit both destinations only for Google Colab.'
        : format === 'pem'
          ? 'PEM signing keys are for credential exchanges only and cannot be used directly in route headers. Supply an unencrypted RSA private key (2048–8192 bits).'
          : '';
  }

  formatSelect.addEventListener('change', () => {
    clearAllCredentials();
    syncInputs();
  });
  inputMethod.addEventListener('change', () => {
    clearPassword(pasteValue);
    clearFile();
    syncInputs();
  });
  syncInputs();

  const form = el('form');
  if (showFormatPicker) {
    const row = el('div', field('Secret name', name), field('Secret format', formatSelect));
    row.className = 'secret-form-grid';
    form.append(row);
  } else {
    form.append(field('Secret name', name));
  }
  if (existing) {
    const warning = rotationWarningText(existing, initialFormat);
    if (warning) {
      const note = el('p', warning);
      note.className = existing.exchanges?.length ? 'warning' : 'secret-format-note';
      form.append(note);
    }
  }
  form.append(formatNote, methodField, textField, fileField, pasteField);

  submit(
    form,
    context,
    async () => {
      const trimmedName = name.value.trim();
      const format = currentFormat();
      if (!existing && state.secrets.some((s) => s.name === trimmedName))
        throw new Error(
          'A secret with this name already exists. Use its Replace action to rotate it explicitly.',
        );
      let credential: string;
      if (format === 'text') {
        credential = textValue.value;
      } else if (inputMethod.value === 'file') {
        const selected = fileInput.files?.[0];
        if (!selected) throw new Error('Choose a key file, or switch to Paste secret.');
        if (selected.size > MAX_STRUCTURED_SECRET_BYTES) {
          throw new Error('Credentials must be 16 KiB or smaller.');
        }
        try {
          credential = await selected.text();
        } catch {
          throw new Error(
            'Could not read the selected file. Choose it again or paste the secret instead.',
          );
        }
        validateStructuredCredential(format, credential);
      } else {
        credential = pasteValue.value;
        validateStructuredCredential(format, credential);
      }
      if (existing && !window.confirm(rotationConfirmMessage(existing, format))) return;
      clearAllCredentials();
      if (format === 'text' && (!existing || existingFormat === 'text')) {
        await api.secret(trimmedName, credential, !!existing);
      } else {
        await api.secret(trimmedName, credential, !!existing, format);
      }
      if (options.stored) await options.stored(trimmedName, format);
      else {
        await context.refresh(`secret:${trimmedName}`);
        context.announce(
          `${existing ? 'Replaced' : 'Stored'} secret ${trimmedName}. The value cannot be read back.`,
        );
      }
    },
    existing ? 'Replace secret' : 'Store secret',
  );
  form.append(
    button('Cancel', () => {
      clearAllCredentials();
      options.cancel();
    }),
  );
  return form;
}

function fieldCodeList(names: string[], emptyText: string): HTMLElement | string {
  if (!names.length) return emptyText;
  const list = el('div', ...names.map((item) => el('code', item)));
  list.className = 'secret-field-list';
  return list;
}

function secretCard(
  secret: ProxySecret,
  api: ProxyClient,
  context: UIContext,
  onReplace: (row: HTMLElement) => void,
): HTMLElement {
  const format = secretFormat(secret);
  const routes = secret.routes ?? [];
  const exchanges = secret.exchanges ?? [];
  const usedByRoutes = routes.length > 0;
  const usedByExchanges = exchanges.length > 0;
  const used = usedByRoutes || usedByExchanges;

  const heading = el('h2', secret.name);
  heading.tabIndex = -1;
  const title = el(
    'div',
    heading,
    badge(
      format === 'json' && secret.key_fields?.length
        ? 'JSON signing key'
        : secretFormatBadges[format],
    ),
  );
  title.className = 'secret-card-title';
  if (secret.source === 'file') title.append(badge('Read-only'));

  const usageParts: string[] = [];
  if (usedByRoutes) usageParts.push(`used by ${routes.join(', ')}`);
  if (usedByExchanges) {
    usageParts.push(
      `used by ${exchanges.length === 1 ? 'exchange' : 'exchanges'} ${exchanges.join(', ')}`,
    );
  }
  if (!usageParts.length) {
    usageParts.push(format === 'text' ? 'not used by any route' : 'not used by any exchange');
  }
  const meta = el('p', `${secret.source} · ${usageParts.join(' · ')}`);
  meta.className = 'secret-meta';

  const row = el('section');
  row.className = 'secret-card';
  row.dataset.focus = `secret:${secret.name}`;
  const header = el('div', title);
  header.className = 'secret-card-header';
  row.append(header, meta);

  if (format === 'json' || format === 'pem') {
    const facts = el('dl');
    facts.className = 'route-facts secret-facts';
    if (format === 'json') {
      facts.append(
        el('dt', 'Signing key fields'),
        el('dd', fieldCodeList(secret.key_fields ?? [], 'None detected')),
        el('dt', 'Claimable public fields'),
        el('dd', fieldCodeList(secret.public_fields ?? [], 'None detected')),
      );
    } else {
      facts.append(el('dt', 'Signing key'), el('dd', 'Unencrypted RSA private key (write-only)'));
    }
    if (usedByExchanges) {
      facts.append(el('dt', 'Used by exchanges'), el('dd', fieldCodeList(exchanges, 'None')));
    }
    row.append(facts);
  }

  const rowActions = actions();
  if (usedByExchanges || format !== 'text') {
    rowActions.append(
      button(usedByExchanges ? 'View exchanges' : 'Open exchanges', () =>
        context.navigate('Exchanges'),
      ),
    );
  }
  if (secret.source === 'stored') {
    const remove = confirmAction(
      `Delete secret ${secret.name}`,
      async () => {
        await api.deleteSecret(secret.name);
        await context.refresh();
        context.announce(`Deleted secret ${secret.name}. Its value cannot be recovered.`);
      },
      context,
      `Delete secret ${secret.name}? Its value cannot be recovered. Referenced secrets cannot be deleted.`,
    );
    remove.disabled = used;
    if (used) {
      remove.title =
        usedByRoutes && usedByExchanges
          ? 'Remove route and exchange references before deleting this secret.'
          : usedByExchanges
            ? 'Remove exchange references before deleting this secret.'
            : 'Remove route references before deleting this secret.';
    }
    rowActions.append(
      button(`Replace ${secret.name}`, () => onReplace(row)),
      remove,
    );
  }
  if (rowActions.childElementCount) row.append(rowActions);
  return row;
}

export function secretsView(state: ProxyState, api: ProxyClient, context: UIContext): HTMLElement {
  const heading = el('h2', 'Secrets');
  heading.tabIndex = -1;
  const introCopy = el(
    'p',
    'Write-only credentials referenced by name. Plain text keys work in routes and relays; JSON and PEM keys are for exchanges only. File-sourced secrets are read-only.',
  );
  const editor = el('div');
  function edit(existing?: ProxySecret) {
    const form = secretForm(state, api, context, {
      existing,
      formats: existing ? undefined : ['text', 'json', 'pem'],
      defaultFormat: 'text',
      cancel: () => {
        editor.replaceChildren();
        view.querySelector('h2')?.focus();
      },
    });
    editor.replaceChildren(card(existing ? 'Replace secret' : 'Store secret', form));
    const firstEditable = existing
      ? secretFormat(existing) === 'text'
        ? form.querySelector<HTMLElement>('input[type=password]')
        : form.querySelector<HTMLElement>('input[type=file]')
      : form.querySelector<HTMLElement>('input');
    firstEditable?.focus();
  }
  const addButton = button('Add secret', () => {
    view.insertBefore(editor, view.children[1] ?? null);
    edit();
  });
  addButton.className = 'primary';
  const introActions = el('div', addButton);
  introActions.className = 'providers-intro-actions';
  const intro = el('section', el('div', heading, introCopy), introActions);
  intro.className = 'page-intro providers-intro';

  const view = el('div', intro, editor);
  const mcpRegistered = (state.mcp ?? []).filter(
    (server) => server.status !== 'draft' && server.client_id,
  );
  if (!state.secrets.length && !mcpRegistered.length) {
    const empty = el(
      'p',
      'No secrets stored yet. Add a plain text API key for routes or a JSON/PEM signing key for credential exchanges.',
    );
    empty.className = 'secret-empty';
    view.append(empty);
  }
  for (const secret of state.secrets) {
    view.append(
      secretCard(secret, api, context, (row) => {
        row.append(editor);
        edit(secret);
      }),
    );
  }
  if (mcpRegistered.length) {
    const mcpHeading = el('h3', 'MCP client secrets');
    mcpHeading.className = 'mcp-secrets-heading';
    const mcpNote = el(
      'p',
      'MCP OAuth client secrets are write-only, scoped to one server registration, and cannot be used by other routes or relays.',
    );
    mcpNote.className = 'secret-meta';
    view.append(mcpHeading, mcpNote);
    for (const server of mcpRegistered) {
      const cardHeading = el('h2', `${server.label || server.id} OAuth client secret`);
      cardHeading.tabIndex = -1;
      const title = el('div', cardHeading, badge('OAuth only'), badge('Write-only'));
      title.className = 'secret-card-title';
      const meta = el(
        'p',
        `Used only by ${server.id} · Replace on this provider’s Connection tab.`,
      );
      meta.className = 'secret-meta';
      const openProvider = button('View provider', () =>
        context.navigate('Routes', `mcp:${server.id}:connection`),
      );
      const row = el('section', title, meta, actions(openProvider));
      row.className = 'secret-card';
      row.dataset.focus = `mcp-secret:${server.id}`;
      view.append(row);
    }
  }
  return view;
}

export function callerCurl(route: ProxyRoute, origin: string): string {
  return `curl -H ${shellQuote(`${route.caller_auth.header}: ${route.caller_auth.prefix}`)}"$TOKEN" -- ${shellQuote(origin + route.local_prefix)}`;
}

export function callersView(state: ProxyState, api: ProxyClient, context: UIContext): HTMLElement {
  const intro = card(
    'Clients',
    el(
      'p',
      'Each client gets its own token and can only use the providers you approve. Approval covers every current route in that provider and delegates its upstream access.',
    ),
  );
  intro.classList.add('page-intro');
  const view = el('div', intro);
  const active = sortCallers(state.callers.filter((caller) => !caller.revoked));
  const revoked = sortCallers(state.callers.filter((caller) => caller.revoked));
  const suffixes = duplicateSuffixes(state.callers);
  const keyNames = new Map(state.admin_keys.map(({ id, name }) => [id, name]));
  const name = input();
  name.required = true;
  name.maxLength = 80;
  name.placeholder = 'e.g. laptop, workstation';
  // Block additions until every native route in a provider is shared and ready.
  const groups = providerGroups(state);
  const nonMCPGroups = groups.filter((group) => !group.mcp);
  const mcpServers = state.mcp ?? [];
  const relayRoutes = new Set(
    nonMCPGroups.flatMap((group) => {
      const route = relayRoute(group);
      return route ? [route.name] : [];
    }),
  );
  const submitClient = relayRoutes.size ? relaySubmit : submit;
  const unavailable = new Map<string, string[]>();
  for (const group of nonMCPGroups) {
    const blocked = group.routes
      .filter((route) => !routeAllowsClientApproval(route, state))
      .map((route) => route.name);
    if (blocked.length) unavailable.set(group.id, blocked);
  }
  const approvable = nonMCPGroups.some((group) => !unavailable.has(group.id));
  const providers = providerChips(
    nonMCPGroups,
    new Map<string, ProviderApprovalState>(),
    'Providers',
    unavailable,
  );
  const form = el('form', field('Client name', name));
  if (nonMCPGroups.length) {
    const approvalNote = el(
      'p',
      'Approval covers every current route in a provider. A route added later is not granted automatically.',
    );
    approvalNote.className = 'client-composer-note';
    const providerSection = el('div', providers.fields, approvalNote);
    providerSection.className = 'client-composer-providers';
    if (unavailable.size) {
      const nativeNote = el(
        'p',
        'Native providers can be approved once their shared routes are enabled and signed in.',
      );
      nativeNote.className = 'client-composer-note';
      providerSection.append(nativeNote);
    }
    if (mcpServers.length) {
      const mcpNote = el(
        'p',
        'MCP servers are approved individually on each server’s Access tab under Providers.',
      );
      mcpNote.className = 'client-composer-note';
      providerSection.append(mcpNote);
    }
    form.append(providerSection);
  } else if (mcpServers.length) {
    const mcpOnlyNote = el(
      'p',
      'MCP servers use dedicated per-server approval. Open a server under Providers → Access to create a dedicated client or approve an existing client.',
    );
    mcpOnlyNote.className = 'client-composer-note';
    form.append(mcpOnlyNote);
  }
  form.className = 'client-composer';
  form.id = 'client-composer';
  const create = submitClient(
    form,
    context,
    async () => {
      const selected = providers.selected();
      if (!selected.length) throw new Error('Select at least one provider to approve.');
      const values = providers.clientValues();
      context.protectToken(true, true);
      context.announce('Creating client… wait for the one-time token.');
      view.inert = true;
      let issued = false;
      try {
        const result = await (values
          ? api.createProviderCaller(name.value.trim(), selected, state.revision, values)
          : api.createProviderCaller(name.value.trim(), selected, state.revision));
        issued = true;
        context.protectToken(true);
        const token = input(result.token);
        token.readOnly = true;
        token.className = 'caller-token';
        token.spellcheck = false;
        const lead = el(
          'p',
          'Shown once. Save it securely before dismissing. It cannot be retrieved later.',
        );
        lead.className = 'client-token-lead';
        // Show the routes the server actually approved, not the ticked provider
        // IDs, so the examples always match the new token's access.
        const granted = new Set(
          result.caller.grants?.length
            ? result.caller.grants
            : groups
                .filter((group) => selected.includes(group.id))
                .flatMap((group) => group.routes.map((route) => route.name)),
        );
        const approvedGroups = groups.filter(
          (group) =>
            group.routes.length > 0 && group.routes.some((route) => granted.has(route.name)),
        );
        const panel = keyedCard(
          `caller:${result.caller.id}`,
          'Copy this token now',
          lead,
          tokenCopyRow(token, context),
        );
        panel.classList.add('client-token-panel');
        const configSnippet = termLLMConfigSection(location.origin, approvedGroups, context, {
          heading: 'h3',
          getToken: () => token.value,
          onTokenFallback: () => selectCopyField(token),
        });
        if (configSnippet) panel.append(configSnippet);
        const routeNote = el(
          'p',
          approvedGroups.every((group) => group.family === 'relay')
            ? 'Use this client token instead of the upstream API key.'
            : 'Approval covers every current route in each approved provider. For curl examples, set TOKEN in your shell to this client token, not the administrator token.',
        );
        routeNote.className = 'client-token-note';
        panel.append(routeNote);
        for (const route of state.routes.filter((candidate) => granted.has(candidate.name))) {
          if (relayRoutes.has(route.name)) {
            panel.append(
              el('h3', route.name),
              relayHandoff(
                route,
                location.origin,
                result.caller.client_values?.[route.name] ?? values?.[route.name],
              ),
            );
            continue;
          }
          const provider = routeNativeProvider(route, state);
          if (provider) {
            if (routeAllowsClientApproval(route, state)) {
              panel.append(
                el('h3', route.name),
                nativeConnectionDetails(
                  provider,
                  { url: location.origin + route.local_prefix, token: result.token },
                  context,
                  'shared-worker',
                ),
              );
            }
            continue;
          }
          const rules = routeRules(route);
          panel.append(el('h3', route.name));
          if (rules.length) {
            // A unified route has no parent client auth; each subpath declares
            // which header carries the same client token.
            const base = rules.find((rule) => rule.path_prefix === '/') ?? rules[0];
            panel.append(
              el(
                'p',
                `Base URL: ${location.origin}${route.local_prefix} · one client token and one grant cover every subpath.`,
              ),
              el(
                'ul',
                ...rules.map((rule) =>
                  el(
                    'li',
                    `${joinLocalPrefix(route.local_prefix, rule.path_prefix)} · client ${authLabel(rule.caller_auth)}`,
                  ),
                ),
              ),
              el(
                'pre',
                callerCurl(
                  {
                    ...route,
                    caller_auth: base.caller_auth,
                    local_prefix: joinLocalPrefix(route.local_prefix, base.path_prefix),
                  },
                  location.origin,
                ),
              ),
            );
          } else
            panel.append(
              el(
                'p',
                `Base URL: ${location.origin}${route.local_prefix} · Header: ${route.caller_auth.header}: ${JSON.stringify(route.caller_auth.prefix)} + <token>`,
              ),
              el('pre', callerCurl(route, location.origin)),
            );
        }
        const dismiss = button('I saved it — dismiss', () => {
          token.value = '';
          panel.querySelectorAll('textarea').forEach((text) => {
            text.value = '';
          });
          context.protectToken(false);
          panel.remove();
          void context.run(async () => {
            await context.refresh(`caller:${result.caller.id}`);
            context.announce('Client created. The one-time token has been dismissed.');
          });
        });
        const footer = actions(dismiss);
        footer.classList.add('client-token-footer');
        panel.append(footer);
        // Only token actions remain reachable until explicit dismissal/navigation.
        view.inert = false;
        view.replaceChildren(intro, panel);
        token.focus();
        token.select();
        context.announce(
          `Created client ${result.caller.name}. Copy the token now; it is shown once.`,
        );
      } finally {
        view.inert = false;
        if (!issued) context.protectToken(false);
      }
    },
    'Create client',
  );
  if (!approvable && state.routes.length) create.disabled = true;
  const cancel = button('Cancel', () => setComposer(false, true));
  const composerFooter = actions(create, cancel);
  composerFooter.classList.add('client-composer-actions');
  form.append(composerFooter);
  if (!state.routes.length) {
    const note = el(
      'p',
      'Add a route before creating a client. ',
      button('Go to routes', () => context.navigate('Routes')),
    );
    note.className = 'client-composer-note';
    form.prepend(note);
  }
  const newClient = button('New client', () =>
    setComposer(newClient.getAttribute('aria-expanded') !== 'true', true),
  );
  newClient.className = 'primary';
  newClient.setAttribute('aria-controls', form.id);
  const counts = el(
    'span',
    `${active.length} active${revoked.length ? ` · ${revoked.length} revoked` : ''}`,
  );
  counts.className = 'client-counts';
  const toolbar = el('div', newClient, counts);
  toolbar.className = 'route-cmd-bar';
  function setComposer(open: boolean, moveFocus: boolean) {
    form.hidden = !open;
    newClient.setAttribute('aria-expanded', String(open));
    if (!open) {
      name.value = '';
      providers.reset();
    }
    if (moveFocus) (open ? name : newClient).focus();
  }
  // With nothing to manage yet, creating a client is the only useful action.
  setComposer(!active.length, false);
  view.append(toolbar, form);

  // The editor is built on expand so collapsed rows hold no form controls.
  function approvalEditor(caller: ProxyCaller, label: string, collapse: () => void): HTMLElement[] {
    const approvals = new Map(
      nonMCPGroups.map((group) => [group.id, providerApproval(group, caller)] as const),
    );
    const chosen = providerChips(
      nonMCPGroups,
      approvals,
      'Provider approvals',
      unavailable,
      caller,
    );
    const editor = el('form');
    if (nonMCPGroups.length) {
      editor.append(
        chosen.fields,
        el(
          'p',
          'Approval covers every current route in the provider. The token stays valid when approvals change. Unchecking revokes access to every route in that provider; dispatched requests may continue. Existing partial approvals stay unchanged unless you change them.',
        ),
      );
      if (relayRoutes.size)
        editor.append(
          el(
            'p',
            'Changing a per-client header value re-approves that relay without issuing a new token.',
          ),
        );
      submitClient(
        editor,
        context,
        async () => {
          const changes = chosen.changes();
          if (!changes.length) {
            context.announce(
              'No provider approval changes to save. Partial approvals are unchanged.',
            );
            return;
          }
          const removed = changes
            .filter((change) => !change.approved)
            .flatMap((change) => nonMCPGroups.filter((group) => group.id === change.id));
          if (removed.length) {
            const providers = removed.map((group) => providerName(group)).join(', ');
            const routes = removed.flatMap((group) => group.routes.map((route) => route.name));
            if (
              !window.confirm(
                `Remove ${label}’s approval for ${providers}? ${removed.length === 1 ? 'All of its' : 'All of their'} routes (${routes.join(', ')}) are revoked for new requests; dispatched requests may continue. The token is not reissued.`,
              )
            )
              return;
          }
          await api.updateProviderApprovals(caller.id, changes, state.revision);
          await context.refresh(`caller:${caller.id}`);
          context.announce(`Saved provider approvals for ${label}. The token was not changed.`);
        },
        'Save approvals',
      );
    }
    const approvedMCP = mcpServers.filter((server) => server.approved.includes(caller.id));
    const revokeMessage = approvedMCP.length
      ? `Revoke ${label}? This token can never make new requests again, including on MCP ${approvedMCP.length === 1 ? 'server' : 'servers'} ${approvedMCP.map((s) => s.id).join(', ')}. Dispatched requests may continue until finish or deadline. Create a new client to restore access.`
      : `Revoke ${label}? This token can never make new requests again. Dispatched requests may continue until finish or deadline. Create a new client to restore access.`;
    const revoke = confirmAction(
      'Revoke…',
      async () => {
        await api.revokeCaller(caller.id);
        await context.refresh();
        context.announce(
          `Revoked ${label}. New requests are blocked; dispatched requests may continue.`,
        );
      },
      context,
      revokeMessage,
    );
    revoke.setAttribute('aria-label', `Revoke ${label}`);
    revoke.classList.add('client-revoke');
    editor.append(button('Cancel', collapse), revoke);
    const meta = el(
      'p',
      `Created ${dateTime(caller.created, 'Unknown')} · Last used ${dateTime(caller.last_used)} · ID ${caller.id}`,
    );
    meta.className = 'client-meta';

    const mcpSectionParts: HTMLElement[] = [];
    if (approvedMCP.length) {
      const list = el('ul');
      list.className = 'mcp-client-access-list';
      for (const server of approvedMCP) {
        const status = mcpStatusSummary(server);
        const statusText = status.ready ? 'Assigned' : status.reason;
        const manage = button('Manage', () =>
          context.navigate('Routes', `mcp:${server.id}:access`),
        );
        const remove = confirmAction(
          'Remove…',
          async () => {
            await api.mcpRemove(server.id, server.version, caller.id);
            await context.refresh(`caller:${caller.id}`);
            context.announce(`Removed ${label}’s access to ${server.id}.`);
          },
          context,
          `Remove ${label}’s access to MCP server ${server.id}? The upstream account and other clients remain intact.`,
        );
        remove.setAttribute('aria-label', `Remove ${label}’s access to ${server.id}`);
        const row = el(
          'li',
          el('span', el('strong', server.id), el('small', ` · ${statusText}`)),
          actions(manage, remove),
        );
        row.className = 'mcp-client-access-row';
        list.append(row);
      }
      const mcpBlock = el(
        'div',
        el('h3', 'MCP server access'),
        el(
          'p',
          'MCP approvals are managed individually per server. Approve new MCP servers from Providers → Access.',
        ),
        list,
      );
      mcpBlock.className = 'mcp-client-access';
      mcpSectionParts.push(mcpBlock);
    }

    const handoffs = nonMCPGroups.flatMap((group) => {
      const route = relayRoute(group);
      return route && caller.grants.includes(route.name)
        ? [
            disclosure(
              `${providerName(group)} connection instructions`,
              relayHandoff(route, location.origin, caller.client_values?.[route.name]),
            ),
          ]
        : [];
    });
    return [meta, editor, ...mcpSectionParts, ...handoffs];
  }
  let closeOpen: (() => void) | undefined;
  function activeRow(caller: ProxyCaller): HTMLElement {
    const label = clientLabel(caller, suffixes);
    const panel = el('div');
    panel.className = 'client-detail';
    const row = clientRow(caller, suffixes, keyNames, groups, {
      panel,
      toggle: (open) => setOpen(open),
    });
    const toggle = () => row.querySelector<HTMLElement>('.client-toggle');
    function setOpen(open: boolean) {
      if (open && closeOpen) closeOpen();
      panel.replaceChildren(
        ...(open
          ? approvalEditor(caller, label, () => {
              setOpen(false);
              toggle()?.focus();
            })
          : []),
      );
      setRowExpanded(row, open);
      closeOpen = open ? () => setOpen(false) : undefined;
    }
    return row;
  }
  if (active.length) {
    const list = el('div', clientListHeader(), ...active.map(activeRow));
    list.className = 'client-list';
    view.append(list);
  }
  if (revoked.length)
    view.append(revokedClients(revoked, suffixes, keyNames, groups, api, context));
  return view;
}
