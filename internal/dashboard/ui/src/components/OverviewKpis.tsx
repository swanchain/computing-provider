import type { ConnectionStatus, EarningsSeries, HubModelView, PeerNode, UsageSeries } from '../types';

/**
 * Four numbers that answer the morning question — is it working, is it
 * earning — across every machine the overview covers. Each says where it
 * came from, because a platform figure and a local count are different claims.
 */
interface Props {
  window_: string;
  scope: 'node' | 'all';
  status?: ConnectionStatus | null;
  peers?: PeerNode[];
  earnings?: EarningsSeries | null;
  usage?: UsageSeries | null;
  hub?: HubModelView | null;
}

const usd = new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD', minimumFractionDigits: 2, maximumFractionDigits: 4 });

function compact(v: number) {
  if (v >= 1_000_000) return `${(v / 1_000_000).toFixed(1)}M`;
  if (v >= 10_000) return `${(v / 1_000).toFixed(1)}k`;
  return v.toLocaleString();
}

function Tile({ label, value, note, tone = 'text-white' }: { label: string; value: string; note: string; tone?: string }) {
  return (
    <div className="min-w-0 rounded-xl border border-slate-800 bg-slate-900/60 px-4 py-3">
      <p className="text-xs text-slate-400">{label}</p>
      <p className={`mt-1 text-xl font-semibold tabular-nums ${tone}`}>{value}</p>
      <p className="mt-0.5 truncate text-xs text-slate-500" title={note}>{note}</p>
    </div>
  );
}

export function OverviewKpis({ window_, scope, status, peers, earnings, usage, hub }: Props) {
  const all = scope === 'all';
  const shownPeers = all ? (peers ?? []) : [];

  // Earned: the platform's figure when it was read, otherwise this node's estimate.
  const earned = earnings?.total_usd;
  const earnedNote = !earnings
    ? 'loading…'
    : earnings.source === 'platform'
      ? (earnings.subscription_usd ?? 0) > 0 ? `${usd.format(earnings.pay_as_you_go_usd ?? 0)} settled · rest pending` : 'Swan Inference figure'
      : 'this node’s own estimate';

  // Hub requests in the window, from the usage history.
  const hubReq = usage?.totals?.hub?.requests;
  const hubTokens = (usage?.totals?.hub?.tokens_in ?? 0) + (usage?.totals?.hub?.tokens_out ?? 0);
  // Failures as the platform last counted them, across the provider's models.
  const recentOk = (hub?.models ?? []).reduce((n, m) => n + m.recent_success_count, 0);
  const recentFail = (hub?.models ?? []).reduce((n, m) => n + m.recent_failure_count, 0);
  const reqNote = recentOk + recentFail > 0
    ? `${hubReq != null ? `${compact(hubTokens)} tokens · ` : ''}${recentFail === 0 ? 'no failures' : `${recentFail} failed`} recently`
    : hubReq != null ? `${compact(hubTokens)} tokens` : 'loading…';

  // Models on the hub, counted once however many machines serve them.
  const onHub = new Set<string>(status?.hub_registered_models ?? status?.registered_models ?? []);
  for (const p of shownPeers) for (const m of p.hub_registered_models) onHub.add(m);

  // Machines: this node plus each peer that is reachable and connected.
  const machines = 1 + shownPeers.length;
  const down = [
    ...(status && !status.connected ? [status.node_name ?? 'this node'] : []),
    ...shownPeers.filter((p) => p.error || p.connected === false).map((p) => p.name),
  ];
  const online = machines - down.length;

  return (
    <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <Tile label={`Earned · ${window_}`} value={earned == null ? '—' : usd.format(earned)} note={earnedNote} tone={earned ? 'text-emerald-300' : 'text-white'} />
      <Tile label={`Hub requests · ${window_}`} value={hubReq == null ? '—' : compact(hubReq)} note={reqNote} tone={recentFail > 0 && recentFail * 10 >= recentOk + recentFail ? 'text-rose-300' : 'text-white'} />
      <Tile label="Models on the hub" value={String(onHub.size)} note={all && machines > 1 ? `across ${machines} machines` : 'this node'} />
      <Tile
        label={all ? 'Machines' : 'Hub connection'}
        value={all ? `${online} / ${machines}` : status?.connected ? 'Connected' : status ? 'Disconnected' : '—'}
        note={down.length ? `${down.join(', ')} not connected` : all ? 'all connected to the hub' : (status?.node_name ?? '')}
        tone={down.length ? 'text-rose-300' : 'text-white'}
      />
    </div>
  );
}
