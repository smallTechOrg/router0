// Typed wrappers for every Phase 1 endpoint in spec/api.md.
// All /api, /admin and /auth calls go through Next.js rewrites to the Go service.

export class ApiError extends Error {
  status: number;
  code?: string;
  type?: string;
  param?: string | null;
  router0?: unknown;
  constructor(status: number, message: string, extra: Partial<ApiError> = {}) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    Object.assign(this, extra);
  }
}

/** Human-readable text for any thrown value. */
export function errorMessage(e: unknown): string {
  if (e instanceof ApiError) return e.code ? `${e.message} (${e.code})` : e.message;
  if (e instanceof Error) return e.message;
  return 'Unexpected error';
}

interface ReqOpts {
  method?: string;
  body?: unknown;
  token?: string;
  query?: Record<string, string | number | undefined | null>;
}

async function request<T>(path: string, opts: ReqOpts = {}): Promise<T> {
  let url = path;
  if (opts.query) {
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(opts.query)) {
      if (v !== undefined && v !== null && v !== '') qs.set(k, String(v));
    }
    const s = qs.toString();
    if (s) url += (url.includes('?') ? '&' : '?') + s;
  }
  const headers: Record<string, string> = {};
  if (opts.body !== undefined) headers['Content-Type'] = 'application/json';
  if (opts.token) headers['Authorization'] = `Bearer ${opts.token}`;
  let res: Response;
  try {
    res = await fetch(url, {
      method: opts.method || 'GET',
      headers,
      body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
      cache: 'no-store',
    });
  } catch {
    throw new ApiError(0, 'Cannot reach the router0 gateway. Is it running?');
  }
  if (res.status === 204) return undefined as T;
  const text = await res.text();
  let data: any = undefined;
  if (text) {
    try { data = JSON.parse(text); } catch { /* non-JSON body */ }
  }
  if (!res.ok) {
    // Both shapes carry error.message; /v1 additionally has param + router0 trail.
    const e = data?.error;
    throw new ApiError(res.status, e?.message || res.statusText || `HTTP ${res.status}`, {
      code: e?.code,
      type: e?.type,
      param: e?.param,
      router0: e?.router0,
    });
  }
  return data as T;
}

// ---------- Types ----------

export type OrgRole = 'owner' | 'admin' | 'member';

export interface Me {
  id: string;
  email: string;
  role: string;
  status: string;
  org: { id: string; name: string; role: OrgRole };
}

export interface ServiceToken {
  id: string;
  name: string;
  prefix: string;
  created_at: string;
  created_by: string | null;
  last_used_at: string | null;
  revoked_at: string | null;
  legacy: boolean;
  /** Monthly USD budget; null = none. Over budget, /v1 returns 402 token_budget_exceeded. */
  monthly_budget_usd?: number | null;
  /** Estimated spend this UTC month. */
  month_spend_usd?: number;
  /** Models/aliases the token may call (canonical, lowercased); null = all. */
  allowed_models?: string[] | null;
}

export interface CreatedToken {
  id: string;
  name: string;
  token: string;
  prefix: string;
  created_at: string;
}

export interface ProviderInfo { id: string; label: string }

export interface KeyState {
  blocked: boolean;
  reason?: 'rate_limited' | 'insufficient_credits' | 'out_of_credits' | 'budget' | string;
  retry_after_s?: number;
  models?: string[];
}

export interface ProviderKey {
  id: string;
  provider: string;
  label: string;
  key_hint: string;
  position: number;
  status: 'active' | 'error' | 'disabled' | string;
  last_tested_at: string | null;
  last_test_result: string | null;
  state?: KeyState | null;
  created_at: string;
  /** Monthly USD budget; null = no budget. */
  monthly_budget_usd?: number | null;
  /** Estimated spend this UTC month (USD); null if unavailable. */
  month_spend_usd?: number | null;
  balance?: KeyBalance | null;
}

export interface KeyBalance {
  /** Whether router0 can poll this provider's balance (OpenRouter only). */
  supported: boolean;
  status: 'ok' | 'exhausted' | 'error' | 'unsupported' | 'pending' | string;
  remaining_usd: number | null;
  limit_usd: number | null;
  usage_usd: number | null;
  polled_at: string | null;
}

export interface TestKeyResult {
  status: 'ok' | 'error';
  latency_ms?: number;
  model_count?: number;
  class?: string;
  message?: string;
}

export interface PriorityProvider {
  provider: string;
  position: number;
  keys: { id: string; label: string; position: number }[];
}
export interface PriorityResponse { providers: PriorityProvider[] }
export interface PriorityUpdate {
  providers: string[];
  key_order?: Record<string, string[]>;
}

export interface CatalogProviderEntry {
  provider: string;
  provider_model_id: string;
  source: string;
  available: boolean;
  last_seen_at: string;
}
export interface CatalogModel { canonical: string; kind: string; providers: CatalogProviderEntry[] }
export interface CatalogRefresh {
  provider: string;
  last_refreshed_at: string | null;
  last_status: string;
  model_count: number;
}
export interface CatalogResponse {
  models: CatalogModel[];
  refreshes: CatalogRefresh[];
  aliases: Alias[];
}

export interface TrailStep {
  order: number;
  provider: string;
  key_label: string;
  outcome: 'success' | 'error' | 'skipped' | string;
  class?: string;
  http_status?: number;
  latency_ms?: number;
  retry_after_s?: number;
  /** Provider's structured error code/type (failed attempts). */
  error_code?: string;
  /** Provider's error message (failed attempts; secrets redacted, max 500 chars). */
  error_message?: string;
  /** Alias step the attempt came from (alias requests only). */
  alias_step?: number;
}

export interface RequestLog {
  request_id: string;
  created_at: string;
  token_name: string | null;
  canonical_model: string | null;
  provider: string | null;
  provider_model_id: string | null;
  key_label: string | null;
  status: 'success' | 'error' | string;
  http_status: number | null;
  error_code: string | null;
  stream: boolean;
  latency_ms: number | null;
  input_tokens: number | null;
  output_tokens: number | null;
  estimated_cost_usd: number | null;
  /** Where the cost came from; 'unknown' = no price (shown as "unpriced"), null = nothing to price. */
  cost_source?: 'provider' | 'catalog' | 'table' | 'unknown' | null;
  /** Streamed requests: ms to the first token. */
  ttft_ms?: number | null;
  attempt_count: number;
  /** Endpoint used: chat (/v1/chat/completions), embedding (/v1/embeddings) or search (/v1/search). */
  kind?: RequestKind;
  /** Requested alias (null for a plain model) and the step that served it. */
  alias?: string | null;
  alias_step?: number | null;
  trail: TrailStep[] | null;
}

/** Kind of a logged request. Not a catalog kind: search is not a model. */
export type RequestKind = 'chat' | 'embedding' | 'search';
export const REQUEST_KIND_LABELS: Record<RequestKind, string> = { chat: 'Chat', embedding: 'Embeddings', search: 'Web search' };

export interface RequestsQuery {
  limit?: number;
  before?: string;
  status?: 'success' | 'error' | '';
  model?: string;
  alias?: string;
  kind?: RequestKind | '';
  token_id?: string;
}
export interface RequestsResponse { requests: RequestLog[]; next_before?: string | null }

/** api.md only says "grouped by org (provider, canonical model, key label)". Shape is parsed defensively. */
export type CostsResponse = Record<string, unknown>;

export interface AdminUser {
  id: string;
  email: string;
  role: string;
  status: string;
  created_at: string;
  org?: { id: string; name: string; role: string } | null;
}
export interface AdminOrg {
  id: string;
  name: string;
  member_count?: number;
  token_count?: number;
  key_count?: number;
  members?: number;
  tokens?: number;
  keys?: number;
  created_at?: string;
}

// ---------- Auth ----------

export const getMe = (token: string) => request<Me>('/api/me', { token });

// ---------- Service tokens ----------

export const listTokens = (token: string) =>
  request<{ tokens: ServiceToken[] }>('/api/tokens', { token });
export const createToken = (token: string, name: string) =>
  request<CreatedToken>('/api/tokens', { method: 'POST', token, body: { name } });
export const updateToken = (token: string, id: string, body: { monthly_budget_usd?: number | null; allowed_models?: string[] | null }) =>
  request<ServiceToken>(`/api/tokens/${encodeURIComponent(id)}`, { method: 'PATCH', token, body });
export const revokeToken = (token: string, id: string) =>
  request<void>(`/api/tokens/${encodeURIComponent(id)}`, { method: 'DELETE', token });

// ---------- Provider keys ----------

export const listProviders = (token: string) =>
  request<{ providers: ProviderInfo[] }>('/api/providers', { token });
export const listKeys = (token: string) => request<{ keys: ProviderKey[] }>('/api/keys', { token });
export const addKey = (token: string, body: { provider: string; key: string; label: string; model_id?: string }) =>
  request<ProviderKey>('/api/keys', { method: 'POST', token, body });
export const deleteKey = (token: string, id: string) =>
  request<void>(`/api/keys/${encodeURIComponent(id)}`, { method: 'DELETE', token });
export const testKey = (token: string, id: string) =>
  request<TestKeyResult>(`/api/keys/${encodeURIComponent(id)}/test`, { method: 'POST', token });
export const updateKey = (token: string, id: string, body: { label?: string; monthly_budget_usd?: number | null }) =>
  request<ProviderKey>(`/api/keys/${encodeURIComponent(id)}`, { method: 'PATCH', token, body });
export const resetKeyState = (token: string, id: string) =>
  request<void>(`/api/keys/${encodeURIComponent(id)}/reset-state`, { method: 'POST', token });
export const pollBalances = (token: string) =>
  request<{ polled: number }>('/api/keys/poll-balances', { method: 'POST', token });

// ---------- Routing priority ----------

export const getPriority = (token: string) =>
  request<PriorityResponse>('/api/routing/priority', { token });
export const putPriority = (token: string, body: PriorityUpdate) =>
  request<PriorityResponse>('/api/routing/priority', { method: 'PUT', token, body });

// ---------- Catalog and aliases ----------

export type CatalogKind = 'chat' | 'image' | 'audio' | 'embedding' | 'other';

export type AliasCapability = 'chat' | 'vision' | 'tools' | 'json' | 'embedding';
export type AliasStrategy = 'ordered' | 'round_robin' | 'weighted' | string;
export interface AliasStep {
  /** null = any provider, in the org's provider order. */
  provider: string | null;
  /** Canonical model id. */
  model: string;
  /** Used by the weighted strategy; 0 = fallback only. */
  weight: number;
}
export interface Alias {
  alias: string;
  description: string;
  capabilities: AliasCapability[];
  strategy: AliasStrategy;
  steps: AliasStep[];
  /** First step's model (compatibility). */
  canonical_model: string;
  created_at: string;
  updated_at: string;
  /** Returned by create/update: capability support that is unknown, providers skipped for a capability. */
  warnings?: string[];
}
export interface AliasInput {
  alias?: string;
  description: string;
  capabilities: AliasCapability[];
  strategy: AliasStrategy;
  steps: AliasStep[];
}
/** true / false / null (unknown) per capability. */
export type CapabilityFlags = Partial<Record<'vision' | 'tools' | 'json', boolean | null>>;
export interface ProviderModelOption {
  /** chat models serve chat aliases, embedding models embedding aliases. */
  kind: 'chat' | 'embedding';
  model: string;
  provider_model_id: string;
  available: boolean;
  capabilities: CapabilityFlags;
}
export interface ProviderModelsResponse {
  providers: { provider: string; models: ProviderModelOption[] }[];
  strategies: string[];
  capabilities: AliasCapability[];
}

export const getCatalog = (token: string, opts: { q?: string; kind?: CatalogKind | '' } = {}) =>
  request<CatalogResponse>('/api/catalog', { token, query: { q: opts.q, kind: opts.kind } });
export const refreshCatalog = (token: string, provider?: string) =>
  request<{ refreshes: CatalogRefresh[] }>('/api/catalog/refresh', {
    method: 'POST',
    token,
    body: provider ? { provider } : {},
  });

export const listAliases = (token: string) => request<{ aliases: Alias[] }>('/api/aliases', { token });
export const getAlias = (token: string, alias: string) =>
  request<Alias>(`/api/aliases/${encodeURIComponent(alias)}`, { token });
export const createAlias = (token: string, body: AliasInput & { alias: string }) =>
  request<Alias>('/api/aliases', { method: 'POST', token, body });
export const updateAlias = (token: string, alias: string, body: AliasInput) =>
  request<Alias>(`/api/aliases/${encodeURIComponent(alias)}`, { method: 'PUT', token, body });
export const getProviderModels = (token: string) =>
  request<ProviderModelsResponse>('/api/catalog/providers', { token });
export const deleteAlias = (token: string, alias: string) =>
  request<void>(`/api/aliases/${encodeURIComponent(alias)}`, { method: 'DELETE', token });

/** Display label for a provider id; unknown ids fall back to the id itself. */
const PROVIDER_LABELS: Record<string, string> = {
  groq: 'Groq', openrouter: 'OpenRouter', google: 'Gemini', nvidia: 'NVIDIA', together: 'Together',
  baseten: 'Baseten', anthropic: 'Anthropic', meshapi: 'Mesh API (AI Fiesta)', tavily: 'Tavily (web search)',
};
export const providerLabelFor = (id: string) => PROVIDER_LABELS[id] || id;

/** OpenAI-compatible model list for a service token (r0-sk-...). Not used by the dashboard session. */
export const listV1Models = (serviceToken: string) =>
  request<{ object: 'list'; data: { id: string; router0?: { kind?: string; providers?: { provider: string; provider_model_id: string }[] } }[] }>(
    '/v1/models',
    { token: serviceToken },
  );

// ---------- Request log and costs ----------

export const listRequests = (token: string, q: RequestsQuery = {}) =>
  request<RequestsResponse>('/api/requests', { token, query: { ...q } });
export const getRequest = (token: string, requestId: string) =>
  request<RequestLog>(`/api/requests/${encodeURIComponent(requestId)}`, { token });
export const getCosts = (token: string) => request<CostsResponse>('/api/costs', { token });

// ---------- Analytics ----------

export interface Percentiles { p50: number | null; p95: number | null }
export interface AnalyticsStats {
  key?: string;
  requests: number;
  errors: number;
  error_rate: number;
  input_tokens: number;
  output_tokens: number;
  estimated_cost_usd: number;
  unpriced_requests: number;
  failover_requests: number;
  recovered_by_failover: number;
  latency_ms: Percentiles;
  ttft_ms: Percentiles;
  streamed_requests: number;
}
export interface AnalyticsPoint {
  start: string;
  key?: string;
  requests: number;
  errors: number;
  input_tokens: number;
  output_tokens: number;
  estimated_cost_usd: number;
  unpriced_requests: number;
  failover_requests: number;
}
export interface AnalyticsMonth {
  month: string;
  spend_usd: number;
  projected_usd: number;
  days_elapsed: number;
  days_in_month: number;
  unpriced_requests: number;
  method: string;
}
export interface AnalyticsFailure {
  provider: string;
  model: string;
  outcome: string;
  error_type: string;
  http_status: number | null;
  provider_error_code: string | null;
  /** Provider's message on the group's latest attempt that recorded one. */
  error_message: string | null;
  count: number;
  requests: number;
  recovered: number;
  last_at: string;
}
/** Why requests failed: error code, model and the provider error behind it. */
export interface AnalyticsErrorCause {
  /** "c1", "c2", ... by count; "other" merges the rest. */
  key: string;
  error_code: string;
  http_status?: number;
  model: string;
  /** Service token name that sent the failed requests ("(no token)" / "(several)" for "other"). */
  agent?: string;
  provider: string | null;
  provider_error_code: string | null;
  error_message: string | null;
  count: number;
  /** Fraction of failed requests. */
  share: number;
  /** Fraction of all requests: the error-rate points this cause adds. */
  rate_contribution: number;
  last_at: string;
}
export interface AnalyticsErrorCausePoint { start: string; key: string; errors: number }
export interface AnalyticsFinalError { error_code: string; http_status?: number; count: number }
export type AnalyticsGroup = 'token' | 'model' | 'provider' | 'alias' | 'kind';
export interface AnalyticsQuery {
  range?: '24h' | '7d' | '30d' | '';
  from?: string;
  to?: string;
  token_id?: string;
  model?: string;
  provider?: string;
  alias?: string;
  /** Only requests of this kind. */
  kind?: RequestKind | '';
  group_by?: AnalyticsGroup;
}
export interface AnalyticsOverview {
  range: string;
  from: string;
  to: string;
  bucket: 'hour' | 'day';
  group_by: AnalyticsGroup;
  totals: AnalyticsStats;
  month: AnalyticsMonth;
  series: AnalyticsPoint[];
  series_by_group: AnalyticsPoint[];
  breakdown: Record<AnalyticsGroup, AnalyticsStats[]>;
  latency: AnalyticsStats[];
  failures: AnalyticsFailure[];
  final_errors: AnalyticsFinalError[];
  error_causes?: AnalyticsErrorCause[];
  error_series_by_cause?: AnalyticsErrorCausePoint[];
  recent_failovers: RequestLog[];
  options: { tokens: { id: string; name: string; revoked: boolean }[]; models: string[]; providers: string[]; aliases: string[] };
}
export interface AgentAnalytics {
  range: string;
  from: string;
  to: string;
  bucket: 'hour' | 'day';
  token: { id: string; name: string; revoked: boolean; monthly_budget_usd: number | null; month_spend_usd: number };
  totals: AnalyticsStats;
  month: AnalyticsMonth;
  series: AnalyticsPoint[];
  series_by_model: AnalyticsPoint[];
  models: AnalyticsStats[];
  final_errors: AnalyticsFinalError[];
  failures: AnalyticsFailure[];
  slowest: RequestLog[];
  recent_failed: RequestLog[];
}

export const getAnalytics = (token: string, q: AnalyticsQuery) =>
  request<AnalyticsOverview>('/api/analytics', { token, query: { ...q } });
export const getAgentAnalytics = (token: string, tokenId: string, q: AnalyticsQuery) =>
  request<AgentAnalytics>(`/api/analytics/agents/${encodeURIComponent(tokenId)}`, { token, query: { ...q } });

// ---------- Admin (platform) ----------

export const listAdminUsers = (token: string) => request<{ users: AdminUser[] }>('/admin/users', { token });
export const listAdminOrgs = (token: string) => request<{ orgs: AdminOrg[] }>('/admin/orgs', { token });
