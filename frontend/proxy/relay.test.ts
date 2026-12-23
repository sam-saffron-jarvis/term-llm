import { afterEach, expect, it, vi } from 'vitest';
import {
  fireEvent,
  getByLabelText,
  getByRole,
  getByText,
  queryByRole,
  waitFor,
} from '@testing-library/preact';
import {
  ProxyAPIError,
  ProxyClient,
  type ProxyAdminRoute,
  type ProxyCaller,
  type ProxyExchange,
  type ProxyPreset,
  type ProxyState,
} from '../src/api/proxy-client';
import type { UIContext } from './dom';
import { providerForm } from './provider-form';
import { routeForm } from './route-form';
import { routesView } from './routes';
import { callersView } from './security';

const route: ProxyAdminRoute = {
  name: 'forum-route',
  provider: 'forum',
  upstream: 'https://forum.example.test/api',
  local_prefix: '/discuss/',
  enabled: true,
  allow_insecure_http: false,
  profile: '',
  serves: [],
  caller_auth: { header: 'Api-Key', prefix: 'Token ' },
  set_headers: { 'Api-Key': { secret: 'private-secret-ref' }, 'X-Tenant': { value: 'example' } },
  allow: ['GET /t/*'],
  client_values: ['Api-Username', 'X-Team'],
  rate_limit_per_minute: 30,
};
const alice: ProxyCaller = {
  id: 'c_alice',
  name: 'Alice',
  created: 1,
  grants: [],
  created_by: '',
  external_id: '',
  revoked: false,
};
const granted: ProxyCaller = {
  ...alice,
  grants: [route.name],
  client_values: { [route.name]: { 'Api-Username': 'alice', 'X-Team': 'ops' } },
};
const state: ProxyState = {
  mode: 'ui',
  auth: 'bearer',
  revision: 4,
  csrf: 'test',
  defaults: null,
  admin_keys: [],
  routes: [route],
  secrets: [{ name: 'private-secret-ref', source: 'stored', routes: [route.name] }],
  callers: [alice],
  providers: [
    {
      id: 'forum',
      label: 'Discourse',
      family: 'relay',
      routes: [route.name],
      status: 'green',
      reason: '',
      testable: true,
    },
  ],
};

function setup(snapshot = state, view = routesView) {
  const api = new ProxyClient(vi.fn());
  const context: UIContext = {
    run: async (action) => {
      await action();
      return true;
    },
    refresh: vi.fn().mockResolvedValue(undefined),
    announce: vi.fn(),
    toast: vi.fn(),
    navigate: vi.fn(),
    protectToken: vi.fn(),
  };
  const root = view(snapshot, api, context);
  document.body.append(root);
  return { root, api, context };
}

function fill(root: HTMLElement, label: string, value: string) {
  fireEvent.input(getByLabelText(root, label, { exact: true }), { target: { value } });
}
function click(root: HTMLElement, name: string) {
  fireEvent.click(getByRole(root, 'button', { name }));
}
function submit(root: HTMLElement, name: string) {
  fireEvent.submit(getByRole(root, 'button', { name }).closest('form')!);
}
function openTab(root: HTMLElement, name: string) {
  fireEvent.click(getByRole(root, 'tab', { name }));
  return getByRole(root, 'tabpanel', { name });
}

afterEach(() => document.body.replaceChildren());

it('sets up a relay from the picker, validates before saving, and displays curated errors inline', async () => {
  const { root, api, context } = setup();
  const create = vi
    .spyOn(api, 'createProvider')
    .mockRejectedValueOnce(new ProxyAPIError(400, 'route prefix is reserved'))
    .mockResolvedValue({ revision: 5 });
  click(root, 'Add provider');
  const section = getByRole(root, 'region', { name: 'Relay' });
  expect(section).toHaveTextContent('the proxy swaps it for your key on the way to one fixed host');
  click(section, 'Relay to an HTTPS API');
  fill(root, 'Relay name', 'forum-test');
  expect(getByLabelText(root, 'Client token prefix')).toHaveValue('Bearer ');
  for (const upstream of [
    'http://example.test',
    'srv://example.test',
    'https://user@example.test',
    'https://example.test?',
    'https://example.test:0',
    'https://example.test/%252e%252e/escape',
  ]) {
    fill(root, 'Upstream base URL', upstream);
    submit(root, 'Create relay');
    await waitFor(() =>
      expect(getByRole(root, 'alert')).toHaveTextContent('Enter an HTTPS upstream URL'),
    );
  }
  fill(root, 'Upstream base URL', 'https://example.test:8443/api');
  submit(root, 'Create relay');
  await waitFor(() =>
    expect(getByRole(root, 'alert')).toHaveTextContent('at least one allow entry'),
  );
  fill(root, 'Allow entries', 'TRACE /*');
  submit(root, 'Create relay');
  await waitFor(() => expect(getByRole(root, 'alert')).toHaveTextContent('TRACE is not allowed'));
  fill(root, 'Allow entries', 'GET /t/*\nPOST =/posts.json');
  fill(root, 'Rate limit per client per minute', '100001');
  submit(root, 'Create relay');
  await waitFor(() =>
    expect(getByRole(root, 'alert')).toHaveTextContent('whole-number rate limit'),
  );
  fill(root, 'Rate limit per client per minute', '30');
  fireEvent.change(getByLabelText(root, 'Client token header', { exact: true }), {
    target: { value: 'Api-Key' },
  });
  expect(getByLabelText(root, 'Upstream key format')).toHaveValue('relay');
  expect(getByLabelText(root, 'Client token prefix')).not.toBeVisible();
  expect(getByLabelText(root, 'Upstream key header')).not.toBeVisible();
  fill(root, 'Upstream key value', 'one-time-input');
  click(root, 'Add fixed header');
  fill(root, 'Fixed header name', 'X-Tenant');
  fill(root, 'Fixed header value', 'example');
  fill(root, 'Per-client header names', 'api-key');
  submit(root, 'Create relay');
  await waitFor(() =>
    expect(getByRole(root, 'alert')).toHaveTextContent('duplicate or already managed'),
  );
  expect(create).not.toHaveBeenCalled();
  fill(root, 'Per-client header names', 'Api-Username');
  submit(root, 'Create relay');
  await waitFor(() =>
    expect(getByRole(root, 'alert')).toHaveTextContent('route prefix is reserved'),
  );
  submit(root, 'Create relay');
  expect(create).toHaveBeenLastCalledWith(4, {
    family: 'relay',
    name: 'forum-test',
    label: 'forum-test',
    value: 'one-time-input',
    route: {
      local_prefix: '/forum-test/',
      upstream: 'https://example.test:8443/api',
      enabled: true,
      caller_auth: { header: 'Api-Key', prefix: '' },
      set_headers: { 'Api-Key': { secret: 'forum-test' }, 'X-Tenant': { value: 'example' } },
      allow: ['GET /t/*', 'POST =/posts.json'],
      client_values: ['Api-Username'],
      rate_limit_per_minute: 30,
    },
  });
  await waitFor(() => expect(context.refresh).toHaveBeenCalledWith('route:forum-test'));
  expect(getByLabelText(root, 'Upstream key value')).toHaveValue('');
});

it('keeps custom upstream credentials independent across client and source changes', () => {
  const { root, api } = setup();
  const create = vi.spyOn(api, 'createProvider').mockResolvedValue({ revision: 5 });
  click(root, 'Add provider');
  click(getByRole(root, 'region', { name: 'Relay' }), 'Relay to an HTTPS API');
  fill(root, 'Relay name', 'custom-test');
  fill(root, 'Upstream base URL', 'https://example.test');
  fill(root, 'Allow entries', 'GET /*');
  const choose = (label: string, value: string) =>
    fireEvent.change(getByLabelText(root, label), { target: { value } });
  choose('Upstream key format', 'custom');
  expect(getByLabelText(root, 'Upstream key header')).toBeVisible();
  fill(root, 'Upstream key header', 'X-Service');
  fill(root, 'Upstream key prefix', 'Key ');
  choose('Upstream key source', 'exchange');
  choose('Client token header', 'X-Api-Key');
  choose('Upstream key source', 'new');
  fill(root, 'Upstream key value', 'one-time-input');
  submit(root, 'Create relay');
  expect(create).toHaveBeenCalledWith(
    4,
    expect.objectContaining({
      route: expect.objectContaining({
        caller_auth: { header: 'X-Api-Key', prefix: '' },
        set_headers: { 'X-Service': { secret: 'custom-test', prefix: 'Key ' } },
      }),
    }),
  );
});

it('groups relays and offers relay-only connection settings and masked dry run', async () => {
  const { root, api, context } = setup();
  expect(
    getByRole(getByRole(root, 'list', { name: 'Relay' }), 'button', { name: /forum/ }),
  ).toHaveAttribute('aria-current', 'true');
  expect(queryByRole(root, 'tab', { name: 'Client config' })).toBeNull();
  expect(queryByRole(root, 'button', { name: 'Test connection' })).toBeNull();
  const settings = openTab(root, 'Settings');
  expect(getByRole(settings, 'button', { name: 'Delete provider forum' })).toBeVisible();
  const connection = openTab(root, 'Connection');
  click(connection, 'Edit forum-route');
  expect(getByLabelText(connection, 'Stored secret')).toHaveValue('private-secret-ref');
  expect(getByLabelText(connection, 'Client token header')).toHaveValue('custom');
  expect(getByLabelText(connection, 'Upstream key format')).toHaveValue('custom');
  expect(getByLabelText(connection, 'Upstream key prefix')).toHaveValue('');
  const config = vi.spyOn(api, 'config').mockResolvedValue();
  fill(connection, 'Rate limit per client per minute', '42');
  submit(connection, 'Save relay');
  expect(config).toHaveBeenCalledWith(state, [{ ...route, rate_limit_per_minute: 42 }]);
  await waitFor(() =>
    expect(context.announce).toHaveBeenCalledWith(
      'Saved relay forum. No upstream request was made.',
    ),
  );
  click(connection, 'Cancel');
  const preview = vi
    .spyOn(api, 'previewRelay')
    .mockResolvedValueOnce({
      allowed: false,
      reason: 'needs_approval',
      managed_headers: { 'Api-Key': '[redacted]' },
    })
    .mockResolvedValue({
      allowed: true,
      matched_entry: 'GET /t/*',
      upstream_url: 'https://forum.example.test/api/t/123?sort=date',
      managed_headers: { 'Api-Key': '[redacted]' },
    });
  fireEvent.change(getByLabelText(connection, 'Client', { exact: true }), {
    target: { value: alice.id },
  });
  fill(connection, 'Path relative to the relay mount', '/t/123?sort=date');
  submit(connection, 'Preview request');
  expect(preview).toHaveBeenCalledWith('forum', 'c_alice', 'GET', '/t/123?sort=date');
  await waitFor(() => expect(connection).toHaveTextContent('This client needs approval'));
  submit(connection, 'Preview request');
  await waitFor(() =>
    expect(connection).toHaveTextContent('https://forum.example.test/api/t/123?sort=date'),
  );
  expect(connection).toHaveTextContent('Api-Key: [redacted]');
  expect(connection).toHaveTextContent('Matched entry: GET /t/*');
});

it('requires all relay slots and sends provider-scoped approval values', async () => {
  const { root, api } = setup();
  const approve = vi.spyOn(api, 'updateProviderApprovals').mockResolvedValue();
  const summary = getByText(root, 'Approve Alice', { selector: 'summary' });
  const section = summary.closest('details')!;
  section.open = true;
  fill(section, 'Api-Username', 'alice');
  submit(section, 'Approve');
  await waitFor(() =>
    expect(getByRole(section, 'alert')).toHaveTextContent('Enter a value for X-Team'),
  );
  expect(approve).not.toHaveBeenCalled();
  fill(section, 'X-Team', 'ops');
  submit(section, 'Approve');
  expect(approve).toHaveBeenCalledWith(
    'c_alice',
    [{ id: 'forum', approved: true, client_values: { 'Api-Username': 'alice', 'X-Team': 'ops' } }],
    4,
  );
});

it('re-approves an existing relay client without issuing a token and shows existing-token instructions', () => {
  const { root, api } = setup({ ...state, callers: [granted] });
  const approve = vi.spyOn(api, 'updateProviderApprovals').mockResolvedValue();
  const create = vi.spyOn(api, 'createProviderCaller');
  const row = getByRole(root, 'form', { name: 'Update Alice’s relay values' });
  expect(getByLabelText(row, 'Api-Username')).toHaveValue('alice');
  fill(row, 'Api-Username', 'alice-new');
  submit(row, 'Save values & re-approve');
  expect(approve).toHaveBeenCalledWith(
    'c_alice',
    [
      {
        id: 'forum',
        approved: true,
        client_values: { 'Api-Username': 'alice-new', 'X-Team': 'ops' },
      },
    ],
    4,
  );
  expect(create).not.toHaveBeenCalled();
  expect(root.querySelector('.relay-handoff')).toHaveTextContent('Api-Key: Token <token>');
  expect(queryByRole(root, 'heading', { name: 'Copy this token now' })).toBeNull();
});

it('keeps a client waiting for a new per-client header in view and prefills its other values', () => {
  const waiting: ProxyCaller = {
    ...alice,
    pending: [route.name],
    client_values: { [route.name]: { 'Api-Username': 'alice' } },
  };
  const clients = setup({ ...state, callers: [waiting] }, callersView);
  expect(clients.root.querySelector('.client-row')).toHaveTextContent('forum (needs approval)');

  const { root, api } = setup({ ...state, callers: [waiting] });
  const approve = vi.spyOn(api, 'updateProviderApprovals').mockResolvedValue();
  expect(root.querySelector('.provider-list-item')).toHaveTextContent('1 client needs approval');
  const row = root.querySelector<HTMLElement>('.route-access-client')!;
  expect(row).toHaveTextContent('Alice');
  expect(row).toHaveTextContent('Needs approval');
  expect(queryByRole(row, 'button', { name: 'Save values & re-approve' })).toBeNull();
  const section = getByText(root, 'Approve Alice (needs approval)', {
    selector: 'summary',
  }).closest('details')!;
  section.open = true;
  expect(getByLabelText(section, 'Api-Username')).toHaveValue('alice');
  fill(section, 'X-Team', 'ops');
  submit(section, 'Approve');
  expect(approve).toHaveBeenCalledWith(
    'c_alice',
    [{ id: 'forum', approved: true, client_values: { 'Api-Username': 'alice', 'X-Team': 'ops' } }],
    4,
  );
});

it.each(['Providers', 'Clients'])(
  'shows relay connection details with the one-time token from %s',
  async (page) => {
    const { root, api } = setup(
      { ...state, callers: [] },
      page === 'Clients' ? callersView : routesView,
    );
    const create = vi
      .spyOn(api, 'createProviderCaller')
      .mockResolvedValue({ token: 'tlp_client-token', caller: granted });
    if (page === 'Clients') fireEvent.click(getByRole(root, 'checkbox', { name: 'forum' }));
    fill(root, 'Client name', 'Alice');
    fill(root, 'Api-Username', 'alice');
    fill(root, 'X-Team', 'ops');
    submit(root, 'Create client');
    expect(create).toHaveBeenCalledWith('Alice', ['forum'], 4, granted.client_values);
    await waitFor(() =>
      expect(getByRole(root, 'heading', { name: 'Copy this token now' })).toBeVisible(),
    );
    expect(root.querySelector('.caller-token')).toHaveValue('tlp_client-token');
    const handoff = root.querySelector('.relay-handoff');
    expect(handoff).toHaveTextContent(`${location.origin}/discuss/`);
    expect(handoff).toHaveTextContent('Api-Key: Token <token>');
    expect(handoff).toHaveTextContent('Api-Key (value hidden)');
    expect(handoff).toHaveTextContent('Api-Username: alice');
    expect(handoff).toHaveTextContent('X-Tenant: example');
    expect(handoff).not.toHaveTextContent('private-secret-ref');
    expect(root).not.toHaveTextContent('TERM_LLM_PROXY_TOKEN');
    expect(queryByRole(root, 'button', { name: 'Copy YAML' })).toBeNull();
  },
);

it('re-approves changed values from Clients and supports an explicitly empty slot', async () => {
  const { root, api } = setup({ ...state, callers: [granted] }, callersView);
  const approve = vi.spyOn(api, 'updateProviderApprovals').mockResolvedValue();
  fireEvent.click(root.querySelector('.client-toggle')!);
  const editor = root.querySelector<HTMLElement>('.client-detail form')!;
  fill(editor, 'X-Team', '');
  submit(editor, 'Save approvals');
  await waitFor(() =>
    expect(getByRole(editor, 'alert')).toHaveTextContent('Enter a value for X-Team'),
  );
  expect(approve).not.toHaveBeenCalled();
  fireEvent.click(getByRole(editor, 'checkbox', { name: 'Send an empty value for X-Team' }));
  submit(editor, 'Save approvals');
  expect(approve).toHaveBeenCalledWith(
    'c_alice',
    [{ id: 'forum', approved: true, client_values: { 'Api-Username': 'alice', 'X-Team': '' } }],
    4,
  );
});

it('sends a one-click GET from the Test tab with preselected approved client and keeps dry run under Connection', async () => {
  const bob: ProxyCaller = {
    id: 'c_bob',
    name: 'Bob',
    created: 2,
    grants: [],
    created_by: '',
    external_id: '',
    revoked: false,
  };
  const { root, api } = setup({
    ...state,
    callers: [bob, granted],
    providers: [{ ...state.providers[0], status: 'grey', testable: false }],
  });
  const test = vi.spyOn(api, 'testProvider').mockResolvedValue({
    ok: true,
    status: 200,
    latency_ms: 140,
    message: 'HTTP 200 OK',
    health: {
      status: 'green',
      reason: '',
      last_success_ms: Date.now(),
      last_success_source: 'test',
      last_test_ms: Date.now(),
      last_test_ok: true,
    },
  });
  // Opening the Test tab never sends a request automatically.
  const testPanel = openTab(root, 'Test');
  expect(test).not.toHaveBeenCalled();
  // Approved client is preselected even though Bob is newer.
  expect(getByLabelText(testPanel, 'Client headers')).toHaveValue(granted.id);
  expect(getByLabelText(testPanel, 'Path')).toHaveValue('/t/');
  submit(testPanel, 'Send GET');
  await waitFor(() =>
    expect(test).toHaveBeenCalledWith('forum', { path: '/t/', client_id: 'c_alice' }),
  );
  expect(getByRole(testPanel, 'status')).toHaveTextContent('✓ HTTP 200 OK');
  expect(getByRole(testPanel, 'status')).toHaveTextContent('140 ms');
  expect(getByRole(testPanel, 'status')).toHaveTextContent('GET https://forum.example.test/api/t/');
  // Dots update in place while keeping the manual result visible.
  expect(root.querySelector('.provider-detail-title .provider-dot')).toHaveClass(
    'provider-dot-green',
  );
  expect(root.querySelector('.provider-list-item .provider-dot')).toHaveClass('provider-dot-green');
  expect(getByRole(testPanel, 'status')).toHaveTextContent('✓ HTTP 200 OK');

  // Selecting an unapproved client blocks submission inline with a link to Access.
  fireEvent.change(getByLabelText(testPanel, 'Client headers'), { target: { value: bob.id } });
  expect(getByRole(testPanel, 'status')).toBeEmptyDOMElement();
  submit(testPanel, 'Send GET');
  expect(getByRole(testPanel, 'status')).toHaveTextContent(
    'This client needs approval under Access',
  );
  expect(test).toHaveBeenCalledTimes(1);
});

it('omits the client selector when a relay needs no client_values and switches path per GET rule', async () => {
  const multiRuleRoute: ProxyAdminRoute = {
    ...route,
    allow: ['GET =/health', 'GET /t/*', 'POST =/posts.json'],
    client_values: [],
  };
  const { root, api } = setup({
    ...state,
    callers: [],
    routes: [multiRuleRoute],
    providers: [{ ...state.providers[0], status: 'grey', testable: undefined }],
  });
  const test = vi.spyOn(api, 'testProvider').mockResolvedValue({
    ok: true,
    status: 200,
    latency_ms: 88,
    message: 'HTTP 200 OK',
  });
  const testPanel = openTab(root, 'Test');
  expect(testPanel.querySelector('select[id]')).not.toBeNull();
  expect(queryByRole(testPanel, 'combobox', { name: 'Client headers' })).toBeNull();
  expect(getByLabelText(testPanel, 'Path')).toHaveValue('/health');
  fireEvent.change(getByLabelText(testPanel, 'Rule'), { target: { value: 'GET /t/*' } });
  expect(getByLabelText(testPanel, 'Path')).toHaveValue('/t/');
  fill(testPanel, 'Path', '/t/42');
  submit(testPanel, 'Send GET');
  await waitFor(() => expect(test).toHaveBeenCalledWith('forum', { path: '/t/42' }));
  expect(getByRole(testPanel, 'status')).toHaveTextContent(
    'GET https://forum.example.test/api/t/42',
  );
});

it('shows testing unavailable for a relay whose allow list permits no GET requests', () => {
  const postOnly: ProxyAdminRoute = { ...route, allow: ['POST =/hooks'], client_values: [] };
  const { root } = setup({
    ...state,
    routes: [postOnly],
    providers: [{ ...state.providers[0], status: 'grey', testable: undefined }],
  });
  const testPanel = openTab(root, 'Test');
  expect(testPanel).toHaveTextContent('does not allow GET requests');
  expect(queryByRole(testPanel, 'button', { name: 'Send GET' })).toBeNull();
});

const bqExchange: ProxyExchange = {
  type: 'oauth2_jwt_bearer',
  secret: 'analytics-sa',
  token_url: 'https://oauth2.googleapis.com/token',
  allowed_origin: 'https://bigquery.googleapis.com',
  signing: { algorithm: 'RS256', key_field: 'private_key', kid: { field: 'private_key_id' } },
  assertion_lifetime_seconds: 300,
  claims: {
    iss_field: 'client_email',
    aud: 'https://oauth2.googleapis.com/token',
    scope: 'https://www.googleapis.com/auth/bigquery.readonly',
  },
};

const crmExchange: ProxyExchange = {
  type: 'oauth2_jwt_bearer',
  secret: 'salesforce-pem',
  token_url: 'https://login.salesforce.com/services/oauth2/token',
  allowed_origin: 'https://acme.my.salesforce.com',
  signing: { algorithm: 'RS256' },
  assertion_lifetime_seconds: 180,
  claims: {
    iss: 'crm-client',
    aud: 'https://login.salesforce.com',
    sub: 'integration@example.com',
  },
};

it('creates a relay backed by a matching credential exchange with fixed Authorization Bearer and rejects origin mismatch', async () => {
  const { root, api, context } = setup({
    ...state,
    secrets: [
      { name: 'plain-key', source: 'stored', routes: null, format: 'text' },
      { name: 'analytics-sa', source: 'stored', routes: null, format: 'json' },
      { name: 'salesforce-pem', source: 'stored', routes: null, format: 'pem' },
    ],
    exchanges: { 'analytics-reader': bqExchange, 'crm-sync': crmExchange },
    exchange_status: {
      'analytics-reader': {
        issuer: 'reader@project.iam.gserviceaccount.com',
        cached: true,
      },
    },
  });
  const create = vi.spyOn(api, 'createProvider').mockResolvedValue({ revision: 5 });

  click(root, 'Add provider');
  click(getByRole(root, 'region', { name: 'Relay' }), 'Relay to an HTTPS API');

  fill(root, 'Relay name', 'bigquery');
  fill(root, 'Upstream base URL', 'https://bigquery.googleapis.com:443/bigquery/v2');
  fill(root, 'Allow entries', 'POST =/queries');

  // Structured JSON/PEM secrets must be excluded from static Stored secret selector.
  fireEvent.change(getByLabelText(root, 'Upstream key source'), { target: { value: 'existing' } });
  const secretSelect = getByLabelText(root, 'Stored secret') as HTMLSelectElement;
  expect([...secretSelect.options].map((o) => o.value)).toEqual(['', 'plain-key']);

  // Switching to credential exchange fixes Authorization: Bearer and filters by matching origin.
  fireEvent.change(getByLabelText(root, 'Upstream key source'), { target: { value: 'exchange' } });
  expect(getByLabelText(root, 'Upstream key format')).not.toBeVisible();
  expect(getByLabelText(root, 'Upstream key header')).not.toBeVisible();

  const exchangeSelect = getByLabelText(root, 'Credential exchange') as HTMLSelectElement;
  expect([...exchangeSelect.options].map((o) => o.value)).toEqual(['', 'analytics-reader']);

  fireEvent.change(exchangeSelect, { target: { value: 'analytics-reader' } });
  expect(root.textContent).toContain('Authorization: Bearer <exchange: analytics-reader>');
  expect(root.textContent).toContain('reader@project.iam.gserviceaccount.com');

  // Changing upstream URL to a mismatched origin displays an inline error and blocks submit.
  fill(root, 'Upstream base URL', 'https://other.example.test/api');
  expect(root.textContent).toContain('Origin mismatch: exchange analytics-reader allows');
  submit(root, 'Create relay');
  await waitFor(() =>
    expect(getByRole(root, 'alert')).toHaveTextContent(
      'Origin mismatch: exchange analytics-reader',
    ),
  );
  expect(create).not.toHaveBeenCalled();

  // Restoring matching origin succeeds and writes Authorization: { exchange, prefix: 'Bearer ' }.
  fill(root, 'Upstream base URL', 'https://bigquery.googleapis.com/bigquery/v2');
  submit(root, 'Create relay');
  await waitFor(() =>
    expect(create).toHaveBeenCalledWith(4, {
      family: 'relay',
      name: 'bigquery',
      label: 'bigquery',
      route: {
        local_prefix: '/bigquery/',
        upstream: 'https://bigquery.googleapis.com/bigquery/v2',
        enabled: true,
        caller_auth: { header: 'Authorization', prefix: 'Bearer ' },
        set_headers: {
          Authorization: { exchange: 'analytics-reader', prefix: 'Bearer ' },
        },
        allow: ['POST =/queries'],
        client_values: undefined,
        rate_limit_per_minute: undefined,
      },
    }),
  );
  await waitFor(() => expect(context.refresh).toHaveBeenCalledWith('route:bigquery'));
});

it('displays and preserves exchange references on relay detail and edit', async () => {
  const exchangeRoute: ProxyAdminRoute = {
    ...route,
    name: 'bigquery',
    provider: 'bigquery',
    upstream: 'https://bigquery.googleapis.com/bigquery/v2',
    local_prefix: '/bigquery/',
    caller_auth: { header: 'Authorization', prefix: 'Bearer ' },
    set_headers: {
      Authorization: { exchange: 'analytics-reader', prefix: 'Bearer ' },
      'X-Tenant': { value: 'ops' },
    },
    client_values: undefined,
  };
  const snapshot: ProxyState = {
    ...state,
    routes: [exchangeRoute],
    providers: [
      {
        id: 'bigquery',
        label: 'BigQuery',
        family: 'relay',
        routes: ['bigquery'],
        status: 'green',
        reason: '',
        testable: false,
      },
    ],
    exchanges: { 'analytics-reader': bqExchange },
    exchange_status: {
      'analytics-reader': {
        issuer: 'reader@project.iam.gserviceaccount.com',
        cached: false,
        last_error: 'token endpoint returned HTTP 400',
      },
    },
  };
  const { root, api, context } = setup(snapshot);
  const config = vi.spyOn(api, 'config').mockResolvedValue();

  // Header credentialSummary reflects the exchange rather than "No upstream credential".
  expect(root.querySelector('.provider-detail-meta')).toHaveTextContent(
    'Exchange analytics-reader',
  );

  // Delete confirmation explains exchanges stay until removed separately.
  const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false);
  const settings = openTab(root, 'Settings');
  click(settings, 'Delete provider bigquery');
  expect(confirm.mock.calls[0]?.[0]).toContain(
    'Credential exchanges stay until removed separately.',
  );

  // Connection tab shows exchange details and navigates to Exchanges.
  const connection = openTab(root, 'Connection');
  expect(connection).toHaveTextContent(
    'Upstream credential exchange: analytics-reader (Authorization: Bearer <token>)',
  );
  expect(connection).toHaveTextContent('reader@project.iam.gserviceaccount.com');
  expect(connection).toHaveTextContent('token endpoint returned HTTP 400');
  expect(connection).toHaveTextContent('Fixed or key-backed headers: X-Tenant');

  click(connection, 'View exchanges');
  expect(context.navigate).toHaveBeenCalledWith('Exchanges', 'exchange:analytics-reader');

  // Editing preserves exchange reference and keeps Authorization: Bearer fixed.
  click(connection, 'Edit bigquery');
  expect(getByLabelText(connection, 'Upstream key source')).toHaveValue('exchange');
  expect(getByLabelText(connection, 'Credential exchange')).toHaveValue('analytics-reader');
  expect(getByLabelText(connection, 'Upstream key format')).not.toBeVisible();

  fill(connection, 'Rate limit per client per minute', '60');
  submit(connection, 'Save relay');
  await waitFor(() =>
    expect(config).toHaveBeenCalledWith(snapshot, [
      {
        ...exchangeRoute,
        rate_limit_per_minute: 60,
        set_headers: {
          Authorization: { exchange: 'analytics-reader', prefix: 'Bearer ' },
          'X-Tenant': { value: 'ops' },
        },
      },
    ]),
  );
});

it('excludes structured JSON and PEM secrets from static header selectors in providerForm and routeForm', () => {
  const api = new ProxyClient(vi.fn());
  const context: UIContext = {
    run: async (action) => {
      await action();
      return true;
    },
    refresh: vi.fn().mockResolvedValue(undefined),
    announce: vi.fn(),
    toast: vi.fn(),
    navigate: vi.fn(),
    protectToken: vi.fn(),
  };
  const mixedState: ProxyState = {
    ...state,
    secrets: [
      { name: 'openai', source: 'stored', routes: null, format: 'json' },
      { name: 'pem-key', source: 'stored', routes: null, format: 'pem' },
      { name: 'plain-api-key', source: 'stored', routes: null, format: 'text' },
      { name: 'legacy-key', source: 'stored', routes: null },
    ],
  };
  const preset: ProxyPreset = {
    id: 'openai',
    label: 'OpenAI',
    upstream: 'https://api.openai.com/v1',
    auth: { header: 'Authorization', prefix: 'Bearer ' },
    family: 'inference',
  };

  // providerForm must NOT auto-select structured secret matching preset.id and must omit json/pem.
  const pf = providerForm(preset, mixedState, api, context, vi.fn());
  document.body.append(pf);
  expect(getByLabelText(pf, 'Credential source')).toHaveValue('new');
  fireEvent.change(getByLabelText(pf, 'Credential source'), { target: { value: 'existing' } });
  const providerSecret = getByLabelText(pf, 'Secret name') as HTMLSelectElement;
  expect([...providerSecret.options].map((o) => o.value)).toEqual([
    '',
    'plain-api-key',
    'legacy-key',
  ]);
  pf.remove();

  // routeForm single substitution must omit json/pem secrets.
  const rf = routeForm(mixedState, api, context, vi.fn(), undefined, preset);
  document.body.append(rf);
  const routeSecret = getByLabelText(rf, 'Secret name') as HTMLSelectElement;
  expect([...routeSecret.options].map((o) => o.value)).toEqual(['', 'plain-api-key', 'legacy-key']);
  rf.remove();

  // routeForm shared subpath rule selector must omit json/pem secrets.
  const unifiedPreset: ProxyPreset = {
    ...preset,
    id: 'exa',
    label: 'Exa',
    rules: [
      {
        path_prefix: '/search/',
        upstream: 'https://api.exa.ai/',
        auth: { header: 'x-api-key', prefix: '' },
      },
    ],
  };
  const urf = routeForm(mixedState, api, context, vi.fn(), undefined, unifiedPreset);
  document.body.append(urf);
  const sharedSecret = getByLabelText(urf, 'Secret name') as HTMLSelectElement;
  expect([...sharedSecret.options].map((o) => o.value)).toEqual([
    '',
    'plain-api-key',
    'legacy-key',
  ]);
  urf.remove();
});

it('creates an exchange inline without losing the relay draft or submitting a stale revision', async () => {
  const initial: ProxyState = {
    ...state,
    secrets: [
      {
        name: 'analytics-sa',
        source: 'stored',
        routes: [],
        format: 'json',
        key_fields: ['private_key'],
        public_fields: ['client_email', 'private_key_id'],
      },
    ],
  };
  const { root, api, context } = setup(initial);
  const save = vi.spyOn(api, 'saveExchange').mockResolvedValue(undefined);
  const create = vi.spyOn(api, 'createProvider').mockResolvedValue({ revision: 6 });
  vi.mocked(context.refresh).mockResolvedValueOnce({
    ...initial,
    revision: 5,
    exchanges: { reader: bqExchange },
  });
  click(root, 'Add provider');
  click(getByRole(root, 'region', { name: 'Relay' }), 'Relay to an HTTPS API');
  fill(root, 'Relay name', 'bigquery');
  fill(root, 'Upstream base URL', 'https://bigquery.googleapis.com/bigquery/v2');
  fill(root, 'Allow entries', 'POST =/queries');
  fireEvent.change(getByLabelText(root, 'Upstream key source'), { target: { value: 'exchange' } });
  click(root, 'New exchange');
  const dialog = getByRole(root, 'dialog');
  fireEvent.click(getByRole(dialog, 'button', { name: /Google service account/ }));
  fill(dialog, 'Exchange name', 'reader');
  expect(getByLabelText(dialog, 'Allowed upstream origin')).toHaveValue(bqExchange.allowed_origin);
  submit(dialog, 'Create exchange');
  await waitFor(() => expect(getByLabelText(root, 'Credential exchange')).toHaveValue('reader'));
  expect(save).toHaveBeenCalledWith(
    4,
    'reader',
    expect.objectContaining({ allowed_origin: bqExchange.allowed_origin }),
  );
  expect(create).not.toHaveBeenCalled();
  submit(root, 'Create relay');
  await waitFor(() =>
    expect(create).toHaveBeenCalledWith(5, expect.objectContaining({ name: 'bigquery' })),
  );
});
