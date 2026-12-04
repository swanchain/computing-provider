import { useState } from 'react';
import { CheckCircle, XCircle, AlertCircle, ChevronDown, ChevronUp, LockKeyhole, Power, RefreshCw, RotateCcw, SlidersHorizontal } from 'lucide-react';
import { api } from '../api/client';
import type { ConcurrencyMetrics, ModelPrice, ModelsResponse, ModelStatus, RegistrationDrops } from '../types';

// A strip of recent health samples, oldest to newest. The current state is one
// dot; whether it has been flapping is the shape of the whole row, which a
// single indicator cannot show.
const HEALTH_DOT: Record<string, string> = {
  healthy: 'bg-emerald-400',
  degraded: 'bg-amber-400',
  unhealthy: 'bg-red-500',
  unknown: 'bg-slate-600',
};

function HealthStrip({ samples }: { samples: string[] }) {
  if (!samples || samples.length === 0) return null;
  // Newest on the right, and only the recent tail: an hour of 30-second samples
  // is more dots than a row can carry legibly.
  const shown = samples.slice(-40);
  const counts = shown.reduce<Record<string, number>>((a, s) => {
    a[s] = (a[s] ?? 0) + 1;
    return a;
  }, {});
  const summary = Object.entries(counts).map(([k, v]) => `${v} ${k}`).join(', ');
  return (
    <div className="mt-1.5 flex items-center gap-2">
      <div className="flex gap-px" role="img" aria-label={`Recent health: ${summary}`}>
        {shown.map((state, i) => (
          <span
            key={i}
            title={state}
            className={`block h-3 w-1 rounded-sm ${HEALTH_DOT[state] ?? HEALTH_DOT.unknown}`}
          />
        ))}
      </div>
      <span className="text-[10px] text-slate-400">recent</span>
    </div>
  );
}

interface ModelsPanelProps {
  models: ModelStatus[];
  healthLog?: Record<string, string[]>;
  prices: Record<string, ModelPrice>;
  loading: boolean;
  error?: Error | null;
  onRefresh: () => void;
  onModelClick?: (modelId: string) => void;
  authenticated: boolean;
  onUnlock: () => void;
  /** Another machine's models: shown without the controls that change a node. */
  readOnly?: boolean;
  summary?: ModelsResponse['summary'];
  compact?: boolean;
  /** How often each model left the hub registration since the daemon started. */
  drops?: Record<string, RegistrationDrops>;
  /** The concurrency each model is declared to the hub with. */
  capacity?: Record<string, number>;
  /** Live in-flight counts, for the limits line. */
  concurrency?: ConcurrencyMetrics;
}

// One line per model saying what it is held to. Each limit is either the
// model's own (from models.json) or the global default, and the line says
// which, because "0/10" means something different when the 10 was never
// chosen for this model.
function LimitsLine({ model, capacity, active }: { model: ModelStatus; capacity?: number; active: number }) {
  const own = model.max_concurrent && model.max_concurrent > 0;
  const slots = capacity ?? model.max_concurrent;
  return (
    <div className="mt-0.5 text-xs text-slate-400">
      <span title={own ? 'Own limit from models.json, declared to Swan Inference' : 'Global default; set an own limit to declare it to Swan Inference'}>
        {active}/{slots ?? '—'} in flight{own ? '' : ' (default)'}
      </span>
      {' · '}
      <span title={model.rpm ? 'Own limit from models.json' : 'No own rate limit; the global one applies'}>
        {model.rpm && model.rpm > 0 ? `${model.rpm} rpm` : 'rate: global'}
      </span>
    </div>
  );
}

// Inline editor for the two limits. Empty restores the default; the save goes
// to models.json, so it survives a restart, and a concurrency change is
// declared to the hub at once.
export function LimitsEditor({ model, onSaved, onCancel }: { model: ModelStatus; onSaved: () => void; onCancel: () => void }) {
  const [maxConcurrent, setMaxConcurrent] = useState(model.max_concurrent ? String(model.max_concurrent) : '');
  const [rpm, setRpm] = useState(model.rpm ? String(model.rpm) : '');
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const save = async () => {
    const mc = maxConcurrent.trim() === '' ? 0 : Number(maxConcurrent);
    const r = rpm.trim() === '' ? 0 : Number(rpm);
    if (!Number.isInteger(mc) || mc < 0 || !Number.isFinite(r) || r < 0) {
      setError('Max concurrent must be a whole number and rpm a number; leave a field empty for the default.');
      return;
    }
    setSaving(true);
    setError(null);
    try {
      await api.setModelLimits(model.id, { max_concurrent: mc, rpm: r });
      onSaved();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to save limits');
    } finally {
      setSaving(false);
    }
  };

  const field = 'w-24 rounded border border-slate-600 bg-slate-800 px-2 py-1 text-sm text-slate-100 focus:outline-none focus:ring-2 focus:ring-blue-500';
  return (
    <form
      className="mt-2 flex flex-wrap items-end gap-3 rounded-lg border border-slate-600 bg-slate-800/60 p-3"
      onSubmit={(e) => { e.preventDefault(); void save(); }}
      aria-label={`Limits for ${model.id}`}
    >
      <label className="text-xs text-slate-300">
        Max concurrent
        <input className={`${field} mt-1 block`} inputMode="numeric" placeholder="default" value={maxConcurrent} onChange={(e) => setMaxConcurrent(e.target.value)} />
      </label>
      <label className="text-xs text-slate-300">
        Requests / min
        <input className={`${field} mt-1 block`} inputMode="decimal" placeholder="none" value={rpm} onChange={(e) => setRpm(e.target.value)} />
      </label>
      <div className="flex gap-2">
        <button type="submit" disabled={saving} className="min-h-9 rounded-lg bg-blue-600 px-3 text-sm font-medium text-white hover:bg-blue-500 disabled:opacity-50">
          {saving ? 'Saving…' : 'Save'}
        </button>
        <button type="button" onClick={onCancel} className="min-h-9 rounded-lg border border-slate-600 px-3 text-sm text-slate-300 hover:bg-slate-700">
          Cancel
        </button>
      </div>
      <p className="basis-full text-[11px] text-slate-400">Saved to models.json. Concurrency is declared to Swan Inference; hub requests over either limit get 429.</p>
      {error && <p role="alert" className="basis-full text-xs text-red-300">{error}</p>}
    </form>
  );
}

const priceFormatter = new Intl.NumberFormat('en-US', {
  style: 'currency',
  currency: 'USD',
  minimumFractionDigits: 2,
  maximumFractionDigits: 4,
});

// A local-only model is not health-checked: nothing routes to it but this
// machine's own clients. Its status is the last local request's outcome.
function localOnlyHealth(health?: string): string {
  if (health === 'healthy') return 'last local request answered';
  if (health === 'unreachable') return 'last local request failed';
  return 'not health-checked · no local requests yet';
}

export function ModelsPanel({ models, healthLog, prices, loading, error, onRefresh, onModelClick, authenticated, onUnlock, summary, compact = false, drops, capacity, concurrency, readOnly = false }: ModelsPanelProps) {
  const [editingLimits, setEditingLimits] = useState<string | null>(null);
  const [actionLoading, setActionLoading] = useState<string | null>(null);
  const [actionError, setActionError] = useState('');
  const [showAll, setShowAll] = useState(false);

  const requireAccess = () => {
    if (authenticated) return true;
    onUnlock();
    return false;
  };

  const handleToggle = async (model: ModelStatus) => {
    if (!requireAccess()) return;
    setActionLoading(model.id);
    setActionError('');
    try {
      if (model.enabled) {
        await api.disableModel(model.id);
      } else {
        await api.enableModel(model.id);
      }
      onRefresh();
    } catch (err) {
      setActionError(err instanceof Error ? err.message : 'Failed to update model');
    } finally {
      setActionLoading(null);
    }
  };

  const handleHealthCheck = async (modelId: string) => {
    if (!requireAccess()) return;
    setActionLoading(`health-${modelId}`);
    setActionError('');
    try {
      await api.forceHealthCheck(modelId);
      onRefresh();
    } catch (err) {
      setActionError(err instanceof Error ? err.message : 'Failed to run health check');
    } finally {
      setActionLoading(null);
    }
  };

  const handleReload = async () => {
    if (!requireAccess()) return;
    setActionLoading('reload');
    setActionError('');
    try {
      await api.reloadModels();
      onRefresh();
    } catch (err) {
      setActionError(err instanceof Error ? err.message : 'Failed to reload models');
    } finally {
      setActionLoading(null);
    }
  };

  if (loading) {
    return (
      <div className="bg-slate-800 rounded-lg p-4 border border-slate-700">
        <h3 className="text-lg font-semibold text-slate-200 mb-4">Models</h3>
        <div className="animate-pulse space-y-3">
          {[...Array(2)].map((_, i) => (
            <div key={i} className="h-16 bg-slate-700 rounded"></div>
          ))}
        </div>
      </div>
    );
  }

  // A local-only model is never health-checked, so its hub health is always
  // unknown; it is ready unless its last local request failed.
  const isHealthy = (model: ModelStatus) => model.local_only ? model.local_health !== 'unreachable' : model.health_string === 'healthy';
  // A model whose local backend is down is served to the hub but not to local
  // clients, so it needs attention even while its hub endpoint is healthy.
  const localDown = (model: ModelStatus) => model.local_health === 'unreachable';
  const attentionModels = models.filter((model) => !model.enabled || !isHealthy(model) || localDown(model));
  // A short list is shown whole: folding two models to show one hides more
  // than it saves.
  const fold = compact && models.length > 5;
  const shownModels = fold && !showAll ? attentionModels : models;
  const readyCount = summary?.ready ?? models.filter((model) => model.enabled && isHealthy(model)).length;
  const unhealthyCount = summary?.unhealthy ?? models.filter((model) => model.enabled && !isHealthy(model)).length;
  const disabledCount = summary?.disabled ?? models.filter((model) => !model.enabled).length;

  return (
    <div className="rounded-xl border border-slate-700 bg-slate-900 p-4">
      <div className="mb-4 flex flex-wrap items-center justify-between gap-3">
        <div>
          <h3 className="text-lg font-semibold text-slate-100">Models</h3>
          <p className="mt-0.5 text-xs text-slate-400">
            {readyCount} ready
            {` · ${models.filter((model) => model.local_only).length} local only`}
            {unhealthyCount > 0 && ` · ${unhealthyCount} unhealthy`}
            {disabledCount > 0 && ` · ${disabledCount} disabled`}
          </p>
        </div>
        <button
          type="button"
          onClick={handleReload}
          disabled={actionLoading === 'reload'}
          className={`${readOnly ? 'hidden' : 'flex'} min-h-10 items-center gap-1.5 rounded-lg border border-slate-600 bg-slate-800 px-3 text-sm transition-colors hover:bg-slate-700 disabled:opacity-50`}
        >
          {authenticated ? <RotateCcw aria-hidden="true" size={14} className={actionLoading === 'reload' ? 'animate-spin' : ''} /> : <LockKeyhole aria-hidden="true" size={14} />}
          Reload Config
        </button>
      </div>

      {actionError && <p role="alert" className="mb-3 rounded-lg border border-red-800/60 bg-red-950/30 px-3 py-2 text-sm text-red-300">{actionError}</p>}

      {!models || models.length === 0 ? (
        <p className="text-slate-400">{error ? 'API unreachable' : 'No models configured'}</p>
      ) : fold && !showAll && attentionModels.length === 0 ? (
        <div className="rounded-lg border border-emerald-900/60 bg-emerald-950/20 px-4 py-5 text-center">
          <CheckCircle aria-hidden="true" size={24} className="mx-auto text-emerald-300" />
          <p className="mt-2 text-sm font-medium text-emerald-100">All configured endpoints report ready</p>
          <p className="mt-1 text-xs text-slate-400">Account limits are in Proxies; platform listings appear below.</p>
        </div>
      ) : (
        <div className="space-y-3">
          {shownModels.map((model) => {
            const price = prices[model.id];
            return (
            <div key={model.id}>
            <div
              className="flex items-start justify-between gap-2 rounded-lg border border-slate-600 bg-slate-700/50 p-3 transition-colors hover:border-slate-500 sm:items-center"
            >
              <button
                type="button"
                className="flex min-w-0 flex-1 items-start gap-3 rounded text-left focus:outline-none focus:ring-2 focus:ring-blue-500 sm:items-center"
                onClick={() => onModelClick?.(model.id)}
                aria-label={`View details for ${model.id}`}
              >
                <div className="flex-shrink-0">
                  {!model.enabled ? (
                    <AlertCircle size={20} className="text-slate-400" />
                  ) : isHealthy(model) ? (
                    <CheckCircle size={20} className="text-green-400" />
                  ) : (
                    <XCircle size={20} className="text-red-400" />
                  )}
                </div>
                <div className="min-w-0">
                  <div className="break-words font-medium text-slate-200">
                    {model.id}
                    {model.local_only && (
                      <span
                        className="ml-2 rounded bg-slate-600/60 px-1.5 py-0.5 text-[11px] font-normal text-slate-300"
                        title="Served to the local gateway only; never offered to Swan Inference"
                      >
                        local only
                      </span>
                    )}
                    {drops?.[model.id] && (
                      <span
                        className="ml-2 rounded bg-amber-500/15 px-1.5 py-0.5 text-[11px] font-normal text-amber-200"
                        title={`Last left the hub registration at ${new Date(drops[model.id].last_at).toLocaleString()}: ${drops[model.id].last_reason}`}
                      >
                        ⚠ dropped from hub {drops[model.id].count}× · {drops[model.id].last_reason}
                      </span>
                    )}
                  </div>
                  <div className="mt-0.5 break-all text-xs text-slate-400">
                    {model.endpoint} • {model.category}
                    {model.gpu_memory > 0 && ` • ${(model.gpu_memory / 1024).toFixed(1)}GB VRAM`}
                  </div>
                  {localDown(model) && (
                    <div className="mt-0.5 break-all text-xs text-red-300" title={model.local_error || undefined}>
                      ✗ local gateway backend {model.local_endpoint || model.endpoint} failed its last request — see Proxies
                    </div>
                  )}
                  <div className="text-xs text-slate-400 mt-0.5">
                    {model.state_string} • {model.local_only ? localOnlyHealth(model.local_health) : model.health_string}
                  </div>
                  {!model.local_only && (
                    <LimitsLine model={model} capacity={capacity?.[model.id]} active={concurrency?.per_model_active?.[model.id] ?? 0} />
                  )}
                  <HealthStrip samples={healthLog?.[model.id] ?? []} />
                  {price && (
                    <div className="mt-2 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs">
                      <span className="font-medium text-emerald-300">Provider payout / 1M</span>
                      <span className="text-blue-200">In {priceFormatter.format(price.provider_input_price)}</span>
                      <span className="text-violet-200">Out {priceFormatter.format(price.provider_output_price)}</span>
                    </div>
                  )}
                </div>
              </button>

              <div className={readOnly ? 'hidden' : 'flex flex-shrink-0 items-center gap-1 sm:gap-2'}>
                {!model.local_only && (
                  <button
                    type="button"
                    onClick={() => (authenticated ? setEditingLimits(editingLimits === model.id ? null : model.id) : onUnlock())}
                    className={`p-2 rounded transition-colors hover:bg-slate-600 ${editingLimits === model.id ? 'text-blue-300' : 'text-slate-400 hover:text-slate-200'}`}
                    title="Concurrency and rate limits"
                    aria-label={`Edit limits for ${model.id}`}
                    aria-expanded={editingLimits === model.id}
                  >
                    <SlidersHorizontal size={16} />
                  </button>
                )}
                <button
                  type="button"
                  onClick={() => handleHealthCheck(model.id)}
                  disabled={actionLoading === `health-${model.id}` || !model.enabled}
                  className="p-2 text-slate-400 hover:text-slate-200 hover:bg-slate-600 rounded transition-colors disabled:opacity-50"
                  title="Force health check"
                  aria-label={`Run health check for ${model.id}`}
                >
                  <RefreshCw
                    size={16}
                    className={actionLoading === `health-${model.id}` ? 'animate-spin' : ''}
                  />
                </button>
                <button
                  type="button"
                  onClick={() => handleToggle(model)}
                  disabled={actionLoading === model.id}
                  className={`p-2 rounded transition-colors ${
                    model.enabled
                      ? 'text-green-400 hover:text-green-300 hover:bg-green-900/30'
                      : 'text-slate-400 hover:text-slate-300 hover:bg-slate-600'
                  } disabled:opacity-50`}
                  title={model.enabled ? 'Disable model' : 'Enable model'}
                  aria-label={`${model.enabled ? 'Disable' : 'Enable'} ${model.id}`}
                >
                  <Power size={16} />
                </button>
              </div>
            </div>
            {editingLimits === model.id && (
              <LimitsEditor
                model={model}
                onSaved={() => { setEditingLimits(null); onRefresh(); }}
                onCancel={() => setEditingLimits(null)}
              />
            )}
            </div>
            );
          })}
        </div>
      )}

      {fold && (
        <button
          type="button"
          onClick={() => setShowAll((value) => !value)}
          className="mt-4 inline-flex min-h-10 w-full items-center justify-center gap-2 rounded-lg border border-slate-700 bg-slate-950/40 px-3 text-sm text-slate-200 transition hover:border-slate-600 hover:bg-slate-800 focus:outline-none focus:ring-2 focus:ring-blue-500"
          aria-expanded={showAll}
        >
          {showAll ? <ChevronUp aria-hidden="true" size={16} /> : <ChevronDown aria-hidden="true" size={16} />}
          {showAll ? 'Hide healthy models' : `Show all ${models.length} models`}
        </button>
      )}
    </div>
  );
}
