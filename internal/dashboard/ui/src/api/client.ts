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

async function fetchJson<T>(endpoint: string, prefix = ''): Promise<T> {
  const response = await fetch(`${API_BASE}${prefix}${endpoint}`, { headers: authHeaders() });
  if (!response.ok) {
    const body = await response.json().catch(() => null) as { error?: string } | null;
    throw new ApiError(response.status, body?.error ?? `API error: ${response.status} ${response.statusText}`);
  }
  return response.json();
}

async function postJson<T>(endpoint: string, body?: unknown): Promise<T> {
  const response = await fetch(`${API_BASE}${endpoint}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', ...authHeaders() },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (!response.ok) {
    const responseBody = await response.json().catch(() => null) as { error?: string } | null;
    throw new ApiError(response.status, responseBody?.error ?? `API error: ${response.status} ${response.statusText}`);
  }
  return response.json();
}

async function putJson<T>(endpoint: string, body: unknown): Promise<T> {
  const response = await fetch(`${API_BASE}${endpoint}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json', ...authHeaders() },
    body: JSON.stringify(body),
  });
  if (!response.ok) {
    const responseBody = await response.json().catch(() => null) as { error?: string } | null;
    throw new ApiError(response.status, responseBody?.error ?? `API error: ${response.status} ${response.statusText}`);
  }
  return response.json();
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
  removeProxyAccount: (endpoint: string, file: string) =>
    postJson<{ status: string; backup: string }>('/proxy-accounts/remove', { endpoint, file }),

  // Everything serving models: this node, its backends, the other nodes and theirs
  getSuppliers: () => fetchJson<SupplierList>('/suppliers'),
  /** One view of one supplier; `{state: 'not_provided'}` when it has no such thing. */
  getSupplierView: <T>(id: string, view: string, query = '') =>
    fetchJson<T | SupplierViewAbsent>(`/suppliers/${encodeURIComponent(id)}/${view}${query ? `?${query}` : ''}`),

  // Traffic as source -> model -> backend links over a window
  getRoutes: (window: string, scope: 'node' | 'all' = 'node') => fetchJson<RouteMap>(`/routes?window=${window}${scope === 'all' ? '&scope=all' : ''}`),

  // The node's own log. Needs the control token.
  getLogs: (opts: { levels: LogLevel[]; since?: Date; until?: Date; q?: string; limit?: number }) => {
    const params = new URLSearchParams();
    if (opts.levels.length) params.set('levels', opts.levels.join(','));
    if (opts.since) params.set('since', opts.since.toISOString());
    if (opts.until) params.set('until', opts.until.toISOString());
    if (opts.q) params.set('q', opts.q);
    if (opts.limit) params.set('limit', opts.limit.toString());
    return fetchJson<LogsResponse>(`/logs?${params.toString()}`);
  },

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
 * otherwise a peer read through this node. Every per-machine page reads
 * through this, so a page that works for this node works for the others.
 * Nothing here changes a node; another machine is managed on that machine.
 */
export function machineApi(machine?: string | null) {
  const prefix = machine ? `/peers/${encodeURIComponent(machine)}/read` : '';
  const get = <T>(endpoint: string) => fetchJson<T>(endpoint, prefix);
  return {
    machine: machine || null,
    getMetrics: () => get<InferenceMetrics>('/metrics'),
    getStatus: () => get<ConnectionStatus>('/status'),
    getModels: () => get<ModelsResponse>('/models'),
    getRequestManagement: () => get<RequestManagement>('/request-management'),
    getEarnings: () => get<Earnings>('/earnings'),
    getHubModels: () => get<HubModelView>('/hub/models'),
    getProxyAccounts: () => get<ProxyAccountsReport>('/proxy-accounts'),
    getUsageHistory: (duration: string) => get<UsageSeries>(`/usage/history?duration=${duration}`),
    getModelMetrics: (id: string) => get<ModelDetailedMetrics>(`/models/${modelPath(id)}/metrics`),
    getMetricsHistory: (duration?: string, resolution?: string) => {
      const params = new URLSearchParams();
      if (duration) params.set('duration', duration);
      if (resolution) params.set('resolution', resolution);
      const query = params.toString();
      return get<HistoricalMetricsResponse>(`/metrics/history${query ? `?${query}` : ''}`);
    },
    getLogs: (opts: { levels: LogLevel[]; since?: Date; until?: Date; q?: string; limit?: number }) => {
      const params = new URLSearchParams();
      if (opts.levels.length) params.set('levels', opts.levels.join(','));
      if (opts.since) params.set('since', opts.since.toISOString());
      if (opts.until) params.set('until', opts.until.toISOString());
      if (opts.q) params.set('q', opts.q);
      if (opts.limit) params.set('limit', opts.limit.toString());
      return get<LogsResponse>(`/logs?${params.toString()}`);
    },
  };
}
