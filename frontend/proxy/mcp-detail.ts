import {
  ProxyAPIError,
  type ProxyCaller,
  type ProxyClient,
  type ProxyMCPPending,
  type ProxyMCPServer,
  type ProxyMCPTestResult,
  type ProxyState,
} from '../src/api/proxy-client';
import { clipboardButton, selectCopyField } from './clipboard';
import { clientLabel, duplicateSuffixes, lastSeen, sortCallers } from './client-list';
import {
  actions,
  badge,
  button,
  check,
  clearPassword,
  dateTime,
  disclosure,
  el,
  field,
  input,
  submit,
  type UIContext,
} from './dom';
import {
  clearMCPPreviouslyApprovedCaller,
  getMCPNotice,
  getMCPPreviouslyApproved,
  isMCPRotatedInRepair,
  mcpOAuthPanel,
  setMCPNotice,
  setMCPRotatedInRepair,
  startMCPSignIn,
} from './mcp-oauth';
import { copyCodeRow, factRow, mcpIssuerHost, mcpNotice, mcpRegisterComposer } from './mcp-setup';
import {
  mcpStatusSummary,
  providerApproval,
  providerGroups,
  providerName,
  providerTitle,
  type ProviderGroup,
} from './provider-groups';
import { approvalCounts, providerDot } from './provider-list';
import { activateProviderTab, providerTabs, type ProviderTab } from './provider-tabs';

export interface MCPDetailDeps {
  state: ProxyState;
  api: ProxyClient;
  context: UIContext;
  readonly: boolean;
  componentContext: () => UIContext;
  blocked: () => boolean;
  tab: string;
  onTab: (id: string) => boolean;
  onDeleted: (id: string) => void;
  pending?: ProxyMCPPending;
  onOAuthStarted: () => void;
  onOAuthChanged: () => void;
}

function clientCount(count: number): string {
  return `${count} ${count === 1 ? 'client' : 'clients'}`;
}

function activeApprovedCallers(server: ProxyMCPServer, state: ProxyState): ProxyCaller[] {
  const approved = new Set(server.approved);
  return sortCallers(state.callers.filter((caller) => !caller.revoked && approved.has(caller.id)));
}

function otherApprovalsFor(
  caller: ProxyCaller,
  currentServerID: string,
  state: ProxyState,
): string[] {
  const groups = providerGroups(state);
  const names: string[] = [];
  for (const group of groups) {
    if (group.mcp?.id === currentServerID) continue;
    if (providerApproval(group, caller) !== 'none') names.push(providerName(group));
  }
  return names;
}

function suggestDedicatedClientName(server: ProxyMCPServer, state: ProxyState): string {
  const base = `Client · ${server.id}`;
  const existing = new Set(
    state.callers.filter((caller) => !caller.revoked).map((caller) => caller.name.toLowerCase()),
  );
  if (!existing.has(base.toLowerCase())) return base;
  for (let n = 2; ; n++) {
    const candidate = `${base} ${n}`;
    if (!existing.has(candidate.toLowerCase())) return candidate;
  }
}

function identityBlock(server: ProxyMCPServer): HTMLElement {
  const issuerHost = mcpIssuerHost(server.issuer || server.authorization_endpoint);
  const title = el('p', el('strong', server.account), el('span', ' · Your label'));
  title.className = 'mcp-identity-name';
  const note = el(
    'small',
    `Account unverified · ${issuerHost} did not confirm which user signed in.`,
  );
  const scopeText = server.scope
    ? `Reported scopes: ${server.scope}`
    : `Scopes not reported. Check them at ${issuerHost}.`;
  const scope = el('small', scopeText);
  const box = el('div', title, note, scope);
  box.className = 'mcp-identity';
  return box;
}

function connectionDiagram(server: ProxyMCPServer, ready: boolean): HTMLElement {
  const approvedCount = server.approved.length;
  const downstreamActive = ready && approvedCount > 0;
  const clientState = downstreamActive
    ? clientCount(approvedCount)
    : approvedCount
      ? server.status !== 'connected'
        ? 'Blocked'
        : 'Paused by admin'
      : 'No access';
  const bridgeState =
    server.status === 'repair'
      ? 'Secret rejected'
      : server.status === 'blocked'
        ? server.blocked_reason === 'metadata_changed'
          ? 'Metadata changed'
          : server.blocked_reason === 'origin_changed'
            ? 'Origin mismatch'
            : 'Blocked'
        : 'Secret saved';
  const serverState = ready
    ? 'Signed in'
    : server.status === 'reconnect' || server.status === 'repair' || server.status === 'blocked'
      ? 'Unavailable'
      : server.paused
        ? 'Paused'
        : 'Not signed in';

  const node = (label: string, stateText: string) => {
    const box = el('div', el('strong', label), el('small', stateText));
    box.className = 'mcp-flow-node';
    return box;
  };
  const wire = (on: boolean, label: string) => {
    const line = el('div', el('span', label));
    line.className = `mcp-flow-wire ${on ? 'mcp-flow-wire-on' : 'mcp-flow-wire-off'}`;
    return line;
  };

  const diagram = el(
    'div',
    node('MCP client', clientState),
    wire(downstreamActive, 'Bridge token'),
    node('Bridge', bridgeState),
    wire(ready, 'OAuth 2.1'),
    node('MCP server', serverState),
  );
  diagram.className = 'mcp-flow-diagram';
  diagram.setAttribute('aria-label', 'How this connection works');
  return diagram;
}

function termLLMQuickStart(server: ProxyMCPServer, context: UIContext): HTMLElement {
  const infoCommand = `term-llm mcp info ${server.id}`;
  const chatCommand = `term-llm chat --mcp ${server.id}`;
  const hints = el(
    'ul',
    el(
      'li',
      'If a local MCP server already uses the same name, run ',
      el('code', 'term-llm mcp list'),
      ' to see the actual name.',
    ),
    el(
      'li',
      'If the client sets ',
      el('code', 'proxy.providers'),
      ', add ',
      el('code', `mcp:${server.id}`),
      '.',
    ),
  );
  hints.className = 'mcp-quickstart-hints';
  const block = el(
    'div',
    el('h4', 'term-llm quick start'),
    el(
      'p',
      'Approved MCP servers are discovered automatically by term-llm clients already using Bridge. Inspect this server’s tools, or select it explicitly for a chat:',
    ),
    copyCodeRow(infoCommand, 'Copy info command', context, 'MCP info command copied.'),
    copyCodeRow(chatCommand, 'Copy chat command', context, 'MCP chat command copied.'),
    hints,
  );
  block.className = 'mcp-quickstart';
  return block;
}

export function mcpProviderDetail(group: ProviderGroup, deps: MCPDetailDeps): HTMLElement {
  const server = group.mcp!;
  const { state, api, context, readonly, componentContext } = deps;
  const summary = mcpStatusSummary(server);
  const ready = summary.ready;
  const issuerHost = mcpIssuerHost(server.authorization_endpoint || server.issuer);

  if (server.status !== 'repair') {
    setMCPRotatedInRepair(context, server.id, false);
  }

  // ------------------------------------------------------------------ header
  const heading = el('h2', providerName(group));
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
    title.append(status);
  }

  const credentialMeta =
    server.status === 'draft'
      ? 'Draft · Credentials needed'
      : server.account
        ? `Account ${server.account} (unverified)`
        : 'OAuth app saved · Not signed in';
  const metaParts: HTMLElement[] = [el('span', 'MCP'), el('span', credentialMeta)];
  if (server.status !== 'draft' && server.client_url) {
    metaParts.push(el('span', el('code', server.client_url)));
  }
  const meta = el('p', ...metaParts);
  meta.className = 'provider-detail-meta';
  const head = el('div', title, meta);
  head.className = 'provider-detail-head';

  const view = el('section', head);
  view.className = 'provider-detail mcp-detail';
  view.dataset.provider = group.id;
  view.dataset.focus = `mcp:${server.id}`;
  view.setAttribute('aria-label', providerTitle(group));

  const switchTab = (tabID: string) => {
    activateProviderTab(view, tabID);
  };

  async function runConflictSafe(operation: () => Promise<void>, source?: HTMLElement) {
    const ctx = componentContext();
    await ctx.run(async () => {
      try {
        await operation();
      } catch (error) {
        if (error instanceof ProxyAPIError && error.status === 409) {
          try {
            await ctx.refresh(`mcp:${server.id}`);
          } catch {
            // Keep original 409 error visible.
          }
        }
        throw error;
      }
    }, source);
  }

  // ------------------------------------------------------- Tab 1: Connection
  function connectionPanel(): HTMLElement {
    const panel = el('div');
    panel.className = 'provider-section mcp-section';

    if (server.status === 'draft') {
      const renderDraftSummary = () => {
        const facts = el(
          'dl',
          factRow('Upstream', el('code', server.url)),
          factRow('Issuer', el('code', server.issuer)),
          factRow(
            'Redirect URL',
            copyCodeRow(server.callback, 'Copy redirect URL', context, 'Redirect URL copied.'),
          ),
        );
        facts.className = 'mcp-facts';
        const parts: HTMLElement[] = [
          mcpNotice(
            'info',
            el(
              'p',
              'Draft saved. No client can connect yet. This redirect URL stays the same when you reopen setup.',
            ),
          ),
          el('h3', 'Register your OAuth app'),
          el(
            'p',
            `Copy the redirect URL to ${issuerHost}, then finish setup with your client ID and secret.`,
          ),
          facts,
        ];
        if (!readonly) {
          const finish = button('Finish registration', () => {
            if (deps.blocked()) return;
            const formContext = componentContext();
            const registerView = mcpRegisterComposer(server, api, formContext, {
              onFinishLater: () => {
                renderDraftSummary();
              },
              onRegistered: () => {
                void formContext.run(async () => {
                  await formContext.refresh(`mcp:${server.id}:connection`);
                  const msg = 'Registration saved. No client access.';
                  formContext.announce(msg);
                  formContext.toast(msg, 'success');
                });
              },
            });
            panel.replaceChildren(registerView);
            registerView.querySelector<HTMLElement>('input, h2')?.focus();
          });
          finish.className = 'primary';

          const deleteDraft = button('Delete draft…', () => {
            if (deps.blocked()) return;
            if (
              !window.confirm(
                `Delete draft ${server.id}? Its reserved redirect URL will be discarded.`,
              )
            )
              return;
            void runConflictSafe(async () => {
              await api.mcpDelete(server.id, server.version);
              deps.onDeleted(server.id);
              await context.refresh();
              context.announce(`Deleted draft ${server.id}.`);
            }, deleteDraft);
          });
          deleteDraft.className = 'danger';
          parts.push(actions(finish, deleteDraft));
        }
        panel.replaceChildren(...parts);
      };
      renderDraftSummary();
      return panel;
    }

    const parts: HTMLElement[] = [];

    if (server.paused && server.status !== 'connected') {
      const openSettings = button('Open Settings', () => switchTab('settings'));
      openSettings.className = 'mcp-link-button';
      parts.push(
        mcpNotice(
          'warn',
          el(
            'p',
            'Paused by admin. After resolving the connection issue below, resume access in ',
            openSettings,
            '.',
          ),
        ),
      );
    }

    const noticeText = getMCPNotice(context, server.id);
    if (noticeText) {
      parts.push(mcpNotice('warn', el('p', noticeText)));
    }

    const oauthBox = mcpOAuthPanel({
      server,
      state,
      api,
      context: componentContext(),
      pending: deps.pending,
      onChanged: deps.onOAuthChanged,
    });
    if (oauthBox) parts.push(oauthBox);

    const rotateSlot = el('div');
    const openRotateForm = () => {
      if (deps.blocked()) return;
      const secretInput = input('', 'password');
      secretInput.maxLength = 8192;
      secretInput.autocomplete = 'off';
      secretInput.required = true;
      const err = el('p');
      err.className = 'mcp-inline-error';
      err.setAttribute('role', 'alert');

      const form = el(
        'form',
        el('h3', 'Replace the OAuth client secret'),
        el(
          'p',
          `Update the application at ${issuerHost} first. Only the secret for ${server.id} changes. This is not a new sign-in.`,
        ),
        ...(server.status === 'repair'
          ? [
              mcpNotice(
                'warn',
                el(
                  'p',
                  'Calls remain blocked until Bridge verifies the replacement with a token refresh.',
                ),
              ),
            ]
          : []),
        field(
          'New client secret',
          secretInput,
          'Write-only. Bridge uses it at its next token exchange.',
        ),
        err,
      );
      form.className = 'mcp-inline-panel';
      form.noValidate = true;

      const cancelRotate = button('Cancel', () => {
        clearPassword(secretInput);
        rotateSlot.replaceChildren();
      });
      const saveRotate = submit(
        form,
        componentContext(),
        async () => {
          err.textContent = '';
          const value = secretInput.value;
          if (!value.trim()) {
            err.textContent = 'Enter the replacement client secret.';
            secretInput.focus();
            return;
          }
          clearPassword(secretInput);
          try {
            await api.mcpRotate(server.id, server.version, value);
          } catch (error) {
            if (error instanceof ProxyAPIError && error.status === 409) {
              try {
                await context.refresh(`mcp:${server.id}:connection`);
              } catch {
                // Keep original 409 error visible.
              }
            }
            throw error;
          }
          if (server.status === 'repair') {
            setMCPRotatedInRepair(context, server.id, true);
          }
          await context.refresh(`mcp:${server.id}:connection`);
          const message =
            server.status === 'repair'
              ? server.account
                ? 'Client secret replaced. Run Check refresh to verify and restore access.'
                : 'Client secret replaced. Sign in to verify it.'
              : 'Client secret replaced.';
          context.announce(message);
          context.toast(message, 'success');
        },
        'Save replacement secret',
      );
      form.append(actions(cancelRotate, saveRotate));
      rotateSlot.replaceChildren(form);
      secretInput.focus();
    };

    const runRefreshCheck = (source: HTMLButtonElement) => {
      if (deps.blocked()) return;
      void runConflictSafe(async () => {
        await api.mcpRefresh(server.id, server.version);
        setMCPRotatedInRepair(context, server.id, false);
        await context.refresh(`mcp:${server.id}:connection`);
        const message = server.paused
          ? 'Refresh succeeded. Still paused by admin.'
          : 'Refresh succeeded. Existing approvals restored.';
        context.announce(message);
        context.toast(message, 'success');
      }, source);
    };

    const runStartLogin = (source: HTMLButtonElement) => {
      if (deps.blocked()) return;
      void runConflictSafe(async () => {
        await startMCPSignIn(server, api, componentContext(), deps.onOAuthStarted);
      }, source);
    };

    const nextBox = (headingText: string, description: string, ...buttons: HTMLButtonElement[]) => {
      const box = el(
        'div',
        el('div', el('h3', headingText), el('p', description)),
        ...(buttons.length ? [actions(...buttons)] : []),
      );
      box.className = 'mcp-next-action';
      return box;
    };

    if (!oauthBox) {
      const flowBox = el('div', connectionDiagram(server, ready));
      flowBox.className = 'mcp-flow-box';

      if (server.status === 'blocked') {
        const blockedTitle =
          server.blocked_reason === 'metadata_changed'
            ? 'OAuth metadata changed'
            : server.blocked_reason === 'origin_changed'
              ? 'Public origin changed'
              : 'Registration blocked';
        const blockedDesc =
          server.blocked_reason === 'metadata_changed'
            ? 'The authorization server’s published OAuth metadata no longer matches this registration’s pinned endpoints. Review the server’s metadata, then delete and recreate this registration if you trust the new endpoints.'
            : server.blocked_reason === 'origin_changed'
              ? `Bridge’s current public HTTPS origin no longer matches this registration’s callback (${server.callback}). Restore the original origin or delete and recreate this server.`
              : 'This registration is blocked because the public origin or OAuth metadata no longer matches what was pinned. Restore the original configuration or delete and recreate this server.';
        flowBox.append(nextBox(blockedTitle, blockedDesc));
      } else if (server.paused && server.status === 'connected') {
        const manage = button('Manage pause', () => switchTab('settings'));
        manage.className = 'primary';
        flowBox.append(
          nextBox(
            'Paused by admin',
            `No calls can go through. ${clientCount(server.approved.length)} still assigned.`,
            ...(readonly ? [] : [manage]),
          ),
        );
      } else if (server.status === 'repair') {
        const rotated = isMCPRotatedInRepair(context, server.id);
        const repairButtons: HTMLButtonElement[] = [];
        if (!readonly) {
          if (server.account && rotated) {
            const checkRefresh = button('Check refresh', () => runRefreshCheck(checkRefresh));
            checkRefresh.className = 'primary';
            const replaceAgain = button('Replace secret…', openRotateForm);
            repairButtons.push(checkRefresh, replaceAgain);
          } else if (server.account) {
            const repair = button('Repair secret', openRotateForm);
            repair.className = 'primary';
            const checkRefresh = button('Check refresh', () => runRefreshCheck(checkRefresh));
            repairButtons.push(repair, checkRefresh);
          } else {
            const repair = button('Repair secret', openRotateForm);
            repair.className = 'primary';
            repairButtons.push(repair);
          }
        }
        flowBox.append(
          nextBox(
            server.account && rotated ? 'Check the replacement' : 'Client secret rejected',
            server.account
              ? rotated
                ? 'Access remains blocked until Bridge refreshes the sign-in using the replacement secret.'
                : 'Access is blocked. Replace the app secret on Bridge, then run Check refresh to restore access.'
              : 'Update the app secret before signing in.',
            ...repairButtons,
          ),
        );
      } else if (server.status === 'reconnect') {
        const reconnect = button('Reconnect', () => runStartLogin(reconnect));
        reconnect.className = 'primary';
        flowBox.append(
          nextBox(
            'Sign-in expired',
            `Access is blocked for ${clientCount(server.approved.length)}. Reconnect and approve each client again.`,
            ...(readonly ? [] : [reconnect]),
          ),
        );
      } else if (server.status === 'signin') {
        const signIn = button(noticeText ? 'Retry sign-in' : 'Sign in', () =>
          runStartLogin(signIn),
        );
        signIn.className = 'primary';
        flowBox.append(
          nextBox(
            'Connect your account',
            `All approved clients will use the account you choose. Sign in through ${issuerHost}. Signing in alone grants no client access.`,
            ...(readonly ? [] : [signIn]),
          ),
        );
      } else {
        const manage = button(server.approved.length ? 'Manage access' : 'Set up a client', () =>
          switchTab('access'),
        );
        manage.className = 'primary';
        flowBox.append(
          nextBox(
            `${server.account || 'Signed in'} · Your label`,
            `Account unverified · ${server.approved.length ? `${clientCount(server.approved.length)} approved.` : 'No clients have access yet.'}`,
            manage,
          ),
        );
      }

      parts.push(flowBox);
    }

    parts.push(rotateSlot);

    if (server.account) {
      parts.push(identityBlock(server));
    }

    const clientURLSection = el(
      'div',
      el('h3', 'Client URL'),
      copyCodeRow(server.client_url, 'Copy Bridge client URL', context, 'Client URL copied.'),
    );
    clientURLSection.className = 'mcp-subsection';
    parts.push(clientURLSection);

    const secretCell = el('span', 'Write-only · OAuth only');
    if (!readonly) {
      const rotateBtn = button('Replace secret…', openRotateForm);
      rotateBtn.className = 'mcp-inline-button';
      secretCell.append(' ', rotateBtn);
    }

    const oauthFacts = el(
      'dl',
      factRow('Upstream only', el('code', server.url)),
      factRow('Issuer', el('code', server.issuer)),
      factRow('Sign-in URL', el('code', server.authorization_endpoint)),
      factRow('Token URL', el('code', server.token_endpoint)),
      factRow('Client auth', el('code', server.auth_method)),
      factRow('Flow', 'Authorization code · PKCE S256'),
      factRow('Client ID', el('code', server.client_id)),
      factRow('Client secret', secretCell),
      factRow(
        'Redirect URL',
        copyCodeRow(server.callback, 'Copy redirect URL', context, 'Redirect URL copied.'),
      ),
    );
    oauthFacts.className = 'mcp-facts';
    const appSection = el('div', el('h3', 'OAuth application'), oauthFacts);
    appSection.className = 'mcp-subsection';
    parts.push(appSection);

    if (server.account && !readonly && !oauthBox) {
      const bottomButtons: HTMLButtonElement[] = [];
      if (server.status === 'connected' && !server.paused) {
        const signInAgain = button('Sign in again', () => runStartLogin(signInAgain));
        bottomButtons.push(signInAgain);
      }
      const disconnect = button('Disconnect…', () => confirmDisconnect(disconnect));
      disconnect.className = 'danger';
      bottomButtons.push(disconnect);
      parts.push(actions(...bottomButtons));
    }

    panel.replaceChildren(...parts);
    return panel;
  }

  // ------------------------------------------------------- Tab 2: Access
  function accessPanel(): HTMLElement {
    let currentState = state;
    let currentServer = server;
    let tokenShown = false;

    const panel = el('div');
    panel.className = 'provider-section mcp-section';
    const accessContext = componentContext();

    function tokenGuard(message: string): boolean {
      if (!accessContext.hasProtectedToken?.()) return false;
      accessContext.announce(message);
      return true;
    }

    function showOneTimeToken(tokenValue: string, clientName: string) {
      tokenShown = true;
      const tokenInput = input(tokenValue);
      tokenInput.readOnly = true;
      tokenInput.className = 'caller-token';
      tokenInput.spellcheck = false;

      const copyRaw = clipboardButton('Copy bearer token', accessContext, {
        read: () => tokenInput.value,
        copied: 'Bearer token copied. Store it safely before closing.',
        fallback: () => selectCopyField(tokenInput),
        unavailable: 'Copy the selected bearer token manually.',
      });
      copyRaw.className = 'primary';

      const copyHeader = clipboardButton('Copy Authorization header', accessContext, {
        read: () => (tokenInput.value ? `Authorization: Bearer ${tokenInput.value}` : undefined),
        copied: 'Authorization header copied. Store it safely before closing.',
        empty: 'Client token is no longer available.',
        fallback: () => selectCopyField(tokenInput),
        unavailable: 'Copy the bearer token and prefix it with "Authorization: Bearer ".',
      });

      const [savedLabel, savedCheckbox] = check('I saved this client token', false);
      const done = button('Done', () => {
        if (!savedCheckbox.checked) {
          accessContext.announce('Confirm that you saved the one-time token before closing.');
          return;
        }
        void accessContext.run(async () => {
          tokenInput.value = '';
          accessContext.protectToken(false);
          tokenShown = false;
          try {
            await accessContext.refresh(`mcp:${currentServer.id}:config`);
          } catch (error) {
            if (error instanceof ProxyAPIError && error.status === 401) throw error;
            renderAccess();
            accessContext.announce('Token cleared. Refresh state to view updated client list.');
          }
        }, done);
      });
      done.className = 'primary';
      done.disabled = true;
      savedCheckbox.addEventListener('change', () => {
        done.disabled = !savedCheckbox.checked;
      });

      const rawRow = el('div', field('Bearer token (raw)', tokenInput), copyRaw);
      rawRow.className = 'token-copy-row';

      const headerCode = el('code', 'Authorization: Bearer <bridge-token>');
      const headerRow = el('div', headerCode, copyHeader);
      headerRow.className = 'mcp-copy-row';

      const tokenCard = el(
        'section',
        el('h3', `Copy client token for ${clientName}`),
        mcpNotice(
          'warn',
          el(
            'p',
            'Shown once. Save it securely before closing or leaving. If lost, revoke this client under Clients and create a replacement.',
          ),
        ),
        el('h4', 'Streamable HTTP URL'),
        copyCodeRow(
          currentServer.client_url,
          'Copy Bridge client URL',
          accessContext,
          'Client URL copied.',
        ),
        el('h4', 'Authentication (same Bridge token)'),
        el(
          'p',
          'Use the raw token in a bearer-token field, or copy the full Authorization header for clients with custom headers. Never embed tokens in persistent snippets or URLs.',
        ),
        rawRow,
        headerRow,
        savedLabel,
        actions(done),
      );
      tokenCard.className = 'mcp-token-panel';
      panel.replaceChildren(tokenCard);
      tokenInput.focus();
    }

    function renderAccess() {
      if (tokenShown) return;
      const currentSummary = mcpStatusSummary(currentServer);
      const isReady = currentSummary.ready;
      const suffixes = duplicateSuffixes(currentState.callers);
      const approved = activeApprovedCallers(currentServer, currentState);
      const approvedIDs = new Set(currentServer.approved);
      const eligibleExisting = sortCallers(
        currentState.callers.filter((caller) => !caller.revoked && !approvedIDs.has(caller.id)),
      );
      const previousIDs = new Set(getMCPPreviouslyApproved(context, currentServer.id));
      const previouslyApproved = eligibleExisting.filter((caller) => previousIDs.has(caller.id));

      const parts: HTMLElement[] = [el('h3', 'Client access')];
      if (currentServer.account) parts.push(identityBlock(currentServer));

      const actionSlot = el('div');

      function openApproveExistingConfirm(caller: ProxyCaller) {
        if (deps.blocked()) return;
        const name = clientLabel(caller, suffixes);
        const others = otherApprovalsFor(caller, currentServer.id, currentState);
        const form = el(
          'form',
          el('h4', `Approve ${name}?`),
          el(
            'p',
            `Give ${name} access to ${currentServer.id} using its existing token. You cannot view that token again.`,
          ),
          identityBlock(currentServer),
          ...(others.length
            ? [
                mcpNotice(
                  'warn',
                  el(
                    'p',
                    `This token also grants access to: ${others.join(', ')}. Avoid using a broad token on a shared site.`,
                  ),
                ),
              ]
            : []),
          mcpNotice(
            'warn',
            el(
              'p',
              'All users and agents sharing this token act as the same account. It grants every available tool, including future tools and permitted writes.',
            ),
          ),
        );
        form.className = 'mcp-inline-panel';
        const cancelApprove = button('Cancel', () => actionSlot.replaceChildren());
        const confirmApprove = submit(
          form,
          accessContext,
          async () => {
            if (tokenGuard('Save or dismiss the open one-time token before approving a client.'))
              return;
            try {
              await api.mcpApprove(currentServer.id, currentServer.version, { caller: caller.id });
            } catch (error) {
              if (error instanceof ProxyAPIError && error.status === 409) {
                try {
                  await accessContext.refresh(`mcp:${currentServer.id}:access`);
                } catch {
                  // Keep original 409 error visible.
                }
              }
              throw error;
            }
            clearMCPPreviouslyApprovedCaller(context, currentServer.id, caller.id);
            await accessContext.refresh(`mcp:${currentServer.id}:access`);
            const msg = `Approved ${name} for ${currentServer.id}. Existing token unchanged.`;
            accessContext.announce(msg);
            accessContext.toast(msg, 'success');
          },
          'Approve client',
        );
        form.append(actions(cancelApprove, confirmApprove));
        actionSlot.replaceChildren(form);
        confirmApprove.focus();
      }

      function openCreateDedicatedForm() {
        if (deps.blocked()) return;
        const nameInput = input(suggestDedicatedClientName(currentServer, currentState));
        nameInput.maxLength = 80;
        nameInput.required = true;
        const err = el('p');
        err.className = 'mcp-inline-error';
        err.setAttribute('role', 'alert');

        const form = el(
          'form',
          el('h4', 'Create dedicated client'),
          el(
            'p',
            `Give one application access only to ${currentServer.id}. This creates a new revocable Bridge token.`,
          ),
          identityBlock(currentServer),
          field('Client name', nameInput),
          mcpNotice(
            'warn',
            el(
              'p',
              'All users and agents sharing this token act as the same account. It grants every available tool, including future tools and permitted writes.',
            ),
          ),
          err,
        );
        form.className = 'mcp-inline-panel';
        form.noValidate = true;

        const cancelCreate = button('Cancel', () => actionSlot.replaceChildren());
        const createBtn = submit(
          form,
          accessContext,
          async () => {
            err.textContent = '';
            if (tokenGuard('Save or dismiss the open one-time token before creating a client.'))
              return;
            const requested = nameInput.value.trim();
            if (!requested) {
              err.textContent = 'Enter a client name.';
              nameInput.focus();
              return;
            }
            accessContext.protectToken(true, true);
            let issued = false;
            try {
              const result = await api.mcpApprove(currentServer.id, currentServer.version, {
                name: requested,
              });
              if (result.token) {
                issued = true;
                accessContext.protectToken(true);
                showOneTimeToken(result.token, requested);
                try {
                  const latest = await accessContext.refresh(undefined, true);
                  if (latest) {
                    currentState = latest;
                    const updated = latest.mcp?.find((s) => s.id === currentServer.id);
                    if (updated) currentServer = updated;
                  }
                  accessContext.announce(
                    `Created dedicated client ${requested}. Copy the token now; it is shown once.`,
                  );
                } catch (error) {
                  if (error instanceof ProxyAPIError && error.status === 401) throw error;
                  accessContext.announce(
                    'Client created. Save or dismiss the token now; state refresh is unavailable.',
                  );
                }
              } else {
                accessContext.protectToken(false);
                await accessContext.refresh(`mcp:${currentServer.id}:access`);
              }
            } catch (error) {
              if (!issued) {
                accessContext.protectToken(false);
                if (error instanceof ProxyAPIError && error.status === 409) {
                  try {
                    await accessContext.refresh(`mcp:${currentServer.id}:access`);
                  } catch {
                    // Keep original 409 error visible.
                  }
                }
              }
              throw error;
            } finally {
              if (!issued) accessContext.protectToken(false);
            }
          },
          'Create and approve',
        );
        form.append(actions(cancelCreate, createBtn));
        actionSlot.replaceChildren(form);
        nameInput.focus();
      }

      function openExistingChooser() {
        if (deps.blocked()) return;
        const list = el('ul');
        list.className = 'route-access-clients';
        for (const caller of eligibleExisting) {
          const name = clientLabel(caller, suffixes);
          const others = otherApprovalsFor(caller, currentServer.id, currentState);
          const metaText = others.length
            ? `Also approved for ${others.join(', ')}`
            : 'Token already issued';
          const approveBtn = button('Approve…', () => openApproveExistingConfirm(caller));
          approveBtn.setAttribute('aria-label', `Approve ${name}`);
          const row = el(
            'li',
            el('span', el('strong', name)),
            el('small', metaText),
            actions(approveBtn),
          );
          row.className = 'route-access-client';
          list.append(row);
        }
        const closeChooser = button('Cancel', () => actionSlot.replaceChildren());
        const chooser = el(
          'div',
          el('h4', 'Choose an existing client'),
          el(
            'p',
            'Prefer a dedicated token for a shared service. Any other approvals on an existing token remain usable.',
          ),
          list,
          actions(closeChooser),
        );
        chooser.className = 'mcp-inline-panel';
        actionSlot.replaceChildren(chooser);
      }

      if (isReady && !readonly) {
        parts.push(
          el(
            'p',
            'Every approved client can use this account’s current and future tools, including permitted writes.',
          ),
        );
        const createDedicated = button('Create dedicated client', openCreateDedicatedForm);
        createDedicated.className = 'primary';
        const topButtons: HTMLButtonElement[] = [createDedicated];
        if (eligibleExisting.length) {
          topButtons.push(button('Use existing client…', openExistingChooser));
        }
        parts.push(actions(...topButtons), actionSlot);
      } else if (!isReady) {
        const goFix = button(
          currentServer.paused && currentServer.status === 'connected'
            ? 'Manage pause'
            : 'Open Connection',
          () =>
            switchTab(
              currentServer.paused && currentServer.status === 'connected'
                ? 'settings'
                : 'connection',
            ),
        );
        goFix.className = 'mcp-link-button';
        parts.push(mcpNotice('warn', el('p', 'No calls can go through. ', goFix)));
      }

      if (isReady && !readonly && previouslyApproved.length) {
        const prevList = el('ul');
        prevList.className = 'route-access-clients';
        for (const caller of previouslyApproved) {
          const name = clientLabel(caller, suffixes);
          const reapprove = button('Approve…', () => openApproveExistingConfirm(caller));
          reapprove.setAttribute('aria-label', `Reapprove ${name}`);
          const row = el(
            'li',
            el('span', el('strong', name)),
            el('small', 'Token already issued'),
            actions(reapprove),
          );
          row.className = 'route-access-client';
          prevList.append(row);
        }
        const prevBox = el(
          'div',
          el('h4', 'Previously approved'),
          el(
            'p',
            'These clients lost access when the sign-in changed. Review each one individually to reuse its existing token.',
          ),
          prevList,
        );
        prevBox.className = 'mcp-inline-panel';
        parts.push(prevBox);
      }

      const currentHeading = el('h4', 'Approved clients');
      if (approved.length) {
        const countBadge = el('span', String(approved.length));
        countBadge.className = 'route-access-count';
        currentHeading.append(' ', countBadge);
        const list = el('ul');
        list.className = 'route-access-clients';
        for (const caller of approved) {
          const name = clientLabel(caller, suffixes);
          const statusChip = isReady
            ? badge('Approved', 'ok')
            : badge(currentSummary.reason, currentSummary.status === 'red' ? 'down' : 'warn');
          const nameSpan = el('span', el('strong', name), ' ', statusChip);
          nameSpan.className = 'route-access-name';
          const seen = el('small', `Last seen ${lastSeen(caller.last_used)}`);
          seen.title = caller.last_used ? dateTime(caller.last_used) : 'Never used';
          const rowParts: HTMLElement[] = [nameSpan, seen];
          if (!readonly) {
            const remove = button('Remove…', () => {
              if (tokenGuard('Save or dismiss the open one-time token before removing access.'))
                return;
              if (
                !window.confirm(
                  `Remove ${name}’s access to ${currentServer.id}? The upstream account and other clients remain intact.`,
                )
              )
                return;
              void runConflictSafe(async () => {
                await api.mcpRemove(currentServer.id, currentServer.version, caller.id);
                await accessContext.refresh(`mcp:${currentServer.id}:access`);
                accessContext.announce(`Removed ${name}’s access to ${currentServer.id}.`);
              }, remove);
            });
            remove.className = 'danger route-access-remove';
            remove.setAttribute('aria-label', `Remove ${name}’s access to ${currentServer.id}`);
            rowParts.push(actions(remove));
          }
          const item = el('li', ...rowParts);
          item.className = 'route-access-client';
          list.append(item);
        }
        parts.push(currentHeading, list);
        const instructionsBtn = button('Client setup instructions', () => switchTab('config'));
        const requestsBtn = button('View requests', () =>
          context.navigate('Requests', `provider:${currentServer.id}`),
        );
        parts.push(actions(instructionsBtn, requestsBtn));
      } else {
        const empty = el('p', 'No clients approved.');
        empty.className = 'route-access-empty';
        parts.push(currentHeading, empty);
      }

      panel.replaceChildren(...parts);
    }

    renderAccess();
    return panel;
  }

  // ------------------------------------------------------- Tab 3: Client config
  function clientConfigPanel(): HTMLElement {
    const approved = activeApprovedCallers(server, state);
    const suffixes = duplicateSuffixes(state.callers);
    const names = approved.map((caller) => clientLabel(caller, suffixes)).join(', ');

    const statusBanner =
      ready && approved.length
        ? mcpNotice('good', el('p', `Approved: ${names}.`))
        : mcpNotice(
            'warn',
            el(
              'p',
              'Calls are blocked. ',
              (() => {
                const go = button(ready ? 'Approve a client' : 'Open Connection', () =>
                  switchTab(ready ? 'access' : 'connection'),
                );
                go.className = 'mcp-link-button';
                return go;
              })(),
            ),
          );

    const authFacts = el(
      'dl',
      factRow('Bearer token field', 'Paste the raw Bridge token without a prefix.'),
      factRow('Custom header', el('code', 'Authorization: Bearer <bridge-token>')),
    );
    authFacts.className = 'mcp-facts';

    const panel = el(
      'div',
      el('h3', 'Connect a client'),
      el('p', 'Clients use their own Bridge tokens. Existing tokens cannot be shown again.'),
      statusBanner,
      ...(ready && approved.length ? [termLLMQuickStart(server, context)] : []),
      el('h4', 'Streamable HTTP URL'),
      copyCodeRow(server.client_url, 'Copy Bridge client URL', context, 'Client URL copied.'),
      el('h4', 'Authentication'),
      el(
        'p',
        'Choose the format your client accepts. These are two ways to send the same Bridge token, not two credentials.',
      ),
      authFacts,
      mcpNotice(
        'warn',
        el(
          'p',
          'Use only the Bridge token. Each user sharing the client acts as the same upstream account. Never embed tokens in persistent snippets, URLs, or browser storage.',
        ),
      ),
      el('p', 'Test the URL from your MCP client. Upstream sign-in and refresh stay on Bridge.'),
      disclosure(
        'Check a token or replace a lost one',
        el(
          'p',
          'With the client’s bearer header, send ',
          el('code', 'GET /_proxy/client/v1/whoami'),
          ' on this Bridge origin to check the client identity and assigned routes (not upstream health). If a token was lost, revoke the client under Clients and create a replacement.',
        ),
      ),
    );
    panel.className = 'provider-section mcp-section';
    return panel;
  }

  // ------------------------------------------------------- Tab 4: Test
  function testPanel(): HTMLElement {
    const resultSlot = el('div');
    const panel = el(
      'div',
      el('h3', 'Test the upstream connection'),
      el(
        'p',
        'Check server capabilities and list advertised tools if available. This runs no tools and does not verify a client’s token.',
      ),
    );
    panel.className = 'provider-section mcp-section';

    if (!ready) {
      const goFix = button(
        server.paused && server.status === 'connected' ? 'Manage pause' : 'Open Connection',
        () => switchTab(server.paused && server.status === 'connected' ? 'settings' : 'connection'),
      );
      goFix.className = 'mcp-link-button';
      panel.append(mcpNotice('warn', el('p', 'A working sign-in is required. ', goFix)));
      return panel;
    }

    function renderResult(result: ProxyMCPTestResult) {
      const capsText = result.capabilities.length
        ? `Capabilities: ${result.capabilities.join(', ')}`
        : 'No optional capabilities advertised';
      const summaryParts = [
        el('strong', 'Connection verified'),
        result.protocol ? ` · MCP ${result.protocol}` : '',
        ` · ${capsText}`,
      ];
      const parts: HTMLElement[] = [mcpNotice('good', el('p', ...summaryParts))];
      if (result.tools.length) {
        const list = el('div', ...result.tools.map((tool) => el('code', tool)));
        list.className = 'mcp-tool-list';
        const titleText = `Advertised tools (${result.tools.length}${result.partial ? ', partial preview' : ''})`;
        const toolsDetail = disclosure(
          titleText,
          list,
          ...(result.partial
            ? [el('p', 'Partial list shown; the server may advertise additional tools.')]
            : []),
        );
        toolsDetail.open = true;
        parts.push(toolsDetail);
      } else {
        parts.push(el('p', 'No tools advertised. A server with no tools can still be healthy.'));
      }
      const viewConfig = button('View client config', () => switchTab('config'));
      viewConfig.className = 'mcp-link-button';
      const viewRequests = button('View requests', () =>
        context.navigate('Requests', `route:${server.id}`),
      );
      viewRequests.className = 'mcp-link-button';
      parts.push(el('p', 'Verify the client separately. ', viewConfig, ' · ', viewRequests));
      resultSlot.replaceChildren(...parts);
    }

    const runTest = button('Test connection', () => {
      void runConflictSafe(async () => {
        const result = await api.mcpTest(server.id, server.version);
        renderResult(result);
        context.announce(
          result.tools.length
            ? `Connection verified (${result.protocol || 'MCP'}). ${result.tools.length} advertised ${result.tools.length === 1 ? 'tool' : 'tools'}.`
            : `Connection verified (${result.protocol || 'MCP'}). No tools advertised.`,
        );
      }, runTest);
    });
    runTest.className = 'primary';

    panel.append(identityBlock(server), actions(runTest), resultSlot);
    return panel;
  }

  // ------------------------------------------------------- Tab 5: Settings
  function confirmDisconnect(source: HTMLButtonElement) {
    if (deps.blocked()) return;
    const approved = activeApprovedCallers(server, state);
    const suffixes = duplicateSuffixes(state.callers);
    const names = approved.map((caller) => clientLabel(caller, suffixes)).join(', ');
    const message = approved.length
      ? `Disconnect ${server.id}? This removes the saved sign-in and clears approvals for ${names}. The OAuth application secret stays on Bridge.`
      : `Disconnect ${server.id}? This removes the saved sign-in. The OAuth application secret stays on Bridge.`;
    if (!window.confirm(message)) return;
    void runConflictSafe(async () => {
      await api.mcpDisconnect(server.id, server.version);
      setMCPNotice(context, server.id, undefined);
      await context.refresh(`mcp:${server.id}:connection`);
      context.announce(`Disconnected ${server.id}.`);
    }, source);
  }

  function settingsPanel(): HTMLElement {
    const panel = el('div');
    panel.className = 'provider-section mcp-section';

    const labelInput = input(server.label);
    labelInput.maxLength = 65;
    labelInput.required = true;
    const labelForm = el('form', el('h3', 'Server settings'), field('Display label', labelInput));
    labelForm.className = 'provider-label-form';
    submit(
      labelForm,
      componentContext(),
      async () => {
        const nextLabel = labelInput.value.trim();
        if (!nextLabel) throw new Error('Enter a display label.');
        try {
          await api.mcpLabel(server.id, server.version, nextLabel);
        } catch (error) {
          if (error instanceof ProxyAPIError && error.status === 409) {
            try {
              await context.refresh(`mcp:${server.id}:settings`);
            } catch {
              // Keep original 409 error visible.
            }
          }
          throw error;
        }
        await context.refresh(`mcp:${server.id}:settings`);
        context.announce('Label updated.');
        context.toast('Label updated.', 'success');
      },
      'Save label',
    );
    panel.append(
      labelForm,
      el(
        'p',
        'The server ID, destination URL and OAuth registration are fixed. For a new client ID, create a new registration. Reusing this ID after deletion creates a new redirect URL and no approvals.',
      ),
    );

    const approved = activeApprovedCallers(server, state);
    const suffixes = duplicateSuffixes(state.callers);
    const affectedNames = approved.map((caller) => clientLabel(caller, suffixes)).join(', ');

    if (server.status !== 'draft') {
      if (server.paused && server.status !== 'connected') {
        const goConn = button('Open Connection', () => switchTab('connection'));
        goConn.className = 'mcp-link-button';
        panel.append(
          mcpNotice('warn', el('p', 'Resolve the connection error before resuming. ', goConn)),
        );
      } else if (server.paused || server.status === 'connected') {
        const pauseBtn = button(server.paused ? 'Resume' : 'Pause…', () => {
          if (deps.blocked()) return;
          if (!server.paused) {
            const msg = approved.length
              ? `Pause access to ${server.id}? Calls from ${affectedNames} will be rejected until resumed. Approvals and sign-in stay intact.`
              : `Pause access to ${server.id}? Calls will be rejected until resumed.`;
            if (!window.confirm(msg)) return;
          }
          void runConflictSafe(async () => {
            await api.mcpPause(server.id, server.version, !server.paused);
            await context.refresh(
              server.paused ? `mcp:${server.id}:connection` : `mcp:${server.id}:settings`,
            );
            const msg = server.paused ? 'Access resumed.' : 'Access paused.';
            context.announce(msg);
            context.toast(msg, 'success');
          }, pauseBtn);
        });
        const pauseRow = el(
          'div',
          el(
            'div',
            el('strong', server.paused ? 'Resume access' : 'Pause access'),
            el('p', 'Keep the OAuth app, sign-in and approvals. Calls require a usable grant.'),
          ),
          pauseBtn,
        );
        pauseRow.className = 'mcp-settings-row';
        panel.append(pauseRow);
      }
    }

    if (server.account) {
      const disconnectBtn = button('Disconnect…', () => confirmDisconnect(disconnectBtn));
      disconnectBtn.className = 'danger';
      const disconnectRow = el(
        'div',
        el(
          'div',
          el('strong', 'Disconnect account'),
          el('p', 'Remove sign-in and all client approvals. Keep the OAuth application secret.'),
        ),
        disconnectBtn,
      );
      disconnectRow.className = 'mcp-settings-row';
      panel.append(disconnectRow);
    }

    const deleteBtn = button('Delete…', () => {
      if (deps.blocked()) return;
      const msg = approved.length
        ? `Delete ${server.id}? This removes the endpoint, OAuth secret, sign-in and approvals for ${affectedNames}. Can’t be undone.`
        : `Delete ${server.id}? This removes the endpoint, OAuth secret and registration. Can’t be undone.`;
      if (!window.confirm(msg)) return;
      void runConflictSafe(async () => {
        await api.mcpDelete(server.id, server.version);
        deps.onDeleted(server.id);
        await context.refresh();
        context.announce(`Deleted ${server.id}.`);
      }, deleteBtn);
    });
    deleteBtn.className = 'danger';
    const deleteZone = el(
      'div',
      el(
        'div',
        el('strong', 'Delete provider'),
        el('p', 'Remove this endpoint, OAuth secret, sign-in and all client approvals.'),
      ),
      deleteBtn,
    );
    deleteZone.className = 'provider-danger-zone';
    panel.append(deleteZone);

    return panel;
  }

  // ------------------------------------------------------------------ tabs
  const tone: ProviderTab['tone'] =
    group.status === 'red' ? 'down' : group.status === 'orange' ? 'warn' : undefined;
  const pausedOnly = server.paused && server.status === 'connected';

  const tabs: ProviderTab[] = [
    {
      id: 'connection',
      label: 'Connection',
      tone: pausedOnly ? undefined : tone,
      panel: connectionPanel(),
    },
  ];
  if (server.status !== 'draft') {
    tabs.push(
      {
        id: 'access',
        label: 'Access',
        count: approvalCounts(group, state).access,
        panel: accessPanel(),
      },
      {
        id: 'config',
        label: 'Client config',
        panel: clientConfigPanel(),
      },
      {
        id: 'test',
        label: 'Test',
        panel: testPanel(),
      },
    );
  }
  if (!readonly) {
    tabs.push({
      id: 'settings',
      label: 'Settings',
      tone: pausedOnly ? tone : undefined,
      panel: settingsPanel(),
    });
  }

  const hasPendingForServer =
    (deps.pending && deps.pending.status !== 'none' && deps.pending.id === server.id) || false;
  const initialTab = hasPendingForServer ? 'connection' : deps.tab;

  view.append(providerTabs(`${providerName(group)} settings`, tabs, initialTab, deps.onTab));
  return view;
}
