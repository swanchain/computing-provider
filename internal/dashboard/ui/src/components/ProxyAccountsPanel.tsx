import { createContext, useContext, useState } from 'react';
import { Cell, Pie, PieChart, ResponsiveContainer } from 'recharts';
import type { UsePollingResult } from '../hooks/usePolling';
import { MAX_COLOURED_MODELS, OTHER_COLOUR, OTHER_LABEL, SERIES_COLOURS } from '../lib/modelPalette';
import { api } from '../api/client';
import { accountWideCooldown, isPast, pastBy, pauseCause, providerName, proxyTitle } from '../lib/proxyStatus';
import type { ModelStatus, ProxyAccount, ProxyAccountsReport, ProxyInstance, ProxyQuotaWindow } from '../types';

function dateLabel(value?: string) {
  if (!value || !Number.isFinite(Date.parse(value))) return 'time unknown';
  return new Date(value).toLocaleString([], { month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit', timeZoneName: 'short' });
}

// The proxy learns an account's usage only from the headers on responses it
// relays, so the figure stops moving whenever this proxy is idle — while the
// same account can still be used elsewhere. Past this age it is flagged.
const QUOTA_STALE_MS = 30 * 60 * 1000;

function ageLabel(value?: string) {
  const ms = value ? Date.now() - Date.parse(value) : NaN;
  if (!Number.isFinite(ms)) return 'time unknown';
  const mins = Math.max(0, Math.floor(ms / 60000));
  if (mins < 1) return 'just now';
  if (mins < 60) return mins + 'm ago';
  const hours = Math.floor(mins / 60);
  if (hours < 48) return hours + 'h ' + (mins % 60) + 'm ago';
  return Math.floor(hours / 24) + 'd ago';
}

function quotaStale(value?: string) {
  const t = value ? Date.parse(value) : NaN;
  return !Number.isFinite(t) || Date.now() - t > QUOTA_STALE_MS;
}

function compactCount(n: number) {
  return new Intl.NumberFormat(undefined, { notation: 'compact', maximumFractionDigits: 1 }).format(n);
}

function WindowBar({ w, stale }: { w: ProxyQuotaWindow; stale: boolean }) {
  const pct = Math.max(0, Math.min(100, w.used_percent));
  // A window that has reset since the report says nothing about the current one.
  if (stale && w.reset_at && isPast(w.reset_at)) return <div className="min-w-0 text-sm">
    <p className="text-slate-300">{w.label} usage</p>
    <p className="mt-1 text-xs text-slate-400">Reset {dateLabel(w.reset_at)}, after the last report. Current usage is unknown until this account serves a request.</p>
  </div>;
  return <div className="min-w-0">
    <div className="mb-1 flex flex-wrap justify-between gap-x-3 text-sm">
      <span className="text-slate-300">{w.label} usage</span>
      <span className={pct >= 90 ? 'text-amber-200' : 'text-slate-200'}>{stale ? 'at least ' : ''}{pct.toFixed(0)}% used{pct >= 90 ? ' · near limit' : ''}</span>
    </div>
    <div role="meter" aria-label={w.label + ' usage'} aria-valuemin={0} aria-valuemax={100} aria-valuenow={pct} className="h-2 overflow-hidden rounded bg-slate-700">
      <div className={'h-full ' + (pct >= 90 ? 'bg-amber-400' : 'bg-emerald-400') + (stale ? ' opacity-50' : '')} style={{ width: pct + '%' }} />
    </div>
    {w.reset_at && <p className="mt-1 text-xs text-slate-400">Resets {dateLabel(w.reset_at)}</p>}
  </div>;
}

// The split covers the last 24 hours, or since the node started counting if
// that is more recent. An older node reports no window: its counts are since
// requests_since.
function windowIsFullDay(inst: ProxyInstance) {
  return !!inst.requests_window_start && inst.requests_window_start !== inst.requests_since;
}

function windowLabel(inst: ProxyInstance) {
  if (windowIsFullDay(inst)) return 'in the last 24 h';
  return inst.requests_since ? 'since ' + dateLabel(inst.requests_since) : 'so far';
}

function accountRequests(a: ProxyAccount) {
  return (a.requests?.success ?? 0) + (a.requests?.failed ?? 0);
}

// An API key is not an auth file, so the proxy reports no status for it; its
// last request through the usage queue is the only evidence it works.
function apiKeyStatus(a: ProxyAccount): [string, boolean] {
  const r = a.requests;
  if (!r) return ['No requests yet', false];
  if (r.last_failed) return ['Last request failed' + (r.last_status ? ' (HTTP ' + r.last_status + ')' : ''), true];
  return ['Serving', false];
}

// Switching a sign-in on or off, and removing it. The proxy is changed
// directly: turning one off or removing it asks first and says what it leaves
// the proxy with; turning one back on does not need asking.
function useAccountActions(a: ProxyAccount, endpoint: string, othersEnabled: number, onChanged: () => void) {
  const [busy, setBusy] = useState<'' | 'status' | 'remove'>('');
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const file = a.file;
  const who = `${providerName(a.provider)} sign-in ${a.account}`;
  const lastOne = !a.disabled && othersEnabled === 0
    ? `\n\nThis is the last enabled ${providerName(a.provider)} account on this proxy. Requests for its models will fail until another account is switched on.`
    : '';
  const run = async (kind: 'status' | 'remove', action: () => Promise<string>) => {
    setBusy(kind); setError(''); setNotice('');
    try { setNotice(await action()); onChanged(); }
    catch (e) { setError(e instanceof Error ? e.message : String(e)); }
    finally { setBusy(''); }
  };
  const toggle = () => {
    if (!file || busy) return;
    if (!a.disabled && !window.confirm(`Switch off the ${who}? The proxy stops using it until you switch it back on.${lastOne}`)) return;
    void run('status', async () => { await api.setProxyAccountDisabled(endpoint, file, !a.disabled); return ''; });
  };
  const remove = () => {
    if (!file || busy) return;
    if (!window.confirm(`Remove the ${who} from this proxy? Its auth file is copied to proxy-removed/ in the node's config directory first; putting it back needs that copy or a new sign-in. To stop using it for now, switch it off instead.${lastOne}`)) return;
    void run('remove', async () => { const r = await api.removeProxyAccount(endpoint, file); return 'Removed. Copy kept at ' + r.backup; });
  };
  return { file, busy, error, notice, toggle, remove };
}

// An on/off switch. While a change is in flight it shows the state being
// switched to, so the control does not snap back before the next refresh.
function AccountSwitch({ on, busy, label, onToggle }: { on: boolean; busy: boolean; label: string; onToggle: () => void }) {
  const shown = busy ? !on : on;
  return <button type="button" role="switch" aria-checked={shown} aria-label={label} title={shown ? 'On — click to switch off' : 'Off — click to switch on'} onClick={onToggle} disabled={busy}
    className="inline-flex min-h-10 items-center gap-2 rounded-full focus-visible:outline focus-visible:outline-sky-400 disabled:cursor-wait">
    <span className={'relative inline-flex h-6 w-11 shrink-0 items-center rounded-full transition-colors ' + (shown ? 'bg-emerald-500' : 'bg-slate-600') + (busy ? ' opacity-60' : '')}>
      <span className={'inline-block h-5 w-5 rounded-full bg-white shadow transition-transform ' + (shown ? 'translate-x-5' : 'translate-x-0.5')} />
    </span>
    <span className="w-7 text-left text-xs font-medium text-slate-300">{shown ? 'On' : 'Off'}</span>
  </button>;
}

// True while another machine's proxies are shown: its sign-ins are listed
// without the switches, which act on this node's proxies only.
const ReadOnly = createContext(false);

function Account({ a, modelIds, endpoint, othersEnabled, onChanged }: { a: ProxyAccount; modelIds: string[]; endpoint: string; othersEnabled: number; onChanged: () => void }) {
  const apiKey = a.kind === 'api_key';
  const expired = isPast(a.expires);
  const unavailable = accountWideCooldown(a);
  const cause = pauseCause(a);
  const claude = a.provider === 'claude' || a.provider === 'anthropic';
  const stale = quotaStale(a.quota_observed_at);
  const [keyStatus, keyFailing] = apiKeyStatus(a);
  const status = a.disabled ? 'Switched off' : apiKey ? keyStatus : expired ? 'Check sign-in' : unavailable ? 'Temporarily unavailable' : a.status === 'active' ? 'Signed in' : a.status || 'Status unknown';
  const live = useAccountActions(a, endpoint, othersEnabled, onChanged);
  const readOnly = useContext(ReadOnly);
  const actions = readOnly ? { ...live, file: undefined } : live;
  // Long expired: not just a token the proxy has not refreshed yet. A switched
  // off sign-in is not refreshed at all, so its token lapsing within hours is
  // normal; a day past it is a sign-in that has gone stale.
  const longExpired = !apiKey && pastBy(a.expires, 24 * 3600 * 1000);
  const style = a.disabled ? 'bg-slate-800 text-slate-400' : (apiKey ? keyFailing : expired || unavailable) ? 'bg-amber-500/10 text-amber-200' : apiKey && !a.requests ? 'bg-slate-800 text-slate-300' : 'bg-emerald-500/10 text-emerald-200';
  return <li className="min-w-0 p-4 sm:p-5">
    <div className="flex flex-wrap items-start justify-between gap-3">
      <div className="min-w-0">
        <h4 className="text-base font-semibold text-white">{providerName(a.provider)}{apiKey && <span className="ml-2 rounded bg-slate-800 px-1.5 py-0.5 align-middle text-xs font-normal text-slate-300">API key</span>}</h4>
        <p className="mt-1 break-all text-sm text-slate-300">{a.account}</p>
        {a.plan && <p className="mt-1 break-words text-xs text-slate-400">Plan: {a.plan.replace(/_/g, ' ')}</p>}
      </div>
      <div className="flex items-center gap-3">
        {longExpired && <span className="rounded-full bg-amber-500/10 px-3 py-1 text-xs font-medium text-amber-200" title={'Access token expired ' + dateLabel(a.expires)}>⚠ Expired</span>}
        <span className={'rounded-full px-3 py-1 text-xs font-medium ' + style}>{status}</span>
        {actions.file && <AccountSwitch on={!a.disabled} busy={actions.busy === 'status'} label={`${providerName(a.provider)} ${a.account}`} onToggle={actions.toggle} />}
      </div>
    </div>
    {!a.disabled && apiKey && <div className="mt-4 text-sm leading-6 text-slate-400">
      <p>Billed per token, not against a subscription limit.{claude && <> <a className="text-sky-300 underline underline-offset-4" href="https://console.anthropic.com/usage" target="_blank" rel="noreferrer">View usage in Claude Console ↗</a></>}</p>
      {a.requests?.last_failed && (a.requests.last_status === 401 || a.requests.last_status === 403) && <p className="mt-2 text-amber-200">The provider rejected this key. Requests given to it are retried on another credential, so nothing is billed to it until the key is replaced.</p>}
    </div>}
    {!a.disabled && !apiKey && <div className="mt-4">
      {a.windows.length ? <div className="grid gap-4 xl:grid-cols-2">{a.windows.map((w) => <WindowBar key={w.label} w={w} stale={stale} />)}</div> :
        <p className="text-sm leading-6 text-slate-400">{claude ? <>Subscription usage isn’t available here. <a className="text-sky-300 underline underline-offset-4" href="https://claude.ai/settings/usage" target="_blank" rel="noreferrer">View usage in Claude ↗</a></> : a.provider === 'codex' ? 'Usage has not been reported yet. It appears after this account serves a request.' : 'This provider does not report subscription usage to the proxy.'}</p>}
      {a.windows.length > 0 && (stale
        ? <p className="mt-2 text-xs leading-5 text-amber-200">⚠ Usage last reported {ageLabel(a.quota_observed_at)} ({dateLabel(a.quota_observed_at)}). It updates only when this proxy serves a request, so any use of this account elsewhere since then is not counted.</p>
        : <p className="mt-2 text-xs text-slate-400">Usage last reported {ageLabel(a.quota_observed_at)} ({dateLabel(a.quota_observed_at)})</p>)}
    </div>}
    {!!a.cooldowns.length && <div className="mt-4 rounded-lg border border-amber-800/50 bg-amber-950/20 p-3">
      <p className="text-sm font-medium text-amber-200">{unavailable ? 'Paused by the proxy' : 'Model restrictions'}{cause && ' · ' + cause}</p>
      <ul className="mt-2 space-y-2 text-sm text-amber-100">
        {a.cooldowns.map((c, i) => {
          const listed = !c.model || modelIds.some((id) => id === c.model || id.split('/').slice(1).join('/') === c.model);
          return <li key={i}><p className="break-words">{c.model || 'All models'} · {c.reason === 'quota' ? 'quota blocked' : c.reason?.replace(/_/g, ' ') || 'temporarily restricted'}</p>
            {!listed && <p className="mt-1 text-xs text-slate-300">No matching configured model ID. Check the full model list under Token consumption.</p>}
            <p className="mt-1 text-xs text-slate-400">Proxy retry: {dateLabel(c.retry_at)}</p></li>;
        })}
      </ul>
    </div>}
    {longExpired && a.disabled && <p className="mt-3 text-sm text-amber-200">Access token expired {dateLabel(a.expires)}. Switching it on makes the proxy try to renew it; if that fails, sign in again or remove it.</p>}
    {expired && !a.disabled && <p className="mt-3 text-sm text-amber-200">Stored access token has expired. Check whether automatic renewal is working; sign in again if requests fail.</p>}
    <details className="mt-3 text-sm text-slate-400">
      <summary className="min-h-10 cursor-pointer py-2 focus-visible:outline focus-visible:outline-sky-400">Account details</summary>
      <div className="space-y-2 border-t border-slate-800 pt-3">
        {apiKey ? <p>{(a.requests?.success ?? 0).toLocaleString()} successful / {(a.requests?.failed ?? 0).toLocaleString()} failed requests · since this node started counting</p>
          : <p>{a.success.toLocaleString()} successful / {a.failed.toLocaleString()} failed requests · since proxy restart</p>}
        {a.file && <p className="break-all">Auth file <span className="font-mono text-xs text-slate-300">{a.file}</span></p>}
        {a.priority !== undefined && <p>Routing priority {a.priority}</p>}
        {a.expires && !a.disabled && <p>Access token {expired ? 'expired' : 'expires'} {dateLabel(a.expires)}. Automatic renewal is handled by the proxy.</p>}
        {a.status_message && <p className="break-words">{a.status_message}</p>}
      </div>
    </details>
    {actions.file && <div className="mt-3">
      <button type="button" onClick={actions.remove} disabled={!!actions.busy} className="min-h-10 rounded-lg border border-red-900/70 px-3 text-sm text-red-200 hover:bg-red-950/40 focus-visible:outline focus-visible:outline-sky-400 disabled:opacity-50">{actions.busy === 'remove' ? 'Removing…' : 'Remove'}</button>
      {actions.error && <p role="alert" className="mt-2 break-words text-sm text-amber-200">{actions.error}</p>}
      {actions.notice && <p role="status" className="mt-2 break-all text-sm text-emerald-200">{actions.notice}</p>}
    </div>}
  </li>;
}

// How the proxy shares requests among one provider's credentials: it uses the
// highest priority tier with a usable credential and rotates within it, so
// credentials in a lower tier take requests only while every higher one is
// unavailable. Under weighted round-robin each credential in the tier takes a
// share in proportion to its weight.
function RequestSplit({ inst, onChanged }: { inst: ProxyInstance; onChanged: () => void }) {
  const byProvider = new Map<string, ProxyAccount[]>();
  for (const a of inst.accounts) {
    if (a.disabled || !a.provider) continue;
    byProvider.set(a.provider, [...(byProvider.get(a.provider) ?? []), a]);
  }
  const pools = [...byProvider.entries()].filter(([, list]) => list.length > 1);
  if (!pools.length) return null;
  const weighted = inst.routing_strategy === 'weighted-round-robin';
  return <div className="space-y-4 border-b border-slate-800 p-4 sm:p-5">
    {pools.map(([provider, list]) => {
      const priorities = [...new Set(list.map((a) => a.priority ?? 0))].sort((x, y) => y - x);
      const balanced = priorities.length === 1;
      const total = list.reduce((s, a) => s + accountRequests(a), 0);
      const lifetime = list.reduce((s, a) => s + (a.requests?.total_success ?? 0) + (a.requests?.total_failed ?? 0), 0);
      const shares = targetShares(list, weighted);
      return <div key={provider} className="min-w-0">
        <div className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1">
          <h4 className="text-sm font-semibold text-white">{providerName(provider)} · request split{inst.requests_window_start ? ' · ' + (windowIsFullDay(inst) ? 'last 24 h' : 'since ' + dateLabel(inst.requests_since)) : ''}</h4>
          <span className={'text-xs ' + (balanced ? 'text-emerald-200' : 'text-amber-200')}>{!balanced ? 'Overflow · lower priority used only when higher is unavailable' : weighted ? 'Weighted · ' + list.length + ' credentials' : 'Balanced · rotates across ' + list.length + ' credentials'}</span>
        </div>
        {total > 0 && <SplitBar label="Actual" values={list.map((a) => accountRequests(a) / total * 100)} />}
        {balanced && <SplitBar label="Target" values={shares} dim />}
        <ul className="mt-2 space-y-1 text-xs">
          {list.map((a, i) => <li key={a.account} className="flex items-start gap-2">
            <span className="mt-0.5 block h-2.5 w-2.5 shrink-0 rounded-sm" style={{ background: SERIES_COLOURS[i % SERIES_COLOURS.length] }} />
            <span className="min-w-0 flex-1 break-all text-slate-300">{a.account}{!balanced && <span className="ml-2 text-slate-400">priority {a.priority ?? 0}</span>}</span>
            <span className="shrink-0 tabular-nums text-slate-300" title="Share of requests in this window">{total ? ((accountRequests(a) / total) * 100).toFixed(0) + '%' : '—'}</span>
            {balanced && <span className="w-16 shrink-0 text-right tabular-nums text-slate-400" title="Target share">target {shares[i].toFixed(0)}%</span>}
            <span className="w-24 shrink-0 text-right tabular-nums text-slate-400">{accountRequests(a).toLocaleString()} req{a.requests?.failed ? ' · ' + a.requests.failed + ' failed' : ''}</span>
          </li>)}
        </ul>
        <p className="mt-2 text-xs text-slate-400">{(total ? 'Upstream attempts ' : 'No requests ') + windowLabel(inst) + (total ? ', failed attempts included.' : '.')}{lifetime > total ? ' ' + lifetime.toLocaleString() + ' since ' + dateLabel(inst.requests_since) + '.' : ''}</p>
        {balanced && <SplitEditor inst={inst} provider={provider} list={list} shares={shares} weighted={weighted} onChanged={onChanged} />}
      </div>;
    })}
  </div>;
}

// The share each credential is meant to take: by weight under weighted
// round-robin (an unset weight counts as 1), evenly otherwise.
function targetShares(list: ProxyAccount[], weighted: boolean) {
  const w = list.map((a) => (weighted ? Math.max(a.weight ?? 1, 0) : 1));
  const sum = w.reduce((s, x) => s + x, 0) || 1;
  return w.map((x) => (x / sum) * 100);
}

function SplitBar({ label, values, dim }: { label: string; values: number[]; dim?: boolean }) {
  return <div className="mt-2 flex items-center gap-2">
    <span className="w-12 shrink-0 text-xs text-slate-400">{label}</span>
    <div className="flex h-2 min-w-0 flex-1 overflow-hidden rounded bg-slate-700" aria-hidden="true">
      {values.map((v, i) => <div key={i} className={'h-full' + (dim ? ' opacity-70' : '')} style={{ width: v + '%', background: SERIES_COLOURS[i % SERIES_COLOURS.length] }} />)}
    </div>
  </div>;
}

// Sets each credential's share. The percentages are sent as the weights, so
// the proxy's own figures read back as the same numbers. Only sign-ins carry
// a weight this node can set; a pool with an API key in it is left as is.
function SplitEditor({ inst, provider, list, shares, weighted, onChanged }: { inst: ProxyInstance; provider: string; list: ProxyAccount[]; shares: number[]; weighted: boolean; onChanged: () => void }) {
  const readOnly = useContext(ReadOnly);
  const [draft, setDraft] = useState<number[] | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  if (readOnly || !inst.routing_strategy) return null;
  const files = list.map((a) => a.file);
  if (files.some((f) => !f)) return <p className="mt-2 text-xs text-slate-500">The split cannot be set here while an API key shares this pool.</p>;
  const name = providerName(provider);
  if (!draft) {
    return <div className="mt-2 flex flex-wrap items-center gap-2">
      <button type="button" onClick={() => { setError(''); setDraft(roundToHundred(shares)); }} className="min-h-10 rounded-lg border border-slate-600 px-3 text-xs font-medium text-slate-200 hover:bg-slate-800 focus-visible:outline focus-visible:outline-sky-400">Set split…</button>
      {!weighted && <span className="text-xs text-slate-500">The proxy rotates evenly today.</span>}
    </div>;
  }
  const sum = draft.reduce((s, x) => s + x, 0);
  const valid = draft.every((x) => Number.isInteger(x) && x >= 1 && x <= 100) && sum === 100;
  const save = async () => {
    if (!valid || busy) return;
    const strategyNote = weighted ? '' : `\n\nThis switches the proxy at ${inst.endpoint} to weighted round-robin. Credentials of other providers on it keep an equal share unless you set one.`;
    if (!window.confirm(`Set the ${name} split to ${list.map((a, i) => a.account + ' ' + draft[i] + '%').join(', ')}?${strategyNote}`)) return;
    setBusy(true); setError('');
    try {
      const weights: Record<string, number> = {};
      list.forEach((a, i) => { weights[a.file as string] = draft[i]; });
      await api.setProxyAccountWeights(inst.endpoint, weights);
      setDraft(null);
      onChanged();
    } catch (e) { setError(e instanceof Error ? e.message : String(e)); }
    finally { setBusy(false); }
  };
  return <div className="mt-3 rounded-lg border border-slate-700 bg-slate-950/40 p-3">
    <SplitBar label="New" values={draft.map((x) => (sum ? (x / sum) * 100 : 0))} />
    <ul className="mt-2 space-y-2">
      {list.map((a, i) => <li key={a.account} className="flex items-center gap-2 text-xs">
        <span className="block h-2.5 w-2.5 shrink-0 rounded-sm" style={{ background: SERIES_COLOURS[i % SERIES_COLOURS.length] }} />
        <label htmlFor={'split-' + provider + '-' + i} className="min-w-0 flex-1 break-all text-slate-300">{a.account}</label>
        <input type="range" min={1} max={99} value={draft[i]} aria-hidden="true" tabIndex={-1}
          onChange={(e) => setDraft(rebalance(draft, i, Number(e.target.value)))} className="hidden w-32 accent-sky-400 sm:block" />
        <input id={'split-' + provider + '-' + i} type="number" inputMode="numeric" min={1} max={100} step={1} value={draft[i]} aria-label={a.account + ' share, percent'}
          onChange={(e) => { const next = [...draft]; next[i] = Math.round(Number(e.target.value)); setDraft(next); }}
          className="min-h-10 w-16 rounded border border-slate-600 bg-slate-900 px-2 text-right tabular-nums text-white focus-visible:outline focus-visible:outline-sky-400" />
        <span className="text-slate-400">%</span>
      </li>)}
    </ul>
    <p className={'mt-2 text-xs ' + (valid ? 'text-slate-400' : 'text-amber-200')}>{sum === 100 ? 'Each share from 1 to 100%. ' : `Shares add up to ${sum}%; they must add up to 100%. `}Quotas and cooldowns still move requests to the others while a credential is unavailable.</p>
    {error && <p role="alert" className="mt-2 break-words text-xs text-amber-200">{error}</p>}
    <div className="mt-3 flex flex-wrap gap-2">
      <button type="button" onClick={() => void save()} disabled={!valid || busy} className="min-h-10 rounded-lg bg-sky-600 px-3 text-xs font-medium text-white hover:bg-sky-500 focus-visible:outline focus-visible:outline-sky-300 disabled:cursor-not-allowed disabled:opacity-50">{busy ? 'Saving…' : 'Save split'}</button>
      <button type="button" onClick={() => setDraft(roundToHundred(list.map(() => 100 / list.length)))} disabled={busy} className="min-h-10 rounded-lg border border-slate-600 px-3 text-xs text-slate-200 hover:bg-slate-800 focus-visible:outline focus-visible:outline-sky-400">Even</button>
      <button type="button" onClick={() => { setDraft(null); setError(''); }} disabled={busy} className="min-h-10 rounded-lg px-3 text-xs text-slate-300 hover:bg-slate-800 focus-visible:outline focus-visible:outline-sky-400">Cancel</button>
    </div>
  </div>;
}

// Whole percentages that add up to 100, at least 1 each.
function roundToHundred(values: number[]) {
  const floors = values.map((v) => Math.max(1, Math.floor(v)));
  let rest = 100 - floors.reduce((s, x) => s + x, 0);
  const order = values.map((v, i) => [v - Math.floor(v), i] as const).sort((a, b) => b[0] - a[0]);
  for (let k = 0; rest > 0 && k < order.length * 100; k++, rest--) floors[order[k % order.length][1]]++;
  for (let k = 0; rest < 0 && k < order.length * 100; k++) {
    const i = order[order.length - 1 - (k % order.length)][1];
    if (floors[i] > 1) { floors[i]--; rest++; }
  }
  return floors;
}

// Moving one slider takes the difference from the others in proportion, so
// the total stays at 100.
function rebalance(draft: number[], index: number, value: number) {
  const others = draft.map((x, i) => (i === index ? 0 : x));
  const othersSum = others.reduce((s, x) => s + x, 0);
  const left = 100 - value;
  const next = draft.map((_, i) => (i === index ? value : othersSum ? (others[i] / othersSum) * left : left / (draft.length - 1)));
  const fixed = roundToHundred(next);
  if (fixed[index] !== value) {
    // Rounding may have nudged the one being dragged; put it back and take
    // the difference from the largest other share.
    const diff = fixed[index] - value;
    fixed[index] = value;
    const j = fixed.reduce((best, x, i) => (i !== index && x > fixed[best] ? i : best), index === 0 ? 1 : 0);
    fixed[j] = Math.max(1, fixed[j] + diff);
  }
  return fixed;
}

function Instance({ inst, onChanged }: { inst: ProxyInstance; onChanged: () => void }) {
  const hub = inst.roles.includes('hub');
  const local = inst.roles.includes('local');
  const title = proxyTitle(inst);
  const enabled = inst.accounts.filter((a) => !a.disabled);
  const disabled = inst.accounts.filter((a) => a.disabled);
  const othersEnabled = (a: ProxyAccount) => enabled.filter((o) => o !== a && o.provider === a.provider).length;
  return <section className="min-w-0 overflow-hidden rounded-xl border border-slate-700 bg-slate-900/60">
    <div className="border-b border-slate-800 bg-slate-800/40 p-4 sm:p-5">
      <div className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1">
        <h3 className="text-lg font-semibold text-white">{title}</h3>
        <span className="break-all font-mono text-xs text-sky-200">{inst.endpoint}</span>
      </div>
      <p className="mt-1 text-sm text-slate-300">{hub && local ? 'Serves hub requests and your own clients.' : hub ? 'Serves requests routed by Swan Inference.' : 'Serves your own clients through the client gateway.'}</p>
      <p className="mt-3 text-sm text-slate-300">{enabled.length} enabled account{enabled.length === 1 ? '' : 's'} · {inst.models.length} configured models</p>
      <div className="mt-4 border-t border-slate-700 pt-4 text-sm">
        <p className="text-xs text-slate-400">Last 24 hours · {inst.measured_24h ? compactCount(inst.tokens_in_24h) + ' input / ' + compactCount(inst.tokens_out_24h) + ' output tokens' : 'token usage not measured yet'}</p>
      </div>
    </div>
    {inst.error ? <p role="alert" className="break-words p-5 text-sm text-amber-200">Account status unavailable: {inst.error}</p> : <>
      {!inst.accounts.length && <p className="p-5 text-sm text-amber-200">No accounts configured. Requests through this proxy will fail.</p>}
      {!!inst.accounts.length && !enabled.length && <p className="p-5 text-sm text-amber-200">All accounts are disabled. This proxy cannot serve requests.</p>}
      <RequestSplit inst={inst} onChanged={onChanged} />
      <ul className="divide-y divide-slate-800">{enabled.map((a) => <Account key={a.provider + ':' + (a.file ?? a.account)} a={a} modelIds={inst.models} endpoint={inst.endpoint} othersEnabled={othersEnabled(a)} onChanged={onChanged} />)}</ul>
      {!!disabled.length && <div className="border-t border-slate-800">
        <p className="px-5 pt-3 text-xs font-medium uppercase tracking-wide text-slate-500">Switched off · {disabled.length}</p>
        <ul className="divide-y divide-slate-800 bg-slate-950/30">{disabled.map((a) => <Account key={a.provider + ':' + (a.file ?? a.account)} a={a} modelIds={inst.models} endpoint={inst.endpoint} othersEnabled={othersEnabled(a)} onChanged={onChanged} />)}</ul>
      </div>}
    </>}
  </section>;
}

interface UsageRow { model: string; tokensIn: number; tokensOut: number; total: number; configured: boolean }

function usageRows(inst: ProxyInstance): UsageRow[] {
  const usage = new Map((inst.model_usage_24h ?? []).filter((r) => r.measured_24h).map((r) => [r.model, r]));
  const configured = new Set(inst.models);
  return [...new Set([...inst.models, ...usage.keys()])].map((model) => {
    const r = usage.get(model);
    const tokensIn = r?.tokens_in_24h ?? 0;
    const tokensOut = r?.tokens_out_24h ?? 0;
    return { model, tokensIn, tokensOut, total: tokensIn + tokensOut, configured: configured.has(model) };
  }).sort((a, b) => b.total - a.total || a.model.localeCompare(b.model));
}

function UsagePie({ inst }: { inst: ProxyInstance }) {
  const [active, setActive] = useState<string | null>(null);
  const title = proxyTitle(inst);
  const rows = usageRows(inst);
  const used = rows.filter((r) => r.total > 0);
  // Ranked within this proxy: the two proxies serve different mixes, and a
  // shared ranking left most of one chart in Other. Past the palette's four
  // hues the rest fold into Other, as on the earnings charts.
  const colours = new Map<string, string>(used.slice(0, MAX_COLOURED_MODELS).map((r, i) => [r.model, SERIES_COLOURS[i]]));
  const slices = used.filter((r) => colours.has(r.model)).map((r) => ({ name: r.model, value: r.total, fill: colours.get(r.model)! }));
  const otherTotal = used.filter((r) => !colours.has(r.model)).reduce((s, r) => s + r.total, 0);
  if (otherTotal > 0) slices.push({ name: OTHER_LABEL, value: otherTotal, fill: OTHER_COLOUR });
  const total = used.reduce((s, r) => s + r.total, 0);
  return <section className="min-w-0 rounded-xl border border-slate-700 bg-slate-900/60 p-4">
    <div className="flex flex-wrap items-baseline justify-between gap-x-3">
      <h3 className="text-base font-semibold text-white">{title}</h3>
      <p className="text-xs text-slate-400">{inst.measured_24h ? compactCount(inst.tokens_in_24h) + ' in / ' + compactCount(inst.tokens_out_24h) + ' out' : 'not measured yet'}</p>
    </div>
    {inst.model_usage_24h === undefined ? <p className="mt-3 text-xs text-slate-400">Per-model counts are available after updating this provider.</p> : !total ? <p className="mt-3 text-sm text-slate-400">No tokens through this proxy in the last 24 hours.</p> :
      <div className="mt-3 flex flex-col gap-4 sm:flex-row sm:items-center">
        <div className="relative h-36 w-36 shrink-0 self-center">
          <ResponsiveContainer width="100%" height="100%">
            <PieChart>
              <Pie data={slices} dataKey="value" nameKey="name" innerRadius="60%" outerRadius="100%" paddingAngle={1} stroke="none" isAnimationActive={false}
                onMouseEnter={(_, i) => setActive(slices[i]?.name ?? null)} onMouseLeave={() => setActive(null)}>
                {slices.map((s) => <Cell key={s.name} fill={s.fill} opacity={active === null || active === s.name ? 1 : 0.35} />)}
              </Pie>
            </PieChart>
          </ResponsiveContainer>
          <div className="pointer-events-none absolute inset-0 flex flex-col items-center justify-center">
            <span className="text-lg font-semibold tabular-nums text-white">{compactCount(total)}</span>
            <span className="text-[11px] text-slate-400">tokens</span>
          </div>
        </div>
        <ul className="min-w-0 flex-1 space-y-1">
          {slices.map((s) => <li key={s.name} onMouseEnter={() => setActive(s.name)} onMouseLeave={() => setActive(null)}
            className={'flex items-start gap-2 rounded px-1 py-0.5 text-xs ' + (active === s.name ? 'bg-slate-800' : '')}>
            <span className="mt-0.5 block h-2.5 w-2.5 shrink-0 rounded-sm" style={{ background: s.fill }} />
            <span className="min-w-0 flex-1 break-all font-mono text-slate-300">{s.name === OTHER_LABEL ? OTHER_LABEL + ' (' + (used.length - slices.length + 1) + ' models)' : s.name}</span>
            <span className="shrink-0 tabular-nums text-slate-300">{((s.value / total) * 100).toFixed(1)}%</span>
            <span className="w-14 shrink-0 text-right tabular-nums text-slate-400">{compactCount(s.value)}</span>
          </li>)}
        </ul>
      </div>}
    {!!rows.length && <details className="mt-3 text-xs">
      <summary className="min-h-10 cursor-pointer py-2 text-slate-400 focus-visible:outline focus-visible:outline-sky-400">All {rows.length} models · input / output</summary>
      <table className="w-full border-t border-slate-800">
        <tbody>{rows.map((r) => <tr key={r.model} className="border-b border-slate-800/70">
          <td className="break-all py-1.5 pr-2 font-mono text-slate-300">{r.model}{!r.configured && <span className="ml-2 font-sans text-slate-400">not configured here</span>}</td>
          <td className="whitespace-nowrap py-1.5 text-right tabular-nums text-slate-400">{r.total ? compactCount(r.tokensIn) + ' / ' + compactCount(r.tokensOut) : '—'}</td>
        </tr>)}</tbody>
      </table>
    </details>}
  </section>;
}

// Gateway backends are not probed; their status is the last request the local
// gateway sent them.
function localBackendLabel(health?: string): string {
  if (health === 'healthy') return 'last request answered';
  if (health === 'unreachable') return 'last request failed';
  return 'no requests yet';
}

export function ProxyUsageCharts({ instances }: { instances: ProxyInstance[] }) {
  return <div>
    <div className="mb-3 flex flex-wrap items-baseline justify-between gap-x-3">
      <h3 className="text-base font-semibold text-white">Token consumption by model</h3>
      <p className="text-xs text-slate-400">Last 24 hours · all clients through each proxy · separate from subscription limits</p>
    </div>
    <div className={'grid items-start gap-5 ' + (instances.length > 1 ? 'lg:grid-cols-2' : '')}>{instances.map((inst) => <UsagePie key={inst.endpoint} inst={inst} />)}</div>
  </div>;
}

export function ProxyRoutingPanel({ models }: { models: ModelStatus[] }) {
  const split = models.filter((m) => m.local_endpoint || m.local_only).sort((a, b) => Number(!!b.local_only) - Number(!!a.local_only) || a.id.localeCompare(b.id));
  return <details className="rounded-xl border border-slate-700 bg-slate-900/60">
    <summary className="min-h-12 cursor-pointer p-4 text-base font-semibold text-white focus-visible:outline focus-visible:outline-sky-400">Model routing · {split.length} models with local routing</summary>
    <div className="border-t border-slate-800 p-4">
      <p className="mb-4 text-sm leading-6 text-slate-400">The client gateway forwards your requests to these backends. Reachability confirms a responding endpoint; it does not confirm remaining account quota.</p>
      {!split.length && <p className="text-sm text-slate-400">No separate local routes configured. Models use their standard endpoint for both hub and client requests.</p>}
      <div className="grid gap-3 lg:grid-cols-2">{split.map((m) => <article key={m.id} className="min-w-0 rounded-lg border border-slate-800 bg-slate-950/40 p-4">
        <h4 className="break-words text-sm font-medium text-white">{m.id}</h4>
        <p className={'mt-2 text-xs ' + (m.local_only ? 'text-sky-300' : 'text-slate-300')}>{m.local_only ? 'Local only · not registered to hub' : 'Hub and local routing configured'}</p>
        <dl className="mt-3 space-y-3 text-sm">
          {!m.local_only && <div><dt className="text-slate-400">Hub backend · {m.health_string}</dt><dd className="mt-1 break-all font-mono text-xs text-slate-300">{m.endpoint}</dd></div>}
          <div><dt className="text-slate-400">Local backend · {localBackendLabel(m.local_health)}</dt><dd className="mt-1 break-all font-mono text-xs text-slate-300">{m.local_endpoint || m.endpoint}</dd></div>
        </dl>
        {m.local_error && <p className="mt-2 break-words text-sm text-amber-200">{m.local_error}</p>}
      </article>)}</div>
    </div>
  </details>;
}

export function ProxyAccountsPanel({ report, machine }: { report: UsePollingResult<ProxyAccountsReport>; machine?: string | null }) {
  const { data, loading, error, refreshing, refetch, lastUpdated } = report;
  const instances = [...(data?.instances ?? [])].sort((a, b) => Number(b.roles.includes('hub')) - Number(a.roles.includes('hub')));
  return <div className="space-y-4">
    <div className="flex flex-wrap items-center justify-between gap-3">
      <p className="text-sm text-slate-400">{lastUpdated ? 'Accounts checked ' + lastUpdated.toLocaleTimeString() : 'Checking accounts…'} · updates every minute</p>
      <button type="button" onClick={() => void refetch()} disabled={refreshing} className="min-h-11 rounded-lg border border-slate-700 px-4 text-sm text-slate-200 hover:bg-slate-800 focus-visible:outline focus-visible:outline-sky-400 disabled:opacity-50">{refreshing ? 'Refreshing accounts…' : 'Refresh accounts'}</button>
    </div>
    {error && <p role="alert" className="rounded-lg border border-amber-800/60 p-4 text-sm text-amber-200">{data ? 'Account refresh failed. Showing previously fetched status.' : 'Could not load proxy accounts: ' + error.message}</p>}
    {loading && !data ? <p role="status" className="text-slate-400">Loading accounts…</p> : data?.note ? <p className="text-sm text-slate-400">{machine ? `${machine} reports: ` : ''}{data.note}</p> : data && !instances.length ? <p className="text-slate-400">No subscription proxies configured{machine ? ` on ${machine}: its models are served without one` : ''}.</p> : <ReadOnly.Provider value={!!machine}>
      <ProxyUsageCharts instances={instances} />
      <h3 className="pt-2 text-base font-semibold text-white">Accounts</h3>
      <div className={`grid items-start gap-5 ${instances.length > 1 ? 'lg:grid-cols-2' : ''}`}>{instances.map((inst) => <Instance key={inst.endpoint} inst={inst} onChanged={() => void refetch()} />)}</div>
    </ReadOnly.Provider>}
  </div>;
}
