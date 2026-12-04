// Which machine a per-machine page shows. Another machine is read through
// this node and is read-only here.
export function MachineTabs({ nodeName, peers, machine, onChange }: { nodeName?: string; peers: string[]; machine: string | null; onChange: (m: string | null) => void }) {
  if (!peers.length) return null;
  const tab = (value: string | null, label: string) => (
    <button
      key={label}
      type="button"
      onClick={() => onChange(value)}
      aria-pressed={machine === value}
      className={`min-h-10 rounded-md px-3 text-sm ${machine === value ? 'bg-slate-700 text-white' : 'text-slate-400 hover:text-slate-200'}`}
    >
      {label}
    </button>
  );
  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
      <div role="group" aria-label="Machine" className="flex flex-wrap rounded-lg border border-slate-700 p-0.5">
        {tab(null, `This node${nodeName ? ` · ${nodeName}` : ''}`)}
        {peers.map((p) => tab(p, p))}
      </div>
      {machine && <p className="text-xs text-slate-400">Read-only here. Change {machine} from its own dashboard.</p>}
    </div>
  );
}
