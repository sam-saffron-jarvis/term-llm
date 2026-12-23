import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  fireEvent,
  getByLabelText,
  getByRole,
  getByText,
  getByTitle,
  queryByLabelText,
  queryByRole,
  waitFor,
} from '@testing-library/preact';
import {
  ProxyAPIError,
  ProxyClient,
  type ProxyExchange,
  type ProxySecret,
  type ProxyState,
} from '../src/api/proxy-client';
import { mountProxy } from './app';
import type { UIContext } from './dom';
import { secretForm } from './security';

const sampleExchange: ProxyExchange = {
  type: 'oauth2_jwt_bearer',
  secret: 'analytics-sa',
  token_url: 'https://oauth2.googleapis.com/token',
  allowed_origin: 'https://bigquery.googleapis.com',
  signing: {
    algorithm: 'RS256',
    key_field: 'private_key',
    kid: { field: 'private_key_id' },
  },
  assertion_lifetime_seconds: 300,
  claims: {
    iss_field: 'client_email',
    aud: 'https://oauth2.googleapis.com/token',
    scope: 'https://www.googleapis.com/auth/bigquery.readonly',
  },
};

const sampleJSONSecret = JSON.stringify({
  client_email: 'reader@example.iam.gserviceaccount.com',
  private_key_id: 'key-1',
  private_key: '-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBg==\n-----END PRIVATE KEY-----\n',
});

const samplePEMSecret =
  '-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQ==\n-----END PRIVATE KEY-----\n';

function state(overrides: Partial<ProxyState> = {}): ProxyState {
  return {
    defaults: null,
    providers: [],
    auth: 'bearer',
    mode: 'ui',
    revision: 7,
    routes: [],
    secrets: [],
    exchanges: {},
    exchange_status: {},
    callers: [],
    admin_keys: [],
    csrf: 'csrf-token',
    ...overrides,
  };
}

const disposals: (() => void)[] = [];

function setup(snapshot = state(), initialURL = '/_proxy/?tab=secrets') {
  window.history.replaceState(null, '', initialURL);
  const api = new ProxyClient(vi.fn());
  vi.spyOn(api, 'authStatus').mockResolvedValue({
    auth: 'bearer',
    setup_required: false,
    bootstrap_available: false,
    recovery_available: false,
    bootstrap_verified: false,
    recovery_verified: false,
    csrf: 'preauth',
    origin: 'https://proxy.example',
  });
  vi.spyOn(api, 'state').mockResolvedValue(snapshot);
  vi.spyOn(api, 'timeline').mockResolvedValue({
    timezone: 'UTC',
    range: '30d',
    start: '2026-10-18T00:00:00Z',
    end: '2026-11-17T00:00:00Z',
    currencies: [],
    buckets: [],
  });
  const root = document.createElement('div');
  document.body.append(root);
  const dispose = mountProxy(root, api);
  disposals.push(dispose);
  return { api, root, dispose };
}

async function click(root: HTMLElement, name: string) {
  fireEvent.click(await waitFor(() => getByRole(root, 'button', { name })));
}

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
});

afterEach(() => {
  disposals.splice(0).forEach((dispose) => dispose());
  document.body.replaceChildren();
  vi.restoreAllMocks();
  window.history.replaceState(null, '', '/');
});

describe('Credentials parent tab and navigation', () => {
  it('replaces top-level Secrets label with Credentials while preserving tab=secrets and tab=exchanges', async () => {
    const { root } = setup(
      state({
        secrets: [
          {
            name: 'analytics-sa',
            source: 'stored',
            routes: null,
            format: 'json',
            key_fields: ['private_key'],
            public_fields: ['client_email', 'private_key_id'],
            exchanges: ['analytics-reader'],
          },
        ],
        exchanges: { 'analytics-reader': sampleExchange },
        exchange_status: {
          'analytics-reader': {
            issuer: 'reader@example.iam.gserviceaccount.com',
            cached: false,
          },
        },
      }),
      '/_proxy/?tab=secrets',
    );
    await waitFor(() => expect(getByRole(root, 'heading', { name: 'Secrets' })).toBeVisible());
    const topNav = getByRole(root, 'navigation', { name: 'Proxy administration' });
    expect(getByRole(topNav, 'button', { name: 'Credentials' })).toHaveAttribute(
      'aria-current',
      'page',
    );
    expect(queryByRole(topNav, 'button', { name: 'Secrets' })).toBeNull();
    const subNav = getByRole(root, 'navigation', { name: 'Credentials' });
    expect(getByRole(subNav, 'button', { name: 'Secrets' })).toHaveAttribute(
      'aria-current',
      'page',
    );
    expect(window.location.search).toBe('?tab=secrets');

    await click(subNav, 'Exchanges');
    await waitFor(() =>
      expect(getByRole(root, 'heading', { name: 'Credential exchanges' })).toBeVisible(),
    );
    expect(window.location.search).toBe('?tab=exchanges');
    expect(
      getByRole(getByRole(root, 'navigation', { name: 'Proxy administration' }), 'button', {
        name: 'Credentials',
      }),
    ).toHaveAttribute('aria-current', 'page');
    expect(
      getByRole(getByRole(root, 'navigation', { name: 'Credentials' }), 'button', {
        name: 'Exchanges',
      }),
    ).toHaveAttribute('aria-current', 'page');
    expect(getByRole(root, 'button', { name: 'Add exchange' })).toBeVisible();

    // Clicking active Credentials parent tab while on Exchanges must stay on Exchanges without adding history.
    const historyLen = window.history.length;
    await click(getByRole(root, 'navigation', { name: 'Proxy administration' }), 'Credentials');
    expect(window.location.search).toBe('?tab=exchanges');
    expect(window.history.length).toBe(historyLen);

    // Back / Forward toggle between Secrets and Exchanges.
    window.history.back();
    await waitFor(() => expect(getByRole(root, 'heading', { name: 'Secrets' })).toBeVisible());
    expect(window.location.search).toBe('?tab=secrets');
    window.history.forward();
    await waitFor(() =>
      expect(getByRole(root, 'heading', { name: 'Credential exchanges' })).toBeVisible(),
    );
    expect(window.location.search).toBe('?tab=exchanges');
  });

  it('opens Exchanges directly from ?tab=exchanges and preserves it across sign in', async () => {
    const { root, api } = setup(state(), '/_proxy/?tab=exchanges');
    vi.spyOn(api, 'state').mockRejectedValueOnce(new ProxyAPIError(401, 'Sign in.'));
    vi.spyOn(api, 'login').mockResolvedValue();
    const token = await waitFor(() => getByLabelText(root, /Administrator token/));
    fireEvent.input(token, { target: { value: 'admin' } });
    await click(root, 'Sign in');
    await waitFor(() =>
      expect(getByRole(root, 'heading', { name: 'Credential exchanges' })).toBeVisible(),
    );
    expect(window.location.search).toBe('?tab=exchanges');
    expect(
      getByRole(getByRole(root, 'navigation', { name: 'Credentials' }), 'button', {
        name: 'Exchanges',
      }),
    ).toHaveAttribute('aria-current', 'page');
  });

  it('maps ?tab=credentials to Credentials → Secrets', async () => {
    const { root } = setup(state(), '/_proxy/?tab=credentials');
    await waitFor(() => expect(getByRole(root, 'heading', { name: 'Secrets' })).toBeVisible());
    expect(window.location.search).toBe('?tab=secrets');
  });
});

describe('Structured secrets management', () => {
  it('accepts Colab authorized-user JSON and clears the write-only field', async () => {
    const { root, api } = setup(state());
    const write = vi.spyOn(api, 'secret').mockResolvedValue();
    await waitFor(() => expect(getByRole(root, 'heading', { name: 'Secrets' })).toBeVisible());
    await click(root, 'Add secret');
    const value = JSON.stringify({ client_id: 'fixture', refresh_token: 'private-fixture' });
    fireEvent.input(getByLabelText(root, 'Secret name'), { target: { value: 'colab-oauth' } });
    fireEvent.change(getByLabelText(root, 'Secret format'), { target: { value: 'json' } });
    fireEvent.change(getByLabelText(root, 'Input method'), { target: { value: 'paste' } });
    const field = getByLabelText(root, 'Pasted secret');
    fireEvent.input(field, { target: { value } });
    await click(root, 'Store secret');
    await waitFor(() => expect(write).toHaveBeenCalledWith('colab-oauth', value, false, 'json'));
    expect(field).toHaveValue('');
    expect(root.textContent).not.toContain('private-fixture');
  });

  it('requires both destinations for a custom OAuth credential without echoing the secret', async () => {
    const { root, api } = setup(state());
    const write = vi.spyOn(api, 'secret').mockResolvedValue();
    await waitFor(() => expect(getByRole(root, 'heading', { name: 'Secrets' })).toBeVisible());
    await click(root, 'Add secret');
    fireEvent.input(getByLabelText(root, 'Secret name'), { target: { value: 'reader' } });
    fireEvent.change(getByLabelText(root, 'Secret format'), { target: { value: 'json' } });
    fireEvent.change(getByLabelText(root, 'Input method'), { target: { value: 'paste' } });
    const field = getByLabelText(root, 'Pasted secret');
    const credential = {
      client_id: 'fixture',
      refresh_token: 'private-fixture',
      token_url: 'https://login.example.com/token',
    };
    fireEvent.input(field, { target: { value: JSON.stringify(credential) } });
    await click(root, 'Store secret');
    await waitFor(() =>
      expect(root.textContent).toContain('Include both token_url and allowed_origin'),
    );
    expect(write).not.toHaveBeenCalled();
    expect(root.textContent).not.toContain('private-fixture');
    const value = JSON.stringify({ ...credential, allowed_origin: 'https://api.example.com' });
    fireEvent.input(field, { target: { value } });
    await click(root, 'Store secret');
    await waitFor(() => expect(write).toHaveBeenCalledWith('reader', value, false, 'json'));
    expect(field).toHaveValue('');
  });

  it('stores a JSON signing secret from a private file without exposing contents or persisting credentials', async () => {
    const { root, api } = setup(state());
    const write = vi.spyOn(api, 'secret').mockResolvedValue();
    await waitFor(() => expect(getByRole(root, 'heading', { name: 'Secrets' })).toBeVisible());
    await click(root, 'Add secret');

    fireEvent.input(getByLabelText(root, 'Secret name'), { target: { value: 'analytics-sa' } });
    fireEvent.change(getByLabelText(root, 'Secret format'), { target: { value: 'json' } });

    const fileInput = getByLabelText(root, 'Key file') as HTMLInputElement;
    const file = new File([sampleJSONSecret], 'service-account.json', {
      type: 'application/json',
    });
    Object.defineProperty(file, 'text', { value: () => Promise.resolve(sampleJSONSecret) });
    fireEvent.change(fileInput, { target: { files: [file] } });

    expect(root.textContent).toContain('service-account.json');
    expect(root.textContent).not.toContain('BEGIN PRIVATE KEY');
    expect(root.textContent).not.toContain('MIIEvQIBADANBg');

    vi.mocked(api.state).mockResolvedValue(
      state({
        secrets: [
          {
            name: 'analytics-sa',
            source: 'stored',
            routes: null,
            format: 'json',
            key_fields: ['private_key'],
            public_fields: ['client_email', 'private_key_id'],
            exchanges: [],
          },
        ],
      }),
    );

    await click(root, 'Store secret');
    await waitFor(() =>
      expect(write).toHaveBeenCalledWith('analytics-sa', sampleJSONSecret, false, 'json'),
    );
    expect(root.textContent).not.toContain('MIIEvQIBADANBg');
    expect(localStorage.length).toBe(0);
    expect(sessionStorage.length).toBe(0);
    expect(getByRole(root, 'heading', { name: 'analytics-sa' })).toBeVisible();
    expect(root.textContent).toContain('private_key');
    expect(root.textContent).toContain('client_email');
    expect(root.textContent).toContain('private_key_id');
  });

  it('stores a PEM signing secret via masked multiline paste and clears it on format switch or submit', async () => {
    const { root, api } = setup(state());
    const write = vi.spyOn(api, 'secret').mockResolvedValue();
    await waitFor(() => expect(getByRole(root, 'heading', { name: 'Secrets' })).toBeVisible());
    await click(root, 'Add secret');

    fireEvent.input(getByLabelText(root, 'Secret name'), { target: { value: 'sf-signing' } });
    fireEvent.change(getByLabelText(root, 'Secret format'), { target: { value: 'pem' } });
    fireEvent.change(getByLabelText(root, 'Input method'), { target: { value: 'paste' } });

    const paste = getByLabelText(root, 'Pasted secret') as HTMLTextAreaElement;
    expect(paste).toHaveAttribute('data-masked', 'true');
    expect(paste).toHaveClass('secret-masked');
    fireEvent.input(paste, { target: { value: samplePEMSecret } });
    expect(paste.value).toBe(samplePEMSecret);

    // Switching format clears the pasted secret immediately.
    fireEvent.change(getByLabelText(root, 'Secret format'), { target: { value: 'text' } });
    expect(paste.value).toBe('');

    fireEvent.change(getByLabelText(root, 'Secret format'), { target: { value: 'pem' } });
    fireEvent.change(getByLabelText(root, 'Input method'), { target: { value: 'paste' } });
    fireEvent.input(paste, { target: { value: samplePEMSecret } });
    await click(root, 'Store secret');

    await waitFor(() =>
      expect(write).toHaveBeenCalledWith('sf-signing', samplePEMSecret, false, 'pem'),
    );
    expect(paste.value).toBe('');
    expect(root.textContent).not.toContain('MIIEvQIBADANBgkqhki');
  });

  it('rejects malformed JSON and encrypted PEM locally without echoing secret content', async () => {
    const { root, api } = setup(state());
    const write = vi.spyOn(api, 'secret').mockResolvedValue();
    await waitFor(() => expect(getByRole(root, 'heading', { name: 'Secrets' })).toBeVisible());
    await click(root, 'Add secret');

    fireEvent.input(getByLabelText(root, 'Secret name'), { target: { value: 'bad-json' } });
    fireEvent.change(getByLabelText(root, 'Secret format'), { target: { value: 'json' } });
    fireEvent.change(getByLabelText(root, 'Input method'), { target: { value: 'paste' } });
    fireEvent.input(getByLabelText(root, 'Pasted secret'), {
      target: { value: '{not-valid-secret-payload-xyz' },
    });
    await click(root, 'Store secret');
    await waitFor(() =>
      expect(root.textContent).toContain(
        'Expected a valid JSON object containing an RSA signing key',
      ),
    );
    expect(root.textContent).not.toContain('not-valid-secret-payload-xyz');
    expect(write).not.toHaveBeenCalled();

    fireEvent.change(getByLabelText(root, 'Secret format'), { target: { value: 'pem' } });
    fireEvent.change(getByLabelText(root, 'Input method'), { target: { value: 'paste' } });
    fireEvent.input(getByLabelText(root, 'Pasted secret'), {
      target: {
        value: '-----BEGIN ENCRYPTED PRIVATE KEY-----\nabc\n-----END ENCRYPTED PRIVATE KEY-----',
      },
    });
    await click(root, 'Store secret');
    await waitFor(() =>
      expect(root.textContent).toContain('Passphrase-encrypted PEM keys are not supported'),
    );
    expect(write).not.toHaveBeenCalled();
  });

  it('shows metadata, used-by exchanges, rotation warnings, and disables delete while referenced by exchanges', async () => {
    const secrets: ProxySecret[] = [
      {
        name: 'analytics-sa',
        source: 'stored',
        routes: null,
        format: 'json',
        key_fields: ['private_key'],
        public_fields: ['client_email', 'private_key_id'],
        exchanges: ['analytics-reader'],
      },
      {
        name: 'file-pem',
        source: 'file',
        routes: null,
        format: 'pem',
        exchanges: [],
      },
    ];
    const { root, api } = setup(
      state({
        secrets,
        exchanges: { 'analytics-reader': sampleExchange },
      }),
    );
    const write = vi.spyOn(api, 'secret').mockResolvedValue();
    await waitFor(() => expect(getByRole(root, 'heading', { name: 'analytics-sa' })).toBeVisible());

    expect(getByTitle(root, 'JSON signing key')).toHaveTextContent('JSON');
    expect(getByRole(root, 'button', { name: 'Open exchange analytics-reader' })).toBeVisible();
    expect(getByTitle(root, 'PEM signing key')).toHaveTextContent('PEM');
    expect(root.textContent).toContain('Read-only');
    expect(queryByRole(root, 'button', { name: 'Replace file-pem' })).toBeNull();
    expect(queryByRole(root, 'button', { name: 'More actions for file-pem' })).toBeNull();

    // Referenced by an exchange -> Delete must be disabled even when routes is null.
    await click(root, 'More actions for analytics-sa');
    expect(getByRole(root, 'button', { name: 'Delete secret analytics-sa' })).toBeDisabled();
    expect(root.textContent).toContain('In use by analytics-reader. Remove it there first.');

    // Key fields stay available on demand.
    expect(getByText(root, 'Signing key fields')).not.toBeVisible();
    await click(root, 'Show key fields');
    expect(getByText(root, 'Signing key fields')).toBeVisible();
    expect(queryByRole(root, 'button', { name: 'Delete secret analytics-sa' })).toBeNull();

    // Clicking Replace displays an inline rotation warning; name and format are fixed.
    await click(root, 'Replace analytics-sa');
    expect(root.textContent).toContain('invalidates cached access tokens');
    expect(root.textContent).toContain('keep access and will act as the account');
    expect(queryByLabelText(root, 'Secret name')).toBeNull();
    expect(queryByLabelText(root, 'Secret format')).toBeNull();

    fireEvent.change(getByLabelText(root, 'Input method'), { target: { value: 'paste' } });
    fireEvent.input(getByLabelText(root, 'Pasted secret'), { target: { value: sampleJSONSecret } });

    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false);
    await click(root, 'Replace secret');
    expect(confirm).toHaveBeenCalledOnce();
    expect(confirm.mock.calls[0]?.[0]).toContain('analytics-reader');
    expect(confirm.mock.calls[0]?.[0]).toContain('invalidated');
    expect(write).not.toHaveBeenCalled();

    confirm.mockReturnValue(true);
    await click(root, 'Replace secret');
    await waitFor(() =>
      expect(write).toHaveBeenCalledWith('analytics-sa', sampleJSONSecret, true, 'json'),
    );

    // The usage link navigates to that exchange.
    await click(root, 'Open exchange analytics-reader');
    await waitFor(() =>
      expect(getByRole(root, 'heading', { name: 'Credential exchanges' })).toBeVisible(),
    );
    expect(window.location.search).toBe('?tab=exchanges');
  });

  const textSecrets: ProxySecret[] = Array.from({ length: 8 }, (_, index) => ({
    name: `key-${index}`,
    source: 'stored',
    routes: index ? [`route-${index}`] : null,
  }));

  it('filters by name or use without hiding the secret being replaced', async () => {
    const { root } = setup(state({ secrets: textSecrets }));
    await waitFor(() => expect(getByRole(root, 'heading', { name: 'key-0' })).toBeVisible());
    const filter = getByRole(root, 'searchbox', { name: 'Filter secrets' });
    fireEvent.input(filter, { target: { value: 'ROUTE-3' } });
    expect(getByRole(root, 'heading', { name: 'key-3' })).toBeVisible();
    expect(queryByRole(root, 'heading', { name: 'key-4' })).toBeNull();
    expect(root).toHaveTextContent('1 of 8 secrets');

    await click(root, 'Replace key-3');
    const value = getByLabelText(root, 'New secret value');
    expect(value).toHaveFocus();
    fireEvent.input(value, { target: { value: 'typed-credential' } });
    fireEvent.input(filter, { target: { value: 'key-4' } });
    expect(value).toBeVisible();
    expect(value).toHaveValue('typed-credential');

    // Opening another editor closes this one and restores its actions.
    fireEvent.input(filter, { target: { value: '' } });
    await click(root, 'Replace key-4');
    expect(value).not.toBeInTheDocument();
    expect(getByRole(root, 'button', { name: 'Replace key-3' })).toBeVisible();
    await click(root, 'Cancel');
    expect(getByRole(root, 'button', { name: 'Replace key-4' })).toHaveFocus();

    fireEvent.input(filter, { target: { value: 'nothing-like-this' } });
    expect(root).toHaveTextContent('No secrets match.');
  });

  it('deletes an unused secret from its menu, which closes on Escape or an outside press', async () => {
    const { root, api } = setup(state({ secrets: textSecrets }));
    const remove = vi.spyOn(api, 'deleteSecret').mockResolvedValue();
    await waitFor(() => expect(getByRole(root, 'heading', { name: 'key-0' })).toBeVisible());
    expect(getByText(root, 'Unused')).toBeVisible();

    const more = getByRole(root, 'button', { name: 'More actions for key-0' });
    fireEvent.click(more);
    const item = getByRole(root, 'button', { name: 'Delete secret key-0' });
    fireEvent.keyDown(item, { key: 'Escape' });
    expect(item).not.toBeVisible();
    expect(more).toHaveFocus();
    fireEvent.click(more);
    fireEvent.pointerDown(document.body);
    expect(item).not.toBeVisible();

    fireEvent.click(more);
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false);
    fireEvent.click(item);
    expect(remove).not.toHaveBeenCalled();
    confirm.mockReturnValue(true);
    fireEvent.click(item);
    await waitFor(() => expect(remove).toHaveBeenCalledWith('key-0'));
  });

  it('keeps secretForm backwards-compatible for plain text and supports restricted formats for inline embedding', async () => {
    const api = new ProxyClient(vi.fn());
    const write = vi.spyOn(api, 'secret').mockResolvedValue();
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

    // Legacy caller (like route-form.ts): omits formats -> plain text only, no format select.
    const legacyStored = vi.fn().mockResolvedValue(undefined);
    const legacyForm = secretForm(state(), api, context, {
      name: 'api-key',
      stored: legacyStored,
      cancel: vi.fn(),
    });
    document.body.append(legacyForm);
    expect(queryByLabelText(legacyForm, 'Secret format')).toBeNull();
    fireEvent.input(getByLabelText(legacyForm, 'New secret value'), {
      target: { value: 'sk-plain-123' },
    });
    fireEvent.submit(legacyForm);
    await waitFor(() => expect(write).toHaveBeenCalledWith('api-key', 'sk-plain-123', false));
    expect(legacyStored).toHaveBeenCalledWith('api-key', 'text');
    legacyForm.remove();

    // Embedded exchange signing secret caller: restricts to ['json', 'pem'].
    const embeddedStored = vi.fn().mockResolvedValue(undefined);
    const embeddedForm = secretForm(state(), api, context, {
      name: 'sa-key',
      formats: ['json', 'pem'],
      defaultFormat: 'json',
      stored: embeddedStored,
      cancel: vi.fn(),
    });
    document.body.append(embeddedForm);
    const formatSelect = getByLabelText(embeddedForm, 'Secret format') as HTMLSelectElement;
    expect([...formatSelect.options].map((o) => o.value)).toEqual(['json', 'pem']);
    fireEvent.change(getByLabelText(embeddedForm, 'Input method'), { target: { value: 'paste' } });
    fireEvent.input(getByLabelText(embeddedForm, 'Pasted secret'), {
      target: { value: sampleJSONSecret },
    });
    fireEvent.submit(embeddedForm);
    await waitFor(() =>
      expect(write).toHaveBeenCalledWith('sa-key', sampleJSONSecret, false, 'json'),
    );
    expect(embeddedStored).toHaveBeenCalledWith('sa-key', 'json');
  });
});
