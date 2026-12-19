import { afterEach, describe, expect, it, vi } from 'vitest';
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
  type ProxyState,
} from '../src/api/proxy-client';
import type { UIContext } from './dom';
import { exchangeCreator } from './exchange-form';
import { exchangesView } from './exchanges';

const bqRoute: ProxyAdminRoute = {
  name: 'bigquery',
  provider: 'bigquery',
  upstream: 'https://bigquery.googleapis.com/bigquery/v2/projects/demo',
  local_prefix: '/bigquery/',
  enabled: true,
  allow_insecure_http: false,
  profile: '',
  serves: [],
  caller_auth: { header: 'Authorization', prefix: 'Bearer ' },
  set_headers: { Authorization: { exchange: 'analytics-reader', prefix: 'Bearer ' } },
  allow: ['POST =/queries'],
  rate_limit_per_minute: 30,
};

const callers: ProxyCaller[] = [
  {
    id: 'c_1',
    name: 'analytics-tool',
    created: 1,
    grants: ['bigquery'],
    created_by: '',
    external_id: '',
    revoked: false,
  },
  {
    id: 'c_2',
    name: 'reporting-job',
    created: 1,
    grants: ['bigquery'],
    created_by: '',
    external_id: '',
    revoked: false,
  },
];

const analyticsExchange: ProxyExchange = {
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
  secret: 'salesforce-key',
  token_url: 'https://login.salesforce.com/services/oauth2/token',
  allowed_origin: 'https://acme.my.salesforce.com',
  signing: { algorithm: 'RS256' },
  assertion_lifetime_seconds: 180,
  claims: {
    iss: 'connected-app-consumer',
    aud: 'https://login.salesforce.com',
    sub: 'integration@example.com',
  },
};

function makeState(overrides: Partial<ProxyState> = {}): ProxyState {
  const futureSec = Math.floor(Date.now() / 1000) + 2700;
  return {
    mode: 'ui',
    auth: 'bearer',
    revision: 7,
    csrf: 'test',
    defaults: null,
    admin_keys: [],
    providers: [
      {
        id: 'bigquery',
        label: 'BigQuery',
        family: 'relay',
        routes: ['bigquery'],
        status: 'green',
        reason: '',
      },
    ],
    routes: [bqRoute],
    callers,
    secrets: [
      {
        name: 'analytics-sa',
        source: 'stored',
        routes: [],
        format: 'json',
        key_fields: ['private_key'],
        public_fields: ['client_email', 'private_key_id', 'project_id'],
        exchanges: ['analytics-reader'],
      },
      {
        name: 'alt-sa',
        source: 'stored',
        routes: [],
        format: 'json',
        key_fields: ['rsa_key'],
        public_fields: ['issuer', 'kid'],
      },
      {
        name: 'salesforce-key',
        source: 'stored',
        routes: [],
        format: 'pem',
        exchanges: ['crm-sync'],
      },
      {
        name: 'reader',
        source: 'stored',
        format: 'json',
        public_fields: ['client_id'],
        routes: [],
      },
      {
        name: 'forum-api-key',
        source: 'stored',
        routes: [],
        format: 'text',
      },
    ],
    exchanges: {
      'analytics-reader': analyticsExchange,
      'crm-sync': crmExchange,
    },
    exchange_status: {
      'analytics-reader': {
        issuer: 'analytics-sa@demo.iam.gserviceaccount.com',
        cached: true,
        expires_at: futureSec,
      },
      'crm-sync': {
        issuer: 'connected-app-consumer',
        cached: false,
        last_error: 'token endpoint returned 400 invalid_grant',
      },
    },
    ...overrides,
  };
}

function makeContext(): UIContext {
  return {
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
}

function setup(state = makeState()) {
  const api = new ProxyClient(vi.fn());
  const context = makeContext();
  const root = exchangesView(state, api, context);
  document.body.append(root);
  return { root, api, context, state };
}

function fill(root: HTMLElement, label: string, value: string) {
  fireEvent.input(getByLabelText(root, label, { exact: true }), { target: { value } });
}

function choose(root: HTMLElement, label: string, value: string) {
  fireEvent.change(getByLabelText(root, label, { exact: true }), { target: { value } });
}

function openTab(root: HTMLElement, name: string) {
  fireEvent.click(getByRole(root, 'tab', { name }));
  return getByRole(root, 'tabpanel', { name });
}

afterEach(() => document.body.replaceChildren());

describe('exchangesView', () => {
  it('shows the imported Colab grant without fabricating JWT settings', () => {
    const { root } = setup(
      makeState({
        exchanges: {
          colab: {
            type: 'oauth2_refresh_token',
            secret: 'colab-oauth',
            token_url: 'https://oauth2.googleapis.com/token',
            allowed_origin: 'https://colab.research.google.com',
          },
        },
      }),
    );
    expect(root.textContent).toContain('OAuth 2.0 refresh token');
    expect(root.textContent).toContain('all active Colab runtimes');
    expect(root.textContent).not.toContain('RS256');
    const yaml = openTab(root, 'YAML').textContent;
    expect(yaml).toContain('type: oauth2_refresh_token');
    expect(yaml).not.toMatch(/signing:|claims:|assertion_lifetime_seconds:/);
    expect(openTab(root, 'Configuration').textContent).toContain('Import configuration');
  });

  it('shows the scope and relay warning for a custom refresh grant', () => {
    const { root } = setup(
      makeState({
        exchanges: {
          reports: {
            type: 'oauth2_refresh_token',
            secret: 'reader',
            token_url: 'https://login.example.com/token',
            allowed_origin: 'https://api.example.com',
            scope: 'reports.read',
          },
        },
      }),
    );
    expect(root.textContent).toContain('Only allow trusted API paths');
    expect(root.textContent).not.toMatch(/Colab|RS256/);
    expect(root.textContent).toContain('reports.read');
    expect(openTab(root, 'YAML').textContent).toContain('scope: "reports.read"');
    expect(openTab(root, 'Configuration').textContent).toContain('must match the credential');
  });

  it('preserves an injected Credentials switch in .providers-intro-actions across wizard open and cancel', () => {
    const { root } = setup();
    const actionsSlot = root.querySelector('.providers-intro-actions');
    expect(actionsSlot).not.toBeNull();
    const credSwitch = document.createElement('div');
    credSwitch.className = 'cred-switch';
    credSwitch.textContent = 'Secrets | Exchanges';
    actionsSlot?.prepend(credSwitch);

    fireEvent.click(getByRole(root, 'button', { name: 'Add exchange' }));
    expect(getByText(root, 'Choose a starting point')).toBeInTheDocument();

    fireEvent.click(getByRole(root, 'button', { name: 'Cancel' }));
    expect(root.querySelector('.providers-intro-actions .cred-switch')).toBe(credSwitch);
  });

  it('displays live overview cache, server error status, YAML preview, and navigation links', () => {
    const { root, context } = setup();
    expect(getByRole(root, 'heading', { name: 'Credential exchanges' })).toBeInTheDocument();
    expect(root).toHaveTextContent('analytics-sa@demo.iam.gserviceaccount.com');
    expect(root).toHaveTextContent(/Cached · \d+ min left/);

    fireEvent.click(getByRole(root, 'button', { name: 'analytics-sa' }));
    expect(context.navigate).toHaveBeenCalledWith('Secrets', 'secret:analytics-sa');

    fireEvent.click(getByRole(root, 'button', { name: 'Open relay' }));
    expect(context.navigate).toHaveBeenCalledWith('Routes', 'route:bigquery');

    const yamlPanel = openTab(root, 'YAML');
    expect(yamlPanel).toHaveTextContent('iss_field: "client_email"');
    expect(yamlPanel).toHaveTextContent('Relay header · bigquery');

    // Switch to failed exchange in sidebar.
    fireEvent.click(root.querySelector<HTMLButtonElement>('[data-exchange="crm-sync"]')!);
    openTab(root, 'Overview');
    expect(root).toHaveTextContent('Last exchange error');
    expect(root).toHaveTextContent('token endpoint returned 400 invalid_grant');
  });

  it('shows the saved test result in the header and list without claiming a cached token', async () => {
    const { root, api } = setup(makeState({ exchange_status: {} }));
    vi.spyOn(api, 'testExchange')
      .mockResolvedValueOnce({ ok: true })
      .mockResolvedValueOnce({ ok: false, error: 'invalid_grant' });
    const run = () => fireEvent.click(getByRole(root, 'button', { name: 'Test exchange' }));
    const item = () => root.querySelector('[data-exchange="analytics-reader"]')!;
    expect(root).toHaveTextContent('On demand');
    run();
    await waitFor(() => expect(root).toHaveTextContent('Test passed'));
    expect(root.querySelector('.provider-detail-title .provider-dot-green')).not.toBeNull();
    expect(item().querySelector('.provider-dot-green')).not.toBeNull();
    expect(root).toHaveTextContent('No token cached');
    expect(root).toHaveTextContent('Issued on demand');
    fireEvent.click(getByRole(root, 'button', { name: 'Dismiss' }));
    expect(root).toHaveTextContent('Test passed');
    run();
    await waitFor(() => expect(root).toHaveTextContent('Exchange test failed'));
    expect(root).not.toHaveTextContent('Test passed');
    expect(item().querySelector('.provider-dot-red')).not.toBeNull();
  });

  it('runs a live Overview test exchange and shows success and failure traces', async () => {
    const { root, api } = setup();
    const testSpy = vi
      .spyOn(api, 'testExchange')
      .mockResolvedValueOnce({ ok: true })
      .mockResolvedValueOnce({ ok: false, error: 'invalid_grant' });

    fireEvent.click(getByRole(root, 'button', { name: 'Test exchange' }));
    await waitFor(() => expect(root).toHaveTextContent('Exchange test succeeded'));
    expect(testSpy).toHaveBeenCalledWith(analyticsExchange);
    expect(root).toHaveTextContent('Discarded test token');

    fireEvent.click(getByRole(root, 'button', { name: 'Dismiss' }));
    expect(root).not.toHaveTextContent('Exchange test succeeded');

    fireEvent.click(getByRole(root, 'button', { name: 'Test exchange' }));
    await waitFor(() => expect(root).toHaveTextContent('Exchange test failed'));
    expect(root).toHaveTextContent('invalid_grant');
  });

  it('does not attribute a delayed success to an edited draft', async () => {
    const { root, api } = setup();
    let finish!: () => void;
    const pending = new Promise<{ ok: boolean }>((resolve) => {
      finish = () => resolve({ ok: true });
    });
    vi.spyOn(api, 'testExchange').mockReturnValue(pending);
    const edit = openTab(root, 'Configuration');
    fireEvent.click(getByRole(edit, 'button', { name: 'Test exchange' }));
    expect(edit).toHaveTextContent('Testing exchange');
    fill(edit, 'OAuth scope', 'different.scope');
    finish();
    await pending;
    expect(edit).not.toHaveTextContent('Exchange test succeeded');
  });

  it('creates an exchange from templates with dynamic JSON/PEM field mapping, draft test, and save', async () => {
    const { root, api, context } = setup();
    const testSpy = vi.spyOn(api, 'testExchange').mockResolvedValue({ ok: true });
    const saveSpy = vi.spyOn(api, 'saveExchange').mockResolvedValue(undefined);

    fireEvent.click(getByRole(root, 'button', { name: 'Add exchange' }));
    fireEvent.click(getByRole(root, 'button', { name: /Google service account/ }));

    // Plain API keys and refresh credentials must not appear in Signing secret options.
    const secretSelect = getByLabelText(root, 'Signing secret') as HTMLSelectElement;
    const choices = [...secretSelect.options].map((o) => o.value);
    expect(choices).not.toContain('forum-api-key');
    expect(choices).not.toContain('reader');

    // Switch to second JSON secret and verify dynamic key_fields / public_fields repopulation.
    choose(root, 'Signing secret', 'alt-sa');
    expect(getByLabelText(root, 'Private key field')).toHaveValue('rsa_key');
    expect(getByLabelText(root, 'Issuer field (iss)')).toHaveValue('issuer');

    // Switch to PEM secret: hides JSON fields and requires literal issuer.
    choose(root, 'Signing secret', 'salesforce-key');
    expect(getByLabelText(root, 'Private key field').closest('.exchange-grid')).toHaveAttribute(
      'hidden',
    );
    fill(root, 'Issuer (iss)', 'my-pem-issuer');

    // Switch back to analytics-sa JSON secret.
    choose(root, 'Signing secret', 'analytics-sa');
    choose(root, 'Issuer source', 'field');
    choose(root, 'Issuer field (iss)', 'client_email');
    choose(root, 'Key ID field (kid)', 'private_key_id');

    fill(root, 'Exchange name', 'warehouse-reader');
    fill(root, 'Allowed upstream origin', 'https://bigquery.googleapis.com');
    fill(root, 'OAuth scope', 'https://www.googleapis.com/auth/bigquery.readonly');

    // Draft test before saving.
    fireEvent.click(getByRole(root, 'button', { name: 'Test exchange' }));
    await waitFor(() => expect(root).toHaveTextContent('Exchange test succeeded'));
    expect(testSpy).toHaveBeenCalledTimes(1);
    expect(saveSpy).not.toHaveBeenCalled();

    // Save exchange.
    fireEvent.submit(getByRole(root, 'button', { name: 'Create exchange' }).closest('form')!);
    await waitFor(() => expect(saveSpy).toHaveBeenCalledTimes(1));
    expect(saveSpy).toHaveBeenCalledWith(7, 'warehouse-reader', {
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
    });
    expect(context.refresh).toHaveBeenCalledWith('exchange:warehouse-reader');
  });

  it('keeps approvals for a change only to assertion lifetime', async () => {
    const { root, api } = setup();
    const save = vi.spyOn(api, 'saveExchange').mockResolvedValue(undefined);
    const panel = openTab(root, 'Configuration');
    fill(panel, 'Assertion lifetime (seconds)', '120');
    fireEvent.submit(getByRole(panel, 'button', { name: 'Save changes' }).closest('form')!);
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(queryByRole(root, 'dialog')).toBeNull();
  });

  it('confirms affected approved clients when editing a referenced exchange', async () => {
    const { root, api, context } = setup();
    const saveSpy = vi.spyOn(api, 'saveExchange').mockResolvedValue(undefined);
    const configPanel = openTab(root, 'Configuration');

    fill(configPanel, 'OAuth scope', 'https://www.googleapis.com/auth/bigquery');
    expect(root).toHaveTextContent('Unsaved changes');

    fireEvent.submit(getByRole(configPanel, 'button', { name: 'Save changes' }).closest('form')!);
    const dialog = getByRole(root, 'dialog', { name: 'Review access changes' });
    expect(dialog).toHaveTextContent('2 approved clients');
    expect(dialog).toHaveTextContent('analytics-tool · reporting-job');

    // Cancelling keeps editing and does not call API.
    fireEvent.click(getByRole(dialog, 'button', { name: 'Keep editing' }));
    expect(saveSpy).not.toHaveBeenCalled();

    // Confirming saves and refreshes.
    fireEvent.submit(getByRole(configPanel, 'button', { name: 'Save changes' }).closest('form')!);
    const confirmDialog = getByRole(root, 'dialog', { name: 'Review access changes' });
    fireEvent.click(getByRole(confirmDialog, 'button', { name: 'Save and pause access' }));
    await waitFor(() => expect(saveSpy).toHaveBeenCalledTimes(1));
    expect(context.refresh).toHaveBeenCalledWith('exchange:analytics-reader');
  });

  it('blocks deleting an in-use exchange and deletes an unused exchange with confirmation', async () => {
    const { root, api, context } = setup();
    const deleteSpy = vi.spyOn(api, 'deleteExchange').mockResolvedValue(undefined);
    const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(true);

    const inUseConfig = openTab(root, 'Configuration');
    expect(
      getByRole(inUseConfig, 'button', { name: 'Delete exchange analytics-reader' }),
    ).toBeDisabled();

    // Switch to unused exchange crm-sync.
    fireEvent.click(root.querySelector<HTMLButtonElement>('[data-exchange="crm-sync"]')!);
    const unusedConfig = openTab(root, 'Configuration');
    const delBtn = getByRole(unusedConfig, 'button', { name: 'Delete exchange crm-sync' });
    expect(delBtn).toBeEnabled();
    fireEvent.click(delBtn);

    await waitFor(() => expect(deleteSpy).toHaveBeenCalledWith(7, 'crm-sync'));
    expect(confirmSpy).toHaveBeenCalledTimes(1);
    expect(context.refresh).toHaveBeenCalled();
  });

  it('enforces file mode: read-only notice, no Add, no Configuration, and draft test blocked', () => {
    const { root } = setup(makeState({ mode: 'file' }));
    expect(root).toHaveTextContent('Exchanges are file-managed and read-only');
    expect(queryByRole(root, 'button', { name: 'Add exchange' })).toBeNull();
    expect(queryByRole(root, 'button', { name: 'Test exchange' })).toBeNull();
    expect(queryByRole(root, 'tab', { name: 'Configuration' })).toBeNull();
    expect(getByRole(root, 'tab', { name: 'Overview' })).toBeInTheDocument();
    expect(getByRole(root, 'tab', { name: 'YAML' })).toBeInTheDocument();
  });

  it('guides to Secrets when no JSON or PEM secrets exist', () => {
    const { root, context } = setup(
      makeState({
        exchanges: {},
        exchange_status: {},
        secrets: [{ name: 'plain-key', source: 'stored', routes: [], format: 'text' }],
      }),
    );
    expect(root).toHaveTextContent('No credential exchanges yet');
    fireEvent.click(getByRole(root, 'button', { name: 'Open Secrets' }));
    expect(context.navigate).toHaveBeenCalledWith('Secrets');
  });
});

describe('exchangeCreator (inline relay embed)', () => {
  it('locks allowed_origin, calls onSaved without refreshing global state, and handles API 400 inline', async () => {
    const state = makeState();
    const api = new ProxyClient(vi.fn());
    const context = makeContext();
    const onSaved = vi.fn();
    const onCancel = vi.fn();

    const saveSpy = vi
      .spyOn(api, 'saveExchange')
      .mockRejectedValueOnce(new ProxyAPIError(400, 'issuer is invalid'))
      .mockResolvedValueOnce(undefined);

    const creator = exchangeCreator(
      state,
      api,
      context,
      onSaved,
      onCancel,
      'https://bigquery.googleapis.com/bigquery/v2',
    );
    document.body.append(creator);

    expect(creator).toHaveTextContent(
      'This exchange will be restricted to https://bigquery.googleapis.com.',
    );
    fireEvent.click(getByRole(creator, 'button', { name: /Google service account/ }));

    const originInput = getByLabelText(creator, 'Allowed upstream origin') as HTMLInputElement;
    expect(originInput.value).toBe('https://bigquery.googleapis.com');
    expect(originInput.readOnly).toBe(true);

    fill(creator, 'Exchange name', 'bq-inline');
    fireEvent.submit(getByRole(creator, 'button', { name: 'Create exchange' }).closest('form')!);
    await waitFor(() => expect(creator).toHaveTextContent('issuer is invalid'));
    expect(onSaved).not.toHaveBeenCalled();

    fireEvent.submit(getByRole(creator, 'button', { name: 'Create exchange' }).closest('form')!);
    await waitFor(() => expect(onSaved).toHaveBeenCalledWith('bq-inline'));
    expect(saveSpy).toHaveBeenCalledTimes(2);
    expect(context.refresh).not.toHaveBeenCalled();

    fireEvent.click(getByRole(creator, 'button', { name: 'Cancel' }));
    expect(onCancel).toHaveBeenCalledTimes(1);
  });

  it('blocks creation and draft tests in file mode', () => {
    const state = makeState({ mode: 'file' });
    const api = new ProxyClient(vi.fn());
    const context = makeContext();
    const onCancel = vi.fn();

    const creator = exchangeCreator(
      state,
      api,
      context,
      vi.fn(),
      onCancel,
      'https://api.example.com',
    );
    document.body.append(creator);
    expect(creator).toHaveTextContent('Exchanges are file-managed and read-only');
    expect(queryByRole(creator, 'button', { name: 'Test exchange' })).toBeNull();
    fireEvent.click(getByRole(creator, 'button', { name: 'Cancel' }));
    expect(onCancel).toHaveBeenCalledTimes(1);
  });
});
