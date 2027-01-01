import type {
  Earnings,
  EarningsSeries,
  HubModelView,
  UsageSeries,
  InferenceMetrics,
  ModelsResponse,
  ConnectionStatus,
  RequestManagement,
  HistoricalMetricsResponse,
  ModelDetailedMetrics,
  DashboardSettings,
  AlertSettings,
  SelfCheckSettings,
  LogSettings,
  RequestLimitSettings,
  DashboardModel,
  SettingsSaveResult, ProxyAccountsReport, RouteMap, LogLevel, LogsResponse, PeerNode, MergedRequestHistory, SupplierList, SupplierViewAbsent } from '../types';

const API_BASE = '/api/v1/computing/inference';
const TOKEN_KEY = 'computing-provider-control-token';

let accessToken = sessionStorage.getItem(TOKEN_KEY) ?? '';

function modelPath(id: string): string {
  return encodeURIComponent(id);
}

export class ApiError extends Error {
  status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
  }
}

function authHeaders(): HeadersInit {
  return accessToken ? { Authorization: `Bearer ${accessToken}` } : {};
}

async function fetchJson<T>(endpoint: string): Promise<T> {
  const response = await fetch(`${API_BASE}${endpoint}`, { headers: authHeaders() });
  if (!response.ok) {
    const body = await response.json().catch(() => null) as { error?: string } | null;
    throw new ApiError(response.status, body?.error ?? `API error: ${response.status} ${response.statusText}`);
  }
  return response.json();
}

// Opens the unlock dialog when a change is refused for want of the operator
// token. Resolves true once this tab holds an accepted token, false if the
// operator cancels. Registered by the app; null until then.
type UnlockHandler = () => Promise<boolean>;
let unlockHandler: UnlockHandler | null = null;

export const UNLOCK_NEEDED = 'This change needs the operator token. Unlock operator controls with dashboard.token and try again.';

async function sendJson<T>(method: 'POST' | 'PUT', endpoint: string, body?: unknown): Promise<T> {
  const response = await fetch(`${API_BASE}${endpoint}`, {
    method,
    headers: { 'Content-Type': 'application/json', ...authHeaders() },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (!response.ok) {
    const responseBody = await response.json().catch(() => null) as { error?: string } | null;
    throw new ApiError(response.status, responseBody?.error ?? `API error: ${response.status} ${response.statusText}`);
  }
  return response.json();
}

// A write the dashboard refuses for a missing or stale token (401) asks for
// the token and, once it is accepted, is sent again. Only the token check
// answers 401, and it answers before the change is made, so the change is
// made once.
async function writeJson<T>(method: 'POST' | 'PUT', endpoint: string, body?: unknown): Promise<T> {
  try {
    return await sendJson<T>(method, endpoint, body);
  } catch (error) {
    if (!(error instanceof ApiError) || error.status !== 401) throw error;
    if (unlockHandler && await unlockHandler()) return sendJson<T>(method, endpoint, body);
    throw new ApiError(401, UNLOCK_NEEDED);
  }
}

function postJson<T>(endpoint: string, body?: unknown): Promise<T> {
  return writeJson<T>('POST', endpoint, body);
}

function putJson<T>(endpoint: string, body: unknown): Promise<T> {
  return writeJson<T>('PUT', endpoint, body);
}

export const api = {
  setAccessToken: (token: string) => {
    accessToken = token.trim();
    if (accessToken) sessionStorage.setItem(TOKEN_KEY, accessToken);
    else sessionStorage.removeItem(TOKEN_KEY);
  },
  hasAccessToken: () => Boolean(accessToken),
  clearAccessToken: () => {
    accessToken = '';
    sessionStorage.removeItem(TOKEN_KEY);
  },
  /** Registers what opens the unlock dialog; returns a function that removes it. */
  onUnlockRequired: (handler: UnlockHandler) => {
    unlockHandler = handler;
    return () => { if (unlockHandler === handler) unlockHandler = null; };
  },

  // Metrics
  getMetrics: () => fetchJson<InferenceMetrics>('/metrics'),
  getStatus: () => fetchJson<ConnectionStatus>('/status'),
  getPeers: () => fetchJson<{ peers: PeerNode[] }>('/peers'),

  // Models
  getModels: () => fetchJson<ModelsResponse>('/models'),
  enableModel: (id: string) => postJson<{ success: boolean }>(`/models/${modelPath(id)}/enable`),
  disableModel: (id: string) => postJson<{ success: boolean }>(`/models/${modelPath(id)}/disable`),
  reloadModels: () => postJson<{ success: boolean }>('/models/reload'),
  forceHealthCheck: (id: string) => postJson<{ success: boolean }>(`/models/${modelPath(id)}/healthcheck`),

  // Request Management
  getRequestManagement: () => fetchJson<RequestManagement>('/request-management'),
  setGlobalRateLimit: (rate: number) => postJson<{ success: boolean }>('/ratelimit/global', { rate }),
  setModelRateLimit: (id: string, rpm: number) => postJson<{ success: boolean }>(`/ratelimit/model/${modelPath(id)}`, { rpm }),
  /** Both limits at once, saved to the model's models.json entry; 0 restores the default. */
  setModelLimits: (id: string, limits: { max_concurrent?: number; rpm?: number }) =>
    postJson<{ status: string }>(`/models/${modelPath(id)}/limits`, limits),
  setGlobalConcurrency: (max: number) => postJson<{ success: boolean }>('/concurrency/global', { max }),
  setModelConcurrency: (id: string, max: number) => postJson<{ success: boolean }>(`/concurrency/model/${modelPath(id)}`, { max }),

  // Request History
  // This node and its peers merged; each filter takes any number of values,
  // and an empty one means all.
  getRequestHistory: (opts: { limit?: number; offset?: number; machines?: string[]; models?: string[]; sources?: string[] } = {}) => {
    const params = new URLSearchParams();
    if (opts.limit) params.set('limit', opts.limit.toString());
    if (opts.offset) params.set('offset', opts.offset.toString());
    opts.machines?.forEach((v) => params.append('machine', v));
    opts.models?.forEach((v) => params.append('model', v));
    opts.sources?.forEach((v) => params.append('source', v));
    const query = params.toString();
    return fetchJson<MergedRequestHistory>(`/requests/merged${query ? `?${query}` : ''}`);
  },

  // Earnings
  getEarnings: () => fetchJson<Earnings>('/earnings'),
  getEarningsHistory: (duration: string, scope: 'node' | 'all' = 'node') =>
    fetchJson<EarningsSeries>(`/earnings/history?duration=${duration}${scope === 'node' ? '&scope=node' : ''}`),

  // Usage by source, including work that bypassed the node
  getUsageHistory: (duration: string, scope: 'node' | 'all' = 'node') =>
    fetchJson<UsageSeries>(`/usage/history?duration=${duration}${scope === 'all' ? '&scope=all' : ''}`),

  // Swan Inference's own view of this provider's models
  getHubModels: () => fetchJson<HubModelView>('/hub/models'),

  // The accounts behind each CLIProxyAPI instance
  getProxyAccounts: () => fetchJson<ProxyAccountsReport>('/proxy-accounts'),
  setModelPlacement: (id: string, localOnly: boolean) =>
    postJson<{ status: string }>(`/models/${modelPath(id)}/placement`, { local_only: localOnly }),
  setProxyAccountDisabled: (endpoint: string, file: string, disabled: boolean) =>
    postJson<{ status: string }>('/proxy-accounts/status', { endpoint, file, disabled }),
  setProxyAccountWeights: (endpoint: string, weights: Record<string, number>) =>
    postJson<{ status: string }>('/proxy-accounts/weights', { endpoint, weights }),
  removeProxyAccount: (endpoint: string, file: string) =>
    postJson<{ status: string; backup: string }>('/proxy-accounts/remove', { endpoint, file }),

  // Everything serving models: this node, its backends, the other nodes and theirs
  getSuppliers: () => fetchJson<SupplierList>('/suppliers'),
  /** One view of one supplier; `{state: 'not_provided'}` when it has no such thing. */
  getSupplierView: <T>(id: string, view: string, query = '') =>
    fetchJson<T | SupplierViewAbsent>(`/suppliers/${encodeURIComponent(id)}/${view}${query ? `?${query}` : ''}`),

  // Traffic as source -> model -> backend links over a window
  getRoutes: (window: string, scope: 'node' | 'all' = 'node') => fetchJson<RouteMap>(`/routes?window=${window}${scope === 'all' ? '&scope=all' : ''}`),

  // Historical Metrics
  getMetricsHistory: (duration?: string, resolution?: string) => {
    const params = new URLSearchParams();
    if (duration) params.set('duration', duration);
    if (resolution) params.set('resolution', resolution);
    const query = params.toString();
    return fetchJson<HistoricalMetricsResponse>(`/metrics/history${query ? `?${query}` : ''}`);
  },

  // Model Detailed Metrics
  getModelMetrics: (id: string) => fetchJson<ModelDetailedMetrics>(`/models/${modelPath(id)}/metrics`),

  // Authenticated operator settings
  getSettings: () => fetchJson<DashboardSettings>('/settings'),
  updateAlerts: (settings: AlertSettings) => putJson<SettingsSaveResult>('/settings/alerts', settings),
  updateSelfCheck: (settings: SelfCheckSettings) => putJson<SettingsSaveResult>('/settings/self-check', settings),
  updateLogging: (settings: LogSettings) => putJson<SettingsSaveResult>('/settings/logging', settings),
  updateLimits: (settings: RequestLimitSettings) => putJson<SettingsSaveResult>('/settings/limits', settings),
  updateModels: (models: DashboardModel[]) => putJson<SettingsSaveResult>('/settings/models', { models }),
};

/**
 * The read-only views of one machine: this node when machine is empty,
 * otherwise that node as a supplier, read through this node. Every
 * per-machine page reads through this, so a page that works for this node
 * works for the others. Nothing here changes a node; another machine is
 * managed on that machine.
 */
export function machineApi(machine?: string | null) {
  // Each read is a supplier view; this node's own is the plain path that view stands for.
  const get = <T>(view: string, path: string, params?: URLSearchParams) => {
    const query = params?.toString();
    const endpoint = machine ? `/suppliers/${encodeURIComponent(`node:${machine}`)}/${view}` : path;
    return fetchJson<T>(`${endpoint}${query ? `?${query}` : ''}`);
  };
  return {
    machine: machine || null,
    getMetrics: () => get<InferenceMetrics>('hardware', '/metrics'),
    getStatus: () => get<ConnectionStatus>('status', '/status'),
    getModels: () => get<ModelsResponse>('models', '/models'),
    getRequestManagement: () => get<RequestManagement>('capacity', '/request-management'),
    getEarnings: () => get<Earnings>('earnings', '/earnings'),
    getHubModels: () => get<HubModelView>('platform', '/hub/models'),
    getProxyAccounts: () => get<ProxyAccountsReport>('accounts', '/proxy-accounts'),
    getUsageHistory: (duration: string) => get<UsageSeries>('usage', '/usage/history', new URLSearchParams({ duration })),
    getModelMetrics: (id: string) => get<ModelDetailedMetrics>('model', `/models/${modelPath(id)}/metrics`, machine ? new URLSearchParams({ model: id }) : undefined),
    getMetricsHistory: (duration?: string, resolution?: string) => {
      const params = new URLSearchParams();
      if (duration) params.set('duration', duration);
      if (resolution) params.set('resolution', resolution);
      return get<HistoricalMetricsResponse>('history', '/metrics/history', params);
    },
    getLogs: (opts: { levels: LogLevel[]; since?: Date; until?: Date; q?: string; limit?: number }) => {
      const params = new URLSearchParams();
      if (opts.levels.length) params.set('levels', opts.levels.join(','));
      if (opts.since) params.set('since', opts.since.toISOString());
      if (opts.until) params.set('until', opts.until.toISOString());
      if (opts.q) params.set('q', opts.q);
      if (opts.limit) params.set('limit', opts.limit.toString());
      return get<LogsResponse>('logs', '/logs', params);
    },
  };
}
