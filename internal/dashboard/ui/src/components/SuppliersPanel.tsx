import { Fragment, useCallback, useState } from 'react';
import { ChevronDown, ChevronRight } from 'lucide-react';
import { api } from '../api/client';
import { usePolling, type UsePollingResult } from '../hooks/usePolling';
import type { ProxyAccountsReport, RequestHistoryResponse, RouteMap, Supplier, SupplierList, SupplierViewAbsent } from '../types';
import { ProxyAccountsPanel } from './ProxyAccountsPanel';

const ENGINES: Record<string, string> = {
  sglang: 'SGLang',
  vllm: 'vLLM',
  llamacpp: 'llama.cpp',
  ollama: 'Ollama',
  cliproxy: 'CLIProxyAPI',
  tgi: 'TGI',
  'computing-provider': 'Computing Provider node',
  unknown: 'Not identified',
};

const VIEW_LABELS: Record<string, string> = {
  models: 'Models',
  requests: 'Requests',
  routes: 'Routes',
  usage: 'Usage',
  capacity: 'Limits',
  hardware: 'GPU',
  accounts: 'Accounts',
  logs: 'Logs',
  status: 'Hub connection',
  earnings: 'Earnings',
  platform: 'Platform listing',
  history: 'Metrics history',
  model: 'Per-model metrics',
};

function engineName(engine: string) {
  return ENGINES[engine] ?? engine;
}

function compact(n: number) {
  return new Intl.NumberFormat(undefined, { notation: 'compact', maximumFractionDigits: 1 }).format(n);
}

function absent<T extends object>(v: T | SupplierViewAbsent | null): v is SupplierViewAbsent {
  return !!v && 'state' in v && v.state === 'not_provided';
}

function Health({ s }: { s: Supplier }) {
  const [glyph, label, tone] = s.health === 'up'
    ? ['●', s.kind === 'node' ? 'Connected' : 'Up', 'text-emerald-300']
    : s.health === 'down'
      ? ['▲', s.kind === 'node' ? 'Disconnected' : 'Down', 'text-red-300']
      : ['○', s.error ? 'Not readable' : 'Not checked', 'text-slate-400'];
  return <span className={`whitespace-nowrap ${tone}`}><span aria-hidden="true">{glyph}</span> {label}</span>;
}

/** Which views a supplier answers, each with its own word so colour is never the only signal. */
function Views({ s, order }: { s: Supplier; order: string[] }) {
  return (
    <ul className="flex flex-wrap gap-1.5" aria-label="What this supplier reports">
      {order.map((v) => {
        const state = s.views[v] ?? 'not_provided';
        const tone = state === 'provided' ? 'border-slate-600 text-slate-200' : state === 'error' ? 'border-amber-800/70 text-amber-200' : 'border-slate-800 text-slate-500';
        return (
          <li key={v} className={`rounded border px-2 py-0.5 text-xs ${tone}`}>
            {VIEW_LABELS[v] ?? v}{state === 'provided' ? '' : state === 'error' ? ' · not readable' : ' · none'}
          </li>
        );
      })}
    </ul>
  );
}

function RoutesView({ s }: { s: Supplier }) {
  const { data, error, loading } = usePolling(useCallback(() => api.getSupplierView<RouteMap>(s.id, 'routes', 'window=24h'), [s.id]), 60_000);
  if (loading && !data) return <p className="text-sm text-slate-400">Loading routes…</p>;
  if (error && !data) return <p role="alert" className="text-sm text-amber-200">Routes could not be read: {error.message}</p>;
  if (!data || absent(data)) return null;
  const links = data.links;
  if (!links.length) return <p className="text-sm text-slate-400">No traffic in the last 24 hours.</p>;
  return (
    <div className="overflow-x-auto">
      <table className="w-full min-w-[32rem] text-left text-sm">
        <caption className="pb-1 text-left text-xs text-slate-400">Traffic in the last 24 hours</caption>
        <thead className="text-xs text-slate-400">
          <tr><th className="py-1 pr-3 font-normal">Source</th><th className="py-1 pr-3 font-normal">Model</th><th className="py-1 pr-3 text-right font-normal">Requests</th><th className="py-1 pr-3 text-right font-normal">Failed</th><th className="py-1 text-right font-normal">Tokens in / out</th></tr>
        </thead>
        <tbody className="text-slate-200">
          {links.map((l) => (
            <tr key={`${l.source}|${l.model}|${l.backend}`} className="border-t border-slate-800">
              <td className="py-1 pr-3">{l.source}</td>
              <td className="break-all py-1 pr-3">{l.model}</td>
              <td className="py-1 pr-3 text-right tabular-nums">{l.source === 'direct' ? '—' : l.requests.toLocaleString()}</td>
              <td className={`py-1 pr-3 text-right tabular-nums ${l.failures ? 'text-red-300' : ''}`}>{l.source === 'direct' ? '—' : l.failures.toLocaleString()}</td>
              <td className="py-1 text-right tabular-nums">{compact(l.tokens_in)} / {compact(l.tokens_out)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function RequestsView({ s }: { s: Supplier }) {
  const { data, error, loading } = usePolling(useCallback(() => api.getSupplierView<RequestHistoryResponse>(s.id, 'requests', 'limit=8'), [s.id]), 30_000);
  if (loading && !data) return <p className="text-sm text-slate-400">Loading requests…</p>;
  if (error && !data) return <p role="alert" className="text-sm text-amber-200">Requests could not be read: {error.message}</p>;
  if (!data || absent(data)) return null;
  if (!data.requests.length) return <p className="text-sm text-slate-400">No requests recorded for this supplier.</p>;
  return (
    <div className="overflow-x-auto">
      <table className="w-full min-w-[32rem] text-left text-sm">
        <caption className="pb-1 text-left text-xs text-slate-400">Latest {data.requests.length} of {data.total.toLocaleString()} recorded requests</caption>
        <thead className="text-xs text-slate-400">
          <tr><th className="py-1 pr-3 font-normal">Started</th><th className="py-1 pr-3 font-normal">Source</th><th className="py-1 pr-3 font-normal">Model</th><th className="py-1 pr-3 font-normal">Result</th><th className="py-1 text-right font-normal">Tokens in / out</th></tr>
        </thead>
        <tbody className="text-slate-200">
          {data.requests.map((r) => (
            <tr key={r.request_id} className="border-t border-slate-800">
              <td className="whitespace-nowrap py-1 pr-3 tabular-nums">{new Date(r.start_time).toLocaleTimeString()}</td>
              <td className="py-1 pr-3">{r.source ?? 'hub'}</td>
              <td className="break-all py-1 pr-3">{r.model}</td>
              <td className={`py-1 pr-3 ${r.success ? '' : 'text-red-300'}`}>{r.success ? 'OK' : `Failed${r.error_reason ? `: ${r.error_reason.slice(0, 80)}` : ''}`}</td>
              <td className="py-1 text-right tabular-nums">{compact(r.tokens_in)} / {compact(r.tokens_out)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function AccountsView({ s, self }: { s: Supplier; self: string }) {
  const report = usePolling(useCallback(async () => {
    const r = await api.getSupplierView<ProxyAccountsReport>(s.id, 'accounts');
    return absent(r) ? { instances: [] } : r;
  }, [s.id]), 60_000);
  return <ProxyAccountsPanel report={report} machine={s.machine === self ? null : s.machine} />;
}

function Detail({ s, order, self, onOpenMachine }: { s: Supplier; order: string[]; self: string; onOpenMachine: (machine: string | null) => void }) {
  const has = (v: string) => s.views[v] === 'provided';
  return (
    <div className="space-y-4 border-t border-slate-800 bg-slate-950/40 px-4 py-4">
      <Views s={s} order={order} />
      {s.error && <p role="alert" className="text-sm text-amber-200">{s.error}</p>}
      {s.note && <p className="text-sm text-slate-400">{s.note}</p>}
      <div>
        <h4 className="text-xs text-slate-400">{s.kind === 'node' ? 'Models offered to the hub' : 'Models served from here'}</h4>
        {s.models.length ? <ul className="mt-1 flex flex-wrap gap-1.5">{s.models.map((m) => <li key={m} className="break-all rounded bg-slate-800 px-2 py-0.5 font-mono text-xs text-slate-200">{m}</li>)}</ul> : <p className="mt-1 text-sm text-slate-400">None.</p>}
      </div>
      {s.kind === 'node' ? (
        <div className="flex flex-wrap items-center gap-3">
          <button type="button" onClick={() => onOpenMachine(s.self ? null : s.name)} className="min-h-11 rounded-lg border border-slate-700 px-4 text-sm text-slate-200 hover:bg-slate-800 focus-visible:outline focus-visible:outline-sky-400">Open {s.name} in Diagnostics</button>
          <p className="text-sm text-slate-400">Its models, GPU, limits and history are there; its backends are listed below it here.</p>
        </div>
      ) : (
        <>
          {has('routes') && <RoutesView s={s} />}
          {has('requests') && <RequestsView s={s} />}
          {has('accounts')
            ? <AccountsView s={s} self={self} />
            : <p className="text-sm text-slate-400">{s.engine === 'unknown' ? 'No accounts are reported for this backend.' : `${engineName(s.engine)} serves models directly and has no accounts to sign in.`}</p>}
        </>
      )}
    </div>
  );
}

/**
 * Every supplier in one table: each node, and under it the backends whose
 * requests pass through that node. All of them are read the same way, so a
 * supplier that has no accounts or no GPU figures says so instead of being
 * left out.
 */
export function SuppliersPanel({ report, onOpenMachine }: { report: UsePollingResult<SupplierList>; onOpenMachine: (machine: string | null) => void }) {
  const { data, error, loading } = report;
  const [open, setOpen] = useState<string | null>(null);
  const suppliers = data?.suppliers ?? [];
  const self = suppliers.find((s) => s.self)?.machine ?? '';
  const order = data?.views ?? [];

  if (loading && !data) return <p role="status" className="text-sm text-slate-400">Loading suppliers…</p>;
  if (error && !data) return <p role="alert" className="rounded-lg border border-amber-800/60 p-4 text-sm text-amber-200">Could not load suppliers: {error.message}</p>;

  return (
    <div className="space-y-2">
      {error && <p role="alert" className="text-sm text-amber-200">Refresh failed. Showing the previous list.</p>}
      <div className="overflow-x-auto rounded-xl border border-slate-800">
        <table className="w-full min-w-[52rem] text-left text-sm">
          <thead className="bg-slate-900/60 text-xs text-slate-400">
            <tr>
              <th scope="col" className="px-4 py-2 font-normal">Supplier</th>
              <th scope="col" className="px-3 py-2 font-normal">Serves with</th>
              <th scope="col" className="px-3 py-2 font-normal">Requests arrive</th>
              <th scope="col" className="px-3 py-2 text-right font-normal">Models</th>
              <th scope="col" className="px-3 py-2 font-normal">State</th>
              <th scope="col" className="px-3 py-2 font-normal">Accounts</th>
            </tr>
          </thead>
          <tbody>
            {suppliers.map((s) => {
              const node = s.kind === 'node';
              const expanded = open === s.id;
              return (
                <Fragment key={s.id}>
                  <tr className={`border-t border-slate-800 ${node ? 'bg-slate-900/40' : ''}`}>
                    <th scope="row" className={`min-w-[15rem] py-1 pr-3 text-left font-normal ${node ? 'pl-2' : 'pl-8'}`}>
                      <button type="button" aria-expanded={expanded} onClick={() => setOpen(expanded ? null : s.id)} className="flex min-h-11 w-full items-center gap-2 rounded px-2 text-left hover:bg-slate-800 focus-visible:outline focus-visible:outline-sky-400">
                        {expanded ? <ChevronDown aria-hidden="true" className="h-4 w-4 shrink-0 text-slate-400" /> : <ChevronRight aria-hidden="true" className="h-4 w-4 shrink-0 text-slate-400" />}
                        <span className={`whitespace-nowrap ${node ? 'font-semibold text-white' : 'font-mono text-slate-200'}`}>{s.name}</span>
                        {s.self && <span className="whitespace-nowrap rounded bg-slate-700 px-1.5 py-0.5 text-xs text-slate-200">this node</span>}
                        {!node && s.roles?.includes('local') && !s.roles.includes('hub') && <span className="whitespace-nowrap rounded bg-slate-800 px-1.5 py-0.5 text-xs text-slate-300">local only</span>}
                      </button>
                    </th>
                    <td className={`whitespace-nowrap px-3 py-2 ${s.engine === 'unknown' ? 'text-slate-400' : 'text-slate-200'}`}>{engineName(s.engine)}</td>
                    <td className="whitespace-nowrap px-3 py-2 text-slate-300">{node ? 'From the hub, on its own connection' : `Through ${s.routed_through}`}</td>
                    <td className="px-3 py-2 text-right tabular-nums text-slate-200">{s.models.length}</td>
                    <td className="px-3 py-2"><Health s={s} /></td>
                    <td className="px-3 py-2 text-slate-300">{node ? '—' : s.views.accounts === 'provided' ? 'Sign-ins' : 'None'}</td>
                  </tr>
                  {expanded && <tr><td colSpan={6} className="p-0"><Detail s={s} order={order} self={self} onOpenMachine={onOpenMachine} /></td></tr>}
                </Fragment>
              );
            })}
          </tbody>
        </table>
      </div>
      <p className="text-xs text-slate-400">A node keeps serving when another node stops. A backend serves only while the node it is listed under is running.</p>
    </div>
  );
}
