import { describe, expect, it } from 'vitest';
import type {
  ProxyAdminRoute,
  ProxyCaller,
  ProxyExchange,
  ProxyState,
} from '../src/api/proxy-client';
import {
  affectedClientsForExchange,
  exchangeConfigEqual,
  exchangeStatusSummary,
  exchangeToYAML,
  normalizeEmbeddedOrigin,
  relaysUsingExchange,
  validateExchangeDraft,
  validHTTPSOrigin,
  validHTTPSURL,
  type ExchangeDraftInput,
} from './exchange-model';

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
    name: 'revoked-job',
    created: 1,
    grants: ['bigquery'],
    created_by: '',
    external_id: '',
    revoked: true,
  },
];

const baseState: ProxyState = {
  mode: 'ui',
  auth: 'bearer',
  revision: 3,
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
      name: 'salesforce-pem',
      source: 'stored',
      routes: [],
      format: 'pem',
    },
    {
      name: 'plain-api-key',
      source: 'stored',
      routes: [],
      format: 'text',
    },
  ],
  exchanges: {
    'analytics-reader': {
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
    },
  },
};

function baseDraft(overrides: Partial<ExchangeDraftInput> = {}): ExchangeDraftInput {
  return {
    name: 'warehouse-reader',
    secret: 'analytics-sa',
    token_url: 'https://oauth2.googleapis.com/token',
    allowed_origin: 'https://bigquery.googleapis.com',
    key_field: 'private_key',
    kid_field: 'private_key_id',
    issuer_source: 'field',
    iss: '',
    iss_field: 'client_email',
    aud: 'https://oauth2.googleapis.com/token',
    sub: '',
    scope: 'https://www.googleapis.com/auth/bigquery.readonly',
    scope_placement: 'claim',
    ttl: '300',
    ...overrides,
  };
}

describe('URL and origin validation', () => {
  it('accepts public and private HTTPS endpoints including loopback and IPv6', () => {
    expect(validHTTPSURL('https://oauth2.googleapis.com/token')).toBe(true);
    expect(validHTTPSURL('https://127.0.0.1:8443/oauth/token')).toBe(true);
    expect(validHTTPSURL('https://[::1]:8443/token')).toBe(true);
    expect(validHTTPSURL('https://localhost/token')).toBe(true);
  });

  it('rejects non-HTTPS, credentials, queries, fragments, and invalid ports', () => {
    for (const bad of [
      'http://127.0.0.1:8443/token',
      'https://user:pass@example.test/token',
      'https://example.test/token?foo=1',
      'https://example.test/token?',
      'https://example.test/token#frag',
      'https://example.test/token#',
      'https://example.test:0/token',
      'https://example.test/tok en',
    ]) {
      expect(validHTTPSURL(bad), bad).toBe(false);
    }
  });

  it('enforces a single canonical HTTPS origin without path', () => {
    expect(validHTTPSOrigin('https://bigquery.googleapis.com')).toBe(true);
    expect(validHTTPSOrigin('https://bigquery.googleapis.com/')).toBe(true);
    expect(validHTTPSOrigin('https://127.0.0.1:8443')).toBe(true);
    expect(validHTTPSOrigin('https://[::1]:8443')).toBe(true);
    expect(validHTTPSOrigin('https://bigquery.googleapis.com/v2')).toBe(false);
    expect(validHTTPSOrigin('http://bigquery.googleapis.com')).toBe(false);
    expect(normalizeEmbeddedOrigin('https://bigquery.googleapis.com/bigquery/v2')).toBe(
      'https://bigquery.googleapis.com',
    );
  });
});

describe('validateExchangeDraft', () => {
  it('builds a JSON secret exchange with iss_field, key_field, kid, and claim scope', () => {
    const res = validateExchangeDraft(baseDraft(), { state: baseState, adding: true });
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.config).toEqual({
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
    });
    expect(res.config.claims.iss).toBeUndefined();
    expect(res.config.scope).toBeUndefined();
  });

  it('builds a PEM secret exchange without key_field, kid, or iss_field and with form scope', () => {
    const res = validateExchangeDraft(
      baseDraft({
        name: 'crm-sync',
        secret: 'salesforce-pem',
        token_url: 'https://login.salesforce.com/services/oauth2/token',
        allowed_origin: 'https://acme.my.salesforce.com',
        issuer_source: 'literal',
        iss: 'connected-app-id',
        aud: 'https://login.salesforce.com',
        sub: 'integration@example.com',
        scope: 'api   refresh_token',
        scope_placement: 'form',
        ttl: '180',
      }),
      { state: baseState, adding: true },
    );
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.config).toEqual({
      type: 'oauth2_jwt_bearer',
      secret: 'salesforce-pem',
      token_url: 'https://login.salesforce.com/services/oauth2/token',
      allowed_origin: 'https://acme.my.salesforce.com',
      signing: { algorithm: 'RS256' },
      assertion_lifetime_seconds: 180,
      scope: 'api refresh_token',
      claims: {
        iss: 'connected-app-id',
        aud: 'https://login.salesforce.com',
        sub: 'integration@example.com',
      },
    });
  });

  it('rejects plain text secrets, private key fields in claims/kid, duplicates, and invalid TTLs', () => {
    expect(
      validateExchangeDraft(baseDraft({ secret: 'plain-api-key' }), {
        state: baseState,
        adding: true,
      }),
    ).toMatchObject({ ok: false, field: 'secret' });

    expect(
      validateExchangeDraft(baseDraft({ iss_field: 'private_key' }), {
        state: baseState,
        adding: true,
      }),
    ).toMatchObject({ ok: false, field: 'iss_field' });

    expect(
      validateExchangeDraft(baseDraft({ kid_field: 'private_key' }), {
        state: baseState,
        adding: true,
      }),
    ).toMatchObject({ ok: false, field: 'kid' });

    expect(
      validateExchangeDraft(baseDraft({ name: 'analytics-reader' }), {
        state: baseState,
        adding: true,
      }),
    ).toMatchObject({ ok: false, field: 'name' });

    expect(
      validateExchangeDraft(baseDraft({ ttl: '300.5' }), { state: baseState, adding: true }),
    ).toMatchObject({ ok: false, field: 'ttl' });

    expect(
      validateExchangeDraft(baseDraft({ ttl: '3601' }), { state: baseState, adding: true }),
    ).toMatchObject({ ok: false, field: 'ttl' });
  });

  it('blocks changing allowed_origin when a linked relay uses the old origin', () => {
    const res = validateExchangeDraft(
      baseDraft({
        name: 'analytics-reader',
        allowed_origin: 'https://storage.googleapis.com',
      }),
      { state: baseState, adding: false, originalName: 'analytics-reader' },
    );
    expect(res).toMatchObject({ ok: false, field: 'allowed_origin' });
  });
});

describe('status, YAML, and affected clients helpers', () => {
  it('interprets expires_at in UNIX seconds and reflects live error states', () => {
    const nowSec = 1_800_000_000;
    const cached = exchangeStatusSummary(
      { issuer: 'sa@demo.iam.gserviceaccount.com', cached: true, expires_at: nowSec + 2880 },
      nowSec,
    );
    expect(cached.dot).toBe('green');
    expect(cached.badge).toBe('Cached');
    expect(cached.flowNote).toBe('Cached · 48 min left');

    const expired = exchangeStatusSummary(
      { issuer: 'sa@demo.iam.gserviceaccount.com', cached: true, expires_at: nowSec - 10 },
      nowSec,
    );
    expect(expired.dot).toBe('grey');
    expect(expired.badge).toBe('Expired');

    const failed = exchangeStatusSummary(
      { issuer: 'sa@demo.iam.gserviceaccount.com', cached: false, last_error: 'invalid_grant' },
      nowSec,
    );
    expect(failed.dot).toBe('red');
    expect(failed.badge).toBe('Exchange failed');
    expect(failed.meta).toContain('invalid_grant');
  });

  it('generates contract-accurate YAML with iss_field and no exported secrets', () => {
    const exchange = baseState.exchanges!['analytics-reader'];
    const yaml = exchangeToYAML('analytics-reader', exchange);
    expect(yaml).toContain('iss_field: "client_email"');
    expect(yaml).not.toContain('iss: {');
    expect(yaml).toContain('key_field: "private_key"');
    expect(yaml).toContain('field: "private_key_id"');
    expect(yaml).toContain('scope: "https://www.googleapis.com/auth/bigquery.readonly"');
  });

  it('computes attached relays, affected active clients, and config equality', () => {
    expect(relaysUsingExchange(baseState, 'analytics-reader')).toHaveLength(1);
    const affected = affectedClientsForExchange(baseState, 'analytics-reader');
    expect(affected.relays).toHaveLength(1);
    expect(affected.uniqueClients.map((c) => c.name)).toEqual(['analytics-tool']);

    const a: ProxyExchange = baseState.exchanges!['analytics-reader'];
    if (a.type !== 'oauth2_jwt_bearer') throw new Error('expected JWT fixture');
    const b: ProxyExchange = {
      ...a,
      assertion_lifetime_seconds: undefined,
    };
    expect(exchangeConfigEqual(a, b)).toBe(true);
    expect(exchangeConfigEqual(a, { ...a, claims: { ...a.claims, sub: 'u@example.com' } })).toBe(
      false,
    );
  });
});
