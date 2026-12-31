import { useState, useCallback, useEffect, useMemo, useRef } from 'react';
import {
  Activity,
  KeyRound,
  LayoutDashboard,
  LockKeyhole,
  LockKeyholeOpen,
  LogOut,
  ReceiptText,
  RefreshCw,
  Route,
  ScrollText,
  Server,
  Settings2,
} from 'lucide-react';
import { refreshDashboard, usePolling } from './hooks/usePolling';
import { api, machineApi } from './api/client';
import { EarningsChart } from './components/EarningsChart';
import { UsageChart } from './components/UsageChart';
import type { ModelColourMap } from './lib/modelPalette';
import { ModelDistribution } from './components/ModelDistribution';
import { MetricsPanel } from './components/MetricsPanel';
import { OverviewKpis } from './components/OverviewKpis';
import { GPUPanel } from './components/GPUPanel';
import { ModelsPanel } from './components/ModelsPanel';
import { HubModelsTable } from './components/HubModelsTable';
import { HubModelsPanel } from './components/HubModelsPanel';
import { ProxyAccountsPanel, ProxyRoutingPanel } from './components/ProxyAccountsPanel';
import { SuppliersPanel } from './components/SuppliersPanel';
import { ModelPlacementBoard } from './components/ModelPlacementBoard';
import { OverviewAttention } from './components/OverviewAttention';
import { RequestManagementPanel } from './components/RequestManagementPanel';
import { ConnectionStatus } from './components/ConnectionStatus';
import { RequestHistoryPanel } from './components/RequestHistoryPanel';
import { HistoricalChart } from './components/HistoricalChart';
import { ModelDetailPanel } from './components/ModelDetailPanel';
import { AuthDialog } from './components/AuthDialog';
import { SettingsPanel } from './components/SettingsPanel';
import { OperationalSummary } from './components/OperationalSummary';
import { RoutingPanel } from './components/RoutingPanel';
import { LogsPanel } from './components/LogsPanel';
import { MachineTabs } from './components/MachineTabs';

const POLL_INTERVAL = 5000;
type DashboardView = 'overview' | 'diagnostics' | 'transactions' | 'routing' | 'proxies' | 'logs' | 'settings';

const views: Array<{ id: DashboardView; label: string; icon: typeof LayoutDashboard }> = [
  { id: 'overview', label: 'Overview', icon: LayoutDashboard },
  { id: 'diagnostics', label: 'Diagnostics', icon: Activity },
  { id: 'transactions', label: 'Requests', icon: ReceiptText },
  { id: 'routing', label: 'Routing', icon: Route },
  { id: 'proxies', label: 'Suppliers', icon: KeyRound },
  { id: 'logs', label: 'Logs', icon: ScrollText },
  { id: 'settings', label: 'Settings', icon: Settings2 },
];

function viewFromHash(): DashboardView {
  const candidate = window.location.hash.replace('#', '');
  return views.some((view) => view.id === candidate) ? candidate as DashboardView : 'overview';
}

function App() {
  const [selectedModelId, setSelectedModelId] = useState<string | null>(null);
  const [selectedModelMachine, setSelectedModelMachine] = useState<string | null>(null);
  // One model-colour map for the usage and earnings charts, owned by the
  // earnings chart, so a model is the same colour in both.
  const [modelColours, setModelColours] = useState<ModelColourMap | null>(null);
  const [activeView, setActiveView] = useState<DashboardView>(viewFromHash);
  const [authenticated, setAuthenticated] = useState(false);
  const [showAuthDialog, setShowAuthDialog] = useState(false);
  const [settingsDirty, setSettingsDirty] = useState(false);
  const [chartWindow, setChartWindow] = useState('24h');
  const [showMix, setShowMix] = useState(false);
  const [showPerformance, setShowPerformance] = useState(false);
  const [routeWindow, setRouteWindow] = useState('15m');

  const {
    data: metrics,
    error: metricsError,
    loading: metricsLoading,
    refreshing: metricsRefreshing,
  } = usePolling(useCallback(() => api.getMetrics(), []), POLL_INTERVAL);

  const {
    data: status,
    error: statusError,
    loading: statusLoading,
    refreshing: statusRefreshing,
    lastUpdated: statusLastUpdated,
    refetch: refetchStatus,
  } = usePolling(useCallback(() => api.getStatus(), []), POLL_INTERVAL);

  const {
    data: earnings,
    error: earningsError,
    loading: earningsLoading,
    refreshing: earningsRefreshing,
  } = usePolling(useCallback(() => api.getEarnings(), []), POLL_INTERVAL);

  const {
    data: models,
    error: modelsError,
    loading: modelsLoading,
    refreshing: modelsRefreshing,
    refetch: refetchModels,
  } = usePolling(useCallback(() => api.getModels(), []), POLL_INTERVAL);

  const {
    data: requestMgmt,
    error: requestMgmtError,
    loading: requestMgmtLoading,
    refreshing: requestMgmtRefreshing,
  } = usePolling(useCallback(() => api.getRequestManagement(), []), POLL_INTERVAL);

  const hubReport = usePolling(useCallback(() => api.getHubModels(), []), 120_000);
  const proxyReport = usePolling(useCallback(() => api.getProxyAccounts(), []), 60_000);
  const usageReport = usePolling(useCallback(() => api.getUsageHistory(chartWindow, 'node'), [chartWindow]), 60_000);
  // The usage chart can cover every machine; the attention strip and the
  // Proxies view keep reading this node's own usage.
  // All machines by default when there are any; null until the operator picks.
  const [pickedUsageScope, setUsageScope] = useState<'node' | 'all' | null>(null);
  const hasPeers = (status?.peers?.length ?? 0) > 0;
  const usageScope = pickedUsageScope ?? (hasPeers ? 'all' : 'node');
  const routeReport = usePolling(useCallback(() => api.getRoutes(routeWindow, usageScope), [routeWindow, usageScope]), 15_000);
  const allUsageReport = usePolling(useCallback(() => (usageScope === 'all' ? api.getUsageHistory(chartWindow, 'all') : Promise.resolve(null)), [chartWindow, usageScope]), 60_000);
  const suppliersReport = usePolling(api.getSuppliers, 30_000);
  // The other machines, from the supplier list; the status list covers the moment before it loads.
  const peerNames = useMemo(() => suppliersReport.data?.suppliers.filter((s) => s.kind === 'node' && !s.self).map((s) => s.name) ?? status?.peers ?? [], [suppliersReport.data, status?.peers]);
  const peersReport = usePolling(useCallback(() => (hasPeers ? api.getPeers() : Promise.resolve(null)), [hasPeers]), 30_000);
  // Diagnostics, Proxies and Logs show one machine at a time: this node, or a
  // peer read through it. The same reads feed the same panels either way.
  const [pickedMachine, setViewMachine] = useState<string | null>(null);
  const viewMachine = pickedMachine && peerNames.includes(pickedMachine) ? pickedMachine : null;
  const perMachineView = activeView === 'diagnostics' || activeView === 'proxies' || activeView === 'logs';
  const peerOn = viewMachine && perMachineView ? viewMachine : null;
  const peerApi = useMemo(() => machineApi(peerOn), [peerOn]);
  const none = useCallback(() => Promise.resolve(null), []);
  const peerMetrics = usePolling(useMemo(() => (peerOn ? peerApi.getMetrics : none), [peerOn, peerApi, none]), POLL_INTERVAL);
  const peerStatus = usePolling(useMemo(() => (peerOn ? peerApi.getStatus : none), [peerOn, peerApi, none]), POLL_INTERVAL);
  const peerEarnings = usePolling(useMemo(() => (peerOn ? peerApi.getEarnings : none), [peerOn, peerApi, none]), POLL_INTERVAL);
  const peerModels = usePolling(useMemo(() => (peerOn ? peerApi.getModels : none), [peerOn, peerApi, none]), POLL_INTERVAL);
  const peerRequestMgmt = usePolling(useMemo(() => (peerOn ? peerApi.getRequestManagement : none), [peerOn, peerApi, none]), POLL_INTERVAL);
  const peerHub = usePolling(useMemo(() => (peerOn ? peerApi.getHubModels : none), [peerOn, peerApi, none]), 120_000);
  const peerProxy = usePolling(useMemo(() => (peerOn ? peerApi.getProxyAccounts : none), [peerOn, peerApi, none]), 60_000);
  const peerUsage = usePolling(useCallback(() => (peerOn ? peerApi.getUsageHistory(chartWindow) : Promise.resolve(null)), [peerOn, peerApi, chartWindow]), 60_000);
  // Per-model earnings in the chart's window, for the table's earned column:
  // the same series the earnings chart draws, summed per model.
  const earningsWindow = usePolling(useCallback(() => api.getEarningsHistory(chartWindow, usageScope), [chartWindow, usageScope]), 60_000);
  const earnedByModel = useMemo(() => {
    if (!earningsWindow.data) return undefined;
    const out: Record<string, number> = {};
    for (const point of earningsWindow.data.points) {
      for (const [model, split] of Object.entries(point.models ?? {})) out[model] = (out[model] ?? 0) + split.usd;
    }
    return out;
  }, [earningsWindow.data]);

  // Probed with or without a stored token: a daemon started with --no-auth
  // answers the settings read to anyone, and the controls should open without
  // asking for a token that is not being checked.
  useEffect(() => {
    api.getSettings()
      .then(() => setAuthenticated(true))
      .catch(() => {
        api.clearAccessToken();
        setAuthenticated(false);
      });
  }, []);

  useEffect(() => {
    const handleHashChange = () => {
      setActiveView(viewFromHash());
      window.scrollTo({ top: 0 });
    };
    window.addEventListener('hashchange', handleHashChange);
    return () => window.removeEventListener('hashchange', handleHashChange);
  }, []);

  const handleRefreshAll = () => {
    refreshDashboard();
  };

  const handleLock = () => {
    api.clearAccessToken();
    setAuthenticated(false);
  };

  // Changes refused for want of the token wait here while the unlock dialog
  // is open: true once a token is accepted (the change is sent again), false
  // if the dialog is closed.
  const unlockWaiters = useRef<Array<(unlocked: boolean) => void>>([]);
  const [unlockForChange, setUnlockForChange] = useState(false);
  const settleUnlock = useCallback((unlocked: boolean) => {
    const waiters = unlockWaiters.current;
    unlockWaiters.current = [];
    waiters.forEach((resolve) => resolve(unlocked));
  }, []);
  useEffect(() => api.onUnlockRequired(() => new Promise<boolean>((resolve) => {
    unlockWaiters.current.push(resolve);
    // The token this tab held, if any, was refused.
    api.clearAccessToken();
    setAuthenticated(false);
    setUnlockForChange(true);
    setShowAuthDialog(true);
  })), []);

  const closeAuthDialog = useCallback(() => {
    setShowAuthDialog(false);
    setUnlockForChange(false);
    settleUnlock(false);
  }, [settleUnlock]);
  const closeModelDetail = useCallback(() => { setSelectedModelId(null); setSelectedModelMachine(null); }, []);
  const handleAuthenticated = useCallback(() => {
    setAuthenticated(true);
    setShowAuthDialog(false);
    setUnlockForChange(false);
    settleUnlock(true);
  }, [settleUnlock]);

  const dx = peerOn ? {
    metrics: peerMetrics.data, metricsLoading: peerMetrics.loading, metricsError: peerMetrics.error,
    status: peerStatus.data, statusLoading: peerStatus.loading, statusError: peerStatus.error, refetchStatus: peerStatus.refetch,
    earnings: peerEarnings.data, earningsLoading: peerEarnings.loading, earningsError: peerEarnings.error,
    models: peerModels.data, modelsLoading: peerModels.loading, modelsError: peerModels.error, refetchModels: peerModels.refetch,
    requestMgmt: peerRequestMgmt.data, requestMgmtLoading: peerRequestMgmt.loading, requestMgmtError: peerRequestMgmt.error,
    hubReport: peerHub as typeof hubReport, proxyReport: peerProxy as typeof proxyReport, usage: peerUsage.data,
  } : {
    metrics, metricsLoading, metricsError,
    status, statusLoading, statusError, refetchStatus,
    earnings, earningsLoading, earningsError,
    models, modelsLoading, modelsError, refetchModels,
    requestMgmt, requestMgmtLoading, requestMgmtError,
    hubReport, proxyReport, usage: usageReport.data,
  };
  const machineTabs = <MachineTabs nodeName={status?.node_name} peers={peerNames} machine={viewMachine} onChange={setViewMachine} />;

  const handleViewChange = (view: DashboardView) => {
    if (activeView === 'settings' && view !== 'settings' && settingsDirty) {
      const leave = window.confirm('Leave settings and discard unsaved changes?');
      if (!leave) return;
    }
    setActiveView(view);
    window.history.replaceState(null, '', `#${view}`);
    window.scrollTo({ top: 0 });
    if (view === 'settings' && !authenticated) setShowAuthDialog(true);
  };

  const refreshing = metricsRefreshing || statusRefreshing || earningsRefreshing || modelsRefreshing || requestMgmtRefreshing || proxyReport.refreshing || hubReport.refreshing || usageReport.refreshing;
  return (
    <div className="min-h-screen bg-slate-950 text-slate-100">
      <header className="border-b border-slate-800 bg-slate-900/95">
        <div className="mx-auto flex max-w-7xl flex-col items-stretch gap-3 px-4 py-4 sm:flex-row sm:items-center sm:justify-between sm:px-6">
          <div className="flex min-w-0 items-center gap-3">
            <div className="rounded-xl bg-blue-500/10 p-2 text-blue-400">
              <Server aria-hidden="true" size={24} />
            </div>
            <div className="min-w-0">
              <h1 className="truncate text-lg font-semibold tracking-tight text-white sm:text-xl">Computing Provider</h1>
              <p className="text-xs text-slate-400">
                Inference operations
                {status?.version && (
                  <>
                    {' · '}
                    {/* The full build string carries the network tag and commit,
                        which is what to quote in a bug report. */}
                    <span title={status.build ?? undefined} className="font-mono text-slate-400">
                      v{status.version}
                    </span>
                  </>
                )}
              </p>
            </div>
          </div>

          <div className="flex min-w-0 items-center justify-between gap-2 sm:justify-end sm:gap-3">
            <ConnectionStatus status={status} loading={statusLoading} error={statusError} lastUpdated={statusLastUpdated} />
            <button
              type="button"
              onClick={handleRefreshAll}
              disabled={refreshing}
              className="inline-flex min-h-10 min-w-10 items-center justify-center gap-2 rounded-lg border border-slate-700 bg-slate-800 px-3 text-sm text-slate-200 transition hover:border-slate-600 hover:bg-slate-700 focus:outline-none focus:ring-2 focus:ring-blue-500"
              aria-label="Refresh dashboard data"
            >
              <RefreshCw aria-hidden="true" size={16} className={refreshing ? 'animate-spin' : ''} />
              <span className="hidden sm:inline">{refreshing ? 'Refreshing…' : 'Refresh'}</span>
            </button>
            {authenticated && !api.hasAccessToken() ? (
              <span
                title="The daemon runs with --no-auth: controls are open to every process on its machine."
                className="inline-flex min-h-10 items-center gap-2 rounded-lg border border-amber-700/60 bg-amber-950/40 px-3 text-sm text-amber-200"
              >
                <LockKeyholeOpen aria-hidden="true" size={16} />
                <span className="hidden sm:inline">Auth off</span>
              </span>
            ) : authenticated ? (
              <button
                type="button"
                onClick={handleLock}
                className="inline-flex min-h-10 items-center gap-2 rounded-lg border border-slate-700 px-3 text-sm text-slate-300 transition hover:bg-slate-800 focus:outline-none focus:ring-2 focus:ring-blue-500"
              >
                <LogOut aria-hidden="true" size={16} />
                <span className="hidden sm:inline">Lock</span>
              </button>
            ) : (
              <button
                type="button"
                onClick={() => setShowAuthDialog(true)}
                className="inline-flex min-h-10 items-center gap-2 rounded-lg bg-blue-600 px-3 text-sm font-medium text-white transition hover:bg-blue-500 focus:outline-none focus:ring-2 focus:ring-blue-400"
              >
                <LockKeyhole aria-hidden="true" size={16} />
                <span className="hidden sm:inline">Unlock controls</span>
                <span className="sm:hidden">Unlock</span>
              </button>
            )}
          </div>
        </div>

        <nav aria-label="Dashboard sections" className="mx-auto max-w-7xl px-4 sm:px-6">
          <div className="flex gap-1 overflow-hidden">
            {views.map((view) => {
              const Icon = view.icon;
              const selected = activeView === view.id;
              return (
                <button
                  key={view.id}
                  type="button"
                  onClick={() => handleViewChange(view.id)}
                  aria-current={selected ? 'page' : undefined}
                  className={`inline-flex min-h-11 min-w-0 flex-1 items-center justify-center gap-1.5 whitespace-nowrap border-b-2 px-2 text-xs font-medium transition focus:outline-none focus:ring-2 focus:ring-inset focus:ring-blue-500 sm:flex-none sm:gap-2 sm:px-5 sm:text-sm ${
                    selected
                      ? 'border-blue-500 text-white'
                      : 'border-transparent text-slate-400 hover:border-slate-700 hover:text-slate-200'
                  }`}
                >
                  <Icon aria-hidden="true" size={16} />
                  {view.label}
                </button>
              );
            })}
          </div>
        </nav>
      </header>

      <main className="mx-auto max-w-7xl px-4 py-5 sm:px-6 sm:py-6">
        {activeView === 'overview' && (
          <div className="space-y-5">
              <OverviewAttention hub={hubReport} usage={usageReport} proxies={proxyReport} peers={hasPeers ? peersReport : undefined} onProxies={() => handleViewChange('proxies')} onUsage={() => document.getElementById('earnings-heading')?.scrollIntoView({ behavior: 'smooth' })} />

            <section aria-labelledby="earnings-heading" className="space-y-4">
              <div className="flex flex-wrap items-center justify-between gap-3">
                <h2 id="earnings-heading" className="sr-only">Usage and earnings</h2>
                {hasPeers ? (
                  <div className="flex flex-wrap gap-1" role="group" aria-label="Machines covered">
                    {(['all', 'node'] as const).map((sc) => <button key={sc} type="button" aria-pressed={usageScope === sc} onClick={() => setUsageScope(sc)} className={`min-h-10 rounded-lg border px-3 text-sm focus-visible:outline focus-visible:outline-sky-400 ${usageScope === sc ? 'border-blue-500 bg-blue-600 text-white' : 'border-slate-700 text-slate-300 hover:bg-slate-800'}`}>{sc === 'all' ? `All machines (${1 + (status?.peers?.length ?? 0)})` : `This node${status?.node_name ? ` · ${status.node_name}` : ''}`}</button>)}
                  </div>
                ) : <span />}
                <div className="flex flex-wrap gap-1" role="group" aria-label="Time range">
                  {[['24h', '24h'], ['7d', '7d'], ['30d', '30d']].map(([value, label]) => <button key={value} type="button" aria-pressed={chartWindow === value} onClick={() => setChartWindow(value)} className={`min-h-10 rounded-lg border px-3 text-sm focus-visible:outline focus-visible:outline-sky-400 ${chartWindow === value ? 'border-blue-500 bg-blue-600 text-white' : 'border-slate-700 text-slate-300 hover:bg-slate-800'}`}>{label}</button>)}
                </div>
              </div>
              <OverviewKpis window_={chartWindow} scope={usageScope} status={status} peers={peersReport.data?.peers} earnings={earningsWindow.data} usage={(usageScope === 'all' ? allUsageReport : usageReport).data} hub={hubReport.data} />
              <div className="grid items-start gap-4 lg:grid-cols-2">
                <UsageChart report={usageScope === 'all' ? allUsageReport : usageReport} window_={chartWindow} models={earnings?.models} colours={modelColours} nodeName={status?.node_name} peers={status?.peers} scope={usageScope} />
                <EarningsChart window_={chartWindow} models={earnings?.models} onColours={setModelColours} scope={usageScope} />
              </div>
            </section>

            <HubModelsTable
              models={models?.models ?? []}
              hub={hubReport.data}
              hubError={hubReport.error}
              capacity={models?.capacity}
              concurrency={requestMgmt?.concurrency_limiter}
              drops={status?.registration_drops}
              autoDisabled={status?.auto_disabled_models}
              earned={earnedByModel}
              earnedWindow={chartWindow}
              loading={modelsLoading}
              error={modelsError}
              authenticated={authenticated}
              onUnlock={() => setShowAuthDialog(true)}
              onRefresh={refetchModels}
              onModelClick={setSelectedModelId}
              onPeerModelClick={(machine, id) => { setSelectedModelMachine(machine); setSelectedModelId(id); }}
              onShowLocal={() => handleViewChange('diagnostics')}
              nodeName={status?.node_name}
              peers={usageScope === 'all' ? peersReport.data?.peers : undefined}
            />
          </div>
        )}

        {activeView === 'diagnostics' && (
          <div className="space-y-5">
            <div>
              <h2 className="text-xl font-semibold text-white">Diagnostics</h2>
              <p className="mt-0.5 text-sm text-slate-400">Every model including local-only ones, GPU, the platform's view of {peerOn ?? 'this node'}, request controls and history.</p>
            </div>
            {machineTabs}
            <MetricsPanel
              metrics={dx.metrics}
              loading={dx.metricsLoading}
              error={dx.metricsError}
              earnings={dx.earnings}
              earningsError={dx.earningsError}
              earningsLoading={dx.earningsLoading}
            />
              <details className="mt-3 rounded-lg border border-slate-800 bg-slate-900/40" onToggle={(event) => setShowMix(event.currentTarget.open)}>
                <summary className="min-h-10 cursor-pointer px-3 py-2 text-sm text-slate-300 focus-visible:outline focus-visible:outline-sky-400">Session mix by model <span className="ml-1 text-slate-500">· since restart</span></summary>
                {showMix && <div className="border-t border-slate-800 p-3"><ModelDistribution earnings={dx.earnings} loading={dx.earningsLoading && !dx.earnings} error={dx.earningsError} /></div>}
              </details>

            <section aria-labelledby="operations-heading">
              <div className="mb-2">
                <h2 id="operations-heading" className="text-xl font-semibold text-white">{peerOn ?? 'This node'}</h2>
              </div>
              <div className="grid items-start gap-4 lg:grid-cols-2">
                  <ModelsPanel
                    compact
                    models={dx.models?.models ?? []}
                    healthLog={dx.models?.health_log}
                    prices={dx.models?.prices ?? {}}
                    summary={dx.models?.summary}
                    drops={dx.status?.registration_drops}
                    capacity={dx.models?.capacity}
                    concurrency={dx.requestMgmt?.concurrency_limiter}
                    loading={dx.modelsLoading}
                    error={dx.modelsError}
                    onRefresh={dx.refetchModels}
                    onModelClick={(id) => { setSelectedModelMachine(peerOn); setSelectedModelId(id); }}
                    authenticated={authenticated}
                    onUnlock={() => setShowAuthDialog(true)}
                    readOnly={!!peerOn}
                  />

                <GPUPanel gpus={dx.metrics?.gpu_metrics ?? []} loading={dx.metricsLoading} error={dx.metricsError} />
              </div>
            </section>

            <section aria-labelledby="provider-health-heading" className="space-y-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <h2 id="provider-health-heading" className="text-xl font-semibold text-white">Provider overview</h2>
                <OperationalSummary
                  status={dx.status}
                  metrics={dx.metrics}
                  models={dx.models}
                  loading={dx.statusLoading || dx.metricsLoading || dx.modelsLoading}
                  dataIssues={[
                    { label: 'connection', error: dx.statusError },
                    { label: 'metrics', error: dx.metricsError },
                    { label: 'models', error: dx.modelsError },
                    { label: 'request controls', error: dx.requestMgmtError },
                    { label: 'earnings', error: dx.earningsError },
                  ]}
                />
              </div>
              <div className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-slate-400">
                <span>{dx.status?.registered_models?.length ?? '—'} registered to hub</span>
                <span>{dx.models ? dx.models.models.filter((m) => m.local_only).length : '—'} local-only models</span>
              </div>
            </section>

            <section aria-label="Platform listings and request controls" className="grid items-start gap-5 lg:grid-cols-2">
              <HubModelsPanel report={dx.hubReport} peers={peersReport.data?.peers} />
              <RequestManagementPanel data={dx.requestMgmt} loading={dx.requestMgmtLoading} error={dx.requestMgmtError} onOpenSettings={peerOn ? undefined : () => handleViewChange('settings')} />
            </section>

            <details className="rounded-xl border border-slate-800 bg-slate-900/60" onToggle={(event) => setShowPerformance(event.currentTarget.open)}>
              <summary className="min-h-12 cursor-pointer px-5 py-4 font-semibold text-white focus-visible:outline focus-visible:outline-sky-400">Performance history <span className="ml-2 text-sm font-normal text-slate-400">Latency, success rate, and throughput</span></summary>
              {showPerformance && <div className="border-t border-slate-800 p-3"><HistoricalChart machine={peerOn} /></div>}
            </details>
          </div>
        )}

        {activeView === 'transactions' && <RequestHistoryPanel models={models?.models ?? []} peers={peersReport.data?.peers} />}

        {activeView === 'routing' && <RoutingPanel report={routeReport} window={routeWindow} onWindowChange={setRouteWindow} scope={hasPeers ? usageScope : undefined} onScopeChange={setUsageScope} nodeName={status?.node_name} />}

        {activeView === 'proxies' && (
          <section aria-labelledby="proxies-heading" className="space-y-6">
            <div className="flex flex-wrap items-start justify-between gap-x-6 gap-y-2">
              <div>
                <h2 id="proxies-heading" className="text-xl font-semibold text-white">Suppliers</h2>
                <p className="mt-0.5 text-sm text-slate-400">Everything that serves models: each node, and the model servers and proxies behind it.</p>
              </div>
              <div className="min-w-0 text-sm text-slate-300 sm:text-right">
                <p>{hasPeers && `${peerOn ?? (dx.status?.node_name || 'This node')}: `}{dx.status?.registered_models?.length ?? '—'} models registered to hub · {dx.models ? dx.models.models.filter((m) => m.local_only).length : '—'} local-only models</p>
                <p className="mt-1">Client gateway: <span className="break-all font-mono text-sky-200">{dx.usage?.local_gateway || 'not reported'}</span></p>
              </div>
            </div>
            <h3 className="text-lg font-semibold text-white">Proxy accounts and usage{hasPeers ? ` on ${peerOn ?? (dx.status?.node_name || 'this node')}` : ''}</h3>
            {machineTabs}
            <ProxyAccountsPanel report={dx.proxyReport} machine={peerOn} />
            {dx.models && !peerOn && <ModelPlacementBoard models={dx.models.models} registered={dx.status?.registered_models} onChanged={() => { void dx.refetchModels(); void dx.refetchStatus(); }} />}
            {dx.modelsError && <p role="status" className="text-sm text-amber-200">Model routes could not be refreshed.{dx.models ? ' Showing previous routes.' : ''}</p>}
            {dx.models ? <ProxyRoutingPanel models={dx.models.models} /> : <p className="text-sm text-slate-400">{dx.modelsLoading ? 'Loading model routes…' : 'Model routes unavailable.'}</p>}
            <h3 className="pt-2 text-lg font-semibold text-white">All suppliers</h3>
            <SuppliersPanel report={suppliersReport} onOpenMachine={(m) => { setViewMachine(m); handleViewChange('diagnostics'); }} />
          </section>
        )}

        {activeView === 'logs' && <div className="space-y-4">{machineTabs}<LogsPanel key={peerOn ?? ''} machine={peerOn} /></div>}

        {activeView === 'settings' && hasPeers && (
          <p className="mb-4 text-sm text-slate-400">These are the settings of this node{status?.node_name ? ` (${status.node_name})` : ''}. {(status?.peers ?? []).join(', ')} {(status?.peers?.length ?? 0) > 1 ? 'are' : 'is'} configured from {(status?.peers?.length ?? 0) > 1 ? 'their own dashboards' : 'its own dashboard'}.</p>
        )}
        {activeView === 'settings' && (
          <SettingsPanel
            authenticated={authenticated}
            onUnlock={() => setShowAuthDialog(true)}
            onModelsSaved={refetchModels}
            onDirtyChange={setSettingsDirty}
          />
        )}
      </main>

      <footer className="mt-8 border-t border-slate-800 bg-slate-900 px-4 py-4 sm:px-6">
        <div className="mx-auto flex max-w-7xl flex-wrap items-center justify-between gap-2 text-xs text-slate-400">
          <span>Computing Provider</span>
          <span>Core monitoring refreshes every {POLL_INTERVAL / 1000}s</span>
        </div>
      </footer>

      {selectedModelId && <ModelDetailPanel modelId={selectedModelId} machine={selectedModelMachine} onClose={closeModelDetail} />}

      <AuthDialog
        open={showAuthDialog}
        forChange={unlockForChange}
        onClose={closeAuthDialog}
        onAuthenticated={handleAuthenticated}
      />
    </div>
  );
}

export default App;
