import type { PeerNode, PeerModel } from '../types';

function modelBadge(m: PeerModel, hub: Set<string>): [string, string, string] {
  if (!m.enabled) return ['–', 'Disabled', 'bg-slate-800 text-slate-400'];
  if (m.local_only) return ['◇', 'Local only', 'bg-sky-500/10 text-sky-200'];
  if (hub.has(m.id)) return ['✓', 'On hub', 'bg-emerald-500/10 text-emerald-200'];
  if (m.health === 'unhealthy') return ['✕', 'Unhealthy · not on hub', 'bg-rose-500/10 text-rose-200'];
  return ['…', 'Not on hub yet', 'bg-amber-500/10 text-amber-200'];
}

// The provider's other machines, as each reports itself. Read-only: this node
// only reads its peers' status and model lists.
export function PeerMachinesPanel({ peers, error, loading }: { peers?: PeerNode[]; error?: Error | null; loading: boolean }) {
  return <section aria-labelledby="peers-heading">
    <div className="mb-3">
      <h2 id="peers-heading" className="text-xl font-semibold text-white">Other machines</h2>
      <p className="mt-0.5 text-sm text-slate-400">The provider's other nodes, as each reports itself. Manage them on the machine itself.</p>
    </div>
    {error && <p role="status" className="mb-2 text-sm text-amber-200">Other machines could not be refreshed.{peers ? ' Showing the previous reading.' : ''}</p>}
    {!peers && <p className="text-sm text-slate-400">{loading ? 'Reading other machines…' : 'Other machines unavailable.'}</p>}
    <div className="grid items-start gap-4 lg:grid-cols-2">
      {peers?.map((p) => {
        const hub = new Set(p.hub_registered_models);
        const unreachable = !!p.error && p.connected === undefined;
        const [cg, cl, cs] = unreachable
          ? ['✕', 'Unreachable', 'bg-rose-500/10 text-rose-200']
          : p.connected ? ['●', 'Connected to hub', 'bg-emerald-500/10 text-emerald-200'] : ['○', 'Not connected', 'bg-amber-500/10 text-amber-200'];
        const models = [...p.models].sort((a, b) => Number(!hub.has(a.id)) - Number(!hub.has(b.id)) || a.id.localeCompare(b.id));
        return <div key={p.name} className="min-w-0 rounded-xl border border-slate-800 bg-slate-900/60 p-4">
          <div className="flex flex-wrap items-start justify-between gap-2">
            <div className="min-w-0">
              <h3 className="break-all font-semibold text-white">{p.name}</h3>
              <p className="text-xs text-slate-400">{[p.node_name && p.node_name !== p.name ? p.node_name : '', p.version ? `v${p.version}` : ''].filter(Boolean).join(' · ') || '—'}</p>
            </div>
            <span className={'shrink-0 rounded-full px-2.5 py-0.5 text-xs font-medium ' + cs}><span aria-hidden className="mr-1">{cg}</span>{cl}</span>
          </div>
          {p.error && <p className="mt-2 break-words text-xs text-amber-200">Could not read {unreachable ? 'this machine' : 'all of it'}: {p.error}</p>}
          {!unreachable && <>
            <p className="mt-3 text-sm text-slate-300">{hub.size} on the hub · {p.models.length} configured</p>
            {models.length === 0
              ? <p className="mt-2 text-sm text-slate-500">No models configured.</p>
              : <ul className="mt-2 divide-y divide-slate-800">{models.map((m) => {
                  const [g, label, style] = modelBadge(m, hub);
                  return <li key={m.id} className="flex flex-wrap items-center justify-between gap-2 py-2">
                    <span className="min-w-0 break-all font-mono text-sm text-white">{m.id}</span>
                    <span className={'shrink-0 rounded-full px-2.5 py-0.5 text-xs font-medium ' + style}><span aria-hidden className="mr-1">{g}</span>{label}</span>
                  </li>;
                })}</ul>}
          </>}
        </div>;
      })}
    </div>
  </section>;
}
