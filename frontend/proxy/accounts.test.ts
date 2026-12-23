import { afterEach, expect, it, vi } from 'vitest';
import { fireEvent, getByLabelText, getByRole, waitFor } from '@testing-library/preact';
import { ProxyClient, type ProxyAccount, type ProxyState } from '../src/api/proxy-client';
import type { UIContext } from './dom';
import {
  accountControls,
  accountDialog,
  accountForm,
  accountStateLabel,
  parseAccountCredentials,
  unusedAccountsView,
} from './accounts';

const account: ProxyAccount = {
  name: 'home-chat',
  kind: 'chatgpt',
  state: 'needs_login',
  generation: 2,
  updated: 1,
};
function setup(auth: 'bearer' | 'passkey' = 'passkey', entry: ProxyAccount = account) {
  const api = new ProxyClient(vi.fn());
  const announce = vi.fn();
  const ctx: UIContext = {
    run: async (action) => {
      try {
        await action();
        return true;
      } catch (error) {
        announce(error instanceof Error ? error.message : 'failed');
        return false;
      }
    },
    toast: vi.fn(),
    announce,
    refresh: vi.fn(),
    protectToken: vi.fn(),
    navigate: vi.fn(),
  };
  vi.spyOn(api, 'beginAssertion');
  const state = { auth, accounts: [entry], routes: [] } as unknown as ProxyState;
  const deps = { state, api, context: ctx };
  const view = accountControls(deps, entry, ['home', 'home-backend']);
  document.body.append(view);
  return { api, view, announce, deps, ctx };
}
afterEach(() => {
  document.body.replaceChildren();
  vi.restoreAllMocks();
});
it('shows account status and every route sharing it without credential fields or nested disclosures', () => {
  const { view } = setup();
  expect(view.querySelector('details')).toBeNull();
  expect(view.textContent).toContain('home-chat');
  expect(view.textContent).toContain('needs login');
  expect(view.textContent).toContain('Shared by routes home, home-backend.');
  expect(view.querySelector('input')).toBeNull();
});
it('clears credential paste before replacement without a second passkey prompt', async () => {
  const { api, view } = setup();
  fireEvent.click(getByRole(view, 'button', { name: 'Replace credentials' }));
  const paste = getByLabelText(view, 'Paste credential JSON (write-only)') as HTMLInputElement;
  expect(paste.type).toBe('password');
  expect(paste.value).toBe('');
  const credentials = {
    access_token: 'canary-access',
    refresh_token: 'canary-refresh',
    account_id: 'canary-account',
    expires_at: 4102444800,
  };
  paste.value = JSON.stringify(credentials);
  vi.spyOn(window, 'confirm').mockReturnValue(true);
  const save = vi.spyOn(api, 'saveAccount').mockImplementation(async () => {
    expect(paste.value).toBe('');
    return { account: { ...account, state: 'ready' } };
  });
  fireEvent.click(getByRole(view, 'button', { name: 'Replace account credentials' }));
  await waitFor(() =>
    expect(save).toHaveBeenCalledWith({
      name: 'home-chat',
      kind: 'chatgpt',
      replace: true,
      credentials,
    }),
  );
  expect(api.beginAssertion).not.toHaveBeenCalled();
  await waitFor(() => expect(view.textContent).toContain('ready'));
  expect(view.textContent).not.toContain('canary-');
});
it('signs out after confirmation without a second passkey prompt', async () => {
  const { api, view } = setup();
  const signOut = vi.spyOn(api, 'signOutAccount').mockResolvedValue({ account });
  vi.spyOn(window, 'confirm').mockReturnValue(true);
  fireEvent.click(getByRole(view, 'button', { name: 'Sign out account' }));
  await waitFor(() => expect(signOut).toHaveBeenCalledWith('home-chat'));
  expect(api.beginAssertion).not.toHaveBeenCalled();
  expect(window.confirm).toHaveBeenCalledWith(
    expect.stringContaining('Routes home, home-backend use it.'),
  );
});
it('removes only unused accounts, after confirmation', async () => {
  const { api, view, deps, ctx } = setup();
  expect(view.querySelector('button.danger')).toBeNull();
  const unused = accountControls(deps, account);
  document.body.append(unused);
  const remove = vi.spyOn(api, 'removeAccount').mockResolvedValue({ removed: 'home-chat' });
  vi.spyOn(window, 'confirm').mockReturnValue(true);
  fireEvent.click(getByRole(unused, 'button', { name: 'Remove account' }));
  await waitFor(() => expect(remove).toHaveBeenCalledWith('home-chat'));
  expect(api.beginAssertion).not.toHaveBeenCalled();
  expect(deps.state.accounts).toEqual([]);
  expect(unused.isConnected).toBe(false);
  expect(ctx.refresh).toHaveBeenCalled();
});
it('sends the remove flag on account removal', async () => {
  const fetcher = vi
    .fn<typeof fetch>()
    .mockResolvedValue(new Response(JSON.stringify({ removed: 'test' })));
  await new ProxyClient(fetcher).removeAccount('test');
  expect(fetcher.mock.calls[0]?.[1]?.method).toBe('DELETE');
  expect(JSON.parse(String(fetcher.mock.calls[0]?.[1]?.body))).toEqual({
    name: 'test',
    remove: true,
  });
});
it('uses real account endpoint verbs and existing CSRF transport', async () => {
  const fetcher = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(new Response(JSON.stringify({ csrf: 'csrf' })))
    .mockResolvedValueOnce(new Response(JSON.stringify({ accounts: null })))
    .mockImplementation(async () => new Response(JSON.stringify({ account })));
  const api = new ProxyClient(fetcher);
  await api.login('admin');
  expect(await api.accounts()).toEqual([]);
  const payload = {
    name: 'test',
    kind: 'copilot' as const,
    credentials: { github_token: 'canary' },
  };
  await api.saveAccount(payload);
  await api.saveAccount({ ...payload, replace: true });
  await api.signOutAccount('test');
  expect(fetcher.mock.calls.map((call) => call[1]?.method)).toEqual([
    'POST',
    'GET',
    'POST',
    'PUT',
    'DELETE',
  ]);
  expect(fetcher.mock.calls[4]?.[1]?.headers).toEqual(
    expect.objectContaining({ 'X-CSRF-Token': 'csrf' }),
  );
});
it.each([
  '{"issuer":"https://evil.example"}',
  '{"origins":[]}',
  '{"__proto__":{}}',
  '{"access_token":"canary\\nsecret"}',
  '{"expires_at":1763200000000}',
  '[]',
  '{}',
  'canary-invalid-json',
])('rejects unsafe paste without echoing it: %s', (raw) => {
  expect(() => parseAccountCredentials(raw)).toThrow();
  try {
    parseAccountCredentials(raw);
  } catch (error) {
    expect(String(error)).not.toContain('canary');
  }
});

it.each(['ready', 'needs_login', 'refreshing'])(
  'excludes Claude accounts from unused account maintenance (%s)',
  (state) => {
    const { deps } = setup('bearer');
    deps.state.accounts = [
      { ...account, name: 'claude', kind: 'claude-bin', auth_mode: 'shared_vault', state },
    ];
    expect(unusedAccountsView(deps)).toBeUndefined();
  },
);

it('lists only accounts no route references as unused', () => {
  const { deps } = setup('bearer');
  deps.state.accounts = [account, { ...account, name: 'spare', kind: 'grok' }];
  deps.state.routes = [{ name: 'home', account: 'home-chat' } as ProxyState['routes'][number]];
  const view = unusedAccountsView(deps)!;
  expect(view.querySelector('details')).toBeNull();
  expect(
    [...view.querySelectorAll('.account-controls-status strong')].map((node) => node.textContent),
  ).toEqual(['spare']);
});

it('offers only proxy-held account kinds and can fix the kind for a route', () => {
  const { deps } = setup('bearer');
  const free = accountForm(deps, { stored: vi.fn(), cancel: vi.fn() });
  const kinds = getByLabelText(free, 'Account kind') as HTMLSelectElement;
  expect([...kinds.options].map((option) => option.value)).toEqual([
    'chatgpt',
    'grok',
    'copilot',
    'aws-sigv4',
  ]);
  expect(kinds).not.toBeDisabled();
  const fixed = accountForm(deps, { kind: 'grok', name: 'grok', stored: vi.fn(), cancel: vi.fn() });
  expect(getByLabelText(fixed, 'Account kind')).toHaveValue('grok');
  expect(getByLabelText(fixed, 'Account kind')).toBeDisabled();
  expect(getByLabelText(fixed, 'Account name')).toHaveValue('grok');
});

it.each(['ready', 'needs_login', 'refreshing'])('keeps non-Claude provider status %s', (state) => {
  expect(accountStateLabel({ ...account, state })).toBe(state.replaceAll('_', ' '));
});

const aws: ProxyAccount = {
  ...account,
  name: 'aws-sigv4',
  kind: 'aws-sigv4',
  region: 'us-west-2',
  state: 'ready',
};

function enterKeys(view: HTMLElement) {
  const access = getByLabelText(view, 'AWS access key ID') as HTMLInputElement;
  const secret = getByLabelText(view, 'AWS secret access key') as HTMLInputElement;
  for (const input of [access, secret]) {
    expect(input.type).toBe('password');
    expect(input).toBeRequired();
    expect(input.value).toBe('');
  }
  access.value = 'canary-id';
  secret.value = 'canary-secret';
  fireEvent.click(getByRole(view, 'button', { name: 'Show aws secret access key' }));
  expect(secret.type).toBe('text');
  return [access, secret];
}

function expectCleared(inputs: HTMLInputElement[]) {
  for (const input of inputs) {
    expect(input.value).toBe('');
    expect(input.type).toBe('password');
  }
}

it('focuses the ARN region first and sends keys only to the account request', async () => {
  HTMLDialogElement.prototype.showModal ??= function (this: HTMLDialogElement) {
    this.open = true;
  };
  HTMLDialogElement.prototype.close ??= function (this: HTMLDialogElement) {
    this.dispatchEvent(new Event('close'));
  };
  const { deps, api, view, announce } = setup();
  const stored = vi.fn();
  const save = vi.spyOn(api, 'saveAccount').mockResolvedValue({ account: aws });
  accountDialog(deps, view, 'aws-sigv4', stored);
  const region = getByLabelText(view, 'AWS region');
  expect(region).toHaveFocus();
  expect(region).toHaveAccessibleDescription(
    /arn:aws:bedrock:us-west-2:.*application-inference-profile/,
  );
  fireEvent.input(region, { target: { value: 'us-west-2' } });
  const keys = enterKeys(view);
  fireEvent.click(getByRole(view, 'button', { name: 'Store account credentials' }));
  expectCleared(keys);
  expect(save).toHaveBeenCalledWith({
    name: aws.name,
    kind: aws.kind,
    region: aws.region,
    credentials: { access_key_id: 'canary-id', secret_access_key: 'canary-secret' },
  });
  await waitFor(() => expect(stored).toHaveBeenCalledWith(aws));
  expect(JSON.stringify([deps.state, announce.mock.calls, stored.mock.calls])).not.toContain(
    'canary',
  );
  expect(view.textContent).not.toContain('canary');
});

it('clears and conceals inactive fields on mode changes, kind changes and cancel', () => {
  const { deps } = setup();
  const view = accountForm(deps, { stored: vi.fn(), cancel: vi.fn(), name: 'example' });
  document.body.append(view);
  const kind = getByLabelText(view, 'Account kind');
  fireEvent.change(kind, { target: { value: aws.kind } });
  const keys = enterKeys(view);
  fireEvent.click(getByLabelText(view, 'Use credential JSON instead'));
  expectCleared(keys);
  const paste = getByLabelText(view, 'Paste credential JSON (write-only)') as HTMLInputElement;
  paste.value = 'canary-json';
  fireEvent.click(getByRole(view, 'button', { name: /Show paste credential json/ }));
  fireEvent.change(kind, { target: { value: 'copilot' } });
  expectCleared([paste]);
  paste.value = '{"github_token":"fixture"}';
  expect(view.querySelector('form')!.checkValidity()).toBe(true);
  fireEvent.change(kind, { target: { value: aws.kind } });
  const next = enterKeys(view);
  fireEvent.click(getByRole(view, 'button', { name: 'Cancel account edit' }));
  expectCleared(next);
});

it('shows the known region and accepts temporary credential JSON on replacement', async () => {
  const { api, view } = setup('bearer', aws);
  expect(view.textContent).toContain('us-west-2 · ready');
  fireEvent.click(getByRole(view, 'button', { name: 'Replace credentials' }));
  expect(getByLabelText(view, 'AWS region')).toHaveValue('us-west-2');
  expect(getByLabelText(view, 'AWS access key ID')).toHaveFocus();
  fireEvent.click(getByLabelText(view, 'Use credential JSON instead'));
  expect(view.textContent).toContain('session_token requires expires_at (Unix seconds)');
  const paste = getByLabelText(view, 'Paste credential JSON (write-only)') as HTMLInputElement;
  const credentials = {
    access_key_id: 'canary-id',
    secret_access_key: 'canary-key',
    session_token: 'canary-token',
    expires_at: 4102444800,
  };
  paste.value = JSON.stringify(credentials);
  vi.spyOn(window, 'confirm').mockReturnValue(true);
  const save = vi.spyOn(api, 'saveAccount').mockResolvedValue({ account: aws });
  fireEvent.click(getByRole(view, 'button', { name: 'Replace account credentials' }));
  expectCleared([paste]);
  expect(save).toHaveBeenCalledWith({
    name: aws.name,
    kind: aws.kind,
    region: aws.region,
    replace: true,
    credentials,
  });
  await waitFor(() => expect(paste.isConnected).toBe(false));
  expect(view.textContent).not.toContain('canary');
});
