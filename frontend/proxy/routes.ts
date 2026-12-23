import { type ProxyClient, type ProxyMCPPending, type ProxyState } from '../src/api/proxy-client';
import { unusedAccountsView } from './accounts';
import { nativeProvider, nativeProviders, routeNativeProvider } from './native';
import {
  actions,
  button,
  card,
  disclosure,
  disposeView,
  el,
  registerViewCleanup,
  type UIContext,
} from './dom';
import { providerFamilies, providerGroups, type ProviderGroup } from './provider-groups';
import { clearNativeSetup, providerOnboarding } from './provider-onboarding';
import { providerDetail, type RouteEditorSlot } from './provider-detail';
import { FILTER_THRESHOLD, matchesFilter, providerList } from './provider-list';
import { routeForm } from './route-form';
import { providerForm } from './provider-form';
import { clientDefaults } from './provider-defaults';
import { routePresetPicker } from './route-presets';
import { relayForm } from './relay-form';
import { deleteClientConfigDraft, reconcileClientConfigStore } from './client-config-draft';
import { mcpProviderDetail } from './mcp-detail';
import {
  createMCPPendingPoller,
  getMCPPendingState,
  setMCPNotice,
  setMCPPendingState,
} from './mcp-oauth';
import { mcpDraftComposer, mcpRegisterComposer, mcpSetupUnavailable } from './mcp-setup';

/** Selection survives refreshes, which rebuild the whole view. */
interface ProviderPreferences {
  selected?: string;
  tab: string;
  filter: string;
}
const preferences = new WeakMap<UIContext, ProviderPreferences>();
const DETAIL_ID = 'provider-detail';

/** Providers-only query parameter; other tabs drop it. */
export const providerQueryKey = 'provider';

/** Mirror the selection into the current history entry without adding navigation steps. */
function writeProviderURL(id?: string): void {
  const url = new URL(window.location.href);
  if (id) url.searchParams.set(providerQueryKey, id);
  else url.searchParams.delete(providerQueryKey);
  if (url.href !== window.location.href) window.history.replaceState(window.history.state, '', url);
}

interface FocusTarget {
  group: ProviderGroup;
  tab?: string;
}

/**
 * The provider a refresh's focus key points at: `route:<name>` after a save,
 * `native:<launcher>` after shared native setup, `mcp:<id>[:<tab>]` for MCP.
 */
function focusedProvider(
  groups: ProviderGroup[],
  state: ProxyState,
  focusKey?: string,
): FocusTarget | undefined {
  const [kind, rest] = focusKey?.split(/:(.*)/s) ?? [];
  if (kind === 'route') {
    const group = groups.find((entry) => entry.routes.some((route) => route.name === rest));
    return group ? { group } : undefined;
  }
  if (kind === 'native') {
    const group = groups.find((entry) =>
      entry.routes.some((route) => routeNativeProvider(route, state)?.launcher === rest),
    );
    return group ? { group } : undefined;
  }
  if (kind === 'mcp' && rest) {
    const [id, tab] = rest.split(/:(.*)/s);
    const group = groups.find((entry) => entry.mcp?.id === id);
    return group ? { group, tab: tab || undefined } : undefined;
  }
  return undefined;
}

export function routesView(
  state: ProxyState,
  api: ProxyClient,
  context: UIContext,
  focusKey?: string,
  onURLChange?: () => void,
): HTMLElement {
  reconcileClientConfigStore(context, state);
  const readonly = state.mode === 'file';
  const view = el('div');
  const groups = providerGroups(state);
  const existingPrefs = preferences.get(context);
  const prefs = existingPrefs ?? { tab: 'access', filter: '' };
  preferences.set(context, prefs);
  const previous = prefs.selected;
  // The URL wins so reloads, Back and shared links reopen the same provider.
  const linked = new URL(window.location.href).searchParams.get(providerQueryKey);
  if (groups.some((group) => group.id === linked)) prefs.selected = linked ?? undefined;
  // Only the refresh that renders this view can move the selection, so a plain
  // Refresh (no key) or an unrelated save never jumps to another provider.
  const target = focusedProvider(groups, state, focusKey);
  if (target) {
    if (target.group.id !== previous) {
      prefs.selected = target.group.id;
      prefs.tab = target.tab ?? (target.group.mcp ? 'connection' : 'access');
    } else if (target.tab) {
      prefs.tab = target.tab;
    }
  }
  // Default to the first row the list shows, which is grouped by family.
  const ordered = providerFamilies.flatMap(([family]) =>
    groups.filter((group) => group.family === family),
  );
  const selectedGroup =
    groups.find((group) => group.id === prefs.selected) ?? ordered[0] ?? groups[0];
  const select = (id?: string) => {
    prefs.selected = id;
    writeProviderURL(id);
    onURLChange?.();
  };
  select(selectedGroup?.id);
  if (!existingPrefs && !target?.tab && selectedGroup?.mcp) {
    prefs.tab = 'connection';
  }
  // Never keep a filter that hides the provider just selected for the operator.
  if (
    groups.length < FILTER_THRESHOLD ||
    (selectedGroup && previous !== selectedGroup.id && !matchesFilter(selectedGroup, prefs.filter))
  )
    prefs.filter = '';

  const heading = el('h2', 'Providers');
  heading.tabIndex = -1;
  function summaryText() {
    const count = groups.filter(
      (group) => group.status === 'red' || group.status === 'orange',
    ).length;
    return `${groups.length} ${groups.length === 1 ? 'provider' : 'providers'}${count ? ` · ${count} ${count === 1 ? 'needs' : 'need'} attention` : ''}`;
  }
  const summary = el('p', summaryText());
  const introActions = el('div');
  introActions.className = 'providers-intro-actions';
  const intro = el('section', el('div', heading, summary), introActions);
  if (!groups.length) summary.hidden = true;
  intro.className = 'page-intro providers-intro';
  view.append(intro);

  // The app guards navigation. Within Providers, an operation must not replace
  // a component that is issuing or displaying a show-once client token.
  let tokenOwner: symbol | undefined;
  const operations = new Map<symbol, number>();
  const tokenShown = (owner?: symbol) => {
    if ((tokenOwner || context.hasProtectedToken?.()) && (!owner || tokenOwner !== owner)) {
      context.announce('Finish saving or dismissing the one-time connection details first.');
      return true;
    }
    return false;
  };
  const blocked = (owner?: symbol) => {
    if (tokenShown(owner)) return true;
    if ([...operations.keys()].some((active) => active !== owner)) {
      context.announce('Wait for the current route action to finish.');
      return true;
    }
    return false;
  };
  const componentContext = (): UIContext => {
    const owner = Symbol();
    return {
      ...context,
      sessionScope: context.sessionScope ?? context,
      async run(action, source) {
        if (blocked(owner)) return false;
        operations.set(owner, (operations.get(owner) ?? 0) + 1);
        try {
          return await context.run(action, source);
        } finally {
          const remaining = (operations.get(owner) ?? 1) - 1;
          if (remaining) operations.set(owner, remaining);
          else operations.delete(owner);
        }
      },
      hasProtectedToken: () => !!tokenOwner || !!context.hasProtectedToken?.(),
      protectToken(shown, pending) {
        if (shown) tokenOwner = owner;
        else if (tokenOwner === owner) tokenOwner = undefined;
        else return;
        context.protectToken(shown, pending);
      },
    };
  };

  function focusWithin(node: HTMLElement) {
    node.querySelector<HTMLElement>('h2, [data-focus], button, input')?.focus();
  }

  let pendingMCP: ProxyMCPPending | undefined = getMCPPendingState(context);
  let composing = false;
  let rerenderDetail: (() => void) | undefined;
  let syncSidebarSelection: ((id: string) => void) | undefined;

  function reviewLeaveAllowed(targetGroupID?: string, targetTab?: string): boolean {
    if (pendingMCP?.status !== 'review' || !pendingMCP.id) return true;
    if (targetGroupID === pendingMCP.id && (!targetTab || targetTab === 'connection')) return true;
    return window.confirm(
      'You have a pending MCP sign-in awaiting review. Leave it for now? You can finish or discard it from the server’s Connection tab.',
    );
  }

  const showConnection = (id?: string) => {
    if (id && !composing && !blocked() && groups.some((g) => g.mcp?.id === id)) {
      select(id);
      prefs.tab = 'connection';
      syncSidebarSelection?.(id);
      rerenderDetail?.();
    }
  };
  // Never revert a tracked sign-in to plain "Sign in" without saying why.
  const reportLost = (id: string | undefined, message: string) => {
    setMCPPendingState(context, undefined);
    pendingMCP = undefined;
    if (id) setMCPNotice(context, id, message);
    else context.announce(message);
    showConnection(id);
  };
  const poller = createMCPPendingPoller(
    api,
    context,
    () => view.isConnected,
    (next) => {
      if (next.status === 'error') {
        reportLost(next.id, next.error || 'Sign-in did not complete. No changes were made.');
        return;
      }
      if (next.status === 'waiting' || next.status === 'review') {
        setMCPPendingState(context, next);
        pendingMCP = next;
        showConnection(next.id);
        return;
      }
      const lost = pendingMCP?.status === 'waiting' || pendingMCP?.status === 'review';
      if (!lost) return;
      reportLost(
        pendingMCP?.id,
        next.elsewhere
          ? 'Bridge has this sign-in, but this browser did not send the cookie that links it to this tab, so it cannot be reviewed here. Start sign-in again from this tab.'
          : 'Bridge no longer has a sign-in for this browser. It expired, a newer sign-in replaced it, or your admin session changed. Start sign-in again.',
      );
    },
    (error) => {
      if (pendingMCP?.status !== 'waiting' && pendingMCP?.status !== 'review') return;
      const reason = error instanceof Error && error.message ? ` (${error.message})` : '';
      reportLost(
        pendingMCP.id,
        `Could not check the sign-in status${reason}. Reload this page to check again.`,
      );
    },
  );

  const composer = el('div');
  const editor: RouteEditorSlot = {
    close() {
      this.current?.form.remove();
      this.current = undefined;
    },
  };

  let disposeDetailSlot: (() => void) | undefined;
  registerViewCleanup(view, () => {
    poller.dispose();
    disposeView(composer);
    disposeDetailSlot?.();
  });

  if (readonly) {
    view.append(
      el(
        'p',
        'Routes are file-managed and read-only. Reloading drops incompatible client grants fail-closed.',
      ),
    );
  } else {
    let lastPickerQuery = '';
    // Adding a provider is one focused task. Hide the existing providers (and
    // their own buttons) until it finishes or is cancelled; a successful setup
    // refreshes the page, which rebuilds the full list with the new provider.
    const setComposing = (on: boolean) => {
      composing = on;
      view.classList.toggle('providers-composing', on);
      addButton.hidden = on;
      summary.hidden = !on && !groups.length;
      summary.textContent = on
        ? 'Adding a provider. Your other providers are back when you finish or cancel.'
        : summaryText();
      for (const node of view.children) {
        if (node !== intro && node !== composer && node instanceof HTMLElement) node.hidden = on;
      }
    };

    function openPicker(restoreSearch = false) {
      if (!restoreSearch) lastPickerQuery = '';
      disposeView(composer);
      editor.close();
      setComposing(true);
      const picker = routePresetPicker(
        state.presets ?? [],
        (preset) => {
          if (blocked()) return;
          disposeView(composer);
          const formContext = componentContext();
          if (preset?.family === 'mcp') {
            if (state.mcp_unavailable) {
              composer.replaceChildren(
                mcpSetupUnavailable(
                  state.mcp_unavailable,
                  formContext,
                  () => openPicker(true),
                  close,
                ),
              );
              focusWithin(composer);
              return;
            }
            const draftPanel = mcpDraftComposer(state, api, formContext, {
              onBack: () => openPicker(true),
              onCancel: close,
              onDraftSaved(draft) {
                const registerPanel = mcpRegisterComposer(draft, api, formContext, {
                  onFinishLater() {
                    void formContext.run(() => formContext.refresh(`mcp:${draft.id}:connection`));
                  },
                  onRegistered() {
                    void formContext.run(async () => {
                      await formContext.refresh(`mcp:${draft.id}:connection`);
                      const message = 'Registration saved. No client access.';
                      formContext.announce(message);
                      formContext.toast(message, 'success');
                    });
                  },
                });
                composer.replaceChildren(registerPanel);
                registerPanel.querySelector<HTMLElement>('input, h2')?.focus();
              },
            });
            composer.replaceChildren(draftPanel);
            draftPanel.querySelector<HTMLElement>('input')?.focus();
            return;
          }
          if (preset?.family === 'relay') {
            composer.replaceChildren(card('New relay', relayForm(state, api, formContext, close)));
            composer.querySelector('input')?.focus();
            return;
          }
          const manualForm = () =>
            preset
              ? card(`Set up ${preset.label}`, providerForm(preset, state, api, formContext, close))
              : routeForm(state, api, formContext, close);
          const guided = preset && providerOnboarding(preset, state, api, formContext, close);
          const panel = guided && preset ? card(`Set up ${preset.label}`, guided) : manualForm();
          if (guided && nativeProvider(preset?.account_kind))
            panel.append(actions(button('Cancel', close)));
          const kind = preset?.account_kind;
          const manualAction =
            kind === 'chatgpt' || kind === 'copilot'
              ? 'Import credentials or use a saved account'
              : kind === 'grok' && state.accounts?.some((account) => account.kind === kind)
                ? 'Use a saved account'
                : undefined;
          if (guided && manualAction) {
            panel.append(
              disclosure(
                'Advanced',
                button(manualAction, () => {
                  if (blocked()) return;
                  composer.replaceChildren(manualForm());
                  composer.querySelector('input')?.focus();
                }),
              ),
            );
          }
          composer.replaceChildren(panel);
          if (guided) focusWithin(composer);
          else composer.querySelector('input')?.focus();
        },
        close,
        {
          initialQuery: lastPickerQuery,
          onQueryChange(value) {
            lastPickerQuery = value;
          },
        },
      );
      composer.replaceChildren(picker);
      addButton.setAttribute('aria-expanded', 'true');
      if (restoreSearch) {
        picker.querySelector<HTMLInputElement>('.route-picker-search')?.focus();
      } else {
        focusWithin(composer);
      }
    }

    const addButton = button('Add provider', () => {
      if (blocked() || !reviewLeaveAllowed()) return;
      if (!composer.childElementCount) {
        openPicker(false);
      } else {
        focusWithin(composer);
      }
    });
    function close() {
      if (tokenOwner || context.hasProtectedToken?.()) {
        context.announce('Finish saving or dismissing the one-time connection details first.');
        return;
      }
      lastPickerQuery = '';
      disposeView(composer);
      composer.replaceChildren();
      setComposing(false);
      addButton.setAttribute('aria-expanded', 'false');
      addButton.focus();
    }
    addButton.className = 'primary';
    addButton.setAttribute('aria-expanded', 'false');
    introActions.append(addButton);
    view.append(composer);
  }

  view.append(clientDefaults(state, api, componentContext()));

  // Keep every disclosure containing a show-once token reachable until the
  // operator has copied or dismissed it (including native device launchers).
  view.addEventListener('click', (event) => {
    if (!(event.target instanceof Element)) return;
    const details = event.target.closest('summary')?.parentElement;
    if (
      details instanceof HTMLDetailsElement &&
      details.open &&
      (tokenOwner || context.hasProtectedToken?.())
    ) {
      event.preventDefault();
      context.announce('Finish saving or dismissing the one-time connection details first.');
    }
  });

  if (groups.length) {
    const detailSlot = el('div');
    detailSlot.className = 'provider-detail-slot';
    disposeDetailSlot = () => disposeView(detailSlot);
    const renderDetail = () => {
      const group = groups.find((entry) => entry.id === prefs.selected);
      if (!group) return;
      disposeView(detailSlot);
      const detail = group.mcp
        ? mcpProviderDetail(group, {
            state,
            api,
            context,
            readonly,
            componentContext,
            blocked: () => blocked(),
            tab: prefs.tab,
            pending: pendingMCP,
            onTab(id) {
              if (tokenShown()) return false;
              if (!reviewLeaveAllowed(group.id, id)) return false;
              prefs.tab = id;
              return true;
            },
            onDeleted(id) {
              if (prefs.selected === id) prefs.selected = undefined;
            },
            onOAuthStarted() {
              pendingMCP = getMCPPendingState(context);
              renderDetail();
              poller.startPolling();
            },
            onOAuthChanged() {
              pendingMCP = getMCPPendingState(context);
              poller.stopPolling();
              renderDetail();
            },
          })
        : providerDetail(group, {
            state,
            api,
            context,
            readonly,
            componentContext,
            blocked: () => blocked(),
            editor,
            tab: prefs.tab,
            onHealthChange() {
              summary.textContent = summaryText();
            },
            onTab(id) {
              // Hiding a show-once token behind another tab invites losing it.
              if (tokenShown()) return false;
              prefs.tab = id;
              return true;
            },
            onDeleted(id) {
              deleteClientConfigDraft(context, id);
              if (prefs.selected === id) prefs.selected = undefined;
            },
          });
      detail.id = DETAIL_ID;
      detailSlot.replaceChildren(detail);
    };
    rerenderDetail = renderDetail;

    const list = providerList({
      groups,
      state,
      selected: prefs.selected,
      filter: prefs.filter,
      detailID: DETAIL_ID,
      onSelect(id) {
        if (blocked() || !reviewLeaveAllowed(id)) return false;
        editor.close();
        select(id);
        syncSidebarSelection?.(id);
        renderDetail();
        // Stacked on narrow screens, the detail sits below the list: move there.
        if (detailSlot.getBoundingClientRect().top >= list.getBoundingClientRect().bottom) {
          detailSlot.scrollIntoView?.({ block: 'start' });
          detailSlot.querySelector<HTMLElement>('h2')?.focus({ preventScroll: true });
        }
        return true;
      },
      onFilter(value) {
        prefs.filter = value;
      },
    });
    syncSidebarSelection = (id: string) => {
      for (const item of list.querySelectorAll<HTMLElement>('[data-provider]')) {
        if (item.dataset.provider === id) item.setAttribute('aria-current', 'true');
        else item.removeAttribute('aria-current');
      }
    };
    renderDetail();
    const workspace = el('div', list, detailSlot);
    workspace.className = 'provider-workspace';
    view.append(workspace);
  } else {
    view.append(
      card(
        'Add your first provider',
        el(
          'p',
          readonly
            ? 'No routes are defined in the proxy configuration file.'
            : 'Choose a provider preset or add a custom endpoint. You can set up client access after saving the route.',
        ),
      ),
    );
  }
  // Native sign-ins can outlive their routes; keep each reset reachable.
  if (!readonly) {
    for (const native of nativeProviders) {
      if (!state.accounts?.some((account) => account.kind === native.kind)) continue;
      if (state.routes.some((route) => routeNativeProvider(route, state) === native)) continue;
      const leftovers = card(
        native.label,
        el(
          'p',
          `Removes every ${native.shortName} route, device connection and saved proxy sign-in.`,
        ),
        actions(clearNativeSetup(native, state, api, componentContext())),
      );
      leftovers.classList.add(`${native.launcher}-leftovers`);
      view.append(leftovers);
    }
  }
  if (state.accounts !== undefined) {
    const unused = unusedAccountsView({ state, api, context: componentContext() });
    if (unused) view.append(unused);
  }

  // Resume any in-progress browser OAuth attempt (e.g. after same-tab callback return).
  if (!readonly && (state.mcp?.length ?? 0) > 0) {
    queueMicrotask(() => {
      if (view.isConnected) void poller.checkNow();
    });
  }

  return view;
}
