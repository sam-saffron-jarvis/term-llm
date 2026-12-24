import type {
  ChartRange,
  ChartGroup,
  IntervalQuery,
  MoneyTimeline,
  TimelineDates,
  TimelineInterval,
  TimelineScope,
} from './proxy-timeline';
import type {
  SerializedPublicKeyCredential,
  WebAuthnCreationWireOptions,
  WebAuthnRequestWireOptions,
} from '../hub/domain/types';

export interface ProxyAuthStatus {
  auth: 'passkey' | 'bearer';
  /** Authenticated by the operator admin header (for example, from an auth gateway). */
  bearer?: boolean;
  setup_required: boolean;
  bootstrap_available: boolean;
  recovery_available: boolean;
  bootstrap_verified: boolean;
  recovery_verified: boolean;
  csrf: string;
  origin: string;
}
export interface ProxyCredential {
  id: string;
  name: string;
  created_at: string;
  last_used_at?: string;
}
export type Enrollment = 'bootstrap' | 'recovery' | 'enroll';
export type Assertion = 'login' | 'reauth';
export type ProxyBilling = 'pay_as_you_go' | 'plan' | 'local' | 'unspecified';
/** Local client credential location, or the matching upstream credential shape. */
export interface ProxyAuth {
  header: string;
  prefix: string;
}
export interface ProxyHeaderRule {
  exchange?: string;
  secret?: string;
  prefix?: string;
  value?: string;
}
/**
 * One subpath of a unified route. The backend selects a rule by path prefix;
 * the rule's caller_auth is the client credential location for that subpath.
 * Parent upstream/set_headers are unused once rules exist.
 */
export interface ProxyRouteRule {
  path_prefix: string;
  upstream: string;
  caller_auth: ProxyAuth;
  set_headers: Record<string, ProxyHeaderRule>;
  allow?: string[];
}
export interface ProxyRoute {
  provider: string;
  profile?: string;
  billing?: ProxyBilling;
  account?: string;
  websocket?: boolean;
  allow?: string[];
  redirects?: 'passthrough' | 'refuse';
  usage?: 'off' | 'auto';
  name: string;
  local_prefix: string;
  upstream: string;
  /** Replaces, or fills in, the model that clients send. */
  model?: string;
  enabled: boolean;
  allow_insecure_http: boolean;
  caller_auth: ProxyAuth;
  set_headers: Record<string, ProxyHeaderRule>;
  request_id_header?: string;
  rules?: ProxyRouteRule[];
  client_values?: string[];
  rate_limit_per_minute?: number;
}
export interface ProxyAdminRoute extends ProxyRoute {
  profile: string;
  serves: string[];
}
/** Creation-time defaults for a unified route's subpath rules. */
export interface ProxyPresetRule {
  path_prefix: string;
  upstream: string;
  auth: ProxyAuth;
  allow?: string[];
}
export type ProxyDeviceProvider = 'chatgpt' | 'grok' | 'copilot';
export interface ProxyDeviceSignIn {
  id: string;
  verification_url: string;
  user_code: string;
}
export type ProxyDeviceSetupStatus =
  | { status: 'pending' }
  | { status: 'connected'; route?: string }
  | { status: 'failed'; error?: string };
export type ProxyNativeLauncher = 'claude' | 'agy';
export interface ProxyNativeConnection {
  revision: number;
  url: string;
  /** Omitted when shared sign-in armed an existing client, which keeps its token. */
  token?: string;
  caller_id: string;
}
/** Shared sign-in arms an existing client or creates one with this name. */
export type ProxyNativeSignInClient = { caller: string } | { name: string };
export type ProxyExchange = {
  secret: string;
  token_url: string;
  allowed_origin: string;
  scope?: string;
} & (
  | {
      type: 'oauth2_jwt_bearer';
      signing: { algorithm: 'RS256'; key_field?: string; kid?: { field: string } };
      assertion_lifetime_seconds?: number;
      claims: { iss?: string; iss_field?: string; aud: string; sub?: string; scope?: string };
    }
  | {
      type: 'oauth2_refresh_token';
      signing?: never;
      assertion_lifetime_seconds?: never;
      claims?: never;
    }
);
export interface ProxyExchangeStatus {
  issuer: string;
  cached: boolean;
  expires_at?: number;
  last_error?: string;
}
export interface ProxySecret {
  format?: 'text' | 'json' | 'pem';
  key_fields?: string[];
  public_fields?: string[];
  exchanges?: string[];
  name: string;
  source: 'stored' | 'file';
  routes: string[] | null;
}
export interface ProxyCaller {
  id: string;
  name: string;
  created: string | number;
  last_used?: number;
  revoked: boolean;
  grants: string[];
  /** Relays that block this client until every per-client header has a value. */
  pending?: string[];
  client_values?: Record<string, ProxyClientValues>;
  created_by: string;
  external_id: string;
}
export interface ProxyAdminKey {
  id: string;
  name: string;
  created: number;
  last_used: number;
}
export interface ProxyPreset {
  id: string;
  label: string;
  upstream: string;
  auth: ProxyAuth;
  note?: string;
  billing?: ProxyBilling;
  usage?: 'off' | 'auto';
  websocket?: boolean;
  /** A trusted account of this kind replaces the static key substitution. */
  account_kind?: ProxyAccount['kind'];
  /** Subpath rules that make this one route serve several protocol roots. */
  rules?: ProxyPresetRule[];
  family: ProxyProviderFamily;
  allow?: string[];
  /** Sibling presets created alongside this one under their own fixed names. */
  companions?: string[];
  /** Takes any provider name and needs the embedding model clients should use. */
  named_embedding?: boolean;
  /** The proxy can set the model for every client of this route. */
  sets_model?: boolean;
}
export interface ProxyAccount {
  name: string;
  kind: 'chatgpt' | 'grok' | 'copilot' | 'claude-bin' | 'agy-bin' | 'aws-sigv4';
  region?: string;
  bedrock_runtime_url?: string;
  state: string;
  generation: number;
  refresh_failure?:
    'network' | 'rate_limited' | 'issuer_unavailable' | 'interrupted' | 'login_required';
  retry_after?: number;
  device_reconnect?: 'eligible' | 'missing_identity' | 'custom_settings';
  auth_mode?: 'token_only' | 'rotating' | 'vault' | 'shared_vault';
  expires_at?: number;
  updated: number;
}
export interface ProxyAccountInput {
  name: string;
  kind: ProxyAccount['kind'];
  region?: string;
  replace?: boolean;
  credentials: {
    mode?: 'token_only' | 'rotating' | 'vault';
    access_token?: string;
    refresh_token?: string;
    github_token?: string;
    account_id?: string;
    expires_at?: number;
    access_key_id?: string;
    secret_access_key?: string;
    session_token?: string;
    scopes?: string[];
  };
}
export interface ProxyClientStallGuard {
  enabled?: boolean;
  shadow?: boolean;
  threshold?: number;
  max_nudges?: number;
}

export interface ProxyClientResponsesConfig {
  reasoning_mode?: string;
  reasoning_context?: string;
  multi_agent?: {
    enabled?: boolean;
    max_concurrent_subagents?: number;
  };
  programmatic_tool_calling?: {
    enabled?: boolean;
    tools?: string[];
  };
  prompt_cache?: {
    mode?: string;
    ttl?: string;
  };
}

export interface ProxyClientFileUploadConfig {
  native_mime_types?: string[];
  max_native_bytes?: number;
  text_embed_mime_types?: string[];
  max_text_embed_bytes?: number;
}

export interface ProxyProviderClientModelObject {
  id?: string;
  alias?: string;
  context_window?: number;
  max_output_tokens?: number;
  parse_reasoning?: boolean;
  include_reasoning?: boolean;
  thinking_param?: string;
  reasoning_efforts?: string[];
  default_reasoning_effort?: string;
  vision_via?: string;
  stall_guard?: ProxyClientStallGuard;
}

export type ProxyProviderClientModel = string | ProxyProviderClientModelObject;

export type ProxyClientConfigJSONValue =
  | string
  | number
  | boolean
  | null
  | ProxyClientConfigJSONValue[]
  | { [key: string]: ProxyClientConfigJSONValue };

export interface ProxyProviderClientConfig {
  type?: string;
  model?: string;
  fast_model?: string;
  fast_provider?: string;
  service_tier?: string;
  allowed_models?: string[];
  models?: ProxyProviderClientModel[];
  reasoning?: string;
  thinking_summaries?: boolean;
  use_websocket?: boolean;
  use_previous_response_id?: boolean;
  request_encrypted_reasoning?: boolean;
  responses?: ProxyClientResponsesConfig;
  file_upload?: ProxyClientFileUploadConfig;
  vision_via?: string;
  use_native_search?: boolean;
  context_window?: number;
  max_output_tokens?: number;
  no_stream_options?: boolean;
  vllm_thinking_param?: string;
  parse_reasoning?: boolean;
  include_reasoning?: boolean;
  thinking_param?: string;
  app_url?: string;
  app_title?: string;
  region?: string;
  model_map?: Record<string, string>;
  think?: boolean;
  think_level?: string;
  top_k?: number;
  min_p?: number;
  presence_penalty?: number;
  num_ctx?: number;
  num_predict?: number;
  headers?: Record<string, string>;
  stall_guard?: ProxyClientStallGuard;
}

export type ProxyClientConfigFieldKind =
  'string' | 'enum' | 'bool' | 'int' | 'number' | 'string_list' | 'string_map';

export interface ProxyClientConfigField {
  path: string;
  scope: 'provider' | 'model';
  kind: ProxyClientConfigFieldKind;
  category: string;
  primary?: boolean;
  proxy_only?: boolean;
  tristate?: boolean;
  min?: number;
  max?: number;
  values?: string[];
}

export interface ProxyClientConfigSchema {
  fields: ProxyClientConfigField[];
  limits: {
    models: number;
    reasoning_efforts: number;
    headers: number;
  };
  effort_suggestions: string[];
  provider_types: string[];
  own_loop_types: string[];
}

export type ProxyValidateProviderConfigInput =
  { yaml: string; config?: never } | { config: ProxyProviderClientConfig; yaml?: never };

export interface ProxyValidatedProviderConfig {
  config: ProxyProviderClientConfig;
  config_yaml: string;
  advertised: ProxyProviderClientConfig | null;
  advertised_yaml: string;
}

export interface ProxyParsedProviderConfig {
  name?: string;
  upstream?: string;
  config: ProxyProviderClientConfig;
  config_yaml: string;
  stripped?: string[];
}

export type ProxyProviderFamily =
  'inference' | 'classification' | 'mcp' | 'search' | 'media' | 'embeddings' | 'relay';
export type ProxyProviderStatus = 'green' | 'orange' | 'red' | 'grey';
export type ProxyDefaultSlot =
  'search' | 'fetch' | 'image' | 'audio' | 'music' | 'transcription' | 'embed' | 'classify';
export type ProxyDefaults = Partial<Record<ProxyDefaultSlot, string>>;

export interface ProxyStoredProvider {
  label: string;
  family?: ProxyProviderFamily;
  client?: ProxyProviderClientConfig;
}

interface ProxyPresetProviderCreate {
  name: string;
  label?: string;
  preset: string;
  model?: string;
  client?: ProxyProviderClientConfig;
  routes?: (Pick<ProxyRoute, 'name' | 'profile'> &
    Partial<
      Pick<ProxyRoute, 'local_prefix' | 'upstream' | 'account' | 'allow_insecure_http' | 'enabled'>
    > & { profile: string })[];
  secret?: string;
  value?: string;
}

export type ProxyProviderCreate =
  | ProxyPresetProviderCreate
  | {
      name: string;
      label?: string;
      family: 'relay';
      route: Pick<
        ProxyRoute,
        'local_prefix' | 'upstream' | 'enabled' | 'caller_auth' | 'set_headers'
      > &
        Pick<ProxyRoute, 'allow' | 'client_values' | 'rate_limit_per_minute'>;
      secret?: string;
      value?: string;
    };

export type ProxyClientValues = Record<string, string>;

export interface ProxyProviderApprovalChange {
  id: string;
  approved: boolean;
  client_values?: ProxyClientValues;
}

export interface ProxyRelayPreview {
  allowed: boolean;
  reason?:
    'query_rejected' | 'client_revoked' | 'needs_approval' | 'route_disabled' | 'policy_denied';
  matched_entry?: string;
  upstream_url?: string;
  managed_headers: Record<string, string>;
}

export type ProxySpendLimitPeriod = 'day' | 'month';

export interface ProxySpendLimitInput {
  period: ProxySpendLimitPeriod;
  limit_micros: number;
}

export interface ProxySpendLimitPreview {
  period: ProxySpendLimitPeriod;
  spent_micros: number;
  timezone: string;
  resets_at: string;
  clients?: Record<string, number>;
  unpriced?: number;
  unavailable?: boolean;
}

export interface ProxySpendLimitStatus extends ProxySpendLimitPreview {
  limit_micros: number;
}

export interface ProxyProvider {
  id: string;
  label: string;
  family: ProxyProviderFamily;
  status: ProxyProviderStatus;
  reason: string;
  routes: string[];
  config?: ProxyProviderClientConfig;
  config_yaml?: string;
  /** The provider has an enabled route that "Test connection" can check. */
  testable?: boolean;
  last_success_ms?: number;
  last_success_source?: 'request' | 'test';
  last_test_ms?: number;
  last_test_ok?: boolean;
  /** Pay-as-you-go provider eligible for a shared USD spending limit. */
  spend_limit_eligible?: boolean;
  /** Active shared USD spending limit and current period spend status. */
  spend_limit?: ProxySpendLimitStatus;
}

export interface ProxyProviderTestOptions {
  input?: string;
  path?: string;
  client_id?: string;
  client_values?: ProxyClientValues;
}

export type ProxyProviderTestDraft =
  | { create: ProxyProviderCreate }
  | { route: ProxyRoute; replace?: string; value?: string; secret?: string; config_yaml?: string };

/** Bounded result of an explicit upstream operation. */
export interface ProxyProviderCheck {
  health?: Pick<
    ProxyProvider,
    | 'status'
    | 'reason'
    | 'last_success_ms'
    | 'last_success_source'
    | 'last_test_ms'
    | 'last_test_ok'
  >;
  ok: boolean;
  route?: string;
  status?: number;
  models?: number;
  sample?: string[];
  latency_ms?: number;
  message: string;
}

export interface ProxyImport {
  revision: number;
  yaml: string;
  mode: 'merge' | 'replace';
}

export interface ProxyImportPreview {
  added: string[];
  changed: string[];
  removed: string[];
  grants_lost: string[];
  destinations: string[];
  token: string;
}

export type ProxyMCPStatus = 'draft' | 'signin' | 'connected' | 'reconnect' | 'repair' | 'blocked';

export type ProxyMCPBlockedReason = 'origin_changed' | 'metadata_changed';

export interface ProxyMCPServer {
  id: string;
  label: string;
  url: string;
  issuer: string;
  authorization_endpoint: string;
  token_endpoint: string;
  auth_method: string;
  callback: string;
  client_url: string;
  client_id: string;
  account: string;
  scope: string;
  status: ProxyMCPStatus;
  blocked_reason?: ProxyMCPBlockedReason;
  paused: boolean;
  version: number;
  approved: string[];
}

export interface ProxyMCPPending {
  status: 'none' | 'waiting' | 'review' | 'error';
  id?: string;
  version?: number;
  scope?: string;
  error?: string;
  /** With status none: this admin has a sign-in that another browser cookie owns. */
  elsewhere?: boolean;
}

export interface ProxyMCPTestResult {
  protocol: string;
  capabilities: string[];
  tools: string[];
  partial: boolean;
}

export interface ProxyState {
  accounts?: ProxyAccount[];
  providers: ProxyProvider[];
  mcp?: ProxyMCPServer[];
  mcp_unavailable?: string;
  defaults: ProxyDefaults | null;
  money?: ProxyMoneySettings;
  pricing_fetched_at?: string;
  presets?: ProxyPreset[];
  auth: 'passkey' | 'bearer';
  bearer?: boolean;
  mode: 'ui' | 'file';
  revision: number;
  strip_request_headers?: string[];
  routes: ProxyAdminRoute[];
  secrets: ProxySecret[];
  exchanges?: Record<string, ProxyExchange>;
  exchange_status?: Record<string, ProxyExchangeStatus>;
  callers: ProxyCaller[];
  admin_keys: ProxyAdminKey[];
  csrf: string;
  retention_days?: number;
  has_requests?: boolean;
  has_native_usage?: boolean;
}
export interface ProxyUsageWindow {
  label: string;
  duration_minutes: number;
  used_percent: number;
  resets_at?: string;
  percent_unknown?: boolean;
  limit_reached?: boolean;
  detail?: string;
  disabled?: boolean;
}
export interface ProxyUsageGroup {
  name: string;
  detail?: string;
  windows: ProxyUsageWindow[];
}
export interface ProxyUsageReport {
  plan?: string;
  detail?: string;
  groups: ProxyUsageGroup[];
}
export interface ProxyUsageProvider {
  id: string;
  route?: string;
  report?: ProxyUsageReport;
  updated_at?: string;
  error?: string;
}
export interface ProxyUsageSnapshot {
  interval_minutes: number;
  refreshing: boolean;
  providers: ProxyUsageProvider[];
}
export interface ProxyMoneyRate {
  provider: string;
  model: string;
  tier: string;
  currency: string;
  source: string;
  asof: string;
  input_micros_per_million: number;
  output_micros_per_million: number;
  cache_read_micros_per_million?: number;
  cache_write_micros_per_million?: number;
  cache_write_1h_micros_per_million?: number;
}
export interface ProxyAPIEquivalent {
  kind: 'estimated' | 'estimated_floor' | 'unpriced' | 'unmeasured';
  amount_micros?: number;
  currency?: string;
  source?: string;
  asof?: string;
  reason?: string;
  rate?: ProxyMoneyRate;
}
export interface ProxyMoney {
  api_equivalent?: ProxyAPIEquivalent;
  rate?: ProxyMoneyRate;
  unit_price?: { unit: 'song'; quantity: 1; amount_micros: number };
  billing: 'pay_as_you_go' | 'plan' | 'local' | 'unspecified';
  kind:
    | 'charged'
    | 'estimated'
    | 'estimated_floor'
    | 'unpriced'
    | 'unmeasured'
    | 'included'
    | 'none'
    | 'no_charge_expected'
    | 'unspecified';
  amount_micros?: number;
  currency?: string;
  source?: string;
  asof?: string;
  reason?: string;
}
export interface MoneyTotal {
  currency: string;
  charged_micros: number;
  estimated_micros: number;
  floor_micros: number;
  total_micros: number;
  qualifier: 'charged' | 'about' | 'at_least';
  sources: { source: string; asof: string; kind: string }[];
}
export interface MoneyPeriod {
  api_equivalent_totals?: MoneyTotal[];
  api_equivalent_covered?: number;
  api_equivalent_unpriced?: number;
  plan_unmeasured: number;
  totals: MoneyTotal[];
  requests: number;
  included: number;
  local: number;
  unpriced: number;
  unmeasured: number;
  unspecified: number;
  no_charge_expected: number;
}
export interface MoneyBreakdown {
  name: string;
  paused: boolean;
  period: MoneyPeriod;
}
export interface MoneySummary {
  asof: string;
  timezone: string;
  month_label: string;
  month: MoneyPeriod;
  today: MoneyPeriod;
  budget?: {
    currency: string;
    limit_micros: number;
    remaining_micros: number;
    used_percent: number;
    warning_only: boolean;
    incomplete: boolean;
  };
  devices: MoneyBreakdown[];
  apps: MoneyBreakdown[];
  providers: MoneyBreakdown[];
}
export interface ProxyMoneySettings {
  timezone: string;
  budget?: { currency: string; limit_micros: number };
  rates?: ProxyMoneyRate[];
}
// Response-only evidence. Missing counters and -1 are unknown, not zero;
// protocol preserves whether cache/reasoning counts overlap other counters.
export interface ProxyObservedUsage {
  protocol?:
    | 'responses'
    | 'chat_completions'
    | 'messages'
    | 'gemini'
    | 'gemini_interactions'
    | 'ollama'
    | 'bedrock'
    | 'not_applicable'
    | '';
  usage?: {
    input?: number;
    cached_input?: number;
    cache_write?: number;
    output?: number;
    reasoning?: number;
    total?: number;
    model?: string;
    tier?: string;
    ambiguous?: boolean;
    source?: 'reported' | 'partial' | 'unknown' | 'not_applicable';
    turns?: number;
  };
}
/** Passive HTTP settings, never billing inputs. Missing legacy metadata is unobserved. */
export interface ProxyRequestMetadata {
  state: 'observed' | 'not_observed' | 'unsupported' | 'truncated' | 'invalid';
  protocol?: string;
  model?: string;
  reasoning_effort?: string;
  reasoning_mode?: string;
  reasoning_context?: string;
  reasoning_summary?: string;
  thinking_mode?: string;
  thinking_budget?: number;
  thinking_budget_mode?: 'dynamic';
  output_limit?: number;
  output_limit_mode?: 'unlimited' | 'context';
  service_tier?: string;
  temperature?: number;
  top_p?: number;
  background?: boolean;
  stream?: boolean;
  verbosity?: string;
  tool_choice?: string;
  parallel_tools?: boolean;
  declared_tools?: number;
  multi_agent?: boolean;
  agent_limit?: number;
  cache_mode?: string;
  cache_ttl?: string;
}
/** Finite provider diagnostics, separate from usage/price and HTTP outcome. */
export interface ProxyResponseMetadata {
  state: 'observed' | 'partial';
  status?: string;
  interaction?: {
    text_blocks?: number;
    audio_blocks?: number;
    inline_audio_bytes?: number;
    audio_mime_type?: string;
    error_count?: number;
  };
  finish?: string;
  incomplete_reason?: string;
  choices?: { index: number; reason: string }[];
  cache_write_5m?: number;
  cache_write_1h?: number;
  web_search_requests?: number;
  web_fetch_requests?: number;
}
export interface ProxyRequest {
  relay?: boolean;
  rule?: string;
  client_values?: ProxyClientValues;
  upstream?: string;
  request_meta?: ProxyRequestMetadata;
  response_meta?: ProxyResponseMetadata;
  usage?: ProxyObservedUsage;
  money?: ProxyMoney;
  speed_tier?: 'priority' | 'ultrafast';
  speed_tier_source?: 'requested' | 'reported';
  id: string;
  // Responses WebSocket turn rows link to the original connection request and capture.
  websocket_connection_id?: string;
  seq: number;
  started: string | number;
  ended: string | number;
  caller_id: string;
  caller_name: string;
  tag?: string;
  route: string;
  revision: number;
  method: string;
  local_prefix?: string;
  path: string;
  peer: string;
  status: number;
  outcome: string;
  sent: number;
  received: number;
  header_ms: number;
  first_byte_ms: number;
  total_ms: number;
  upstream_id: string;
}
export interface RequestPage {
  requests: ProxyRequest[];
  next: number;
  total?: number;
  page?: number;
  page_size?: number;
}
export type RequestFilters = Partial<
  Record<
    | 'before'
    | 'page'
    | 'page_size'
    | 'caller'
    | 'provider'
    | 'route'
    | 'method'
    | 'path'
    | 'outcome'
    | 'since'
    | 'until'
    | 'id',
    string
  >
>;

export interface ProxyDebugState {
  enabled: boolean;
  directory: string;
  preview_limit_bytes?: number;
  /** Header-name patterns whose values are hidden in new captures. */
  hidden_headers?: string[];
  default_hidden_headers?: string[];
  max_bytes_per_stream?: number;
  max_total_bytes?: number;
  remaining_bytes?: number;
  record_count?: number;
  record_limit?: number;
}
export interface ProxyDebugCaptureFiles {
  id: string;
  finished: boolean;
  files: ProxyDebugFile[];
  response_decoder?: 'eventstream';
  streams?: Partial<
    Record<ProxyDebugFile, { bytes_seen: number; bytes_stored: number; truncated: boolean }>
  >;
}
export interface ProxyDebugCapture extends ProxyDebugCaptureFiles {
  started: number;
  ended?: number;
  route: string;
  method: string;
  local_path: string;
  outcome: string;
  status?: number;
  websocket: boolean;
}
export type ProxyDebugFile =
  | 'manifest.json'
  | 'request.body'
  | 'response.body'
  | 'request.headers'
  | 'upstream-request.headers'
  | 'upstream-response.headers'
  | 'websocket-client.frames'
  | 'websocket-server.frames';
export interface ProxyDebugPreview {
  id: string;
  file: ProxyDebugFile;
  bytes_returned: number;
  content: string;
  encoding: 'utf8' | 'base64' | 'websocket' | 'eventstream';
  offset: number;
  /** The next frame-aligned offset for a decoded preview, omitted at the end. */
  next_offset?: number;
  total_bytes: number;
  truncated: boolean;
}

export class ProxyAPIError extends Error {
  constructor(
    readonly status: number,
    message: string,
    readonly retryAfter?: string,
    readonly path?: string,
  ) {
    super(message);
    this.name = 'ProxyAPIError';
  }
}

interface CuratedAPIError {
  error: string;
  path?: string;
}

function setScope(params: URLSearchParams, scope?: TimelineScope): void {
  for (const group of ['client', 'provider', 'model'] as const) {
    const key = scope?.[group];
    if (key !== undefined) params.set(`scope_${group}`, key);
  }
}

// Only these status codes carry the backend's curated, credential-safe JSON errors.
// Bound both the read and display; never display HTML, arbitrary text or other statuses.
async function curatedError(response: Response): Promise<CuratedAPIError | undefined> {
  if (
    ![400, 409].includes(response.status) ||
    !/^application\/json(?:\s*;|$)/i.test(response.headers.get('Content-Type') ?? '') ||
    !response.body
  )
    return;
  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let body = '';
  let bytes = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      bytes += value.byteLength;
      if (bytes > 4096) {
        await reader.cancel();
        return;
      }
      body += decoder.decode(value, { stream: true });
    }
    const parsed = JSON.parse(body + decoder.decode());
    if (typeof parsed?.error === 'string' && parsed.error.trim()) {
      const path =
        typeof parsed?.path === 'string' && parsed.path.trim()
          ? parsed.path.trim().slice(0, 256)
          : undefined;
      return { error: parsed.error.slice(0, 512), ...(path ? { path } : {}) };
    }
  } catch {
    /* Malformed or interrupted errors fall back to the generic status message. */
  } finally {
    reader.releaseLock();
  }
}

// All proxy transport lives here. No token is persisted or put in a URL.
export class ProxyClient {
  private csrf = '';
  constructor(private readonly fetcher: typeof fetch = globalThis.fetch.bind(globalThis)) {}

  private async request<T>(
    path: string,
    method = 'GET',
    body?: unknown,
    text = false,
    clearSession = true,
    signal?: AbortSignal,
  ): Promise<T> {
    const response = await this.fetcher(`/_proxy/api/${path}`, {
      method,
      credentials: 'same-origin',
      cache: 'no-store',
      redirect: 'error',
      ...(signal ? { signal } : {}),
      headers: {
        Accept: text && path === 'export' ? 'text/yaml' : 'application/json',
        ...(body === undefined ? {} : { 'Content-Type': 'application/json' }),
        ...(method === 'GET' ? {} : { 'X-CSRF-Token': this.csrf }),
      },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    if (!response.ok) {
      if (response.status === 401 && clearSession) this.csrf = '';
      // Never echo arbitrary response bodies: a failed write may contain a credential.
      const messages: Record<number, string> = {
        400: 'Invalid input. Check the fields and try again.',
        401: 'Please sign in to proxy administration.',
        429: 'Too many attempts. Wait before trying again.',
        403: 'Not authorized. Refresh your session and try again.',
        409: 'Conflict: configuration changed, is file-managed, or this secret is still referenced. Refresh state before retrying.',
      };
      const curated = await curatedError(response);
      throw new ProxyAPIError(
        response.status,
        curated?.error ?? messages[response.status] ?? `Proxy request failed (${response.status}).`,
        response.status === 503 ? (response.headers.get('Retry-After') ?? undefined) : undefined,
        curated?.path,
      );
    }
    if (text) {
      const contents = await response.text();
      if (
        path === 'export' &&
        (!contents.trim() ||
          !/^(application|text)\/yaml(?:\s*;|$)/i.test(response.headers.get('Content-Type') ?? ''))
      ) {
        throw new Error('Configuration export failed: expected a YAML file.');
      }
      return contents as T;
    }
    if (response.status === 204) return undefined as T;
    const raw = await response.text();
    return (raw ? JSON.parse(raw) : undefined) as T;
  }
  async authStatus(): Promise<ProxyAuthStatus> {
    const status = await this.request<ProxyAuthStatus>('auth/status');
    this.csrf = status.csrf;
    return status;
  }
  verifySecret(kind: 'bootstrap' | 'recovery', token: string): Promise<void> {
    return this.request(`auth/${kind}/verify`, 'POST', { token });
  }
  beginEnrollment(kind: Enrollment, name: string): Promise<WebAuthnCreationWireOptions> {
    return this.request(`auth/${kind}/begin`, 'POST', { name });
  }
  beginAssertion(kind: Assertion): Promise<WebAuthnRequestWireOptions> {
    return this.request(`auth/${kind}/begin`, 'POST', {});
  }
  async finishPasskey(
    kind: Enrollment | Assertion,
    credential: SerializedPublicKeyCredential,
  ): Promise<void> {
    const result = await this.request<{ csrf: string }>(`auth/${kind}/finish`, 'POST', credential);
    this.csrf = result.csrf;
  }
  credentials(): Promise<{ credentials: ProxyCredential[]; sessions: number }> {
    return this.request('auth/credentials');
  }
  deleteCredential(id: string): Promise<void> {
    return this.request('auth/credentials', 'DELETE', { id });
  }
  revokeSessions(): Promise<void> {
    return this.request('auth/sessions/revoke', 'POST', {});
  }
  async state(): Promise<ProxyState> {
    const state = await this.request<ProxyState>('state');
    this.csrf = state.csrf;
    // Go's empty slices/maps may be serialized as null on an empty installation.
    return {
      ...state,
      routes: (state.routes ?? []).map((route) => ({
        ...route,
        serves: route.serves ?? [],
        set_headers: route.set_headers ?? {},
        ...(route.rules
          ? {
              rules: route.rules.map((rule) => ({
                ...rule,
                caller_auth: rule.caller_auth ?? { header: '', prefix: '' },
                set_headers: rule.set_headers ?? {},
              })),
            }
          : {}),
      })),
      strip_request_headers: state.strip_request_headers ?? [],
      secrets: state.secrets ?? [],
      callers: (state.callers ?? []).map((caller) => ({ ...caller, grants: caller.grants ?? [] })),
      admin_keys: state.admin_keys ?? [],
      ...(state.mcp !== undefined
        ? {
            mcp: (state.mcp ?? []).map((server) => ({
              ...server,
              approved: server.approved ?? [],
            })),
          }
        : {}),
    };
  }
  async login(token: string): Promise<void> {
    const result = await this.request<{ csrf: string }>('login', 'POST', { token });
    this.csrf = result.csrf;
  }
  async logout(): Promise<void> {
    await this.request('logout', 'POST');
    this.csrf = '';
  }
  startDeviceSetup(
    provider: ProxyDeviceProvider,
    input: { name?: string; account?: string },
  ): Promise<ProxyDeviceSignIn> {
    return this.request(`${provider}/setup`, 'POST', input);
  }
  deviceSetupStatus(provider: ProxyDeviceProvider, id: string): Promise<ProxyDeviceSetupStatus> {
    return this.request(`${provider}/setup?id=${encodeURIComponent(id)}`);
  }
  cancelDeviceSetup(provider: ProxyDeviceProvider, id: string): Promise<void> {
    return this.request(`${provider}/setup?id=${encodeURIComponent(id)}`, 'DELETE');
  }
  // Operator launchers create or reconnect a shared route; worker launchers require an existing route.
  setupNative(
    ...args:
      | [launcher: ProxyNativeLauncher, revision: number, route: string]
      | [
          launcher: ProxyNativeLauncher,
          revision: number,
          route: undefined,
          sharedAction: 'create',
          client: ProxyNativeSignInClient,
        ]
      | [
          launcher: ProxyNativeLauncher,
          revision: number,
          route: string,
          sharedAction: 'connect',
          client: ProxyNativeSignInClient,
        ]
  ): Promise<ProxyNativeConnection> {
    const [launcher, revision, route, sharedAction, client] = args;
    return this.request(`${launcher}/setup`, 'POST', {
      revision,
      ...(route ? { route } : {}),
      ...(sharedAction ? { shared_action: sharedAction } : {}),
      ...client,
    });
  }
  clearNative(launcher: ProxyNativeLauncher, revision: number): Promise<void> {
    return this.request(`${launcher}/setup`, 'DELETE', { revision });
  }
  config(
    state: ProxyState,
    routes: ProxyRoute[],
    newProviders: Record<string, ProxyStoredProvider> = {},
    providerConfigYAML?: Record<string, string>,
  ): Promise<void> {
    const providers = Object.fromEntries(
      state.providers.map((provider) => [
        provider.id,
        {
          label: provider.label,
          ...(provider.config ? { client: provider.config } : {}),
          // Admin state exposes the effective family; profiled routes must omit it in storage.
          ...(provider.family !== 'inference' &&
          !routes.some((r) => r.provider === provider.id && r.profile)
            ? { family: provider.family }
            : {}),
        },
      ]),
    );
    return this.request('config', 'PUT', {
      revision: state.revision,
      routes: routes.map((route) => {
        const config: ProxyRoute & Partial<ProxyAdminRoute> = { ...route };
        delete config.serves;
        return config;
      }),
      providers: { ...providers, ...newProviders },
      defaults: state.defaults,
      ...(providerConfigYAML ? { provider_config_yaml: providerConfigYAML } : {}),
    });
  }
  createProvider(revision: number, input: ProxyProviderCreate): Promise<{ revision: number }> {
    return this.request('providers', 'POST', { revision, ...input });
  }
  /** Client approvals, defaults and price cards follow the provider's new name. */
  renameProvider(revision: number, name: string, newName: string): Promise<{ revision: number }> {
    return this.request(`providers/${encodeURIComponent(name)}`, 'PUT', {
      revision,
      name: newName,
    });
  }
  renameProviderLabel(
    revision: number,
    name: string,
    label: string,
  ): Promise<{ revision: number }> {
    return this.request(`providers/${encodeURIComponent(name)}`, 'PUT', { revision, label });
  }
  providerSpendLimit(
    id: string,
    period: ProxySpendLimitPeriod,
    signal?: AbortSignal,
  ): Promise<ProxySpendLimitPreview> {
    const params = new URLSearchParams({ period });
    return this.request<ProxySpendLimitPreview>(
      `providers/${encodeURIComponent(id)}/spend-limit?${params.toString()}`,
      'GET',
      undefined,
      false,
      true,
      signal,
    );
  }
  updateProviderSpendLimit(
    revision: number,
    id: string,
    spend_limit: ProxySpendLimitInput | null,
  ): Promise<{ revision: number }> {
    return this.request(`providers/${encodeURIComponent(id)}/spend-limit`, 'PUT', {
      revision,
      spend_limit,
    });
  }
  testProvider(name: string, options: ProxyProviderTestOptions = {}): Promise<ProxyProviderCheck> {
    return this.request(`providers/${encodeURIComponent(name)}/test`, 'POST', options);
  }
  testProviderDraft(
    revision: number,
    draft: ProxyProviderTestDraft,
    options: ProxyProviderTestOptions = {},
  ): Promise<ProxyProviderCheck> {
    // Route editors start with an admin projection. Never send its display-only fields.
    if ('route' in draft) {
      const route: ProxyRoute & Partial<ProxyAdminRoute> = { ...draft.route };
      delete route.serves;
      draft = { ...draft, route };
    }
    return this.request('provider-test', 'POST', { revision, draft, ...options });
  }
  previewRelay(
    name: string,
    client_id: string,
    method: string,
    path: string,
  ): Promise<ProxyRelayPreview> {
    return this.request(`providers/${encodeURIComponent(name)}/preview`, 'POST', {
      client_id,
      method,
      path,
    });
  }
  deleteProvider(revision: number, name: string): Promise<{ revision: number }> {
    return this.request(`providers/${encodeURIComponent(name)}`, 'DELETE', { revision });
  }
  updateDefaults(revision: number, defaults: ProxyDefaults): Promise<{ revision: number }> {
    return this.request('defaults', 'PUT', { revision, defaults });
  }
  updateStripRequestHeaders(revision: number, rules: string[]): Promise<{ revision: number }> {
    return this.request('strip-request-headers', 'PUT', { revision, strip_request_headers: rules });
  }
  updateProviderConfig(
    revision: number,
    provider: string,
    yaml: string,
  ): Promise<{ revision: number; config?: ProxyProviderClientConfig; config_yaml?: string }> {
    return this.request('provider-config', 'PUT', { revision, provider, yaml });
  }
  parseProviderConfig(yaml: string): Promise<ProxyParsedProviderConfig> {
    return this.request('provider-config/parse', 'POST', { yaml });
  }
  providerConfigSchema(): Promise<ProxyClientConfigSchema> {
    return this.request('provider-config/schema');
  }
  validateProviderConfig(
    input: ProxyValidateProviderConfigInput,
  ): Promise<ProxyValidatedProviderConfig> {
    return this.request('provider-config/validate', 'POST', input);
  }
  debug(): Promise<ProxyDebugState> {
    return this.request('debug');
  }
  setDebug(enabled: boolean): Promise<ProxyDebugState> {
    return this.request('debug', 'POST', {
      enabled,
      ...(enabled ? { acknowledge_sensitive: true } : {}),
    });
  }
  setDebugHiddenHeaders(patterns: string[]): Promise<ProxyDebugState> {
    return this.request('debug', 'POST', { hidden_headers: patterns });
  }
  debugCaptures(): Promise<{ captures: ProxyDebugCapture[] | null; limit?: number }> {
    return this.request('debug/captures?limit=50');
  }
  // A late 401 from a closed preview must not change the current session.
  // The live view still handles authentication errors through UIContext.run.
  debugCapture(id: string): Promise<ProxyDebugCaptureFiles> {
    return this.request(`debug/captures/${encodeURIComponent(id)}`, 'GET', undefined, false, false);
  }
  debugFile(
    id: string,
    file: ProxyDebugFile,
    offset = 0,
    limit = 65536,
    view?: 'decoded',
  ): Promise<ProxyDebugPreview> {
    const query = `offset=${offset}&limit=${limit}${view ? `&view=${view}` : ''}`;
    return this.request(
      `debug/captures/${encodeURIComponent(id)}/${encodeURIComponent(file)}?${query}`,
      'GET',
      undefined,
      false,
      false,
    );
  }
  reload(): Promise<void> {
    return this.request('reload', 'POST');
  }
  saveExchange(revision: number, name: string, exchange: ProxyExchange): Promise<void> {
    return this.request('exchanges', 'PUT', { revision, name, exchange });
  }
  deleteExchange(revision: number, name: string): Promise<void> {
    return this.request('exchanges', 'DELETE', { revision, name });
  }
  testExchange(exchange: ProxyExchange): Promise<{ ok: boolean; error?: string }> {
    return this.request('exchanges/test', 'POST', { exchange });
  }
  secret(
    name: string,
    value: string,
    replace = false,
    format?: ProxySecret['format'],
  ): Promise<void> {
    return this.request('secrets', 'PUT', { name, value, format, ...(replace ? { replace } : {}) });
  }
  deleteSecret(name: string): Promise<void> {
    return this.request('secrets', 'DELETE', { name });
  }
  createAdminKey(name: string): Promise<{ key: ProxyAdminKey; token: string }> {
    return this.request('admin-keys', 'POST', { name });
  }
  revokeAdminKey(
    id: string,
    revokeClients: boolean,
  ): Promise<{ ok: boolean; revoked_clients: number }> {
    return this.request('admin-keys', 'DELETE', { id, revoke_clients: revokeClients });
  }
  createCaller(
    name: string,
    grants: string[],
    revision: number,
  ): Promise<{ token: string; caller: ProxyCaller }> {
    return this.request('callers', 'POST', { name, grants, revision });
  }
  updateCaller(id: string, grants: string[], revision: number): Promise<void> {
    return this.request('callers', 'PUT', { id, grants, revision });
  }
  createProviderCaller(
    name: string,
    providers: string[],
    revision: number,
    client_values?: Record<string, ProxyClientValues>,
  ): Promise<{ token: string; caller: ProxyCaller }> {
    return this.request('callers', 'POST', {
      name,
      providers,
      revision,
      ...(client_values ? { client_values } : {}),
    });
  }
  updateProviderApprovals(
    id: string,
    changes: ProxyProviderApprovalChange[],
    revision: number,
  ): Promise<void> {
    return this.request('callers', 'PUT', { id, provider_changes: changes, revision });
  }
  revokeCaller(id: string): Promise<void> {
    return this.request('callers', 'DELETE', { id });
  }
  purgeCaller(id: string): Promise<void> {
    return this.request('callers', 'DELETE', { id, purge: true });
  }
  purgeAllRevokedCallers(): Promise<void> {
    return this.request('callers', 'DELETE', { purge_revoked: true });
  }
  async accounts(): Promise<ProxyAccount[]> {
    const result = await this.request<{ accounts: ProxyAccount[] | null }>('accounts');
    return result.accounts ?? [];
  }
  saveAccount(input: ProxyAccountInput): Promise<{ account: ProxyAccount }> {
    return this.request('accounts', input.replace ? 'PUT' : 'POST', input);
  }
  signOutAccount(name: string): Promise<{ account: ProxyAccount }> {
    return this.request('accounts', 'DELETE', { name });
  }
  /** Deletes an account no route uses, freeing its name. */
  removeAccount(name: string): Promise<{ removed: string }> {
    return this.request('accounts', 'DELETE', { name, remove: true });
  }
  timeline(
    range: ChartRange = '30d',
    group: ChartGroup = 'total',
    timezone?: string,
    scope?: TimelineScope,
    dates?: TimelineDates,
    signal?: AbortSignal,
  ): Promise<MoneyTimeline> {
    const params = new URLSearchParams({ range, group });
    if (range === 'custom' && dates) {
      params.set('from', dates.from);
      params.set('to', dates.to);
      if (dates.grain) params.set('grain', dates.grain);
    }
    if (timezone) params.set('timezone', timezone);
    setScope(params, scope);
    return this.request(`timeline?${params.toString()}`, 'GET', undefined, false, true, signal);
  }
  timelineInterval(query: IntervalQuery, signal?: AbortSignal): Promise<TimelineInterval> {
    const { scope, ...interval } = query;
    const params = new URLSearchParams(interval);
    setScope(params, scope);
    const path = `timeline/interval?${params.toString()}`;
    return this.request(path, 'GET', undefined, false, true, signal);
  }
  summary(): Promise<MoneySummary> {
    return this.request('summary');
  }
  moneySettings(): Promise<ProxyMoneySettings> {
    return this.request('money');
  }
  money(settings: ProxyMoneySettings): Promise<void> {
    return this.request('money', 'PUT', settings);
  }
  refreshPricing(): Promise<{ fetched_at: string }> {
    return this.request('pricing/refresh', 'POST');
  }
  usage(signal?: AbortSignal): Promise<ProxyUsageSnapshot> {
    return this.request('usage', 'GET', undefined, false, !signal, signal);
  }
  refreshUsage(signal?: AbortSignal): Promise<void> {
    return this.request('usage/refresh', 'POST', undefined, false, !signal, signal);
  }
  setUsageInterval(intervalMinutes: number, signal?: AbortSignal): Promise<void> {
    return this.request(
      'usage/settings',
      'PUT',
      { interval_minutes: intervalMinutes },
      false,
      !signal,
      signal,
    );
  }
  requests(filters: RequestFilters, signal?: AbortSignal): Promise<RequestPage> {
    return this.request(
      `requests?${this.query(filters)}`,
      'GET',
      undefined,
      false,
      !signal,
      signal,
    );
  }
  requestExport(filters: RequestFilters): Promise<string> {
    return this.request(`requests/export?${this.query(filters)}`, 'GET', undefined, true);
  }
  previewYAML(config: ProxyImport): Promise<ProxyImportPreview> {
    return this.request('import', 'POST', { ...config, preview: true });
  }
  importYAML(
    config: ProxyImport,
    token: string,
    confirmation?: 'REPLACE',
  ): Promise<{ revision: number }> {
    return this.request('import', 'POST', { ...config, token, confirmation });
  }
  exportYAML(): Promise<string> {
    return this.request('export', 'GET', undefined, true);
  }
  mcpDraft(id: string, label: string, url: string): Promise<ProxyMCPServer> {
    return this.request('mcp/draft', 'POST', { id, label, url });
  }
  mcpRegister(
    id: string,
    version: number,
    client_id: string,
    client_secret: string,
  ): Promise<void> {
    return this.request('mcp/register', 'POST', { id, version, client_id, client_secret });
  }
  mcpRotate(id: string, version: number, client_secret: string): Promise<void> {
    return this.request('mcp/rotate', 'POST', { id, version, client_secret });
  }
  mcpPause(id: string, version: number, paused: boolean): Promise<void> {
    return this.request('mcp/pause', 'POST', { id, version, paused });
  }
  mcpLabel(id: string, version: number, label: string): Promise<void> {
    return this.request('mcp/label', 'POST', { id, version, label });
  }
  mcpDisconnect(id: string, version: number): Promise<void> {
    return this.request('mcp/disconnect', 'POST', { id, version });
  }
  mcpDelete(id: string, version: number): Promise<void> {
    return this.request('mcp/delete', 'POST', { id, version });
  }
  mcpRefresh(id: string, version: number): Promise<void> {
    return this.request('mcp/refresh', 'POST', { id, version });
  }
  mcpStart(id: string, version: number): Promise<{ authorization_url: string; version: number }> {
    return this.request('mcp/start', 'POST', { id, version });
  }
  mcpPending(signal?: AbortSignal): Promise<ProxyMCPPending> {
    return this.request('mcp/pending', 'GET', undefined, false, !signal, signal);
  }
  mcpCancel(id: string, version: number): Promise<void> {
    return this.request('mcp/cancel', 'POST', { id, version });
  }
  mcpConfirm(id: string, version: number, account: string): Promise<void> {
    return this.request('mcp/confirm', 'POST', { id, version, account });
  }
  mcpApprove(
    id: string,
    version: number,
    target: { caller: string } | { name: string },
  ): Promise<{ token?: string }> {
    return this.request('mcp/approve', 'POST', { id, version, ...target });
  }
  mcpRemove(id: string, version: number, caller: string): Promise<void> {
    return this.request('mcp/remove', 'POST', { id, version, caller });
  }
  async mcpTest(id: string, version: number): Promise<ProxyMCPTestResult> {
    const result = await this.request<ProxyMCPTestResult>('mcp/test', 'POST', { id, version });
    return {
      protocol: result?.protocol ?? '',
      capabilities: result?.capabilities ?? [],
      tools: result?.tools ?? [],
      partial: Boolean(result?.partial),
    };
  }
  private query(filters: RequestFilters): string {
    return new URLSearchParams(
      Object.entries(filters).filter(([, value]) => value !== ''),
    ).toString();
  }
}
