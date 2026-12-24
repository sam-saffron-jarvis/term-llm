import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  fireEvent,
  getByLabelText,
  getByRole,
  getByText,
  queryByRole,
  queryByText,
  waitFor,
} from '@testing-library/preact';
import {
  ProxyAPIError,
  ProxyClient,
  type ProxyCaller,
  type ProxyMCPServer,
  type ProxyPreset,
  type ProxyState,
} from '../src/api/proxy-client';
import { disposeView, type UIContext } from './dom';
import { homeView } from './home';
import { safeAuthorizationURL } from './mcp-oauth';
import { requestsView } from './requests';
import { routesView } from './routes';
import { secretsView } from './secrets';
import { callersView } from './security';

const presets: ProxyPreset[] = [
  {
    family: 'inference',
    id: 'openai',
    label: 'OpenAI',
    upstream: 'https://api.openai.com/v1',
    auth: { header: 'Authorization', prefix: 'Bearer ' },
    billing: 'pay_as_you_go',
  },
  {
    family: 'search',
    id: 'brave',
    label: 'Brave Search',
    upstream: 'https://api.search.brave.com/res/v1',
    auth: { header: 'X-Subscription-Token', prefix: '' },
  },
];

function mcpServer(overrides: Partial<ProxyMCPServer> = {}): ProxyMCPServer {
  return {
    id: 'team-docs',
    label: 'Team documentation',
    url: 'https://docs.example.org/mcp',
    issuer: 'https://auth.example.org',
    authorization_endpoint: 'https://auth.example.org/authorize',
    token_endpoint: 'https://auth.example.org/token',
    auth_method: 'client_secret_basic',
    callback: 'https://bridge.example.com/_proxy/mcp/reg-1/callback',
    client_url: 'https://bridge.example.com/mcp/team-docs/',
    client_id: 'cid-123',
    account: 'Sam · Team',
    scope: '',
    status: 'connected',
    paused: false,
    version: 3,
    approved: [],
    ...overrides,
  };
}

function makeCaller(overrides: Partial<ProxyCaller> = {}): ProxyCaller {
  return {
    id: 'c_1',
    name: 'Workstation',
    created: 1,
    revoked: false,
    grants: [],
    created_by: '',
    external_id: '',
    ...overrides,
  };
}

function makeState(overrides: Partial<ProxyState> = {}): ProxyState {
  return {
    defaults: null,
    providers: [],
    auth: 'bearer',
    mode: 'ui',
    revision: 7,
    routes: [],
    secrets: [],
    callers: [],
    admin_keys: [],
    csrf: 'csrf-token',
    presets,
    ...overrides,
  };
}

function makeContext(overrides: Partial<UIContext> = {}) {
  const announce = vi.fn();
  const toast = vi.fn();
  const navigate = vi.fn();
  const refresh = vi.fn().mockResolvedValue(undefined);
  let protectedToken = false;
  const protectToken = vi.fn((shown: boolean) => {
    protectedToken = shown;
  });
  const sessionScope = {};
  const context: UIContext = {
    sessionScope,
    run: async (action) => {
      try {
        await action();
        return true;
      } catch (error) {
        announce(error instanceof Error ? error.message : 'failed');
        return false;
      }
    },
    refresh,
    announce,
    toast,
    navigate,
    protectToken,
    hasProtectedToken: () => protectedToken,
    ...overrides,
  };
  return { context, announce, toast, navigate, refresh, protectToken };
}

afterEach(() => {
  for (const child of [...document.body.children]) {
    disposeView(child);
    child.remove();
  }
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe('safeAuthorizationURL', () => {
  const endpoint = 'https://auth.example.org/oauth/authorize';

  it('requires HTTPS and exact origin and pathname matching authorization_endpoint', () => {
    expect(
      safeAuthorizationURL(
        'https://auth.example.org/oauth/authorize?client_id=abc&state=xyz',
        endpoint,
      ),
    ).toBe('https://auth.example.org/oauth/authorize?client_id=abc&state=xyz');
    expect(
      safeAuthorizationURL(
        'http://localhost:8080/oauth/authorize?state=1',
        'http://localhost:8080/oauth/authorize',
      ),
    ).toBeUndefined();
    expect(
      safeAuthorizationURL('http://127.0.0.1/oauth/authorize?state=1', endpoint),
    ).toBeUndefined();
    expect(safeAuthorizationURL('javascript:alert(1)', endpoint)).toBeUndefined();
    expect(
      safeAuthorizationURL('https://evil.example.org/oauth/authorize?state=1', endpoint),
    ).toBeUndefined();
    expect(
      safeAuthorizationURL('https://auth.example.org/other-path?state=1', endpoint),
    ).toBeUndefined();
    expect(
      safeAuthorizationURL('https://user:pass@auth.example.org/oauth/authorize?state=1', endpoint),
    ).toBeUndefined();
  });
});

describe('searchable responsive masonry picker', () => {
  it('offers one MCP family entry, filters to single column, computes masonry spans, and restores search on Back', () => {
    let observedCallback: ResizeObserverCallback | undefined;
    const disconnect = vi.fn();
    class FakeResizeObserver {
      constructor(cb: ResizeObserverCallback) {
        observedCallback = cb;
      }
      observe() {}
      unobserve() {}
      disconnect = disconnect;
    }
    vi.stubGlobal('ResizeObserver', FakeResizeObserver);

    const api = new ProxyClient(vi.fn());
    const { context } = makeContext();
    const root = routesView(makeState(), api, context);
    document.body.append(root);

    fireEvent.click(getByRole(root, 'button', { name: 'Add provider' }));
    const picker = root.querySelector<HTMLElement>('.route-picker')!;
    const mcpFamily = getByRole(picker, 'region', { name: 'MCP' });
    expect(mcpFamily.querySelectorAll('.route-preset-choice')).toHaveLength(1);
    expect(getByRole(mcpFamily, 'button', { name: 'Remote MCP server' })).toBeVisible();

    // Masonry span computation when ResizeObserver measures non-zero card height.
    vi.spyOn(mcpFamily, 'getBoundingClientRect').mockReturnValue({
      height: 120,
      width: 400,
      top: 0,
      left: 0,
      bottom: 120,
      right: 400,
      x: 0,
      y: 0,
      toJSON: () => ({}),
    });
    observedCallback?.([], {} as ResizeObserver);
    expect(mcpFamily.style.gridRowEnd).toBe('span 67');

    // Searching by OAuth/MCP keyword narrows to a single visible family card.
    const search = getByRole(picker, 'searchbox', { name: 'Search providers' });
    fireEvent.input(search, { target: { value: 'streamable' } });
    const grid = picker.querySelector<HTMLElement>('.route-preset-groups')!;
    expect(grid).toHaveClass('single');
    expect(getByRole(picker, 'button', { name: 'Remote MCP server' })).toBeVisible();

    // Opening MCP setup and clicking Back restores the search query.
    fireEvent.click(getByRole(picker, 'button', { name: 'Remote MCP server' }));
    expect(getByRole(root, 'heading', { name: 'Set up a remote MCP server' })).toBeVisible();
    expect(disconnect).toHaveBeenCalled();

    fireEvent.click(getByRole(root, 'button', { name: 'Back' }));
    const restoredSearch = getByRole(root, 'searchbox', { name: 'Search providers' });
    expect(restoredSearch).toHaveValue('streamable');

    // Clear search restores all families.
    fireEvent.input(restoredSearch, { target: { value: 'zzzzz' } });
    fireEvent.click(getByRole(root, 'button', { name: 'Clear search' }));
    expect(restoredSearch).toHaveValue('');
    expect(root.querySelector('.route-preset-groups')).not.toHaveClass('single');
  });

  it('uses collapsible family accordions on compact viewports and expands matching families on search', () => {
    const listeners = new Set<() => void>();
    vi.stubGlobal(
      'matchMedia',
      vi.fn(() => ({
        matches: true,
        media: '(max-width: 739px)',
        addEventListener: (_: string, fn: () => void) => listeners.add(fn),
        removeEventListener: (_: string, fn: () => void) => listeners.delete(fn),
      })),
    );

    const api = new ProxyClient(vi.fn());
    const { context } = makeContext();
    const root = routesView(makeState(), api, context);
    document.body.append(root);

    fireEvent.click(getByRole(root, 'button', { name: 'Add provider' }));
    const picker = root.querySelector<HTMLElement>('.route-picker')!;
    const mcpToggle = picker.querySelector<HTMLButtonElement>(
      '[data-family="mcp"] .route-preset-family-toggle',
    )!;
    const infToggle = picker.querySelector<HTMLButtonElement>(
      '[data-family="inference"] .route-preset-family-toggle',
    )!;
    expect(mcpToggle).toHaveAttribute('aria-expanded', 'true');
    expect(infToggle).toHaveAttribute('aria-expanded', 'false');

    fireEvent.click(infToggle);
    expect(infToggle).toHaveAttribute('aria-expanded', 'true');

    fireEvent.input(getByRole(picker, 'searchbox', { name: 'Search providers' }), {
      target: { value: 'Brave' },
    });
    const searchToggle = picker.querySelector<HTMLButtonElement>(
      '[data-family="search"] .route-preset-family-toggle',
    )!;
    expect(searchToggle).toHaveAttribute('aria-expanded', 'true');
  });
});

describe('MCP registration, drafts, and prerequisites', () => {
  it('blocks credential entry when mcp_unavailable is set', () => {
    const api = new ProxyClient(vi.fn());
    const draftSpy = vi.spyOn(api, 'mcpDraft');
    const { context } = makeContext();
    const root = routesView(
      makeState({ mcp_unavailable: 'Configure --public-url with an HTTPS origin first.' }),
      api,
      context,
    );
    document.body.append(root);

    fireEvent.click(getByRole(root, 'button', { name: 'Add provider' }));
    fireEvent.click(getByRole(root, 'button', { name: 'Remote MCP server' }));
    expect(getByRole(root, 'heading', { name: 'Remote MCP unavailable' })).toBeVisible();
    expect(root).toHaveTextContent('Configure --public-url with an HTTPS origin first.');
    expect(queryByRole(root, 'textbox', { name: 'Server URL' })).toBeNull();
    expect(draftSpy).not.toHaveBeenCalled();
  });

  it('validates URL/ID, saves a draft, supports Finish later, and registers with write-only secret clearing', async () => {
    const draftServer = mcpServer({
      id: 'notes',
      label: 'notes.example.org',
      url: 'https://notes.example.org/mcp',
      status: 'draft',
      client_id: '',
      account: '',
      version: 1,
    });
    const api = new ProxyClient(vi.fn());
    const draftSpy = vi.spyOn(api, 'mcpDraft').mockResolvedValue(draftServer);
    const registerSpy = vi.spyOn(api, 'mcpRegister').mockResolvedValue();
    const { context, refresh } = makeContext();

    const root = routesView(makeState(), api, context);
    document.body.append(root);

    fireEvent.click(getByRole(root, 'button', { name: 'Add provider' }));
    fireEvent.click(getByRole(root, 'button', { name: 'Remote MCP server' }));

    const urlInput = getByLabelText(root, 'Server URL');
    const idInput = getByLabelText(root, 'Server ID');
    const labelInput = getByLabelText(root, 'Display label');

    fireEvent.input(urlInput, { target: { value: 'https://notes.example.org/mcp' } });
    expect(idInput).toHaveValue('notes');
    expect(labelInput).toHaveValue('notes.example.org');

    fireEvent.click(getByRole(root, 'button', { name: 'Check and save draft' }));
    await waitFor(() =>
      expect(getByRole(root, 'heading', { name: 'Register the OAuth app' })).toBeVisible(),
    );
    expect(draftSpy).toHaveBeenCalledWith(
      'notes',
      'notes.example.org',
      'https://notes.example.org/mcp',
    );
    expect(root).toHaveTextContent(draftServer.callback);

    // Finish later clears secret and refreshes focusing the draft server.
    const secretInput = getByLabelText(root, 'Client secret') as HTMLInputElement;
    fireEvent.input(secretInput, { target: { value: 'temp-secret' } });
    fireEvent.click(getByRole(root, 'button', { name: 'Finish later' }));
    expect(secretInput.value).toBe('');
    await waitFor(() => expect(refresh).toHaveBeenCalledWith('mcp:notes:connection'));

    // Reopening the saved draft on Connection shows the same callback and Finish registration.
    disposeView(root);
    root.remove();
    vi.spyOn(api, 'mcpPending').mockResolvedValue({ status: 'none' });
    const draftRoot = routesView(makeState({ mcp: [draftServer] }), api, context);
    document.body.append(draftRoot);
    expect(draftRoot).toHaveTextContent('Credentials needed');
    expect(draftRoot).toHaveTextContent(draftServer.callback);

    fireEvent.click(getByRole(draftRoot, 'button', { name: 'Finish registration' }));
    fireEvent.input(getByLabelText(draftRoot, 'Client ID'), { target: { value: 'my-client' } });
    const regSecret = getByLabelText(draftRoot, 'Client secret') as HTMLInputElement;
    fireEvent.input(regSecret, { target: { value: 'super-secret' } });
    fireEvent.click(getByRole(draftRoot, 'button', { name: 'Save server' }));

    await waitFor(() =>
      expect(registerSpy).toHaveBeenCalledWith('notes', 1, 'my-client', 'super-secret'),
    );
    expect(regSecret.value).toBe('');
  });
});

describe('MCP OAuth login popup, version bump, polling, resume, review, and conflicts', () => {
  it('opens popup, updates version from mcpStart, hides duplicate Sign in CTA, polls to review, and confirms with pending version', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = mcpServer({ status: 'signin', account: '', version: 4 });
    const api = new ProxyClient(vi.fn());
    const startSpy = vi.spyOn(api, 'mcpStart').mockResolvedValue({
      authorization_url: 'https://auth.example.org/authorize?state=s1',
      version: 5,
    });
    const pendingSpy = vi
      .spyOn(api, 'mcpPending')
      .mockResolvedValueOnce({ status: 'none' })
      .mockResolvedValueOnce({ status: 'waiting', id: 'team-docs', version: 5 })
      .mockResolvedValueOnce({ status: 'review', id: 'team-docs', version: 5, scope: 'docs:read' });
    const confirmSpy = vi.spyOn(api, 'mcpConfirm').mockResolvedValue();

    const fakePopup = { opener: window, closed: false };
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(fakePopup as unknown as Window);

    const { context, refresh } = makeContext();
    const root = routesView(makeState({ mcp: [server] }), api, context);
    document.body.append(root);

    await waitFor(() => expect(pendingSpy).toHaveBeenCalledTimes(1));

    fireEvent.click(getByRole(root, 'button', { name: 'Sign in' }));
    await waitFor(() => expect(startSpy).toHaveBeenCalledWith('team-docs', 4));
    expect(openSpy).toHaveBeenCalledWith(
      'https://auth.example.org/authorize?state=s1',
      'bridge_mcp_oauth',
      'popup=yes,width=600,height=740',
    );
    expect(fakePopup.opener).toBeNull();
    expect(server.version).toBe(5);
    expect(getByRole(root, 'heading', { name: 'Waiting for auth.example.org' })).toBeVisible();
    // Duplicate Sign in CTA must be hidden while waiting.
    expect(queryByRole(root, 'button', { name: 'Sign in' })).toBeNull();
    expect(queryByText(root, 'Connect your account')).toBeNull();

    // First poll: waiting. Second poll: review.
    await vi.advanceTimersByTimeAsync(1500);
    await waitFor(() => expect(pendingSpy).toHaveBeenCalledTimes(2));
    await vi.advanceTimersByTimeAsync(1500);
    await waitFor(() =>
      expect(getByRole(root, 'heading', { name: 'Review your sign-in' })).toBeVisible(),
    );

    // Duplicate Sign in CTA must remain hidden during review.
    expect(queryByRole(root, 'button', { name: 'Sign in' })).toBeNull();
    expect(queryByText(root, 'Connect your account')).toBeNull();
    expect(root).toHaveTextContent('Account unverified.');
    expect(root).toHaveTextContent('Reported scopes: docs:read');

    fireEvent.input(getByLabelText(root, 'Label for this sign-in'), {
      target: { value: 'Sam · Docs' },
    });
    fireEvent.click(getByRole(root, 'button', { name: 'Use this sign-in' }));
    await waitFor(() => expect(confirmSpy).toHaveBeenCalledWith('team-docs', 5, 'Sam · Docs'));
    await waitFor(() => expect(refresh).toHaveBeenCalledWith('mcp:team-docs:access'));
  });

  it('explains a sign-in that disappears or cannot be checked instead of silently reverting', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    for (const [next, expected] of [
      [{ status: 'none', id: 'team-docs', elsewhere: true }, 'did not send the cookie'],
      [{ status: 'none' }, 'Bridge no longer has a sign-in for this browser'],
      [new ProxyAPIError(403, 'Forbidden by gateway'), 'Could not check the sign-in status'],
    ] as const) {
      const server = mcpServer({ status: 'signin', account: '', version: 4 });
      const api = new ProxyClient(vi.fn());
      vi.spyOn(api, 'mcpStart').mockResolvedValue({
        authorization_url: 'https://auth.example.org/authorize?state=s3',
        version: 5,
      });
      const pendingSpy = vi.spyOn(api, 'mcpPending').mockResolvedValueOnce({ status: 'none' });
      if (next instanceof Error) pendingSpy.mockRejectedValueOnce(next);
      else pendingSpy.mockResolvedValueOnce(next);
      vi.spyOn(window, 'open').mockReturnValue(null);
      const { context } = makeContext();
      const root = routesView(makeState({ mcp: [server] }), api, context);
      document.body.append(root);
      await waitFor(() => expect(pendingSpy).toHaveBeenCalledTimes(1));

      fireEvent.click(getByRole(root, 'button', { name: 'Sign in' }));
      await waitFor(() =>
        expect(getByRole(root, 'heading', { name: 'Waiting for auth.example.org' })).toBeVisible(),
      );
      await vi.advanceTimersByTimeAsync(1500);
      await waitFor(() => expect(root).toHaveTextContent(expected));
      expect(root.querySelector('.mcp-oauth-panel')).toBeNull();
      expect(getByRole(root, 'button', { name: 'Retry sign-in' })).toBeVisible();
      disposeView(root);
      root.remove();
      vi.restoreAllMocks();
    }
  });

  it('checks a waiting sign-in as soon as the window regains focus', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = mcpServer({ status: 'signin', account: '', version: 4 });
    const api = new ProxyClient(vi.fn());
    const pendingSpy = vi
      .spyOn(api, 'mcpPending')
      .mockResolvedValue({ status: 'waiting', id: 'team-docs', version: 4 });
    const { context } = makeContext();
    const root = routesView(makeState({ mcp: [server] }), api, context);
    document.body.append(root);
    await waitFor(() => expect(pendingSpy).toHaveBeenCalledTimes(1));
    pendingSpy.mockResolvedValue({ status: 'review', id: 'team-docs', version: 4 });
    window.dispatchEvent(new Event('focus'));
    await waitFor(() =>
      expect(getByRole(root, 'heading', { name: 'Review your sign-in' })).toBeVisible(),
    );
    disposeView(root);
  });

  it('cancels using bumped pending version and cleans up polling on disposeView', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const server = mcpServer({ status: 'signin', account: '', version: 4 });
    const api = new ProxyClient(vi.fn());
    vi.spyOn(api, 'mcpStart').mockResolvedValue({
      authorization_url: 'https://auth.example.org/authorize?state=s2',
      version: 5,
    });
    const pendingSpy = vi
      .spyOn(api, 'mcpPending')
      .mockResolvedValue({ status: 'waiting', id: 'team-docs', version: 5 });
    const cancelSpy = vi.spyOn(api, 'mcpCancel').mockResolvedValue();
    vi.spyOn(window, 'open').mockReturnValue(null);

    const { context } = makeContext();
    const root = routesView(makeState({ mcp: [server] }), api, context);
    document.body.append(root);

    await waitFor(() => expect(pendingSpy).toHaveBeenCalledTimes(1));
    // Resumed waiting on mount -> cancel uses pending.version (5).
    fireEvent.click(getByRole(root, 'button', { name: 'Cancel sign-in' }));
    await waitFor(() => expect(cancelSpy).toHaveBeenCalledWith('team-docs', 5));

    // Dispose stops further polling.
    const callsBefore = pendingSpy.mock.calls.length;
    disposeView(root);
    await vi.advanceTimersByTimeAsync(5000);
    expect(pendingSpy).toHaveBeenCalledTimes(callsBefore);
  });

  it('shows conflict reload without retrying on version mismatch or 409 confirm', async () => {
    const server = mcpServer({
      status: 'connected',
      account: 'Old',
      version: 6,
      approved: ['c_1'],
    });
    const api = new ProxyClient(vi.fn());
    vi.spyOn(api, 'mcpPending').mockResolvedValue({
      status: 'review',
      id: 'team-docs',
      version: 6,
    });
    const confirmSpy = vi
      .spyOn(api, 'mcpConfirm')
      .mockRejectedValue(new ProxyAPIError(409, 'Approvals changed in another tab.'));
    const { context, refresh } = makeContext();

    const root = routesView(makeState({ mcp: [server], callers: [makeCaller()] }), api, context);
    document.body.append(root);

    await waitFor(() =>
      expect(getByRole(root, 'heading', { name: 'Replace the current sign-in?' })).toBeVisible(),
    );
    expect(root).toHaveTextContent('Workstation');
    fireEvent.input(getByLabelText(root, 'Label for this sign-in'), { target: { value: 'New' } });
    fireEvent.click(getByRole(root, 'button', { name: 'Replace and clear approvals' }));

    await waitFor(() =>
      expect(getByRole(root, 'heading', { name: 'Connection changed' })).toBeVisible(),
    );
    expect(confirmSpy).toHaveBeenCalledTimes(1);
    fireEvent.click(getByRole(root, 'button', { name: 'Reload connection' }));
    await waitFor(() => expect(refresh).toHaveBeenCalledWith('mcp:team-docs'));
  });
});

describe('MCP blocked reasons, repair/rotate/refresh, access & guarded token, config, test, settings', () => {
  it('renders distinct labels and recovery copy for origin_changed vs metadata_changed blocked servers', () => {
    const originBlocked = mcpServer({
      id: 'origin-srv',
      label: 'Origin Server',
      status: 'blocked',
      blocked_reason: 'origin_changed',
      approved: ['c_1'],
    });
    const metaBlocked = mcpServer({
      id: 'meta-srv',
      label: 'Meta Server',
      status: 'blocked',
      blocked_reason: 'metadata_changed',
      approved: [],
    });
    const api = new ProxyClient(vi.fn());
    vi.spyOn(api, 'mcpPending').mockResolvedValue({ status: 'none' });
    const { context } = makeContext();

    const root = routesView(
      makeState({ mcp: [originBlocked, metaBlocked], callers: [makeCaller()] }),
      api,
      context,
    );
    document.body.append(root);
    expect(root).toHaveTextContent('Public origin changed');
    expect(root).toHaveTextContent('OAuth metadata changed');

    fireEvent.click(getByRole(root, 'button', { name: /meta-srv/i }));
    expect(getByRole(root, 'heading', { name: 'OAuth metadata changed' })).toBeVisible();
    expect(root).toHaveTextContent('published OAuth metadata no longer matches');
  });

  it('shows a concise term-llm quick start for approved clients while preserving generic instructions', async () => {
    const server = mcpServer({ status: 'connected', approved: ['c_1'] });
    const caller = makeCaller({ id: 'c_1', name: 'Workstation' });
    const api = new ProxyClient(vi.fn());
    const { context, toast } = makeContext();
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal('navigator', { clipboard: { writeText } });

    const root = routesView(
      makeState({ mcp: [server], callers: [caller] }),
      api,
      context,
      'mcp:team-docs:config',
    );
    document.body.append(root);

    expect(getByRole(root, 'heading', { name: 'term-llm quick start' })).toBeVisible();
    expect(root).toHaveTextContent(
      'discovered automatically by term-llm clients already using Bridge',
    );
    expect(root).toHaveTextContent('term-llm mcp info team-docs');
    expect(root).toHaveTextContent('term-llm chat --mcp team-docs');
    expect(root).toHaveTextContent(
      'If a local MCP server already uses the same name, run term-llm mcp list to see the actual name.',
    );
    expect(root).toHaveTextContent('If the client sets proxy.providers, add mcp:team-docs.');

    fireEvent.click(getByRole(root, 'button', { name: 'Copy info command' }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith('term-llm mcp info team-docs'));
    expect(toast).toHaveBeenLastCalledWith('MCP info command copied.', 'success');

    fireEvent.click(getByRole(root, 'button', { name: 'Copy chat command' }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith('term-llm chat --mcp team-docs'));
    expect(toast).toHaveBeenLastCalledWith('MCP chat command copied.', 'success');

    // Generic client setup and security guidance stay available.
    expect(getByRole(root, 'heading', { name: 'Streamable HTTP URL' })).toBeVisible();
    expect(root).toHaveTextContent(server.client_url);
    expect(root).toHaveTextContent('Bearer token field');
    expect(root).toHaveTextContent('Authorization: Bearer <bridge-token>');
    expect(root).toHaveTextContent('Use only the Bridge token.');
    expect(root).toHaveTextContent('GET /_proxy/client/v1/whoami');
  });

  it('omits the approved-client quick start while keeping generic client instructions when blocked', () => {
    const server = mcpServer({ status: 'connected', approved: [] });
    const api = new ProxyClient(vi.fn());
    const { context } = makeContext();

    const root = routesView(
      makeState({ mcp: [server], callers: [makeCaller()] }),
      api,
      context,
      'mcp:team-docs:config',
    );
    document.body.append(root);

    expect(queryByRole(root, 'heading', { name: 'term-llm quick start' })).toBeNull();
    expect(root).toHaveTextContent('Calls are blocked.');
    expect(getByRole(root, 'heading', { name: 'Streamable HTTP URL' })).toBeVisible();
    expect(root).toHaveTextContent(server.client_url);
    expect(root).toHaveTextContent('Authorization: Bearer <bridge-token>');
  });

  it('handles dedicated client creation with guarded one-time token, existing client approval, and removal', async () => {
    const server = mcpServer({ status: 'connected', account: 'Sam · Team', version: 10 });
    const existing = makeCaller({ id: 'c_exist', name: 'Existing App', grants: ['openai'] });
    const api = new ProxyClient(vi.fn());
    vi.spyOn(api, 'mcpPending').mockResolvedValue({ status: 'none' });
    const approveSpy = vi
      .spyOn(api, 'mcpApprove')
      .mockResolvedValueOnce({ token: 'bridge-secret-token-xyz' })
      .mockResolvedValueOnce({});
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal('navigator', { clipboard: { writeText } });

    const { context, protectToken, refresh } = makeContext();
    refresh.mockResolvedValue(
      makeState({ mcp: [{ ...server, version: 11 }], callers: [existing] }),
    );

    const root = routesView(
      makeState({
        mcp: [server],
        providers: [
          {
            id: 'openai',
            label: 'OpenAI',
            family: 'inference',
            status: 'green',
            reason: '',
            routes: ['openai'],
          },
        ],
        routes: [
          {
            provider: 'openai',
            profile: 'openai',
            serves: [],
            name: 'openai',
            local_prefix: '/openai/',
            upstream: 'https://api.openai.com/v1',
            enabled: true,
            allow_insecure_http: false,
            caller_auth: { header: 'Authorization', prefix: 'Bearer ' },
            set_headers: {},
          },
        ],
        callers: [existing],
      }),
      api,
      context,
      'mcp:team-docs:access',
    );
    document.body.append(root);

    fireEvent.click(getByRole(root, 'button', { name: 'Create dedicated client' }));
    fireEvent.click(getByRole(root, 'button', { name: 'Create and approve' }));

    await waitFor(() =>
      expect(approveSpy).toHaveBeenCalledWith('team-docs', 10, { name: 'Client · team-docs' }),
    );
    expect(protectToken).toHaveBeenCalledWith(true, true);
    expect(protectToken).toHaveBeenCalledWith(true, undefined);

    const tokenInput = getByLabelText(root, 'Bearer token (raw)') as HTMLInputElement;
    expect(tokenInput.value).toBe('bridge-secret-token-xyz');
    // Raw token must NOT be duplicated into visible Authorization header placeholder.
    expect(root.textContent).not.toContain('bridge-secret-token-xyz');

    fireEvent.click(getByRole(root, 'button', { name: 'Copy Authorization header' }));
    await waitFor(() =>
      expect(writeText).toHaveBeenCalledWith('Authorization: Bearer bridge-secret-token-xyz'),
    );

    const done = getByRole(root, 'button', { name: 'Done' });
    expect(done).toBeDisabled();
    fireEvent.click(getByLabelText(root, 'I saved this client token'));
    expect(done).toBeEnabled();
    fireEvent.click(done);

    await waitFor(() => expect(protectToken).toHaveBeenCalledWith(false, undefined));
    expect(tokenInput.value).toBe('');
  });

  it('runs bounded Test (with partial tools and with no tools) and handles repair rotation + refresh + settings', async () => {
    const server = mcpServer({
      status: 'connected',
      account: 'Sam',
      version: 2,
      approved: ['c_1'],
    });
    const api = new ProxyClient(vi.fn());
    vi.spyOn(api, 'mcpPending').mockResolvedValue({ status: 'none' });
    const testSpy = vi
      .spyOn(api, 'mcpTest')
      .mockResolvedValueOnce({
        protocol: '2025-11-25',
        capabilities: ['tools'],
        tools: ['list_items', 'get_item'],
        partial: true,
      })
      .mockResolvedValueOnce({
        protocol: '2025-11-25',
        capabilities: ['resources'],
        tools: [],
        partial: false,
      });
    const pauseSpy = vi.spyOn(api, 'mcpPause').mockResolvedValue();
    vi.spyOn(window, 'confirm').mockReturnValue(true);

    const { context } = makeContext();
    const root = routesView(
      makeState({ mcp: [server], callers: [makeCaller()] }),
      api,
      context,
      'mcp:team-docs:test',
    );
    document.body.append(root);

    fireEvent.click(getByRole(root, 'button', { name: 'Test connection' }));
    await waitFor(() => expect(testSpy).toHaveBeenCalledWith('team-docs', 2));
    expect(root).toHaveTextContent('MCP 2025-11-25');
    expect(root).toHaveTextContent('list_items');
    expect(root).toHaveTextContent('Partial list shown');

    fireEvent.click(getByRole(root, 'button', { name: 'Test connection' }));
    await waitFor(() => expect(testSpy).toHaveBeenCalledTimes(2));
    expect(root).toHaveTextContent(
      'No tools advertised. A server with no tools can still be healthy.',
    );

    // Settings pause action names affected client before confirming.
    fireEvent.click(getByRole(root, 'tab', { name: 'Settings' }));
    fireEvent.click(getByRole(root, 'button', { name: 'Pause…' }));
    await waitFor(() => expect(pauseSpy).toHaveBeenCalledWith('team-docs', 2, true));

    // Repair state: rotate then Check refresh.
    disposeView(root);
    root.remove();
    const repairServer = mcpServer({ status: 'repair', account: 'Sam', version: 7 });
    const rotateSpy = vi.spyOn(api, 'mcpRotate').mockResolvedValue();
    const refreshSpy = vi.spyOn(api, 'mcpRefresh').mockResolvedValue();
    const { context: repairContext } = makeContext();
    const repairRoot = routesView(makeState({ mcp: [repairServer] }), api, repairContext);
    document.body.append(repairRoot);

    fireEvent.click(getByRole(repairRoot, 'button', { name: 'Repair secret' }));
    const newSecret = getByLabelText(repairRoot, 'New client secret') as HTMLInputElement;
    fireEvent.input(newSecret, { target: { value: 'rotated-secret' } });
    fireEvent.click(getByRole(repairRoot, 'button', { name: 'Save replacement secret' }));
    await waitFor(() => expect(rotateSpy).toHaveBeenCalledWith('team-docs', 7, 'rotated-secret'));
    expect(newSecret.value).toBe('');

    fireEvent.click(getByRole(repairRoot, 'button', { name: 'Check refresh' }));
    await waitFor(() => expect(refreshSpy).toHaveBeenCalledWith('team-docs', 7));
  });
});

describe('Credentials, Clients, Home, and Requests MCP projections', () => {
  it('shows write-only MCP client secrets in Credentials linking to owning provider', () => {
    const registered = mcpServer({ id: 'docs', label: 'Docs', status: 'connected' });
    const draft = mcpServer({ id: 'draft-srv', label: 'Draft', status: 'draft' });
    const api = new ProxyClient(vi.fn());
    const { context, navigate } = makeContext();

    const root = secretsView(makeState({ mcp: [registered, draft] }), api, context);
    document.body.append(root);
    expect(getByRole(root, 'heading', { name: 'MCP client secrets' })).toBeVisible();
    expect(getByRole(root, 'heading', { name: 'Docs' })).toBeVisible();
    expect(queryByRole(root, 'heading', { name: 'Draft' })).toBeNull();

    fireEvent.click(getByRole(root, 'button', { name: 'View provider' }));
    expect(navigate).toHaveBeenCalledWith('Routes', 'mcp:docs:connection');
  });

  it('shows MCP approvals in Clients while keeping generic provider chips strictly non-MCP', async () => {
    const server = mcpServer({ id: 'docs', status: 'connected', version: 9, approved: ['c_1'] });
    const caller = makeCaller({ id: 'c_1', name: 'Laptop' });
    const api = new ProxyClient(vi.fn());
    const removeSpy = vi.spyOn(api, 'mcpRemove').mockResolvedValue();
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    const { context, navigate } = makeContext();

    const root = callersView(makeState({ mcp: [server], callers: [caller] }), api, context);
    document.body.append(root);
    expect(root).toHaveTextContent('docs');

    // Generic client creation must NOT show an MCP checkbox.
    expect(root.querySelector('input[type="checkbox"][data-provider="docs"]')).toBeNull();

    // Expanding client shows dedicated MCP server access with Manage and Remove.
    fireEvent.click(getByRole(root, 'button', { name: 'Laptop' }));
    expect(getByText(root, 'MCP server access')).toBeVisible();
    fireEvent.click(getByRole(root, 'button', { name: 'Manage' }));
    expect(navigate).toHaveBeenCalledWith('Routes', 'mcp:docs:access');

    fireEvent.click(getByRole(root, 'button', { name: 'Remove Laptop’s access to docs' }));
    await waitFor(() => expect(removeSpy).toHaveBeenCalledWith('docs', 9, 'c_1'));
  });

  it('renders MCP attention card on Home for degraded/blocked/paused servers and navigates to Providers', async () => {
    const degraded = mcpServer({
      id: 'meta-srv',
      label: 'Metadata Server',
      status: 'blocked',
      blocked_reason: 'metadata_changed',
      approved: ['c_1'],
    });
    const healthy = mcpServer({ id: 'ok-srv', label: 'Healthy', status: 'connected' });
    const api = new ProxyClient(vi.fn());
    vi.spyOn(api, 'timeline').mockResolvedValue({
      timezone: 'UTC',
      range: '30d',
      start: '2026-10-18T00:00:00Z',
      end: '2026-11-17T00:00:00Z',
      currencies: [],
      buckets: [],
    });
    const { context, navigate } = makeContext();

    const root = homeView(makeState({ mcp: [degraded, healthy] }), api, context);
    document.body.append(root);
    expect(root).toHaveTextContent('MCP connections needing attention · 1');
    expect(root).toHaveTextContent('OAuth metadata changed');
    expect(root).toHaveTextContent('1 client affected');
    expect(root).not.toHaveTextContent('Healthy');

    fireEvent.click(getByRole(root, 'button', { name: 'Open provider' }));
    expect(navigate).toHaveBeenCalledWith('Routes', 'mcp:meta-srv:connection');
  });

  it('opens Requests filtered to an MCP server from its access tab', async () => {
    const state = makeState({
      mcp: [mcpServer({ id: 'docs', approved: ['c_1'] })],
      callers: [makeCaller()],
    });
    const api = new ProxyClient(vi.fn());
    const reqSpy = vi.spyOn(api, 'requests').mockResolvedValue({
      requests: [],
      next: 0,
      total: 0,
      page: 1,
      page_size: 25,
    });
    const { context, navigate } = makeContext();

    const root = routesView(state, api, context, 'mcp:docs:access');
    document.body.append(root);
    fireEvent.click(getByRole(root, 'button', { name: 'View requests' }));
    const [tab, focusKey] = navigate.mock.lastCall!;
    expect(tab).toBe('Requests');

    const view = requestsView(state, api, context, focusKey);
    document.body.append(view.element);
    await waitFor(() =>
      expect(reqSpy).toHaveBeenCalledWith({ provider: 'docs', page: '1', page_size: '25' }),
    );
    expect(getByLabelText(view.element, 'Provider')).toHaveValue('docs');
    expect(view.element.querySelector('summary')).toHaveTextContent('Filters (1)');
    view.dispose();
  });
});
