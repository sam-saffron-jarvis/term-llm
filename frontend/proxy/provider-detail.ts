import {
  ProxyAPIError,
  type ProxyAccount,
  type ProxyClient,
  type ProxyPreset,
  type ProxyRoute,
  type ProxyState,
} from '../src/api/proxy-client';
import { accountControls, connectAccount } from './accounts';
import {
  nativeProvider,
  routeNativeProvider,
  routeSharedNativeAccount,
  type NativeProvider,
} from './native';
import {
  actions,
  badge,
  button,
  dateTime,
  disposeView,
  el,
  field,
  input,
  registerViewCleanup,
  submit,
  type UIContext,
} from './dom';
import {
  providerFamilies,
  providerName,
  providerTitle,
  type ProviderGroup,
} from './provider-groups';
import { approvalCounts, providerDot, syncProviderStatus } from './provider-list';
import { spendLimitHeaderBadge } from './provider-spend-format';
import { providerRouteAction } from './provider-onboarding';
import { providerAccess } from './provider-access';
import { createProviderConfigSection } from './provider-config';
import { activateProviderTab, providerTabs, setTabTone, type ProviderTab } from './provider-tabs';
import { requireProviderName, slugPattern } from './provider-name';
import { providerTestPanel } from './provider-test';
import { routeForm } from './route-form';
import { relayForm } from './relay-form';
import { relayPreview } from './relay-preview';
import { missingCompanions } from './route-companions';
import { embeddingModelHint, matchRoutePreset } from './route-presets';
import { routeSummary } from './route-summary';
import { routeNeedsSecret, routeRules } from './route-rules';

/** One open route editor per page; opening another closes the first. */
export interface RouteEditorSlot {
  current?: { owner: HTMLElement; form: HTMLElement };
  close(): void;
}

export interface ProviderDetailDeps {
  state: ProxyState;
  api: ProxyClient;
  context: UIContext;
  readonly: boolean;
  /** A context whose operations are serialized with the rest of the page. */
  componentContext: () => UIContext;
  blocked: () => boolean;
  editor: RouteEditorSlot;
  tab: string;
  onTab: (id: string) => boolean;
  onHealthChange: () => void;
  onDeleted: (id: string) => void;
}

function routeUsesSecret(route: ProxyRoute): boolean {
  const rules = routeRules(route);
  const destinations = rules.length ? rules : [route];
  return destinations.some((dest) =>
    Object.values(dest.set_headers).some((header) => header.secret !== undefined),
  );
}

function routeUsesExchange(route: ProxyRoute): boolean {
  const rules = routeRules(route);
  const destinations = rules.length ? rules : [route];
  return destinations.some((dest) =>
    Object.values(dest.set_headers).some((header) => !!header.exchange),
  );
}

/** One-line summary beside the button; the confirm dialog has the details. */
function deleteSummary(group: ProviderGroup, state: ProxyState): string {
  const routeNames = new Set(group.routes.map((route) => route.name));
  const clients = state.callers.filter(
    (caller) => !caller.revoked && caller.grants.some((grant) => routeNames.has(grant)),
  ).length;
  const routes = `${group.routes.length} ${group.routes.length === 1 ? 'route' : 'routes'}`;
  return `Removes ${routes}${clients ? ` and access for ${clients} ${clients === 1 ? 'client' : 'clients'}` : ''}. Can’t be undone.`;
}

/** What deleting the provider does, one consequence per entry. */
function deleteProviderConsequences(group: ProviderGroup, state: ProxyState): string[] {
  const routeNames = new Set(group.routes.map((route) => route.name));
  const affected = state.callers
    .filter((caller) => !caller.revoked && caller.grants.some((grant) => routeNames.has(grant)))
    .map((caller) => caller.name)
    .join(', ');
  const routesPart =
    group.routes.length === 1
      ? `Removes route ${group.routes[0].name}`
      : `Removes ${group.routes.length} routes (${group.routes.map((route) => route.name).join(', ')})`;
  const notes = [
    `${routesPart} and permanently revokes client access${affected ? ` for ${affected}` : ''}.`,
  ];
  if (group.routes.some((route) => route.account)) {
    notes.push('Connected accounts stay until removed separately.');
  }
  if (group.routes.some(routeUsesExchange)) {
    notes.push('Credential exchanges stay until removed separately.');
  }
  if (group.routes.some(routeUsesSecret)) {
    notes.push('Keys no other route uses are removed from Secrets.');
  }
  notes.push('Re-adding this provider will not restore grants.');
  notes.push('Only new requests are blocked; dispatched requests may continue.');
  return notes;
}

function deleteProviderConsequence(group: ProviderGroup, state: ProxyState): string {
  return `Delete provider ${group.id}? ${deleteProviderConsequences(group, state).join(' ')}`;
}

/** Plain summary of how the proxy authenticates upstream for this provider. */
export function credentialSummary(group: ProviderGroup, state: ProxyState): string {
  const native = group.routes.map((route) => routeNativeProvider(route, state)).find(Boolean);
  if (native) return `${native.shortName} shared sign-in`;
  const account = group.routes.find((route) => route.account)?.account;
  if (account) return `Account ${account}`;
  const exchanges = new Set<string>();
  const keys = new Set<string>();
  for (const route of group.routes) {
    const rules = routeRules(route);
    for (const dest of rules.length ? rules : [route]) {
      for (const header of Object.values(dest.set_headers)) {
        if (header.exchange) exchanges.add(header.exchange);
        if (header.secret !== undefined) keys.add(header.secret);
      }
    }
  }
  if (exchanges.size) {
    const missingExchange = [...exchanges].some((name) => !state.exchanges?.[name]);
    if (missingExchange) return 'Exchange missing';
    return `Exchange ${[...exchanges].join(', ')}`;
  }
  if (!keys.size) return 'No upstream credential';
  const missing = [...keys].some(
    (name) => !name || !state.secrets.some((secret) => secret.name === name),
  );
  if (missing) return 'API key missing';
  return `${keys.size === 1 ? 'API key' : 'API keys'} ${[...keys].join(', ')}`;
}

function section(title: string, ...children: (Node | string)[]): HTMLElement {
  const node = el('div', el('h3', title), ...children);
  node.className = 'provider-section';
  return node;
}

const refreshReasons = {
  network: 'network error',
  rate_limited: 'rate limit',
  issuer_unavailable: 'OAuth provider temporarily unavailable',
  interrupted: 'interrupted exchange',
  login_required: 'sign-in required',
};

/** The detail pane for one provider: header, then Access/Connection/Config/Settings tabs. */
export function providerDetail(group: ProviderGroup, deps: ProviderDetailDeps): HTMLElement {
  const { state, api, context, readonly, componentContext, blocked, editor } = deps;
  const relay = group.family === 'relay';
  const routes = group.routes.map((route) => ({
    route,
    preset: matchRoutePreset(route, state),
    display: relay ? undefined : routeSummary(route, state),
  }));

  // ------------------------------------------------------------- header
  const heading = el('h2', group.id);
  heading.tabIndex = -1;
  const title = el('div', providerDot(group), heading);
  title.className = 'provider-detail-title';
  if (group.label !== group.id) {
    const label = el('span', group.label);
    label.className = 'provider-detail-label';
    title.append(label);
  }
  if (group.reason) {
    const status = el('span', group.reason);
    status.className = `provider-status provider-status-${group.status}`;
    status.dataset.statusKind = 'health';
    title.append(status);
  }
  const spendBadge = spendLimitHeaderBadge(group);
  if (spendBadge) {
    const status = el('span', spendBadge.text);
    status.className = `provider-status provider-spend-status provider-status-${spendBadge.tone}`;
    status.dataset.statusKind = 'spend';
    title.append(status);
  }
  const family = providerFamilies.find(([id]) => id === group.family)?.[1] ?? group.family;
  const meta = el('p', el('span', family), el('span', credentialSummary(group, state)));
  meta.className = 'provider-detail-meta';
  const prefixes = el('span');
  prefixes.className = 'provider-detail-routes';
  for (const route of group.routes) {
    // Refreshes focus a route by name; the prefix is always on screen.
    const code = el('code', route.local_prefix);
    code.tabIndex = -1;
    code.dataset.focus = `route:${route.name}`;
    if (!route.enabled) code.title = 'Disabled';
    prefixes.append(code);
  }
  meta.append(prefixes);
  if (relay) meta.append(el('span', group.routes[0].upstream));

  // ------------------------------------------------------------- access
  const accessView = providerAccess(group, state, api, componentContext());
  const access = el('div', accessView);
  const seenNative = new Set<NativeProvider>();
  if (!readonly) {
    for (const { route } of routes) {
      const native = routeNativeProvider(route, state);
      if (!native || seenNative.has(native)) continue;
      const setup = providerRouteAction(route, state, api, componentContext());
      if (!setup) continue;
      seenNative.add(native);
      const shared = section('Shared subscription', setup);
      shared.classList.add('provider-account-section');
      access.append(shared);
    }
  }

  // ------------------------------------------------------------- connection
  const connection = el('div');
  const accountDeps = () => ({ state, api, context: componentContext() });
  // Credentials are maintained beside the routes that use them. Native
  // sign-ins are held by the proxy and managed on the Access tab.
  function routeAccountTools(route: ProxyRoute, kind?: ProxyAccount['kind']) {
    if (
      !route.account ||
      state.accounts === undefined ||
      routeNativeProvider(route, state) ||
      nativeProvider(kind)
    )
      return;
    const account = state.accounts.find((a) => a.name === route.account);
    if (!account) return connectAccount(accountDeps(), route.account, kind);
    const usedBy = state.routes.filter((r) => r.account === account.name).map((r) => r.name);
    return accountControls(accountDeps(), account, usedBy, `route:${route.name}`);
  }
  const seenAccounts = new Set<string>();
  for (const { route, preset } of routes) {
    if (!route.account || seenAccounts.has(route.account) || routeNativeProvider(route, state))
      continue;
    seenAccounts.add(route.account);
    // Legacy Grok CLI routes no longer have a picker preset.
    const kind = preset?.account_kind ?? (route.profile === 'grok-bin' ? 'grok' : undefined);
    const account = routeAccountTools(route, kind);
    const signIn = providerRouteAction(route, state, api, componentContext());
    if (!signIn && !account) continue;
    const settings = section('Account');
    settings.classList.add('provider-account-section');
    if (signIn) settings.append(signIn);
    if (account) settings.append(account);
    // Account controls belong to the provider, not to each child route.
    connection.append(settings);
  }

  function routeAdminActions(route: ProxyRoute, panel: HTMLElement, preset?: ProxyPreset) {
    const rowContext = componentContext();
    const edit = (focusAccount = false) => {
      if (blocked()) return;
      if (editor.current?.owner === panel) {
        editor.current.form.querySelector<HTMLElement>('input, select, button')?.focus();
        return;
      }
      editor.close();
      const close = () => {
        if (blocked()) return;
        editor.close();
        editButton.focus();
      };
      const form = relay
        ? relayForm(state, api, rowContext, close, route)
        : routeForm(state, api, rowContext, close, route, preset);
      panel.append(form);
      editor.current = { owner: panel, form };
      const target = focusAccount ? form.querySelector<HTMLSelectElement>('select') : undefined;
      (target ?? form.querySelector<HTMLElement>('input, select'))?.focus();
    };
    const editButton = button('Edit', () => edit());
    editButton.setAttribute('aria-label', `Edit ${route.name}`);
    const toggle = button(route.enabled ? 'Disable' : 'Enable', () => {
      if (blocked()) return;
      if (
        route.enabled &&
        !window.confirm(
          `Disable route ${route.name}? New requests will be blocked. Client grants are kept; dispatched requests may continue until finish or deadline.`,
        )
      )
        return;
      void rowContext.run(async () => {
        await api.config(
          state,
          state.routes.map((r) => (r === route ? { ...r, enabled: !r.enabled } : r)),
        );
        await context.refresh(`route:${route.name}`);
        context.announce(
          `${route.enabled ? 'Disabled' : 'Enabled'} route ${route.name}.${route.enabled ? ' New requests are blocked; dispatched requests may continue.' : ''}`,
        );
      }, toggle);
    });
    toggle.setAttribute('aria-label', `${route.enabled ? 'Disable' : 'Enable'} ${route.name}`);
    const controls = actions(editButton, toggle);
    if (
      !relay &&
      ((route.account && !routeNativeProvider(route, state)) || routeNeedsSecret(route))
    ) {
      controls.append(
        button(route.account ? 'Change linked account' : 'Configure API key', () =>
          edit(!!route.account),
        ),
      );
    }
    return controls;
  }

  const routesSection = section(routes.length === 1 ? 'Route' : 'Routes');
  routesSection.classList.add('provider-routes-section');
  for (const { route, preset, display } of routes) {
    const panel = el('div');
    panel.className = 'provider-route-management';
    panel.dataset.route = route.name;
    const routeHeader = el('div', el('code', route.local_prefix));
    routeHeader.className = 'provider-route-header';
    if (!route.enabled) {
      routeHeader.append(badge('Disabled', 'muted'));
    }
    if (!readonly) routeHeader.append(routeAdminActions(route, panel, preset));
    panel.append(routeHeader);
    if (display) panel.append(display.advanced);
    else {
      panel.append(
        el(
          'p',
          'Client token: ',
          el('code', `${route.caller_auth.header}: ${route.caller_auth.prefix}<token>`),
        ),
        el(
          'p',
          `Rate limit: ${route.rate_limit_per_minute ? `${route.rate_limit_per_minute} requests per client per minute` : 'None'}. Redirects are refused.`,
        ),
        el('p', 'Allowed requests'),
        el('ul', ...(route.allow ?? []).map((entry) => el('li', el('code', entry)))),
      );
      if (route.client_values?.length)
        panel.append(el('p', `Per-client headers: ${route.client_values.join(', ')}`));
      const headerEntries = Object.entries(route.set_headers);
      const exchangeEntries = headerEntries.filter(([, rule]) => !!rule.exchange);
      const otherHeaders = headerEntries.filter(([, rule]) => !rule.exchange);
      for (const [headerName, rule] of exchangeEntries) {
        const exchangeName = rule.exchange!;
        const exchangeCfg = state.exchanges?.[exchangeName];
        const status = state.exchange_status?.[exchangeName];
        const detail = el(
          'p',
          'Upstream credential exchange: ',
          el('code', exchangeName),
          ' (',
          el('code', `${headerName}: ${rule.prefix ?? ''}<token>`),
          ')',
        );
        if (!exchangeCfg) {
          const missing = el('span', ' (missing)');
          missing.className = 'route-fact-missing';
          detail.append(missing);
        }
        detail.append(
          ' ',
          button('View exchanges', () => context.navigate('Exchanges', `exchange:${exchangeName}`)),
        );
        panel.append(detail);
        if (exchangeCfg) {
          const label = exchangeCfg.type === 'oauth2_refresh_token' ? 'OAuth client ID' : 'Issuer';
          const issuer =
            status?.issuer ||
            exchangeCfg.claims?.iss ||
            (exchangeCfg.claims?.iss_field ? `field ${exchangeCfg.claims?.iss_field}` : '');
          const summary = el(
            'p',
            `Allowed origin: ${exchangeCfg.allowed_origin}${issuer ? ` · ${label}: ${issuer}` : ''}`,
          );
          summary.className = 'secret-meta';
          panel.append(summary);
          if (status?.last_error) {
            const err = el('p', `Last exchange error: ${status.last_error}`);
            err.className = 'relay-exchange-error';
            panel.append(err);
          }
        }
      }
      if (otherHeaders.length)
        panel.append(
          el('p', `Fixed or key-backed headers: ${otherHeaders.map(([name]) => name).join(', ')}`),
        );
    }
    routesSection.append(panel);
  }
  connection.append(routesSection);
  if (relay) connection.append(relayPreview(group.id, state, api, componentContext()));
  if (!readonly && !relay) {
    const additions = missingCompanions(group, state).map((preset) => {
      const addRoute = button(`Add ${preset.label} route`, () => {
        if (blocked()) return;
        editor.close();
        const form = routeForm(
          state,
          api,
          componentContext(),
          () => {
            if (blocked()) return;
            editor.close();
            addRoute.focus();
          },
          undefined,
          preset,
          group,
        );
        routesSection.append(form);
        editor.current = { owner: routesSection, form };
        form.querySelector('input')?.focus();
      });
      return addRoute;
    });
    if (additions.length) routesSection.append(actions(...additions));
  }

  // ------------------------------------------------------------- settings
  function modelForm(): HTMLElement {
    const model = input(group.config?.model ?? '');
    model.required = true;
    const form = el('form', field('Embedding model', model, embeddingModelHint));
    form.className = 'provider-label-form';
    submit(
      form,
      componentContext(),
      async () => {
        const value = model.value.trim();
        if (!value) throw new Error('Enter the embedding model.');
        // A JSON string is also a valid quoted YAML scalar.
        await api.updateProviderConfig(
          state.revision,
          group.id,
          `model: ${JSON.stringify(value)}\n`,
        );
        await context.refresh(`route:${group.routes[0].name}`);
        context.announce(`Saved embedding model for ${group.id}.`);
      },
      'Save model',
    );
    return form;
  }

  function nameForm(): HTMLElement {
    const name = input(group.id);
    name.required = true;
    name.pattern = slugPattern;
    name.maxLength = 64;
    const vectors = named ? ' Clients rebuild stored memory vectors under the new name.' : '';
    const form = el(
      'form',
      field(
        'Rename provider',
        name,
        `Clients keep their access and URL. Update any client that selects this provider by name.${vectors}`,
      ),
    );
    form.className = 'provider-label-form';
    submit(
      form,
      componentContext(),
      async () => {
        const next = name.value.trim();
        if (next === group.id) throw new Error('Enter a different name.');
        requireProviderName(next, state);
        await api.renameProvider(state.revision, group.id, next);
        // Routes named after the provider are renamed with it.
        const route = group.routes[0].name;
        const follows = route === group.id || route.startsWith(`${group.id}-`);
        await context.refresh(`route:${follows ? next + route.slice(group.id.length) : route}`);
        context.announce(`Renamed provider ${group.id} to ${next}.`);
      },
      'Rename',
    );
    return form;
  }

  const named = routes.some(({ preset }) => preset?.named_embedding);
  // Search, media and Jina or Voyage embeddings must keep their built-in names.
  const renamable = named || ['inference', 'classification', 'relay'].includes(group.family);

  function settingsPanel(): HTMLElement {
    const label = input(group.label);
    const labelForm = el(
      'form',
      field(
        'Provider label',
        label,
        `Describes the provider beside its name, ${group.id}, which is what lists show.`,
      ),
    );
    labelForm.className = 'provider-label-form';
    submit(
      labelForm,
      componentContext(),
      async () => {
        await api.renameProviderLabel(state.revision, group.id, label.value.trim());
        await context.refresh(`route:${group.routes[0].name}`);
        context.announce(`Saved label for ${group.id}.`);
      },
      'Save label',
    );
    const removeContext = componentContext();
    const remove = button(`Delete provider`, () => {
      if (blocked()) return;
      if (!window.confirm(deleteProviderConsequence(group, state))) return;
      void removeContext.run(async () => {
        try {
          await api.deleteProvider(state.revision, group.id);
        } catch (error) {
          if (error instanceof ProxyAPIError && error.status === 409) {
            try {
              await context.refresh();
            } catch {
              // Preserve the conflict message.
            }
          }
          throw error;
        }
        deps.onDeleted(group.id);
        await context.refresh();
        context.announce(
          `Deleted provider ${group.id}. Its client grants were removed; dispatched requests may continue.`,
        );
      }, remove);
    });
    remove.className = 'danger';
    remove.setAttribute('aria-label', `Delete provider ${providerName(group)}`);
    const danger = el('div', el('p', deleteSummary(group, state)), remove);
    danger.className = 'provider-danger-zone';
    const labelSection = el('div', ...(renamable ? [nameForm()] : []), labelForm);
    if (named) labelSection.append(modelForm());
    labelSection.className = 'provider-section';
    return el('div', labelSection, danger);
  }

  // ------------------------------------------------------------- tabs
  // Mark the tab that holds the fix: shared native sign-in lives on Access.
  const tone = (): ProviderTab['tone'] =>
    group.status === 'red' ? 'down' : group.status === 'orange' ? 'warn' : undefined;
  const nativeSignIn = group.routes.some((route) => {
    if (!routeNativeProvider(route, state)) return false;
    return routeSharedNativeAccount(route, state)?.state !== 'ready';
  });
  const tabs: ProviderTab[] = [
    {
      id: 'access',
      label: 'Access',
      count: approvalCounts(group, state).access,
      tone: nativeSignIn ? tone() : undefined,
      panel: access,
    },
    {
      id: 'connection',
      label: 'Connection',
      tone: nativeSignIn ? undefined : tone(),
      panel: connection,
    },
  ];
  let activateConfig: (() => void) | undefined;
  if (group.family === 'inference') {
    const configSection = createProviderConfigSection(
      group,
      state,
      api,
      componentContext(),
      readonly,
    );
    activateConfig = configSection.activate;
    if (deps.tab === 'config') configSection.activate();
    tabs.push({
      id: 'config',
      label: 'Client config',
      panel: el('div', configSection.element),
    });
  }
  if (!readonly) tabs.push({ id: 'settings', label: 'Settings', panel: settingsPanel() });

  const head = el('div', title, meta);
  head.className = 'provider-detail-head';
  for (const account of state.accounts ?? []) {
    if (!account.refresh_failure || !group.routes.some((r) => r.account === account.name)) continue;
    const retry = account.retry_after
      ? ` Retry on next use after ${dateTime(account.retry_after)}.`
      : '';
    head.append(
      el(
        'p',
        `${account.name} refresh failed at ${dateTime(account.updated)}: ${refreshReasons[account.refresh_failure]}.${retry}`,
      ),
    );
  }
  const view = el('section', head);
  const test = providerTestPanel(group, {
    state,
    api,
    context: componentContext(),
    openTab(id) {
      activateProviderTab(view, id);
    },
    onResult(result) {
      // Only apply server-authoritative health; local denials omit `health`.
      const health = result.health;
      if (!health) return;
      const apply = (target: {
        status: typeof group.status;
        reason: string;
        last_test_ms?: number;
        last_test_ok?: boolean;
        last_success_ms?: number;
        last_success_source?: 'request' | 'test';
      }) => {
        target.status = health.status;
        target.reason = health.reason;
        target.last_success_ms = health.last_success_ms;
        target.last_success_source = health.last_success_source;
        target.last_test_ms = health.last_test_ms;
        target.last_test_ok = health.last_test_ok;
      };
      apply(group);
      const stored = state.providers.find((provider) => provider.id === group.id);
      if (stored) apply(stored);
      syncProviderStatus(view, group, state);
      const tab = view.querySelector<HTMLElement>(
        `[role="tab"][data-tab="${nativeSignIn ? 'access' : 'connection'}"]`,
      );
      if (tab) setTabTone(tab, tone());
      deps.onHealthChange();
    },
  });
  tabs.push({ id: 'test', label: 'Test', panel: test });
  view.append(
    providerTabs(`${providerName(group)} settings`, tabs, deps.tab, (id) => {
      if (!deps.onTab(id)) return false;
      if (id === 'config') activateConfig?.();
      return true;
    }),
  );
  view.className = 'provider-detail';
  view.dataset.provider = group.id;
  // Shared native setup refreshes with this key; focus lands on the heading.
  const native = group.routes.map((route) => routeNativeProvider(route, state)).find(Boolean);
  if (native) view.dataset.focus = `native:${native.launcher}`;
  view.setAttribute('aria-label', providerTitle(group));
  registerViewCleanup(view, () => disposeView(accessView));
  return view;
}
