import { useState } from 'react';
import { Power, SlidersHorizontal } from 'lucide-react';
import { api } from '../api/client';
import type { ConcurrencyMetrics, HubModel, HubModelView, ModelStatus, PeerModel, PeerNode, RegistrationDrops } from '../types';
import { LimitsEditor } from './ModelsPanel';

/**
 * One row per model this node offers to the hub: what the operator looks at
 * every day, on one screen. Each column answers a question the old overview
 * answered somewhere else — the limits line, the platform listings panel, the
 * earnings chart's legend, the registration-drop badge — and the row is where
 * those answers are acted on. Local-only models are not rows: nothing routes
 * to them but this machine's own clients, and they live on Diagnostics.
 */

interface Props {
  models: ModelStatus[];
  hub?: HubModelView | null;
  hubError?: Error | null;
  capacity?: Record<string, number>;
  concurrency?: ConcurrencyMetrics;
  drops?: Record<string, RegistrationDrops>;
  /** Models the node pulled off the hub itself, with the reason. */
  autoDisabled?: Record<string, string>;
  /** Earnings in the chart's window, per model, in USD; absent until loaded. */
  earned?: Record<string, number>;
  earnedWindow: string;
  loading: boolean;
  error?: Error | null;
  authenticated: boolean;
  onUnlock: () => void;
  onRefresh: () => void;
  onModelClick?: (modelId: string) => void;
  /** Opens the same detail view for a model on another machine. */
  onPeerModelClick?: (machine: string, modelId: string) => void;
  onShowLocal: () => void;
  /** This node's name, for the machine column. */
  nodeName?: string;
  /** The provider's other machines; their hub models are listed read-only. */
  peers?: PeerNode[];
}

const usd = new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD', minimumFractionDigits: 2, maximumFractionDigits: 4 });

function formatCount(v: number) {
  if (v >= 1_000_000) return `${(v / 1_000_000).toFixed(1)}M`;
  if (v >= 1_000) return `${(v / 1_000).toFixed(1)}k`;
  return v.toLocaleString();
}

function formatAgo(iso: string) {
  const seconds = Math.max(0, (Date.now() - new Date(iso).getTime()) / 1000);
  if (seconds < 90) return 'just now';
  if (seconds < 5400) return `${Math.round(seconds / 60)}m ago`;
  if (seconds < 172_800) return `${Math.round(seconds / 3600)}h ago`;
  return `${Math.round(seconds / 86_400)}d ago`;
}

function backendLabel(endpoint: string) {
  try {
    const u = new URL(endpoint);
    return u.port ? `:${u.port}` : u.host;
  } catch {
    return endpoint;
  }
}

/** What the platform says about the model, in one cell. */
function HubCell({ model, hubModel, hubKnown, notListed, drop, pulledReason }: {
  model: ModelStatus; hubModel?: HubModel; hubKnown: boolean; notListed: boolean; drop?: RegistrationDrops; pulledReason?: string;
}) {
  if (pulledReason) {
    return <span className="text-rose-300" title={pulledReason}>○ pulled by this node</span>;
  }
  if (!model.enabled) return <span className="text-slate-500">○ disabled</span>;
  if (!hubKnown) return <span className="text-slate-500" title="The platform's listings could not be read">—</span>;
  if (hubModel?.offered) {
    return (
      <span className="text-emerald-300">
        ● offered
        {drop && <span className="ml-1 text-amber-300" title={`Last left the hub registration ${formatAgo(drop.last_at)}: ${drop.last_reason}`}>· dropped {drop.count}×</span>}
      </span>
    );
  }
  if (notListed) return <span className="text-amber-300" title="Registered by this node but not held as offered by the platform; work served for it may not be credited">⚠ not listed</span>;
  return <span className="text-slate-500">○ not offered</span>;
}

/**
 * Limits, shown only where they differ from the defaults: a column of
 * "0 / 10 default · global" on every row says nothing.
 */
function LimitsCell({ active, slots, own, rpm }: { active: number; slots?: number; own: boolean; rpm?: number }) {
  const parts: string[] = [];
  if (own && slots != null) parts.push(`${active} / ${slots}`);
  else if (active > 0) parts.push(`${active} in flight`);
  if (rpm && rpm > 0) parts.push(`${rpm} rpm`);
  if (!parts.length) return <span className="text-slate-600" title={`Global defaults${slots != null ? ` (${slots} concurrent)` : ''}`}>default</span>;
  return <span title={own ? 'Own limit from models.json, declared to the hub' : 'Global concurrency default'}>{parts.join(' · ')}</span>;
}

function peerHealthy(m: PeerModel) {
  return m.enabled && m.health === 'healthy';
}

function RecentCell({ hubModel }: { hubModel?: HubModel }) {
  if (!hubModel) return <span className="text-slate-500">—</span>;
  const total = hubModel.recent_success_count + hubModel.recent_failure_count;
  if (total === 0) return <span className="text-slate-500">none</span>;
  const failing = hubModel.recent_failure_count > 0 && hubModel.recent_failure_count * 10 >= total;
  return (
    <span className="tabular-nums">
      {formatCount(hubModel.recent_success_count)}
      {hubModel.recent_failure_count > 0 && (
        <span className={failing ? 'text-rose-300' : 'text-amber-300'}> · {formatCount(hubModel.recent_failure_count)} failed</span>
      )}
    </span>
  );
}

export function HubModelsTable({ models, hub, hubError, capacity, concurrency, drops, autoDisabled, earned, earnedWindow, loading, error, authenticated, onUnlock, onRefresh, onModelClick, onPeerModelClick, onShowLocal, nodeName, peers }: Props) {
  const [editing, setEditing] = useState<string | null>(null);
  const [busy, setBusy] = useState<string | null>(null);
  const [actionError, setActionError] = useState('');
  const [showQuiet, setShowQuiet] = useState(false);

  const hubByID = new Map<string, HubModel>((hub?.models ?? []).map((m) => [m.model_id, m]));
  const notListed = new Set(hub?.not_listed ?? []);
  const hubKnown = Boolean(hub) && !hub?.error;

  const rows = models.filter((m) => !m.local_only);
  const localCount = models.length - rows.length;
  const healthy = (m: ModelStatus) => m.enabled && m.health_string === 'healthy';
  // Rows the operator has to act on come first; a model the platform does
  // not list is flagged in its Hub cell but sorts with the others, by traffic.
  const needsLook = (m: ModelStatus) => (m.enabled && !healthy(m)) || Boolean(autoDisabled?.[m.id]);
  const recentTotal = (m: ModelStatus) => {
    const h = hubByID.get(m.id);
    return h ? h.recent_success_count + h.recent_failure_count : 0;
  };
  // A healthy model that served nothing recently is a line of noise on a page
  // read every morning; it folds into one row until asked for. Only when the
  // platform's counts could be read: without them every model looks quiet,
  // and a node cut off from the hub would show an empty table.
  // Disabled models, and ones that served nothing recently, fold into one
  // row until asked for: the platform's "not listed" for an idle model is
  // already in the attention strip and need not fill the table.
  const quiet = hubKnown ? rows.filter((m) => !needsLook(m) && (!m.enabled || (recentTotal(m) === 0 && !(earned?.[m.id])))) : rows.filter((m) => !m.enabled);
  const quietNotListed = quiet.filter((m) => m.enabled && notListed.has(m.id)).length;

  const toggle = async (model: ModelStatus) => {
    if (!authenticated) { onUnlock(); return; }
    setBusy(model.id);
    setActionError('');
    try {
      if (model.enabled) await api.disableModel(model.id); else await api.enableModel(model.id);
      onRefresh();
    } catch (err) {
      setActionError(err instanceof Error ? err.message : 'Action failed');
    } finally {
      setBusy(null);
    }
  };

  // Other machines' hub models, read-only: they are managed on their machine.
  const peerRows = (peers ?? []).flatMap((p) => p.models.filter((m) => !m.local_only && (m.enabled || p.hub_registered_models.includes(m.id))).map((m) => ({ machine: p.name, model: m, onHub: p.hub_registered_models.includes(m.id) })));
  const multi = (peers?.length ?? 0) > 0;
  type Entry = { kind: 'local'; model: ModelStatus } | { kind: 'peer'; r: (typeof peerRows)[number] };
  const peerLook = (r: (typeof peerRows)[number]) => r.model.enabled && !peerHealthy(r.model);
  const peerRecent = (r: (typeof peerRows)[number]) => {
    const h = hubByID.get(r.model.id);
    return h ? h.recent_success_count + h.recent_failure_count : 0;
  };
  // One list for every machine, so a busy model elsewhere is not pushed to
  // the bottom below this node's idle ones.
  const entries: Entry[] = [
    ...rows.filter((m) => showQuiet || !quiet.includes(m)).map((model) => ({ kind: 'local' as const, model })),
    ...peerRows.map((r) => ({ kind: 'peer' as const, r })),
  ].sort((a, b) => {
    const look = (e: Entry) => Number(e.kind === 'local' ? needsLook(e.model) : peerLook(e.r));
    const recent = (e: Entry) => (e.kind === 'local' ? recentTotal(e.model) : peerRecent(e.r));
    const id = (e: Entry) => (e.kind === 'local' ? e.model.id : e.r.model.id);
    return look(b) - look(a) || recent(b) - recent(a) || id(a).localeCompare(id(b));
  });
  const cols = multi ? 7 : 6;
  const here = nodeName ?? 'this node';
  const unhealthyCount = rows.filter((m) => m.enabled && !healthy(m)).length + peerRows.filter((r) => r.model.enabled && !peerHealthy(r.model)).length;
  const peerHubCell = (r: { model: PeerModel; onHub: boolean }) => {
    if (!r.model.enabled) return <span className="text-slate-500">○ disabled</span>;
    if (hubByID.get(r.model.id)?.offered) return <span className="text-emerald-300">● offered</span>;
    return r.onHub ? <span className="text-slate-300">● registered</span> : <span className="text-slate-500">○ not on the hub</span>;
  };
  const peerCard = (r: (typeof peerRows)[number]) => (
              <li key={`${r.machine}/${r.model.id}`} className={`px-4 py-3 ${r.model.enabled && !peerHealthy(r.model) ? 'bg-rose-950/20' : ''}`}>
                <div className="flex items-start gap-2.5">
                  <span aria-hidden="true" className={`mt-1.5 h-2.5 w-2.5 flex-shrink-0 rounded-full ${!r.model.enabled ? 'bg-slate-500' : peerHealthy(r.model) ? 'bg-emerald-400' : 'bg-rose-400'}`} />
                  <span className="min-w-0">
                    <button type="button" onClick={() => onPeerModelClick?.(r.machine, r.model.id)} className="block break-all text-left font-mono text-[13px] text-slate-100 hover:text-sky-200 focus-visible:outline focus-visible:outline-sky-400" aria-label={`View details for ${r.model.id} on ${r.machine}`}>{r.model.id}</button>
                    <span className="block text-xs text-slate-500">{r.model.state} · managed on {r.machine}</span>
                  </span>
                </div>
                <dl className="mt-2 grid grid-cols-2 gap-x-3 gap-y-1 text-xs">
                  <div><dt className="text-slate-500">Hub</dt><dd>{peerHubCell(r)}</dd></div>
                  <div><dt className="text-slate-500">Machine</dt><dd className="font-mono text-slate-300">{r.machine}</dd></div>
                  <div><dt className="text-slate-500">Recent requests</dt><dd className="font-mono"><RecentCell hubModel={hubByID.get(r.model.id)} /></dd></div>
                  <div><dt className="text-slate-500">Earned · {earnedWindow}</dt><dd className="font-mono">{amountCell(earned?.[r.model.id])}</dd></div>
                </dl>
              </li>
  );
  const peerRow = (r: (typeof peerRows)[number]) => (
                <tr key={`${r.machine}/${r.model.id}`} className={`border-t border-slate-800 ${r.model.enabled && !peerHealthy(r.model) ? 'bg-rose-950/20' : ''}`}>
                  <td className="px-4 py-2.5">
                    <span className="flex items-center gap-2.5">
                      <span aria-hidden="true" className={`h-2.5 w-2.5 flex-shrink-0 rounded-full ${!r.model.enabled ? 'bg-slate-500' : peerHealthy(r.model) ? 'bg-emerald-400' : 'bg-rose-400'}`} />
                      <span className="min-w-0">
                        <button type="button" onClick={() => onPeerModelClick?.(r.machine, r.model.id)} className="block break-all text-left font-mono text-[13px] text-slate-100 hover:text-sky-200 focus-visible:outline focus-visible:outline-sky-400" aria-label={`View details for ${r.model.id} on ${r.machine}`}>{r.model.id}</button>
                        <span className="block text-xs text-slate-500">{r.model.state}{r.model.health && r.model.health !== 'healthy' ? ` · ${r.model.health}` : ''}</span>
                      </span>
                    </span>
                  </td>
                  <td className="px-3 py-2.5 whitespace-nowrap text-xs text-slate-300">{r.machine}</td>
                  <td className="px-3 py-2.5 whitespace-nowrap">{peerHubCell(r)}</td>
                  <td className="px-3 py-2.5 whitespace-nowrap text-xs text-slate-600">—</td>
                  <td className="px-3 py-2.5 text-right whitespace-nowrap font-mono text-[13px]"><RecentCell hubModel={hubByID.get(r.model.id)} /></td>
                  <td className="px-3 py-2.5 text-right whitespace-nowrap font-mono text-[13px]">{amountCell(earned?.[r.model.id])}</td>
                  <td className="px-4 py-2.5 text-right text-xs text-slate-500" title={`Enable, disable and limits are set on ${r.machine} itself`}>on {r.machine}</td>
                </tr>
  );
  const amountCell = (amount?: number) => amount == null ? <span className="text-slate-500">—</span> : amount === 0 ? <span className="text-slate-500">$0</span> : usd.format(amount);

  return (
    <section aria-labelledby="hub-models-heading" className="overflow-hidden rounded-xl border border-slate-800 bg-slate-900/60">
      <div className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 border-b border-slate-800 px-4 py-3">
        <div className="flex flex-wrap items-baseline gap-x-3 gap-y-1">
          <h2 id="hub-models-heading" className="text-base font-semibold text-white">Serving on the hub</h2>
          <span className="text-sm text-slate-400">
            {rows.length + peerRows.length} model{rows.length + peerRows.length === 1 ? '' : 's'}{multi ? ` on ${1 + (peers?.length ?? 0)} machines` : ''}
            {unhealthyCount > 0 && <span className="text-rose-300"> · {unhealthyCount} unhealthy</span>}
            {hubError && <span className="text-amber-300"> · platform listings unavailable</span>}
          </span>
        </div>
        <div className="flex gap-4 text-sm">
          {localCount > 0 && (
            <button type="button" onClick={onShowLocal} className="min-h-10 text-slate-400 hover:text-slate-200 focus-visible:outline focus-visible:outline-sky-400">
              {localCount} local-only
            </button>
          )}
        </div>
      </div>

      {actionError && <p role="alert" className="mx-4 mt-3 rounded-lg border border-red-800/60 bg-red-950/30 px-3 py-2 text-sm text-red-300">{actionError}</p>}

      {rows.length + peerRows.length === 0 ? (
        <p className="px-4 py-6 text-sm text-slate-400">{loading ? 'Loading models…' : error ? 'API unreachable' : 'No models are offered to the hub. Add one to models.json or start one with `models serve`.'}</p>
      ) : (
        <>
          {/* Phone width: one card per model. A seven-column table cannot be
              read at 390 px, and a scrolling box for it still let the page
              itself scroll sideways. */}
          <ul className="divide-y divide-slate-800 md:hidden" aria-label="Models offered to the hub">
            {entries.map((e) => {
              if (e.kind === 'peer') return peerCard(e.r);
              const model = e.model;
              const hubModel = hubByID.get(model.id);
              const pulled = autoDisabled?.[model.id];
              const attention = needsLook(model);
              const active = concurrency?.per_model_active?.[model.id] ?? 0;
              const slots = capacity?.[model.id] ?? model.max_concurrent;
              const own = Boolean(model.max_concurrent && model.max_concurrent > 0);
              const amount = earned?.[model.id];
              return (
                <li key={model.id} className={`px-4 py-3 ${attention ? 'bg-rose-950/20' : ''}`}>
                  <div className="flex items-start justify-between gap-2">
                    <button type="button" onClick={() => onModelClick?.(model.id)} className="flex min-w-0 items-start gap-2.5 text-left focus-visible:outline focus-visible:outline-sky-400" aria-label={`View details for ${model.id}`}>
                      <span aria-hidden="true" className={`mt-1.5 h-2.5 w-2.5 flex-shrink-0 rounded-full ${!model.enabled ? 'bg-slate-500' : healthy(model) ? 'bg-emerald-400' : 'bg-rose-400'}`} />
                      <span className="min-w-0">
                        <span className="block break-all font-mono text-[13px] text-slate-100">{model.id}</span>
                        <span className={`block text-xs ${attention && model.enabled ? 'text-rose-300' : 'text-slate-500'}`}>
                          {!model.enabled ? 'disabled' : healthy(model) ? `${backendLabel(model.endpoint)} · ${model.category}` : `✗ ${model.state_string} · ${model.health_string}`}
                          {pulled && ` · ${pulled}`}
                        </span>
                      </span>
                    </button>
                    <div className="flex flex-shrink-0 flex-col">
                      <button type="button" onClick={() => (authenticated ? setEditing(editing === model.id ? null : model.id) : onUnlock())} className={`rounded p-2 ${editing === model.id ? 'text-blue-300' : 'text-slate-400'}`} title="Concurrency and rate limits" aria-label={`Edit limits for ${model.id}`} aria-expanded={editing === model.id}><SlidersHorizontal size={16} /></button>
                      <button type="button" onClick={() => toggle(model)} disabled={busy === model.id} className={`rounded p-2 disabled:opacity-50 ${model.enabled ? 'text-emerald-400' : 'text-slate-400'}`} title={model.enabled ? 'Disable model' : 'Enable model'} aria-label={`${model.enabled ? 'Disable' : 'Enable'} ${model.id}`}><Power size={16} /></button>
                    </div>
                  </div>
                  <dl className="mt-2 grid grid-cols-2 gap-x-3 gap-y-1 text-xs">
                    <div><dt className="text-slate-500">Hub</dt><dd><HubCell model={model} hubModel={hubModel} hubKnown={hubKnown} notListed={notListed.has(model.id)} drop={drops?.[model.id]} pulledReason={pulled} /></dd></div>
                    <div><dt className="text-slate-500">{multi ? 'Machine · limits' : 'Limits'}</dt><dd className="font-mono">{multi && <span className="text-slate-300">{here} · </span>}<LimitsCell active={active} slots={slots} own={own} rpm={model.rpm} /></dd></div>
                    <div><dt className="text-slate-500">Recent requests</dt><dd className="font-mono"><RecentCell hubModel={hubModel} /></dd></div>
                    <div><dt className="text-slate-500">Earned · {earnedWindow}</dt><dd className="font-mono">{amountCell(amount)}</dd></div>
                  </dl>
                  {editing === model.id && <LimitsEditor model={model} onSaved={() => { setEditing(null); onRefresh(); }} onCancel={() => setEditing(null)} />}
                </li>
              );
            })}
            {quiet.length > 0 && (
              <li className="px-4 py-2 text-xs text-slate-400">
                <button type="button" onClick={() => setShowQuiet((v) => !v)} className="min-h-9 hover:text-slate-200 focus-visible:outline focus-visible:outline-sky-400" aria-expanded={showQuiet}>
                  {showQuiet ? 'Hide' : 'Show'} {quiet.length} disabled or idle model{quiet.length === 1 ? '' : 's'}{quietNotListed ? ` · ${quietNotListed} not listed by the platform` : ''}
                </button>
              </li>
            )}
          </ul>

          <div className="hidden overflow-x-auto md:block">
          <table className="w-full min-w-[860px] border-collapse text-sm">
            <thead>
              <tr className="text-left text-[11px] uppercase tracking-wider text-slate-500">
                <th scope="col" className="px-4 py-2.5 font-medium">Model</th>
                {multi && <th scope="col" className="px-3 py-2.5 font-medium">Machine</th>}
                <th scope="col" className="px-3 py-2.5 font-medium">Hub</th>
                <th scope="col" className="px-3 py-2.5 font-medium">Limits</th>
                <th scope="col" className="px-3 py-2.5 text-right font-medium">Recent requests</th>
                <th scope="col" className="px-3 py-2.5 text-right font-medium">Earned · {earnedWindow}</th>
                <th scope="col" className="px-4 py-2.5 text-right font-medium"><span className="sr-only">Actions</span></th>
              </tr>
            </thead>
            <tbody>
              {entries.map((e) => {
                if (e.kind === 'peer') return peerRow(e.r);
                const model = e.model;
                const hubModel = hubByID.get(model.id);
                const pulled = autoDisabled?.[model.id];
                const attention = needsLook(model);
                const active = concurrency?.per_model_active?.[model.id] ?? 0;
                const slots = capacity?.[model.id] ?? model.max_concurrent;
                const own = Boolean(model.max_concurrent && model.max_concurrent > 0);
                const amount = earned?.[model.id];
                return [
                  <tr key={model.id} className={`border-t border-slate-800 ${attention ? 'bg-rose-950/20' : ''}`}>
                    <td className="px-4 py-2.5">
                      <button type="button" onClick={() => onModelClick?.(model.id)} className="flex items-center gap-2.5 text-left focus-visible:outline focus-visible:outline-sky-400" aria-label={`View details for ${model.id}`}>
                        <span aria-hidden="true" className={`h-2.5 w-2.5 flex-shrink-0 rounded-full ${!model.enabled ? 'bg-slate-500' : healthy(model) ? 'bg-emerald-400' : 'bg-rose-400'}`} />
                        <span className="min-w-0">
                          <span className="block break-all font-mono text-[13px] text-slate-100">{model.id}</span>
                          <span className={`block text-xs ${attention && model.enabled ? 'text-rose-300' : 'text-slate-500'}`}>
                            {!model.enabled ? 'disabled' : healthy(model) ? `${backendLabel(model.endpoint)} · ${model.category}` : `✗ ${model.state_string} · ${model.health_string}`}
                            {hubModel && hubModel.context_length > 0 && healthy(model) && ` · ${formatCount(hubModel.context_length)} ctx`}
                            {pulled && ` · ${pulled}`}
                          </span>
                        </span>
                      </button>
                    </td>
                    {multi && <td className="px-3 py-2.5 whitespace-nowrap text-xs text-slate-300">{here}</td>}
                    <td className="px-3 py-2.5 whitespace-nowrap">
                      <HubCell model={model} hubModel={hubModel} hubKnown={hubKnown} notListed={notListed.has(model.id)} drop={drops?.[model.id]} pulledReason={pulled} />
                    </td>
                    <td className="px-3 py-2.5 whitespace-nowrap font-mono text-[13px]">
                      <LimitsCell active={active} slots={slots} own={own} rpm={model.rpm} />
                    </td>
                    <td className="px-3 py-2.5 text-right whitespace-nowrap font-mono text-[13px]"><RecentCell hubModel={hubModel} /></td>
                    <td className="px-3 py-2.5 text-right whitespace-nowrap font-mono text-[13px]">{amountCell(amount)}</td>
                    <td className="px-4 py-1.5 text-right whitespace-nowrap">
                      <button
                        type="button"
                        onClick={() => (authenticated ? setEditing(editing === model.id ? null : model.id) : onUnlock())}
                        className={`rounded p-2 transition-colors hover:bg-slate-700 ${editing === model.id ? 'text-blue-300' : 'text-slate-400 hover:text-slate-200'}`}
                        title="Concurrency and rate limits"
                        aria-label={`Edit limits for ${model.id}`}
                        aria-expanded={editing === model.id}
                      >
                        <SlidersHorizontal size={16} />
                      </button>
                      <button
                        type="button"
                        onClick={() => toggle(model)}
                        disabled={busy === model.id}
                        className={`rounded p-2 transition-colors disabled:opacity-50 ${model.enabled ? 'text-emerald-400 hover:bg-emerald-900/30 hover:text-emerald-300' : 'text-slate-400 hover:bg-slate-700 hover:text-slate-200'}`}
                        title={model.enabled ? 'Disable model' : 'Enable model'}
                        aria-label={`${model.enabled ? 'Disable' : 'Enable'} ${model.id}`}
                      >
                        <Power size={16} />
                      </button>
                    </td>
                  </tr>,
                  editing === model.id && (
                    <tr key={`${model.id}-limits`} className="bg-slate-900">
                      <td colSpan={cols} className="px-4 pb-3">
                        <LimitsEditor model={model} onSaved={() => { setEditing(null); onRefresh(); }} onCancel={() => setEditing(null)} />
                      </td>
                    </tr>
                  ),
                ];
              })}
              {quiet.length > 0 && (
                <tr className="border-t border-slate-800">
                  <td colSpan={cols} className="px-4 py-2 text-xs text-slate-400">
                    <button type="button" onClick={() => setShowQuiet((v) => !v)} className="min-h-9 hover:text-slate-200 focus-visible:outline focus-visible:outline-sky-400" aria-expanded={showQuiet}>
                      {showQuiet ? 'Hide' : 'Show'} {quiet.length} disabled or idle model{quiet.length === 1 ? '' : 's'}{quietNotListed ? ` · ${quietNotListed} not listed by the platform` : ''}
                    </button>
                  </td>
                </tr>
              )}
            </tbody>
          </table>
          </div>
        </>
      )}
    </section>
  );
}
