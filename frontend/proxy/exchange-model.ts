import type {
  ProxyAdminRoute,
  ProxyCaller,
  ProxyExchange,
  ProxyExchangeStatus,
  ProxyHeaderRule,
  ProxySecret,
  ProxyState,
} from '../src/api/proxy-client';
import { slugPattern } from './provider-name';

export type ScopePlacement = 'form' | 'claim';
export type IssuerSource = 'field' | 'literal';
export type ExchangeTemplateId = 'google' | 'salesforce' | 'custom';

export interface ExchangeTemplate {
  id: ExchangeTemplateId;
  label: string;
  description: string;
  preferredFormat: 'json' | 'pem' | 'any';
  namePlaceholder: string;
  tokenUrl: string;
  tokenUrlPlaceholder: string;
  audience: string;
  audiencePlaceholder: string;
  originPlaceholder: string;
  scopePlaceholder: string;
  issuerPlaceholder: string;
  subjectPlaceholder: string;
  scopePlacement: ScopePlacement;
  issuerSource: IssuerSource;
  lifetimeSeconds: number;
  preferredKeyField?: string;
  preferredKidField?: string;
  preferredIssuerField?: string;
  openAdvanced: boolean;
}

export const DEFAULT_LIFETIME_SECONDS = 300;
const PREFERRED_ISSUER_FIELDS = ['client_email', 'issuer', 'client_id', 'project_id'] as const;
const SLUG_RE = new RegExp(`^${slugPattern}$`);

export const EXCHANGE_TEMPLATES: readonly ExchangeTemplate[] = [
  {
    id: 'google',
    label: 'Google service account',
    description: 'Use a service account JSON secret to sign the assertion.',
    preferredFormat: 'json',
    namePlaceholder: 'google-bigquery',
    tokenUrl: 'https://oauth2.googleapis.com/token',
    tokenUrlPlaceholder: 'https://oauth2.googleapis.com/token',
    audience: 'https://oauth2.googleapis.com/token',
    audiencePlaceholder: 'https://oauth2.googleapis.com/token',
    originPlaceholder: 'https://bigquery.googleapis.com',
    scopePlaceholder: 'https://www.googleapis.com/auth/bigquery.readonly',
    issuerPlaceholder: 'service-account@project.iam.gserviceaccount.com',
    subjectPlaceholder: 'Leave blank unless using domain-wide delegation',
    scopePlacement: 'claim',
    issuerSource: 'field',
    lifetimeSeconds: 300,
    preferredKeyField: 'private_key',
    preferredKidField: 'private_key_id',
    preferredIssuerField: 'client_email',
    openAdvanced: false,
  },
  {
    id: 'salesforce',
    label: 'Salesforce',
    description: 'Use a PEM key, connected app ID and integration user.',
    preferredFormat: 'pem',
    namePlaceholder: 'salesforce-crm',
    tokenUrl: 'https://login.salesforce.com/services/oauth2/token',
    tokenUrlPlaceholder: 'https://login.salesforce.com/services/oauth2/token',
    audience: 'https://login.salesforce.com',
    audiencePlaceholder: 'https://login.salesforce.com',
    originPlaceholder: 'https://example.my.salesforce.com',
    scopePlaceholder: 'api',
    issuerPlaceholder: 'Connected App consumer key',
    subjectPlaceholder: 'integration@example.com',
    scopePlacement: 'form',
    issuerSource: 'literal',
    lifetimeSeconds: 180,
    openAdvanced: true,
  },
  {
    id: 'custom',
    label: 'Custom JWT bearer',
    description: 'Set your own token endpoint, audience and claims.',
    preferredFormat: 'any',
    namePlaceholder: 'reports-auth',
    tokenUrl: '',
    tokenUrlPlaceholder: 'https://auth.example.com/oauth/token',
    audience: '',
    audiencePlaceholder: 'https://auth.example.com',
    originPlaceholder: 'https://api.example.com',
    scopePlaceholder: 'reports.read',
    issuerPlaceholder: 'client-id-or-issuer',
    subjectPlaceholder: 'Optional subject claim',
    scopePlacement: 'form',
    issuerSource: 'literal',
    lifetimeSeconds: 300,
    openAdvanced: true,
  },
];

export function exchangeEntries(state: ProxyState): [string, ProxyExchange][] {
  return Object.entries(state.exchanges ?? {}).sort(([a], [b]) => a.localeCompare(b));
}

export function isStructuredSecret(
  secret: ProxySecret | undefined,
): secret is ProxySecret & { format: 'pem' | 'json' } {
  return secret?.format === 'json' || secret?.format === 'pem';
}

export function structuredSecrets(state: ProxyState): ProxySecret[] {
  return state.secrets.filter(isStructuredSecret);
}

export function findSecret(state: ProxyState, name: string): ProxySecret | undefined {
  return state.secrets.find((secret) => secret.name === name);
}

export function secretFormatLabel(format: ProxySecret['format']): string {
  if (format === 'json') return 'JSON';
  if (format === 'pem') return 'PEM';
  return 'API key';
}

export interface AttachedRelay {
  route: ProxyAdminRoute;
  header: string;
  prefix: string;
}

export function routeExchangeHeaders(route: ProxyAdminRoute): [string, ProxyHeaderRule][] {
  const matches: [string, ProxyHeaderRule][] = [];
  for (const [header, rule] of Object.entries(route.set_headers ?? {})) {
    if (rule.exchange) matches.push([header, rule]);
  }
  for (const sub of route.rules ?? []) {
    for (const [header, rule] of Object.entries(sub.set_headers ?? {})) {
      if (rule.exchange) matches.push([header, rule]);
    }
  }
  return matches;
}

export function relaysUsingExchange(state: ProxyState, exchangeName: string): AttachedRelay[] {
  const attached: AttachedRelay[] = [];
  for (const route of state.routes) {
    const match = routeExchangeHeaders(route).find(([, rule]) => rule.exchange === exchangeName);
    if (!match) continue;
    attached.push({ route, header: match[0], prefix: match[1].prefix ?? 'Bearer ' });
  }
  return attached.sort((a, b) => a.route.name.localeCompare(b.route.name));
}

export function urlOrigin(raw: string): string | undefined {
  try {
    return new URL(raw).origin;
  } catch {
    return undefined;
  }
}

export function urlHostname(raw: string): string {
  try {
    return new URL(raw).hostname;
  } catch {
    return raw;
  }
}

export function matchingOriginRelays(
  state: ProxyState,
  exchangeName: string,
  allowedOrigin: string,
): ProxyAdminRoute[] {
  const relayProviders = new Set(
    state.providers
      .filter((provider) => provider.family === 'relay')
      .map((provider) => provider.id),
  );
  const attached = new Set(relaysUsingExchange(state, exchangeName).map((item) => item.route.name));
  return state.routes.filter(
    (route) =>
      relayProviders.has(route.provider) &&
      !attached.has(route.name) &&
      urlOrigin(route.upstream) === allowedOrigin,
  );
}

export interface AffectedClientsSummary {
  relays: { route: ProxyAdminRoute; clients: ProxyCaller[] }[];
  uniqueClients: ProxyCaller[];
}

export function affectedClientsForExchange(
  state: ProxyState,
  exchangeName: string,
): AffectedClientsSummary {
  const activeCallers = state.callers.filter((caller) => !caller.revoked);
  const relays: { route: ProxyAdminRoute; clients: ProxyCaller[] }[] = [];
  const seen = new Map<string, ProxyCaller>();
  for (const { route } of relaysUsingExchange(state, exchangeName)) {
    const clients = activeCallers.filter((caller) => caller.grants.includes(route.name));
    if (!clients.length) continue;
    relays.push({ route, clients });
    for (const client of clients) seen.set(client.id, client);
  }
  return {
    relays,
    uniqueClients: [...seen.values()].sort((a, b) => a.name.localeCompare(b.name)),
  };
}

export function validExchangeName(raw: string): boolean {
  return SLUG_RE.test(raw.trim());
}

export function validHTTPSURL(raw: string): boolean {
  const value = raw.trim();
  if (!value || /[\s\\?#]/.test(value)) return false;
  try {
    const parsed = new URL(value);
    return (
      parsed.protocol === 'https:' &&
      Boolean(parsed.hostname) &&
      parsed.port !== '0' &&
      !parsed.username &&
      !parsed.password &&
      !parsed.search &&
      !parsed.hash
    );
  } catch {
    return false;
  }
}

export function normalizeAllowedOrigin(raw: string): string {
  return raw.trim().replace(/\/$/, '');
}

export function normalizeEmbeddedOrigin(raw?: string): string | undefined {
  const trimmed = raw?.trim();
  if (!trimmed) return undefined;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol === 'https:' && !parsed.username && !parsed.password) return parsed.origin;
  } catch {
    // Keep raw string so form validation reports an actionable error.
  }
  return normalizeAllowedOrigin(trimmed);
}

export function validHTTPSOrigin(raw: string): boolean {
  const value = normalizeAllowedOrigin(raw);
  if (!validHTTPSURL(value)) return false;
  try {
    const parsed = new URL(value);
    return parsed.origin === value && parsed.pathname === '/';
  } catch {
    return false;
  }
}

export function formatLifetime(seconds?: number): string {
  const value = seconds ?? DEFAULT_LIFETIME_SECONDS;
  return value === 3600 ? '1 hour' : `${value} ${value === 1 ? 'second' : 'seconds'}`;
}

export function formatCacheRemaining(
  expiresAtSec?: number,
  nowSec = Math.floor(Date.now() / 1000),
): string {
  if (!expiresAtSec) return 'Cached';
  const remaining = expiresAtSec - nowSec;
  if (remaining <= 0) return 'Expired · refreshes on demand';
  if (remaining < 60) return 'Cached · <1 min left';
  const minutes = Math.ceil(remaining / 60);
  if (minutes < 120) return `Cached · ${minutes} min left`;
  const hours = Math.floor(minutes / 60);
  const remMinutes = minutes % 60;
  return remMinutes ? `Cached · ${hours}h ${remMinutes}m left` : `Cached · ${hours}h left`;
}

export interface ExchangeStatusView {
  dot: 'green' | 'red' | 'grey';
  dotLabel: string;
  badge: string;
  badgeTone: 'ok' | 'red' | '';
  meta: string;
  flowNote: string;
  cacheFact: string;
  listNoteTone: '' | 'red';
  listNote?: string;
}

export function exchangeStatusSummary(
  status: ProxyExchangeStatus | undefined,
  nowSec = Math.floor(Date.now() / 1000),
): ExchangeStatusView {
  if (status?.last_error) {
    return {
      dot: 'red',
      dotLabel: `Status: exchange failed, ${status.last_error}`,
      badge: 'Exchange failed',
      badgeTone: 'red',
      meta: `Last error · ${status.last_error}`,
      flowNote: 'Exchange failed',
      cacheFact: `Not cached · ${status.last_error}`,
      listNoteTone: 'red',
      listNote: 'Exchange failed',
    };
  }
  if (status?.cached) {
    const expired = status.expires_at !== undefined && status.expires_at <= nowSec;
    const remaining = formatCacheRemaining(status.expires_at, nowSec);
    const expiryTime = status.expires_at
      ? new Date(status.expires_at * 1000).toLocaleTimeString([], {
          hour: '2-digit',
          minute: '2-digit',
        })
      : '';
    if (expired) {
      return {
        dot: 'grey',
        dotLabel: 'Status: cached token expired, refreshes on demand',
        badge: 'Expired',
        badgeTone: '',
        meta: 'Cached token expired · refreshes on next request',
        flowNote: 'Expired · refreshes on demand',
        cacheFact: expiryTime
          ? `Expired at ${expiryTime} · refreshes on demand`
          : 'Expired · refreshes on demand',
        listNoteTone: '',
      };
    }
    return {
      dot: 'green',
      dotLabel: `Status: cached, ${remaining}`,
      badge: 'Cached',
      badgeTone: 'ok',
      meta: expiryTime ? `${remaining} (until ${expiryTime})` : remaining,
      flowNote: remaining,
      cacheFact: expiryTime ? `${remaining} (until ${expiryTime})` : remaining,
      listNoteTone: '',
    };
  }
  return {
    dot: 'grey',
    dotLabel: 'Status: on demand, no token cached',
    badge: 'On demand',
    badgeTone: '',
    meta: 'No token cached · issues on demand',
    flowNote: 'Issued on demand',
    cacheFact: 'Not cached · minted on demand',
    listNoteTone: '',
  };
}

export function resolvedIssuer(
  exchange: ProxyExchange,
  status?: ProxyExchangeStatus,
): { value: string; fromField?: string; unresolved?: boolean } {
  if (exchange.type === 'oauth2_refresh_token') return { value: status?.issuer || 'Not set' };
  if (status?.issuer) return { value: status.issuer, fromField: exchange.claims.iss_field };
  if (exchange.claims.iss) return { value: exchange.claims.iss };
  if (exchange.claims.iss_field) {
    return {
      value: exchange.claims.iss_field,
      fromField: exchange.claims.iss_field,
      unresolved: true,
    };
  }
  return { value: 'Not set', unresolved: true };
}

export function exchangeScopeInfo(
  exchange: ProxyExchange,
): { value: string; placement: ScopePlacement } | null {
  if (exchange.claims?.scope) return { value: exchange.claims.scope, placement: 'claim' };
  if (exchange.scope) return { value: exchange.scope, placement: 'form' };
  return null;
}

export function pickInitialSecret(
  secrets: ProxySecret[],
  template: ExchangeTemplate,
): ProxySecret | undefined {
  if (template.preferredFormat !== 'any') {
    const match = secrets.find((secret) => secret.format === template.preferredFormat);
    if (match) return match;
  }
  return secrets[0];
}

export function pickDefaultKeyField(
  secret: ProxySecret | undefined,
  preferred?: string,
  current?: string,
): string {
  const keys = secret?.key_fields ?? [];
  if (!keys.length) return '';
  if (current && keys.includes(current)) return current;
  if (preferred && keys.includes(preferred)) return preferred;
  return keys.includes('private_key') ? 'private_key' : keys[0];
}

export function pickDefaultKidField(
  secret: ProxySecret | undefined,
  preferred?: string,
  current?: string,
): string {
  const fields = secret?.public_fields ?? [];
  if (!fields.length) return '';
  if (current !== undefined) return current && fields.includes(current) ? current : '';
  return preferred && fields.includes(preferred) ? preferred : '';
}

export function pickDefaultIssuerField(
  secret: ProxySecret | undefined,
  preferred?: string,
  current?: string,
): string {
  const fields = secret?.public_fields ?? [];
  if (!fields.length) return '';
  if (current && fields.includes(current)) return current;
  if (preferred && fields.includes(preferred)) return preferred;
  return PREFERRED_ISSUER_FIELDS.find((name) => fields.includes(name)) ?? fields[0];
}

export type ValidationField =
  | 'name'
  | 'secret'
  | 'token_url'
  | 'allowed_origin'
  | 'key_field'
  | 'kid'
  | 'iss'
  | 'iss_field'
  | 'aud'
  | 'ttl';

export interface ExchangeDraftInput {
  name: string;
  secret: string;
  token_url: string;
  allowed_origin: string;
  key_field: string;
  kid_field: string;
  issuer_source: IssuerSource;
  iss: string;
  iss_field: string;
  aud: string;
  sub: string;
  scope: string;
  scope_placement: ScopePlacement;
  ttl: string;
}

export type ValidationResult =
  | { ok: true; name: string; config: Extract<ProxyExchange, { type: 'oauth2_jwt_bearer' }> }
  | { ok: false; message: string; field: ValidationField };

export function validateExchangeDraft(
  draft: ExchangeDraftInput,
  options: { state: ProxyState; adding: boolean; originalName?: string },
): ValidationResult {
  const fail = (field: ValidationField, message: string): ValidationResult => ({
    ok: false,
    field,
    message,
  });

  const name = draft.name.trim();
  if (!validExchangeName(name)) {
    return fail(
      'name',
      'Use 1–64 letters, numbers, hyphens or underscores, starting with a letter or number.',
    );
  }
  if (options.adding && options.state.exchanges && Object.hasOwn(options.state.exchanges, name)) {
    return fail('name', `An exchange named ${name} already exists.`);
  }

  const secretName = draft.secret.trim();
  const secret = findSecret(options.state, secretName);
  if (!secretName || !isStructuredSecret(secret)) {
    return fail(
      'secret',
      structuredSecrets(options.state).length
        ? 'Choose a JSON or PEM signing secret.'
        : 'Store a JSON or PEM signing secret under Secrets first.',
    );
  }

  const tokenURL = draft.token_url.trim();
  if (!validHTTPSURL(tokenURL)) {
    return fail(
      'token_url',
      'Enter an HTTPS token endpoint without credentials, query or fragment.',
    );
  }

  const allowedOrigin = normalizeAllowedOrigin(draft.allowed_origin);
  if (!validHTTPSOrigin(allowedOrigin)) {
    return fail(
      'allowed_origin',
      'Enter one HTTPS origin without a path, such as https://bigquery.googleapis.com.',
    );
  }
  if (!options.adding && options.originalName) {
    const attached = relaysUsingExchange(options.state, options.originalName);
    if (attached.some(({ route }) => urlOrigin(route.upstream) !== allowedOrigin)) {
      return fail('allowed_origin', 'Detach the linked relays before changing the allowed origin.');
    }
  }

  const signing: ProxyExchange['signing'] = { algorithm: 'RS256' };
  const claims: ProxyExchange['claims'] = { aud: draft.aud.trim() };

  if (secret.format === 'json') {
    const keyFields = secret.key_fields ?? [];
    const publicFields = secret.public_fields ?? [];
    if (!keyFields.length)
      return fail('key_field', 'The selected JSON secret has no RSA private key field.');
    if (!draft.key_field || !keyFields.includes(draft.key_field)) {
      return fail('key_field', 'Choose a private key field from the selected JSON secret.');
    }
    signing.key_field = draft.key_field;

    if (draft.kid_field) {
      if (!publicFields.includes(draft.kid_field)) {
        return fail('kid', 'Choose a safe public metadata field for Key ID (kid), or None.');
      }
      signing.kid = { field: draft.kid_field };
    }

    if (draft.issuer_source === 'field') {
      if (!draft.iss_field || !publicFields.includes(draft.iss_field)) {
        return fail(
          'iss_field',
          'Choose a safe public metadata field for Issuer (iss), or switch to a literal value.',
        );
      }
      claims.iss_field = draft.iss_field;
    } else if (!draft.iss.trim()) {
      return fail('iss', 'Enter a JWT issuer (iss).');
    } else {
      claims.iss = draft.iss.trim();
    }
  } else {
    if (!draft.iss.trim()) return fail('iss', 'Enter a JWT issuer (iss).');
    claims.iss = draft.iss.trim();
  }

  if (!claims.aud) return fail('aud', 'Specify the JWT audience (aud).');

  const sub = draft.sub.trim();
  if (sub) claims.sub = sub;

  const ttlRaw = draft.ttl.trim();
  const ttl = Number(ttlRaw);
  if (!/^\d+$/.test(ttlRaw) || !Number.isSafeInteger(ttl) || ttl < 1 || ttl > 3600) {
    return fail('ttl', 'Use a lifetime from 1 to 3600 seconds.');
  }

  const scope = draft.scope.trim().split(/\s+/).filter(Boolean).join(' ');
  const config: ProxyExchange = {
    type: 'oauth2_jwt_bearer',
    secret: secretName,
    token_url: tokenURL,
    allowed_origin: allowedOrigin,
    signing,
    assertion_lifetime_seconds: ttl,
    claims,
  };
  if (scope) {
    if (draft.scope_placement === 'claim') config.claims.scope = scope;
    else config.scope = scope;
  }

  return { ok: true, name, config };
}

function canonicalExchange(config: ProxyExchange): ProxyExchange {
  if (config.type === 'oauth2_refresh_token') return config;
  return {
    type: config.type,
    secret: config.secret,
    token_url: config.token_url,
    allowed_origin: config.allowed_origin,
    signing: {
      algorithm: config.signing.algorithm,
      ...(config.signing.key_field ? { key_field: config.signing.key_field } : {}),
      ...(config.signing.kid?.field ? { kid: { field: config.signing.kid.field } } : {}),
    },
    assertion_lifetime_seconds: config.assertion_lifetime_seconds ?? DEFAULT_LIFETIME_SECONDS,
    ...(config.scope ? { scope: config.scope } : {}),
    claims: {
      ...(config.claims.iss ? { iss: config.claims.iss } : {}),
      ...(config.claims.iss_field ? { iss_field: config.claims.iss_field } : {}),
      aud: config.claims.aud,
      ...(config.claims.sub ? { sub: config.claims.sub } : {}),
      ...(config.claims.scope ? { scope: config.claims.scope } : {}),
    },
  };
}

export function exchangeConfigEqual(a: ProxyExchange, b: ProxyExchange): boolean {
  return JSON.stringify(canonicalExchange(a)) === JSON.stringify(canonicalExchange(b));
}

function yamlKey(name: string): string {
  return /^[A-Za-z0-9_-]+$/.test(name) ? name : JSON.stringify(name);
}

export function exchangeToYAML(name: string, exchange: ProxyExchange): string {
  const q = JSON.stringify;
  const lines = [
    'exchanges:',
    `  ${yamlKey(name)}:`,
    `    type: ${exchange.type}`,
    `    secret: ${yamlKey(exchange.secret)}`,
    `    token_url: ${q(exchange.token_url)}`,
    `    allowed_origin: ${q(exchange.allowed_origin)}`,
  ];
  if (exchange.type === 'oauth2_refresh_token') {
    if (exchange.scope) lines.push(`    scope: ${q(exchange.scope)}`);
    return lines.join('\n');
  }
  lines.push('    signing:', `      algorithm: ${exchange.signing.algorithm}`);
  if (exchange.signing.key_field) lines.push(`      key_field: ${q(exchange.signing.key_field)}`);
  if (exchange.signing.kid?.field) {
    lines.push('      kid:', `        field: ${q(exchange.signing.kid.field)}`);
  }
  lines.push(
    `    assertion_lifetime_seconds: ${exchange.assertion_lifetime_seconds ?? DEFAULT_LIFETIME_SECONDS}`,
  );
  if (exchange.scope) lines.push(`    scope: ${q(exchange.scope)}`);
  lines.push('    claims:');
  if (exchange.claims.iss_field) lines.push(`      iss_field: ${q(exchange.claims.iss_field)}`);
  else if (exchange.claims.iss) lines.push(`      iss: ${q(exchange.claims.iss)}`);
  lines.push(`      aud: ${q(exchange.claims.aud)}`);
  if (exchange.claims.sub) lines.push(`      sub: ${q(exchange.claims.sub)}`);
  if (exchange.claims.scope) lines.push(`      scope: ${q(exchange.claims.scope)}`);
  return lines.join('\n');
}

export function relayHeaderYAML(attached: AttachedRelay, exchangeName: string): string {
  return [
    'set_headers:',
    `  ${yamlKey(attached.header)}:`,
    `    exchange: ${yamlKey(exchangeName)}`,
    `    prefix: ${JSON.stringify(attached.prefix)}`,
  ].join('\n');
}
