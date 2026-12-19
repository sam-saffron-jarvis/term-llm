import {
  ProxyAPIError,
  type ProxyClient,
  type ProxyExchange,
  type ProxyState,
} from '../src/api/proxy-client';
import { clipboardButton } from './clipboard';
import { actions, button, card, el, input, type UIContext } from './dom';
import { exchangeCreator, exchangeForm, exchangeTemplatePicker } from './exchange-form';
import { exchangeGlyph, exchangeIcon } from './exchange-icons';
import {
  affectedClientsForExchange,
  exchangeEntries,
  exchangeScopeInfo,
  exchangeStatusSummary,
  exchangeToYAML,
  findSecret,
  formatLifetime,
  isStructuredSecret,
  matchingOriginRelays,
  relayHeaderYAML,
  relaysUsingExchange,
  resolvedIssuer,
  structuredSecrets,
  urlHostname,
  type ExchangeStatusView,
  type ExchangeTemplate,
} from './exchange-model';
import { renderExchangeTestResult, renderLiveExchangeError } from './exchange-trace';
import { FILTER_THRESHOLD } from './provider-list';
import { activateProviderTab, providerTabs, type ProviderTab } from './provider-tabs';
import './exchanges.css';

export { exchangeCreator };

interface ExchangePrefs {
  selected?: string;
  tab: string;
  filter: string;
}

const preferences = new WeakMap<UIContext, ExchangePrefs>();
const DETAIL_ID = 'exchange-detail';

function focusedExchange(
  entries: [string, ProxyExchange][],
  focusKey?: string,
): string | undefined {
  const [kind, name] = focusKey?.split(/:(.*)/s) ?? [];
  if (kind !== 'exchange' || !name) return undefined;
  return entries.some(([entryName]) => entryName === name) ? name : undefined;
}

function statusDot(dot: 'green' | 'red' | 'grey', label?: string): HTMLSpanElement {
  const node = el('span');
  node.className = `provider-dot provider-dot-${dot}`;
  if (label) {
    node.setAttribute('role', 'img');
    node.setAttribute('aria-label', label);
    node.title = label;
  } else {
    node.setAttribute('aria-hidden', 'true');
  }
  return node;
}

function factList(rows: [string, Node | string | null | undefined][]): HTMLDListElement {
  const dl = el('dl');
  dl.className = 'route-facts';
  for (const [label, value] of rows) {
    if (!value) continue;
    dl.append(el('dt', label), el('dd', value));
  }
  return dl;
}

function linkButton(label: string, action: () => void): HTMLButtonElement {
  const node = button(label, action);
  node.className = 'exchange-link-btn';
  return node;
}

function buildFlow(
  exchange: ProxyExchange,
  state: ProxyState,
  flowNote: string,
  dot: 'green' | 'red' | 'grey',
): HTMLDivElement {
  const secret = findSecret(state, exchange.secret);
  const secretNote = !secret
    ? 'Missing secret'
    : secret.format === 'json'
      ? exchange.signing?.key_field
        ? `JSON · ${exchange.signing?.key_field}`
        : 'JSON secret'
      : secret.format === 'pem'
        ? 'PEM · RSA private key'
        : 'Incompatible secret';

  const tile = (
    iconName: 'key' | 'swap' | 'token',
    title: string,
    sub: string,
    tone: '' | 'good' | 'bad' = '',
  ) => {
    const node = el(
      'div',
      exchangeGlyph(iconName, tone),
      el('div', el('strong', title), el('small', sub)),
    );
    node.className = 'exchange-tile';
    return node;
  };
  const connector = () => {
    const node = el('div', exchangeIcon('arrow', 20));
    node.className = 'exchange-connector';
    return node;
  };

  const flow = el(
    'div',
    tile('key', exchange.secret, secretNote, isStructuredSecret(secret) ? '' : 'bad'),
    connector(),
    tile(
      'swap',
      exchange.type === 'oauth2_refresh_token' ? 'Refresh token' : 'JWT bearer',
      urlHostname(exchange.token_url),
    ),
    connector(),
    tile('token', 'Access token', flowNote, dot === 'green' ? 'good' : dot === 'red' ? 'bad' : ''),
  );
  flow.className = 'exchange-flow';
  return flow;
}

export function exchangesView(
  state: ProxyState,
  api: ProxyClient,
  context: UIContext,
  focusKey?: string,
): HTMLElement {
  const readonly = state.mode === 'file';
  const entries = exchangeEntries(state);
  const prefs = preferences.get(context) ?? { tab: 'overview', filter: '' };
  preferences.set(context, prefs);

  const focused = focusedExchange(entries, focusKey);
  if (focused && focused !== prefs.selected) {
    prefs.selected = focused;
    prefs.tab = 'overview';
  }
  if (!prefs.selected || !entries.some(([name]) => name === prefs.selected)) {
    prefs.selected = entries[0]?.[0];
  }
  if (readonly && prefs.tab === 'config') prefs.tab = 'overview';
  if (
    entries.length < FILTER_THRESHOLD ||
    (prefs.selected && !prefs.selected.toLowerCase().includes(prefs.filter.trim().toLowerCase()))
  ) {
    prefs.filter = '';
  }

  const view = el('div');
  view.className = 'exchanges-view';

  const heading = el('h2', 'Credential exchanges');
  heading.tabIndex = -1;
  const introActions = el('div');
  introActions.className = 'providers-intro-actions';
  const intro = el(
    'section',
    el('div', heading, el('p', 'Turn stored secrets into short-lived access tokens for relays.')),
    introActions,
  );
  intro.className = 'page-intro providers-intro';

  const body = el('div');
  const wizard = el('div');
  wizard.className = 'exchange-wizard';
  wizard.hidden = true;

  const detailControl = {
    render: () => {},
    clear: () => {},
  };

  function closeWizard() {
    wizard.replaceChildren();
    wizard.hidden = true;
    intro.hidden = false;
    body.hidden = false;
    detailControl.render();
    heading.focus();
  }

  function openTemplatePicker() {
    if (readonly) return;
    detailControl.clear();
    intro.hidden = true;
    body.hidden = true;
    wizard.hidden = false;

    const trail = el(
      'div',
      linkButton('Credential exchanges', closeWizard),
      exchangeIcon('chevron', 14),
      el('strong', 'Add exchange'),
    );
    trail.className = 'exchange-trail';

    const panel = el(
      'section',
      exchangeTemplatePicker({
        onSelect: openCreateForm,
        onCancel: closeWizard,
      }),
    );
    wizard.replaceChildren(trail, panel);
    panel.querySelector<HTMLButtonElement>('button')?.focus();
  }

  function openCreateForm(template: ExchangeTemplate) {
    if (readonly) return;
    const trail = el(
      'div',
      linkButton('Credential exchanges', closeWizard),
      exchangeIcon('chevron', 14),
      linkButton('Add exchange', openTemplatePicker),
      exchangeIcon('chevron', 14),
      el('strong', template.label),
    );
    trail.className = 'exchange-trail';

    const subtitle = el('p', `OAuth 2.0 JWT bearer · ${template.label} template`);
    subtitle.className = 'provider-note';
    const form = exchangeForm({
      state,
      api,
      context,
      mode: 'create',
      template,
      onSaved: async (name) => {
        prefs.selected = name;
        prefs.tab = 'overview';
        await context.refresh(`exchange:${name}`);
        context.announce(`Created exchange ${name}. Attach a matching relay in Providers.`);
      },
      onCancel: closeWizard,
    });
    const panel = el('section', el('h2', 'New credential exchange'), subtitle, form);
    wizard.replaceChildren(trail, panel);
    form.querySelector<HTMLInputElement>('input')?.focus();
  }

  if (!readonly) {
    const addButton = button('Add exchange', openTemplatePicker);
    addButton.className = 'primary exchange-inline-btn';
    addButton.prepend(exchangeIcon('plus', 15));
    introActions.append(addButton);
  }

  view.append(intro, body, wizard);

  if (readonly) {
    const banner = el(
      'p',
      'Exchanges are file-managed and read-only. Edit the configuration file and use Reload file to apply changes.',
    );
    banner.className = 'provider-note';
    body.append(banner);
  }

  if (!entries.length) {
    const emptyBody: (Node | string)[] = [];
    if (readonly) {
      emptyBody.push(
        el('p', 'No credential exchanges are defined in the proxy configuration file.'),
      );
    } else {
      emptyBody.push(
        el(
          'p',
          'Add a JWT bearer exchange here, or use Import configuration for a non-rotating OAuth refresh token.',
        ),
      );
      const hasSecrets = structuredSecrets(state).length > 0;
      if (!hasSecrets) {
        const hint = el(
          'p',
          'Store a JSON credential or PEM private key under Secrets first, or open the template chooser to inspect settings.',
        );
        hint.className = 'provider-note';
        emptyBody.push(hint);
      }
      const start = button('Add exchange', openTemplatePicker);
      start.className = 'primary';
      const buttons: HTMLElement[] = [start];
      if (!hasSecrets) buttons.unshift(button('Open Secrets', () => context.navigate('Secrets')));
      emptyBody.push(actions(...buttons));
    }
    body.append(card('No credential exchanges yet', ...emptyBody));
    return view;
  }

  // Tests belong to this saved configuration snapshot, not the live token cache.
  const tested = new Map<string, boolean>();
  function summaryFor(name: string): ExchangeStatusView {
    const live = exchangeStatusSummary(state.exchange_status?.[name]);
    const passed = tested.get(name);
    if (passed === undefined || (passed && live.dot !== 'grey')) return live;
    const badge = passed ? 'Test passed' : 'Test failed';
    return {
      ...live,
      dot: passed ? 'green' : 'red',
      dotLabel: `Status: ${badge.toLowerCase()}, ${live.meta}`,
      badge,
      badgeTone: passed ? 'ok' : 'red',
    };
  }

  const detailSlot = el('div');
  detailSlot.className = 'provider-detail-slot';
  detailControl.clear = () => detailSlot.replaceChildren();

  function renderDetail() {
    const entry = entries.find(([name]) => name === prefs.selected) ?? entries[0];
    if (!entry) return;
    const [name, exchange] = entry;
    const refresh = exchange.type === 'oauth2_refresh_token';
    const colab =
      refresh &&
      exchange.token_url === 'https://oauth2.googleapis.com/token' &&
      exchange.allowed_origin === 'https://colab.research.google.com';
    const status = state.exchange_status?.[name];
    const summary = exchangeStatusSummary(status);
    const attached = relaysUsingExchange(state, name);
    const matches = matchingOriginRelays(state, name, exchange.allowed_origin);
    const secret = findSecret(state, exchange.secret);
    const issuer = resolvedIssuer(exchange, status);
    const scope = exchangeScopeInfo(exchange);
    let dirty = false;

    const pane = el('section');
    pane.className = 'provider-detail';
    pane.id = DETAIL_ID;

    const testOut = el('div');
    testOut.className = 'exchange-test-out';
    testOut.setAttribute('aria-live', 'polite');
    if (status?.last_error) {
      testOut.append(renderLiveExchangeError(exchange, status));
    }

    const pendingNotice = el('div', 'Unsaved changes · Overview and YAML show the saved exchange.');
    pendingNotice.className = 'exchange-notice';
    pendingNotice.hidden = true;

    const overviewTest = !readonly
      ? button('Test exchange', () => {
          if (dirty) {
            activateProviderTab(pane, 'config');
            return;
          }
          const checking = el('p', 'Testing exchange…');
          checking.className = 'provider-note';
          testOut.replaceChildren(checking);
          void context.run(async () => {
            let result;
            try {
              result = await api.testExchange(exchange);
            } catch (error) {
              if (!(error instanceof ProxyAPIError && error.status === 400)) {
                testOut.replaceChildren();
                throw error;
              }
              result = { ok: false, error: error.message };
            }
            if (!detailSlot.contains(pane)) return;
            tested.set(name, result.ok);
            updateTitle();
            renderListItems();
            testOut.replaceChildren(renderExchangeTestResult(exchange, result, { status }));
          }, overviewTest);
        })
      : undefined;

    function syncOverviewTestButton(activeTab: string) {
      if (!overviewTest) return;
      overviewTest.hidden = activeTab !== 'overview' || dirty;
    }

    // --------------------------------------------------------- header
    const detailHeading = el('h2', name);
    detailHeading.tabIndex = -1;
    detailHeading.dataset.focus = `exchange:${name}`;
    const titleRow = el('div');
    titleRow.className = 'provider-detail-title';
    function updateTitle() {
      const current = summaryFor(name);
      const pill = el('span', current.badge);
      pill.className = 'provider-status';
      if (current.badgeTone === 'red') pill.classList.add('provider-status-red');
      if (current.badgeTone === 'ok') pill.classList.add('exchange-status-ok');
      titleRow.replaceChildren(statusDot(current.dot, current.dotLabel), detailHeading, pill);
    }
    updateTitle();
    const meta = el(
      'p',
      el('span', refresh ? 'OAuth 2.0 refresh token' : 'OAuth 2.0 JWT bearer'),
      el('span', summary.meta),
    );
    meta.className = 'provider-detail-meta';
    const headerRow = el('div', el('div', titleRow, meta));
    headerRow.className = 'exchange-flex exchange-detail-title';
    if (overviewTest) headerRow.append(overviewTest);

    // --------------------------------------------------------- overview tab
    const signingKeyValue = el(
      'div',
      linkButton(exchange.secret, () => context.navigate('Secrets', `secret:${exchange.secret}`)),
    );
    signingKeyValue.className = 'exchange-inline';
    if (!secret) {
      const missing = el('span', 'Missing secret');
      missing.className = 'route-fact-missing';
      signingKeyValue.append(missing);
    } else if (secret.format === 'json' && exchange.signing?.key_field) {
      signingKeyValue.append(el('code', `→ ${exchange.signing?.key_field}`));
    } else if (secret.format === 'pem') {
      signingKeyValue.append(el('span', 'PEM'));
    } else if (!isStructuredSecret(secret)) {
      const bad = el('span', 'Incompatible secret format');
      bad.className = 'route-fact-missing';
      signingKeyValue.append(bad);
    }

    const issuerNode = el('div', el('code', issuer.value));
    issuerNode.className = 'exchange-inline';
    if (issuer.fromField) {
      const tag = el('span', issuer.unresolved ? 'JSON field' : `from ${issuer.fromField}`);
      tag.className = 'exchange-tag';
      issuerNode.append(tag);
    }

    const scopeNode = scope
      ? (() => {
          const wrap = el('div', el('code', scope.value));
          wrap.className = 'exchange-inline';
          const tag = el('span', scope.placement === 'claim' ? 'JWT claim' : 'form');
          tag.className = 'exchange-tag';
          wrap.append(tag);
          return wrap;
        })()
      : 'Not specified';

    const settingsHeader = el('div', el('h3', 'Exchange settings'));
    settingsHeader.className = 'provider-section-header';
    if (!readonly && !refresh) {
      settingsHeader.append(linkButton('Edit settings', () => activateProviderTab(pane, 'config')));
    }
    const settingsSection = el(
      'div',
      settingsHeader,
      factList([
        [refresh ? 'Credential' : 'Signing key', signingKeyValue],
        [
          'Key ID (kid)',
          exchange.signing?.kid?.field ? el('code', exchange.signing?.kid.field) : null,
        ],
        [refresh ? 'OAuth client ID' : 'Issuer (iss)', issuerNode],
        ['Subject (sub)', exchange.claims?.sub ? el('code', exchange.claims?.sub) : null],
        ['Audience (aud)', refresh ? null : el('code', exchange.claims.aud)],
        ['Token endpoint', el('code', exchange.token_url)],
        ['Scope', scopeNode],
        ['Allowed origin', el('code', exchange.allowed_origin)],
        [
          'Signed assertion',
          refresh ? null : `RS256 · ${formatLifetime(exchange.assertion_lifetime_seconds)}`,
        ],
        ['Token cache', summary.cacheFact],
      ]),
    );
    settingsSection.className = 'provider-section';

    const usageHeader = el(
      'div',
      el('h3', 'Used by'),
      linkButton('Open Providers', () => context.navigate('Routes')),
    );
    usageHeader.className = 'provider-section-header';

    const usageList = el('div');
    usageList.className = 'exchange-usage-list';
    if (attached.length) {
      for (const item of attached) {
        const approved = state.callers.filter(
          (caller) => !caller.revoked && caller.grants.includes(item.route.name),
        ).length;
        const src = el(
          'div',
          exchangeGlyph('server'),
          el(
            'div',
            el('b', item.route.name),
            el(
              'small',
              `${item.route.local_prefix} · ${item.header}: ${item.prefix}•••••••• · ${approved} approved`,
            ),
          ),
        );
        src.className = 'exchange-source';
        const row = el(
          'div',
          src,
          button('Open relay', () => context.navigate('Routes', `route:${item.route.name}`)),
        );
        row.className = 'exchange-flex exchange-used-row';
        usageList.append(row);
      }
    } else {
      const emptyNote = el('p', 'No relay uses this exchange yet.');
      emptyNote.className = 'provider-note';
      usageList.append(emptyNote);
      if (matches.length) {
        const matchNames = matches.map((route) => route.name).join(', ');
        const matchNote = el(
          'p',
          `Relays on ${exchange.allowed_origin}: ${matchNames}. Attach this exchange under Providers → Connection.`,
        );
        matchNote.className = 'provider-note';
        usageList.append(matchNote);
      }
    }
    const usageSection = el('div', usageHeader, usageList);
    usageSection.className = 'provider-section';

    const securityNote = el(
      'div',
      exchangeIcon('lock', 15),
      el(
        'small',
        colab
          ? 'Only approve trusted devices. Clients can spend compute units and access all active Colab runtimes.'
          : 'Only allow trusted API paths. The proxy forwards upstream response bodies to clients.',
      ),
    );
    securityNote.className = 'exchange-inline';
    const overviewFoot = el('div', securityNote);
    overviewFoot.className = 'exchange-foot';

    const overviewPanel = el(
      'div',
      buildFlow(exchange, state, summary.flowNote, summary.dot),
      testOut,
      settingsSection,
      usageSection,
      overviewFoot,
    );
    overviewPanel.className = 'exchange-detail-body';

    // --------------------------------------------------------- tabs
    const tabs: ProviderTab[] = [{ id: 'overview', label: 'Overview', panel: overviewPanel }];

    if (!readonly) {
      const editForm = refresh
        ? el(
            'p',
            'Use Import configuration to edit this exchange. The token endpoint and allowed origin must match the credential under Secrets. Changing scope or credentials requires fresh client approval.',
          )
        : exchangeForm({
            state,
            api,
            context,
            mode: 'edit',
            existingName: name,
            existingConfig: exchange,
            onDirtyChange: (isDirty) => {
              dirty = isDirty;
              pendingNotice.hidden = !isDirty;
              syncOverviewTestButton(prefs.tab);
            },
            onSaved: async (savedName, changed) => {
              const affectedCount = changed
                ? affectedClientsForExchange(state, savedName).uniqueClients.length
                : 0;
              prefs.selected = savedName;
              prefs.tab = 'overview';
              await context.refresh(`exchange:${savedName}`);
              context.announce(
                affectedCount
                  ? `Saved exchange ${savedName}. Review ${affectedCount} paused ${affectedCount === 1 ? 'client' : 'clients'} under Providers → Access.`
                  : `Saved exchange ${savedName}.`,
              );
            },
          });

      const dangerZone = el('div');
      dangerZone.className = 'provider-danger-zone';
      if (attached.length) {
        const relayNames = attached.map((item) => item.route.name).join(', ');
        const deleteBtn = button('Delete exchange');
        deleteBtn.className = 'danger';
        deleteBtn.disabled = true;
        deleteBtn.setAttribute('aria-label', `Delete exchange ${name}`);
        dangerZone.append(
          el(
            'p',
            `Used by ${relayNames}. Detach this exchange from ${attached.length === 1 ? 'that relay' : 'those relays'} in Providers before deleting it.`,
          ),
          actions(
            deleteBtn,
            linkButton('Open Providers', () => context.navigate('Routes')),
          ),
        );
      } else {
        const deleteBtn = button('Delete exchange', () => {
          if (
            !window.confirm(
              `Delete exchange ${name}? Secret ${exchange.secret} stays in Secrets. This cannot be undone.`,
            )
          ) {
            return;
          }
          void context.run(async () => {
            try {
              await api.deleteExchange(state.revision, name);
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
            if (prefs.selected === name) prefs.selected = undefined;
            await context.refresh();
            context.announce(`Deleted exchange ${name}.`);
          }, deleteBtn);
        });
        deleteBtn.className = 'danger';
        deleteBtn.setAttribute('aria-label', `Delete exchange ${name}`);
        dangerZone.append(
          el('p', `Removes ${name}. Secret ${exchange.secret} stays in Secrets. Can’t be undone.`),
          deleteBtn,
        );
      }

      const configPanel = el('div', editForm, dangerZone);
      configPanel.className = 'exchange-detail-body';
      tabs.push({ id: 'config', label: 'Configuration', panel: configPanel });
    }

    // --------------------------------------------------------- yaml reference tab
    const yamlText = exchangeToYAML(name, exchange);
    const copyYaml = clipboardButton('Copy YAML', context, {
      read: () => yamlText,
      copied: 'Copied exchange YAML.',
      unavailable: 'Select and copy the YAML snippet manually.',
    });
    const yamlHead = el(
      'div',
      el('p', 'Configuration reference · Secret values are never exported.'),
      copyYaml,
    );
    yamlHead.className = 'exchange-flex';
    const yamlNote = yamlHead.querySelector('p');
    if (yamlNote) yamlNote.className = 'provider-note';

    const yamlPanel = el('div', yamlHead, el('pre', yamlText));
    yamlPanel.className = 'exchange-detail-body';
    for (const item of attached) {
      yamlPanel.append(
        el('h3', `Relay header · ${item.route.name}`),
        el('pre', relayHeaderYAML(item, name)),
      );
    }
    tabs.push({ id: 'yaml', label: 'YAML', panel: yamlPanel });

    const initialTab = tabs.some((tab) => tab.id === prefs.tab) ? prefs.tab : 'overview';
    prefs.tab = initialTab;
    syncOverviewTestButton(initialTab);

    pane.append(
      headerRow,
      pendingNotice,
      providerTabs('Credential exchange', tabs, initialTab, (tabId) => {
        prefs.tab = tabId;
        syncOverviewTestButton(tabId);
        return true;
      }),
    );
    detailSlot.replaceChildren(pane);
  }

  // ----------------------------------------------------------- sidebar list
  const listCard = el('div');
  listCard.className = 'provider-list';
  const groupTitle = el('h3', 'OAuth 2.0');
  groupTitle.className = 'provider-list-family';
  const itemsWrap = el('div');
  const emptyFilter = el('p', 'No matching exchanges.');
  emptyFilter.className = 'provider-list-empty';
  emptyFilter.hidden = true;

  if (entries.length >= FILTER_THRESHOLD) {
    const filterInput = input(prefs.filter, 'search');
    filterInput.className = 'provider-list-filter';
    filterInput.placeholder = 'Filter exchanges…';
    filterInput.setAttribute('aria-label', 'Filter exchanges');
    filterInput.addEventListener('input', () => {
      prefs.filter = filterInput.value;
      renderListItems();
    });
    listCard.append(filterInput);
  }
  listCard.append(groupTitle, itemsWrap, emptyFilter);

  function renderListItems() {
    const needle = prefs.filter.trim().toLowerCase();
    const visible = needle
      ? entries.filter(
          ([name, exchange]) =>
            name.toLowerCase().includes(needle) || exchange.secret.toLowerCase().includes(needle),
        )
      : entries;
    emptyFilter.hidden = visible.length > 0;
    itemsWrap.replaceChildren(
      ...visible.map(([name, exchange]) => {
        const status = summaryFor(name);
        const count = relaysUsingExchange(state, name).length;
        const countLabel = count ? `${count} ${count === 1 ? 'relay' : 'relays'}` : 'Unused';
        const item = button('', () => {
          prefs.selected = name;
          for (const node of itemsWrap.querySelectorAll<HTMLElement>('[data-exchange]')) {
            if (node.dataset.exchange === name) node.setAttribute('aria-current', 'true');
            else node.removeAttribute('aria-current');
          }
          renderDetail();
          if (detailSlot.getBoundingClientRect().top >= listCard.getBoundingClientRect().bottom) {
            detailSlot.scrollIntoView?.({ block: 'start' });
            detailSlot.querySelector<HTMLElement>('h2')?.focus({ preventScroll: true });
          }
        });
        item.className = 'provider-list-item';
        item.dataset.exchange = name;
        if (name === prefs.selected) item.setAttribute('aria-current', 'true');

        const nameNode = el('span', name);
        nameNode.className = 'provider-list-name';
        const countNode = el('span', countLabel);
        countNode.className = 'provider-list-count';
        const noteNode = el('span', status.listNote ?? exchange.secret);
        noteNode.className = status.listNoteTone
          ? `provider-list-note provider-list-note-${status.listNoteTone}`
          : 'provider-list-note';

        item.append(statusDot(status.dot), nameNode, countNode, noteNode);
        return item;
      }),
    );
  }

  detailControl.render = renderDetail;
  renderListItems();
  renderDetail();

  const asideNote = el(
    'p',
    'Tokens refresh on demand. Only relays on the allowed origin can use an exchange.',
  );
  asideNote.className = 'exchange-aside-note';
  const sidebar = el('aside', listCard, asideNote);
  const workspace = el('div', sidebar, detailSlot);
  workspace.className = 'provider-workspace';
  body.append(workspace);

  return view;
}
