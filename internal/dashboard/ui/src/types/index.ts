// API Response Types based on actual API responses

export interface InferenceMetrics {
  connection_state: string;
  last_connected_at: string;
  last_disconnected_at: string;
  reconnect_count: number;
  total_requests: number;
  successful_requests: number;
  failed_requests: number;
  streaming_requests: number;
  avg_latency_ms: number;
  p50_latency_ms: number;
  p95_latency_ms: number;
  p99_latency_ms: number;
  total_tokens_in: number;
  total_tokens_out: number;
  tokens_per_second: number;
  active_requests: number;
  requests_per_minute: number;
  model_metrics: Record<string, ModelMetrics>;
  gpu_metrics: GPUInfo[];
  cpu_usage_percent: number;
  memory_usage_percent: number;
  memory_used_gb: number;
  memory_total_gb: number;
}

export interface ModelMetrics {
  requests: number;
  successes: number;
  failures: number;
  avg_latency_ms: number;
  tokens_processed: number;
}

export interface GPUInfo {
  index: number;
  name: string;
  utilization_percent: number;
  memory_used_mb: number;
  memory_total_mb: number;
  memory_usage_percent: number;
  temperature_c: number;
  power_draw_w: number;
  power_limit_w: number;
  compute_processes: number;
  /** The GPU shares system RAM (GB10, Jetson): memory figures are the system's. */
  unified_memory?: boolean;
}

export interface ModelStatus {
  id: string;
  container: string;
  endpoint: string;
  gpu_memory: number;
  category: string;
  state: number;
  state_string: string;
  health: number;
  health_string: string;
  loaded_at: string;
  updated_at: string;
  enabled: boolean;
  /** Where the local gateway sends this model, when it is not `endpoint`. */
  local_endpoint?: string;
  /** That backend's last reachability check: healthy, unreachable or unknown. */
  local_health?: string;
  local_error?: string;
  /** Served to the local gateway only; never offered to the hub. */
  local_only?: boolean;
  /** Own in-flight limit from models.json; absent means the global default. */
  max_concurrent?: number;
  /** Own requests-per-minute limit from models.json; absent means no own limit. */
  rpm?: number;
}

export interface EmailSettings {
  host: string;
  port: number;
  username: string;
  password?: string;
  password_set: boolean;
  clear_password?: boolean;
  from: string;
  to: string[];
}

export interface AlertSettings {
  webhook_url: string;
  cooldown_minutes: number;
  disconnect_after_min: number;
  error_rate_threshold: number;
  error_rate_min_requests: number;
  email: EmailSettings;
}

export interface SelfCheckSettings {
  enable: boolean;
  interval_minutes: number;
  auto_disable: boolean;
  auto_recover: boolean;
  failures_before_disable: number;
}

export interface LogSettings {
  dir: string;
  level: string;
  max_size_mb: number;
  max_backups: number;
  max_age_days: number;
  compress: boolean;
  stdout: boolean;
}

export interface RequestLimitSettings {
  requests_per_second: number;
  max_concurrent: number;
}

export interface DashboardModel {
  id: string;
  container?: string;
  endpoint: string;
  gpu_memory: number;
  category: string;
  local_model?: string;
  format?: string;
  quantization?: string;
  api_key?: string;
  api_key_set: boolean;
  clear_api_key?: boolean;
  context_length?: number;
}

export interface DashboardSettings {
  alerts: AlertSettings;
  self_check: SelfCheckSettings;
  log: LogSettings;
  limits: RequestLimitSettings;
  models: DashboardModel[];
}

export interface SettingsSaveResult {
  status: string;
  restart_required: boolean;
}

export interface ModelsResponse {
  /** Rolling per-model health samples, oldest first. Resets when the node restarts. */
  health_log?: Record<string, string[]>;
  models: ModelStatus[];
  prices: Record<string, ModelPrice>;
  /** The concurrency each model is declared to the hub with. */
  capacity?: Record<string, number>;
  summary: {
    total: number;
    ready: number;
    unhealthy: number;
    disabled: number;
  };
}

export interface ModelPrice {
  input_price: number;
  output_price: number;
  provider_input_price: number;
  provider_output_price: number;
  tier?: string;
  unit: string;
}

export interface RateLimiterMetrics {
  total_allowed: number;
  total_throttled: number;
  current_rate: number;
  current_tokens: number;
  burst_size: number;
  adaptive_enabled: boolean;
}

export interface ConcurrencyMetrics {
  global_active: number;
  global_max: number;
  total_acquired: number;
  total_released: number;
  total_rejected: number;
  total_timeouts: number;
  per_model_active: Record<string, number>;
  per_model_max: Record<string, number>;
  avg_hold_time_ms: number;
}

export interface RetryMetrics {
  total_attempts: number;
  total_retries: number;
  total_successes: number;
  total_failures: number;
  total_non_retryable: number;
  avg_retries_per_request: number;
  retry_success_rate: number;
}

export interface ConnectionStatus {
  connected: boolean;
  active_models: string[];
  /** Models this node registers with Swan Inference. */
  registered_models?: string[];
  /** The hub's own list of this node's models, from the register ack. */
  hub_registered_models?: string[] | null;
  /** This node's configured name. */
  node_name?: string;
  /** Names of this provider's other nodes whose usage can be combined here. */
  peers?: string[];
  /** Semantic version of the running provider, e.g. "0.5.0". */
  version?: string;
  /** Full build string, e.g. "0.5.0+mainnet+git.5f7e316". */
  build?: string;
  /** Per model: how often it left the hub registration since the daemon started, and why it last did. */
  registration_drops?: Record<string, RegistrationDrops>;
  /** Models this node pulled off the hub itself (request failures or the audit), with the reason. */
  auto_disabled_models?: Record<string, string>;
}

export interface RegistrationDrops {
  count: number;
  last_at: string;
  last_reason: string;
}

export interface RequestManagement {
  rate_limiter: RateLimiterMetrics;
  concurrency_limiter: ConcurrencyMetrics;
  retry_policy: RetryMetrics;
}

export interface ModelEarnings {
  model: string;
  tokens_in: number;
  tokens_out: number;
  input_usd: number;
  output_usd: number;
  total_usd: number;
  /** False when no rate was available — the row is shown as unpriced, not $0. */
  priced: boolean;
}

export interface PlatformEarnings {
  total_usd: number;
  total_tokens: number;
  total_inferences: number;
  failed_inferences: number;
  uptime_7d_percent: number;
  /** Why the platform figure is missing, when it is. */
  unavailable?: string;
}

export interface Earnings {
  /** Lifetime and authoritative — what the operator is actually paid. */
  platform: PlatformEarnings;
  models: ModelEarnings[];
  /** This process only; the node's counters reset on restart. */
  session_usd: number;
  currency: string;
  unpriced_models: number;
}

export interface ModelEarningsPoint {
  tokens_in: number;
  tokens_out: number;
  usd: number;
}

export interface EarningsPoint {
  timestamp: string;
  tokens_in: number;
  tokens_out: number;
  usd: number;
  /**
   * Per-model split of this interval. Absent for intervals recorded before the
   * provider stored one — those are unattributed, not empty, and must not be
   * split using today's model mix.
   */
  models?: Record<string, ModelEarningsPoint>;
  /** The part of `usd` that could not be assigned to any model. */
  unattributed?: number;
  /**
   * True when this bucket's total came from differencing the platform's own
   * lifetime figure, rather than from local token counts at published rates.
   */
  authoritative?: boolean;
  /** Platform points only: the part billed per request, already settled. */
  pay_as_you_go_usd?: number;
  /**
   * Platform points only: subscription work, accrued at the full rate and
   * pro-rated when its billing period closes — an upper bound until then.
   */
  subscription_usd?: number;
  requests?: number;
}

export interface SubscriptionProRate {
  ratio: number;
  settled: boolean;
  /** False while an open period's ratio means nothing yet. */
  determined: boolean;
}

export interface EarningsSeries {
  points: EarningsPoint[];
  total_usd: number;
  currency: string;
  duration: string;
  /** Counter resets inside the window; the total is a floor, not exact. */
  restarts: number;
  /** How far back the stored history actually reaches. */
  covers?: string;
  /** Seconds each point spans, so labels match what was aggregated. */
  bucket_seconds?: number;
  /** How many points came from the platform's ledger rather than local pricing. */
  authoritative_points?: number;
  /** "platform" when read from Swan Inference's earnings history, "local" otherwise. */
  source?: 'platform' | 'local';
  /** Why the platform's history could not be used, when source is local. */
  platform_error?: string;
  /** True when the split by model is the platform's own. */
  model_split_authoritative?: boolean;
  pay_as_you_go_usd?: number;
  subscription_usd?: number;
  /** Keyed by billing period, e.g. "2026-09". */
  subscription_pro_rate?: Record<string, SubscriptionProRate>;
}

/** Swan Inference's own record of one model this provider offers or offered. */
export interface HubModel {
  model_id: string;
  model_name: string;
  context_length: number;
  /** How the platform arrived at context_length: reported, capped, assumed, … */
  context_source: string;
  input_price: number;
  output_price: number;
  capacity: number;
  available: number;
  total_requests: number;
  total_tokens: number;
  throughput_tok_per_s: number;
  offering_source?: string;
  plan_covered?: boolean;
  recent_success_count: number;
  recent_failure_count: number;
  /** Dispatches that failed before producing a billable answer. */
  dispatch_failures?: number;
  success_count: number;
  failure_count: number;
  last_request_at?: string;
  /** Whether the node is advertising the model now; false rows are history. */
  offered: boolean;
  registered_locally: boolean;
}

export interface HubModelView {
  models: HubModel[];
  /** Registered by this node but not offered on the platform; work served for them may not be credited. */
  not_listed: string[];
  error?: string;
}

export interface RequestLog {
  /** Which machine served it; set on the merged history only. */
  machine?: string;
  request_id: string;
  model: string;
  start_time: string;
  end_time: string;
  latency_ms: number;
  tokens_in: number;
  tokens_out: number;
  streaming: boolean;
  success: boolean;
  error_reason?: string;
  /**
   * Where the request entered this node: "hub" for work routed over the
   * WebSocket, "health" for the engine probe, "selfcheck" for the audit probe.
   * Absent on records written before the field existed.
   */
  source?: RequestSource;
  /** Local-gateway requests only: the calling process and its User-Agent. */
  client?: string;
  /** Route information is absent on history recorded before this feature. */
  route_recorded?: boolean;
  /** Backend origin only; credentials, paths and query strings are never stored. */
  backend_endpoint?: string;
  backend_model?: string;
  backend_attempts?: number;
}

export type RequestSource = 'hub' | 'health' | 'selfcheck' | 'local';

export interface RequestHistoryResponse {
  requests: RequestLog[];
  /** Records matching the filters, not the number on this page. */
  total: number;
  limit: number;
  offset: number;
}

/** Request history across this node and its peers, merged newest first. */
export interface MergedRequestHistory extends RequestHistoryResponse {
  /** Every machine that can be chosen: this node first, then each peer. */
  machines: string[];
  /** How many of the newest matching rows can be paged through; 0 = no limit. */
  max_depth: number;
  /** Machines that could not be read, with why. */
  errors?: Record<string, string>;
}

export interface HistoricalDataPoint {
  timestamp: string;
  total_requests: number;
  success_rate: number;
  avg_latency_ms: number;
  p99_latency_ms: number;
  tokens_per_second: number;
  requests_per_minute: number;
}

export interface HistoricalMetricsResponse {
  data: HistoricalDataPoint[];
  duration: string;
  resolution: string;
}

export interface ModelDetailedMetrics {
  model?: ModelStatus;
  health?: {
    health: number;
    health_string: string;
    last_check: string;
    consecutive_fails: number;
    last_error?: string;
  };
  metrics?: {
    model_name: string;
    total_requests: number;
    successful_requests: number;
    failed_requests: number;
    avg_latency_ms: number;
    total_tokens_in: number;
    total_tokens_out: number;
    tokens_per_second: number;
    active_requests: number;
  };
  price?: ModelPrice;
  recent_requests?: RequestLog[];
}

export interface UsageTotals {
  requests: number;
  tokens_in: number;
  tokens_out: number;
}

/** Keys are request sources plus "direct": work a model server did that never passed through the node. */
export type UsageSource = RequestSource | 'direct';

export interface UsagePoint {
  timestamp: string;
  sources: Partial<Record<UsageSource, UsageTotals>>;
  models: Record<string, Partial<Record<UsageSource, UsageTotals>>>;
}

export interface BackendEndpointStatus {
  endpoint: string;
  models: string[];
  measured: boolean;
  /** Why the endpoint's counters cannot be read, phrased as what to change. */
  reason?: string;
  last_read?: string;
}

export interface UsageSeries {
  points: UsagePoint[];
  duration: string;
  bucket_seconds: number;
  totals: Partial<Record<UsageSource, UsageTotals>>;
  /** Endpoints direct usage is measured on, and since when. */
  direct_coverage: { endpoint: string; models: string[]; since: string }[];
  endpoints: BackendEndpointStatus[];
  /** Where to point local clients; empty when the gateway is off. */
  local_gateway: string;
  /** Set when the series combines several nodes (scope=all). */
  machines?: MachineUsage[];
}

export interface MachineUsage {
  name: string;
  /** The node serving this dashboard. */
  self?: boolean;
  /** Why this node's usage could not be read; it is then absent from the bars. */
  error?: string;
  totals: UsageTotals;
  /** Tokens per bucket, aligned with the series' points. */
  points: UsageTotals[];
}

/** One of a subscription's usage windows, as the upstream last reported it. */
export interface ProxyQuotaWindow {
  label: string;
  window_minutes: number;
  used_percent: number;
  reset_at?: string;
}

export interface ProxyCooldown {
  model?: string;
  reason?: string;
  retry_at: string;
}

export interface ProxyCredentialRequests {
  /** From requests_window_start: the last 24 h at most. */
  success: number;
  failed: number;
  /** Since requests_since; absent on older node versions. */
  total_success?: number;
  total_failed?: number;
  last_at?: string;
  last_failed: boolean;
  last_status?: number;
}

export interface ProxyAccount {
  account: string;
  /** The login's auth file name in the proxy; what disable, enable and remove name. Absent for an API key and on older nodes. */
  file?: string;
  provider?: string;
  /** "login" for a subscription sign-in, "api_key" for a per-token key in the proxy's config. Absent on older nodes. */
  kind?: 'login' | 'api_key';
  plan?: string;
  status: string;
  status_message?: string;
  disabled: boolean;
  unavailable: boolean;
  /** Stored access token expiry; the proxy refreshes before it. */
  expires?: string;
  success: number;
  failed: number;
  windows: ProxyQuotaWindow[];
  quota_observed_at?: string;
  cooldowns: ProxyCooldown[];
  /** Routing tier: requests rotate within the highest tier with a usable credential. */
  priority?: number;
  /** Share under weighted-round-robin, relative within the priority tier; absent means 1. */
  weight?: number;
  /** Upstream attempts seen in the proxy's usage queue: success/failed from requests_window_start (at most 24 h), totals since requests_since. */
  requests?: ProxyCredentialRequests;
}

export interface ProxyInstance {
  endpoint: string;
  /** "hub" when models route there, "local" when the local gateway uses it. */
  roles: string[];
  models: string[];
  accounts: ProxyAccount[];
  error?: string;
  tokens_in_24h: number;
  tokens_out_24h: number;
  measured_24h: boolean;
  /** Per-model proxy traffic from all clients; absent on older node versions. */
  model_usage_24h?: ProxyModelUsage[];
  /** When this node began counting each account's requests. */
  requests_since?: string;
  /** Where each account's success/failed counts begin: 24 h ago, or requests_since if later. */
  requests_window_start?: string;
  /** How the proxy picks among credentials: round-robin, weighted-round-robin or fill-first. Absent on older nodes and proxies. */
  routing_strategy?: string;
}

export interface ProxyModelUsage {
  model: string;
  tokens_in_24h: number;
  tokens_out_24h: number;
  measured_24h: boolean;
}

export interface ProxyAccountsReport {
  instances: ProxyInstance[];
  note?: string;
}

/** Traffic through the node over a window, from GET /inference/routes. */
export interface RouteMap {
  window: string;
  since: string;
  links: RouteLink[];
  backends: RouteBackend[];
  /** Set when every machine was asked for (scope=all). */
  machines?: string[];
  errors?: Record<string, string>;
}

export interface RouteLink {
  machine?: string;
  source: string;
  model: string;
  backend: string;
  requests: number;
  failures: number;
  tokens_in: number;
  tokens_out: number;
  avg_latency_ms: number;
  last_at: string;
  last_error?: string;
}

export interface RouteBackend {
  machine?: string;
  endpoint: string;
  roles: string[];
  models: string[];
  /** "up", "down" or "unknown". */
  health: string;
  error?: string;
}

export type LogLevel = 'error' | 'warning' | 'info' | 'debug';

export interface LogEntry {
  time: string;
  /** As logrus writes it: error, fatal, panic, warning, info, debug, trace. */
  level: string;
  message: string;
  func?: string;
  file?: string;
}

export interface LogsResponse {
  entries: LogEntry[];
  /** More matched than were returned, or the scan stopped before the range start. */
  truncated: boolean;
  partial?: string;
  files: string[];
}

/** One model as another of the provider's machines reports it. */
export interface PeerModel {
  id: string;
  state: string;
  health: string;
  enabled: boolean;
  local_only: boolean;
}

/** Another of the provider's machines, read through its own API. */
export interface PeerNode {
  name: string;
  /** Set when the peer, or part of it, could not be read. */
  error?: string;
  node_name?: string;
  version?: string;
  connected?: boolean;
  registered_models: string[];
  hub_registered_models: string[];
  models: PeerModel[];
}

/** Whether a supplier answers a view: it does, its kind has no such thing, or it could not be read. */
export type SupplierViewState = 'provided' | 'not_provided' | 'error';

/**
 * Anything serving models that this node can show, from GET /inference/suppliers:
 * a node (this one or a peer) or a backend behind one of them.
 */
export interface Supplier {
  /** "node:<name>", "backend:<origin>", or "backend:<origin>@<node>" for a peer's backend. */
  id: string;
  kind: 'node' | 'backend';
  name: string;
  /** Set on the node answering. */
  self?: boolean;
  /** sglang, vllm, llamacpp, ollama, cliproxy, computing-provider or unknown. */
  engine: string;
  machine: string;
  /** The node its requests pass through; empty for a node, which has its own hub connection. */
  routed_through: string;
  roles?: string[];
  models: string[];
  /** "up", "down" or "unknown". */
  health: string;
  error?: string;
  /** Why less is known about this supplier than about others. */
  note?: string;
  views: Record<string, SupplierViewState>;
}

export interface SupplierList {
  suppliers: Supplier[];
  views: string[];
}

/** What a view answers when the supplier has no such thing. */
export interface SupplierViewAbsent {
  state: 'not_provided';
}
