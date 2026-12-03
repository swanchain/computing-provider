import { useState } from 'react';
import type { DragEvent } from 'react';
import { api } from '../api/client';
import type { ModelStatus } from '../types';

type Zone = 'hub' | 'local';

const zoneOf = (m: ModelStatus): Zone => (m.local_only ? 'local' : 'hub');

function hubState(m: ModelStatus, registered: Set<string>): [string, string] {
  if (!m.enabled) return ['Disabled', 'bg-slate-800 text-slate-400'];
  if (registered.has(m.id)) return ['Registered', 'bg-emerald-500/10 text-emerald-200'];
  return [m.health_string === 'unhealthy' ? 'Unhealthy · not registered' : 'Not registered yet', 'bg-amber-500/10 text-amber-200'];
}

// Which models this node offers to Swan Inference and which it keeps to the
// local gateway. Moving one writes local_only in models.json; the daemon then
// registers or deregisters it the way a hand edit of the file would.
export function ModelPlacementBoard({ models, registered, onChanged }: { models: ModelStatus[]; registered?: string[]; onChanged: () => void }) {
  const [moving, setMoving] = useState<Record<string, Zone>>({});
  const [over, setOver] = useState<Zone | ''>('');
  const [error, setError] = useState('');
  const reg = new Set(registered ?? []);
  const placed = (m: ModelStatus): Zone => moving[m.id] ?? zoneOf(m);
  const sorted = [...models].sort((a, b) => a.id.localeCompare(b.id));

  const move = async (m: ModelStatus, to: Zone) => {
    if (zoneOf(m) === to || moving[m.id]) return;
    const backend = m.endpoint;
    const ask = to === 'hub'
      ? `Offer ${m.id} to Swan Inference?\n\nIt is registered with the hub once healthy, and hub requests for it are served by ${backend}. Requests from your own clients keep using ${m.local_endpoint || backend}.`
      : `Keep ${m.id} to the local gateway only?\n\nIt is removed from the hub registration now, and the hub stops sending it requests. Your own clients can still use it through the gateway.`;
    if (!window.confirm(ask)) return;
    setError('');
    setMoving((p) => ({ ...p, [m.id]: to }));
    try {
      await api.setModelPlacement(m.id, to === 'local');
      onChanged();
    } catch (e) {
      setError(`${m.id}: ${e instanceof Error ? e.message : String(e)}`);
    } finally {
      // Keep showing the new place until the refreshed list arrives.
      setTimeout(() => setMoving((p) => { const n = { ...p }; delete n[m.id]; return n; }), 3000);
    }
  };

  const onDrop = (to: Zone) => (e: DragEvent) => {
    e.preventDefault();
    setOver('');
    const m = models.find((x) => x.id === e.dataTransfer.getData('text/plain'));
    if (m) void move(m, to);
  };

  const column = (zone: Zone) => {
    const items = sorted.filter((m) => placed(m) === zone);
    const hub = zone === 'hub';
    return <div
      onDragOver={(e) => { e.preventDefault(); e.dataTransfer.dropEffect = 'move'; setOver(zone); }}
      onDragLeave={(e) => { if (!e.currentTarget.contains(e.relatedTarget as Node)) setOver(''); }}
      onDrop={onDrop(zone)}
      aria-label={hub ? 'Offered to Swan hub' : 'Local only'}
      className={'min-w-0 rounded-xl border-2 border-dashed p-3 transition-colors sm:p-4 ' + (over === zone ? (hub ? 'border-emerald-400/70 bg-emerald-500/5' : 'border-sky-400/70 bg-sky-500/5') : 'border-slate-700')}>
      <div className="mb-3 flex items-baseline justify-between gap-2 px-1">
        <h4 className={'text-base font-semibold ' + (hub ? 'text-emerald-200' : 'text-sky-200')}>{hub ? 'Swan hub' : 'Local only'}</h4>
        <span className="text-xs text-slate-400">{items.length} model{items.length === 1 ? '' : 's'}</span>
      </div>
      <p className="mb-3 px-1 text-xs leading-5 text-slate-400">{hub ? 'Registered with Swan Inference when healthy. Your own clients can use these too.' : 'Served to your own clients through the local gateway only. Never registered; hub requests are refused.'}</p>
      {!items.length && <p className="rounded-lg border border-slate-800 p-4 text-center text-sm text-slate-500">Drop a model here</p>}
      <ul className="space-y-2">{items.map((m) => {
        const busy = !!moving[m.id];
        const [label, style] = hub ? hubState(m, reg) : ['Gateway only', 'bg-sky-500/10 text-sky-200'];
        return <li key={m.id} draggable={!busy} onDragStart={(e) => { e.dataTransfer.setData('text/plain', m.id); e.dataTransfer.effectAllowed = 'move'; }}
          className={'min-w-0 rounded-lg border border-slate-800 bg-slate-950/60 p-3 ' + (busy ? 'opacity-60' : 'cursor-grab active:cursor-grabbing hover:border-slate-600')}>
          <div className="flex flex-wrap items-start justify-between gap-2">
            <span className="min-w-0 break-all font-mono text-sm text-white"><span aria-hidden className="mr-1.5 select-none text-slate-500">⠿</span>{m.id}</span>
            <span className={'shrink-0 rounded-full px-2.5 py-0.5 text-xs font-medium ' + style}>{busy ? 'Moving…' : label}</span>
          </div>
          <div className="mt-2 flex flex-wrap items-center justify-between gap-2">
            <span className="min-w-0 break-all font-mono text-xs text-slate-400">{hub ? m.endpoint : m.local_endpoint || m.endpoint}</span>
            <button type="button" disabled={busy} onClick={() => void move(m, hub ? 'local' : 'hub')}
              className="min-h-9 shrink-0 rounded-lg border border-slate-700 px-2.5 text-xs text-slate-200 hover:bg-slate-800 focus-visible:outline focus-visible:outline-sky-400 disabled:opacity-50">
              {hub ? 'Move to local only →' : '← Offer to hub'}
            </button>
          </div>
        </li>;
      })}</ul>
    </div>;
  };

  return <section aria-labelledby="placement-heading" className="rounded-xl border border-slate-700 bg-slate-900/60 p-4 sm:p-5">
    <h3 id="placement-heading" className="text-lg font-semibold text-white">Hub or local only</h3>
    <p className="mt-1 text-sm leading-6 text-slate-400">Drag a model between the columns, or use its button, to choose whether Swan Inference can send it requests. Saved to models.json and config.toml, so it holds across restarts.</p>
    {error && <p role="alert" className="mt-3 break-words text-sm text-amber-200">{error}</p>}
    <div className="mt-4 grid items-start gap-4 lg:grid-cols-2">{column('hub')}{column('local')}</div>
  </section>;
}
