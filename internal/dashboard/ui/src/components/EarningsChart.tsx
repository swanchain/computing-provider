import { useCallback, useEffect, useMemo, useState } from 'react';
import { AlertCircle } from 'lucide-react';
import { api } from '../api/client';
import { usePolling } from '../hooks/usePolling';
import {
  OTHER_COLOUR,
  OTHER_LABEL,
  UNATTRIBUTED_COLOUR,
  UNATTRIBUTED_LABEL,
  buildModelColours,
  colourFor,
  type ModelColourMap,
} from '../lib/modelPalette';
import type { EarningsPoint, ModelEarnings, ModelEarningsPoint } from '../types';

interface EarningsChartProps {
  window_: string;
  /**
   * Lifetime per-model earnings, used only to decide which models get a colour.
   * Taken from the same source the donut ranks by, so the two agree and neither
   * repaints when this chart's time window changes.
   */
  models?: ModelEarnings[];
  /**
   * Receives the colour map this chart settles on, so the usage chart beside
   * it can paint each model the same colour instead of ranking independently
   * and disagreeing.
   */
  onColours?: (colours: ModelColourMap) => void;
  /**
   * Optional model list used to distinguish other-machine earnings when this
   * component is used with provider-wide data elsewhere.
   */
  localModels?: string[];
  /**
   * 'node' is this node's own estimate; 'all' is Swan Inference's figure for
   * the whole provider account, which covers every machine on it.
   */
  scope?: 'node' | 'all';
}

const WINDOWS = [
  { id: '24h', label: '24 hours' },
  { id: '7d', label: '7 days' },
  { id: '30d', label: '30 days' },
] as const;

/**
 * Label a point by the span it covers, not by the window that was asked for.
 * A daily bucket labelled with a time reads as an instant, and "Sep 4, 14:00"
 * on a bar holding a whole day is simply wrong.
 */
function formatBucket(timestamp: string, bucketSeconds: number | undefined, long = false) {
  const date = new Date(timestamp);
  const daily = (bucketSeconds ?? 3600) >= 86_400;
  if (daily) {
    return date.toLocaleDateString(undefined, {
      year: long ? 'numeric' : undefined,
      month: 'short',
      day: 'numeric',
    });
  }
  return long
    ? date.toLocaleString(undefined, { month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit' })
    : date.toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' });
}

function formatTokens(v: number) {
  if (v >= 1_000_000) return `${(v / 1_000_000).toFixed(2)}M`;
  if (v >= 1_000) return `${(v / 1_000).toFixed(1)}k`;
  return v.toLocaleString();
}

function formatUSD(v: number) {
  if (v === 0) return '$0';
  if (v < 0.01) return `$${v.toFixed(5)}`;
  if (v < 1) return `$${v.toFixed(4)}`;
  return `$${v.toFixed(2)}`;
}

interface Segment {
  key: string;
  label: string;
  colour: string;
  usd: number;
  tokensIn: number;
  tokensOut: number;
}

/**
 * Split one interval into stacked segments, largest first.
 *
 * Models beyond the coloured four are summed into a single Other segment rather
 * than stacked individually — a dozen 1px slivers is not a reading of anything.
 * Whatever the split could not account for becomes its own Unattributed
 * segment, so a bar's segments always sum to its total instead of quietly
 * losing the difference.
 */
function segmentsFor(point: EarningsPoint, colours: ReturnType<typeof buildModelColours>, local?: Set<string>): Segment[] {
  const named: Segment[] = [];
  let otherUSD = 0;
  let otherIn = 0;
  let otherOut = 0;

  for (const [model, m] of Object.entries(point.models ?? {})) {
    if (colours.colours.has(model)) {
      named.push({
        key: model,
        label: local && !local.has(model) ? `${model} · other machine` : model,
        colour: colourFor(colours, model),
        usd: m.usd,
        tokensIn: m.tokens_in,
        tokensOut: m.tokens_out,
      });
    } else {
      otherUSD += m.usd;
      otherIn += m.tokens_in;
      otherOut += m.tokens_out;
    }
  }

  named.sort((a, b) => b.usd - a.usd);
  if (otherUSD > 0 || otherIn > 0 || otherOut > 0) {
    named.push({
      key: '__other',
      label: OTHER_LABEL,
      colour: OTHER_COLOUR,
      usd: otherUSD,
      tokensIn: otherIn,
      tokensOut: otherOut,
    });
  }

  const unattributed = point.unattributed ?? 0;
  if (unattributed > 0.000001) {
    named.push({
      key: '__unattributed',
      label: UNATTRIBUTED_LABEL,
      colour: UNATTRIBUTED_COLOUR,
      usd: unattributed,
      tokensIn: 0,
      tokensOut: 0,
    });
  }
  return named;
}

export function EarningsChart({ models, onColours, localModels, window_, scope = 'node' }: EarningsChartProps) {
  const local = useMemo(() => (localModels && localModels.length ? new Set(localModels) : undefined), [localModels]);
  const [hovered, setHovered] = useState<number | null>(null);
  const { data, loading, error, lastUpdated } = usePolling(
    useCallback(() => api.getEarningsHistory(window_, scope), [window_, scope]),
    60_000,
  );

  /**
   * Colour assignment has to survive a restart.
   *
   * `models` is the provider's lifetime per-model earnings, read from
   * in-memory counters that reset when the process bounces. Straight after a
   * restart it lists only the models that have served since — so every other
   * model in the window lost its colour and folded into "Other", even though
   * the history holds full per-model figures for all of them.
   *
   * The stored history is the durable source, so it is merged in: a model is
   * ranked on whichever total is larger. Lifetime still dominates once the
   * counters have rebuilt, which keeps colours stable across window changes in
   * the ordinary case.
   */
  const colours = useMemo(() => {
    const totals = new Map<string, number>();
    for (const m of models ?? []) totals.set(m.model, m.total_usd);
    // Sum each model across the window, then rank it on whichever figure is
    // larger — the lifetime counter or what the stored history shows.
    const windowTotals = new Map<string, number>();
    for (const p of data?.points ?? []) {
      for (const [id, m] of Object.entries(p.models ?? {})) {
        windowTotals.set(id, (windowTotals.get(id) ?? 0) + m.usd);
      }
    }
    for (const [id, usd] of windowTotals) {
      totals.set(id, Math.max(totals.get(id) ?? 0, usd));
    }
    return buildModelColours(
      [...totals].map(([model, total_usd]) => ({
        model,
        total_usd,
        tokens_in: 0,
        tokens_out: 0,
        input_usd: 0,
        output_usd: 0,
        priced: true,
      })),
    );
  }, [models, data?.points]);
  useEffect(() => {
    onColours?.(colours);
  }, [colours, onColours]);
  const points = useMemo(() => data?.points ?? [], [data?.points]);
  const bucketSeconds = data?.bucket_seconds;
  // How much of this window came from the platform's ledger. The provenance
  // has to be stated: a bar priced locally and a bar read off the ledger are
  // different claims, and only the second reconciles with what is paid.
  const authoritativePoints = data?.authoritative_points ?? 0;
  // The provider-wide figure is the platform's when it could be read; if it
  // fell back to this node's estimate the label has to say so.
  const scopeLabel = scope === 'all'
    ? data?.source === 'local' ? '· all machines · Swan Inference figure unavailable, local estimate shown' : '· all machines · Swan Inference figure'
    : '· this node only · estimated';
  const allAuthoritative = points.length > 0 && authoritativePoints === points.length;
  const fromPlatform = data?.source === 'platform';
  // Subscription work is paid at the full rate only provisionally: it is
  // pro-rated when its billing period closes, so it cannot be presented as
  // money already earned.
  const subscriptionUSD = data?.subscription_usd ?? 0;
  const proRates = Object.entries(data?.subscription_pro_rate ?? {}).sort(([a], [b]) => a.localeCompare(b));
  const peak = points.reduce((m, p) => Math.max(m, p.usd), 0);
  const activeIndex = hovered;
  const active = activeIndex !== null ? points[activeIndex] : null;

  /**
   * Sum every interval in the window into one pseudo-point.
   *
   * This is what the panel shows when nothing is hovered. It previously fell
   * back to the newest bucket, so a 24-hour window described its most recent
   * hour: on a node serving six models over the day but two in the last hour,
   * four models were missing from a panel that appeared to describe the day.
   * The heading already says "in this window", and the figures underneath it
   * have to agree with that.
   */
  const windowTotals = useMemo(() => {
    const models: Record<string, ModelEarningsPoint> = {};
    let usd = 0;
    let tokensIn = 0;
    let tokensOut = 0;
    let unattributed = 0;
    for (const p of points) {
      usd += p.usd;
      tokensIn += p.tokens_in;
      tokensOut += p.tokens_out;
      unattributed += p.unattributed ?? 0;
      for (const [model, m] of Object.entries(p.models ?? {})) {
        const acc = (models[model] ??= { tokens_in: 0, tokens_out: 0, usd: 0 });
        acc.tokens_in += m.tokens_in;
        acc.tokens_out += m.tokens_out;
        acc.usd += m.usd;
      }
    }
    return { timestamp: '', usd, tokens_in: tokensIn, tokens_out: tokensOut, models, unattributed };
  }, [points]);

  // Hovering a bar describes that interval; otherwise the whole window.
  const summary: EarningsPoint | null = active ?? (points.length > 0 ? windowTotals : null);
  const summaryLabel = active
    ? formatBucket(active.timestamp, bucketSeconds, true)
    : (WINDOWS.find((w) => w.id === window_)?.label ?? window_);
  const activeSegments = summary ? segmentsFor(summary, colours, local) : [];

  // Which models actually appear anywhere in this window — the legend should
  // name what is on screen, not every model the node has ever served.
  const legend = useMemo(() => {
    const present = new Set<string>();
    let sawOther = false;
    let sawUnattributed = false;
    for (const p of points) {
      for (const model of Object.keys(p.models ?? {})) {
        if (colours.colours.has(model)) present.add(model);
        else sawOther = true;
      }
      if ((p.unattributed ?? 0) > 0.000001) sawUnattributed = true;
    }
    const entries = colours.ordered
      .filter((m) => present.has(m))
      .map((m) => ({ key: m, label: m, colour: colourFor(colours, m) }));
    if (sawOther) entries.push({ key: '__other', label: OTHER_LABEL, colour: OTHER_COLOUR });
    if (sawUnattributed) {
      entries.push({ key: '__unattributed', label: UNATTRIBUTED_LABEL, colour: UNATTRIBUTED_COLOUR });
    }
    return entries;
  }, [points, colours]);

  // Older inference APIs ignore scope=node and return provider-wide history.
  // Never show that response beneath a node-only label.
  if (scope === 'node' && data && data.source !== 'local') {
    return <div className="rounded-xl border border-amber-800/60 bg-amber-950/20 p-4 text-sm text-amber-200">Node-only earnings are unavailable from this API version.</div>;
  }

  return (
    <div className="min-w-0 overflow-hidden rounded-xl border border-slate-800 bg-slate-900/60">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-800 px-4 py-3">
        <div>
          <h3 className="text-sm font-medium text-slate-300">
            Earnings over time <span className="font-normal text-slate-500">{scopeLabel}</span>
          </h3>
          <p className="text-xs text-slate-400">
            {loading && !data
              ? 'Loading…'
              : error && data
                ? `${formatUSD(data.total_usd)} · showing stale data`
                : subscriptionUSD > 0
                  ? `${formatUSD(data?.pay_as_you_go_usd ?? 0)} settled + up to ${formatUSD(subscriptionUSD)} subscription in this window`
                  : `${formatUSD(data?.total_usd ?? 0)} in this window`}
          </p>
        </div>
        <div className="flex gap-1" role="group" aria-label="Time window">
          <span className="text-xs text-slate-400">{WINDOWS.find((w) => w.id === window_)?.label}</span>
        </div>
      </div>

      <p className="px-4 pt-3 text-xs text-slate-400">{lastUpdated ? `Fetched ${lastUpdated.toLocaleTimeString()}` : 'Loading earnings…'} · {scope === 'all' ? 'whole provider account' : 'this node only'}</p>
      {loading && !data ? <p role="status" className="px-4 py-6 text-sm text-slate-400">Loading earnings for this period…</p> : error && !data ? (
        <p className="px-4 py-6 text-sm text-amber-300">Could not load earnings history: {error.message}</p>
      ) : points.length === 0 ? (
        <p className="px-4 py-6 text-sm text-slate-400">No history for this window yet.</p>
      ) : (
        <div className="px-4 py-4">
          {/* The readout sits above the bars in fixed space rather than
              floating over them: a tooltip that follows the cursor covers the
              neighbouring bars an operator is trying to compare against, and
              reserving the row stops the chart jumping as it appears. The
              latest interval is selected initially so this space is useful
              before the operator interacts with the chart. */}
          <div className="mb-2 h-36" aria-live="polite">
            {summary ? (
              <div className="text-xs">
                <div className="flex items-baseline gap-2">
                  <span className="font-mono text-sm text-white">{formatUSD(summary.usd)}</span>
                  <span className="text-slate-400">{summaryLabel}</span>
                  {!active && points.length > 0 && (
                    <span className="text-slate-500">· hover a bar for one interval</span>
                  )}
                </div>
                {active && (active.subscription_usd ?? 0) > 0 && (
                  <div className="mt-0.5 text-[11px] text-slate-400">
                    {formatUSD(active.pay_as_you_go_usd ?? 0)} pay-as-you-go · up to{' '}
                    {formatUSD(active.subscription_usd ?? 0)} subscription
                  </div>
                )}
                {activeSegments.length > 0 ? (
                  <ul className="mt-1 space-y-0.5 text-[11px]">
                    {activeSegments.map((s) => (
                      <li key={s.key} className="flex items-center gap-2">
                        <span
                          aria-hidden="true"
                          className="h-2 w-2 shrink-0 rounded-sm"
                          style={{ backgroundColor: s.colour }}
                        />
                        <span className="min-w-0 flex-1 truncate text-slate-300">{s.label}</span>
                        <span className="font-mono text-slate-400">{formatUSD(s.usd)}</span>
                        {s.key !== '__unattributed' && (
                          <span className="w-36 shrink-0 whitespace-nowrap text-right font-mono text-slate-400">
                            {formatTokens(s.tokensIn)} in / {formatTokens(s.tokensOut)} out
                          </span>
                        )}
                      </li>
                    ))}
                  </ul>
                ) : (
                  <div className="mt-1 text-slate-400">
                    {formatTokens(summary.tokens_in)} in / {formatTokens(summary.tokens_out)} out
                    <span className="ml-2 text-slate-400">— recorded before the per-model split</span>
                  </div>
                )}
              </div>
            ) : (
              <div className="text-xs text-slate-400">No earnings recorded in this window.</div>
            )}
          </div>

          <div className="flex h-32 items-end gap-px"
               onMouseLeave={() => setHovered(null)}
               role="group"
               aria-label={`Earnings per interval over ${window_}, split by model, totalling ${formatUSD(data?.total_usd ?? 0)}`}>
            {points.map((p, i) => {
              // Against a zero peak every bar would be full height, which reads
              // as a busy period rather than an idle one.
              const h = peak > 0 ? Math.max(2, (p.usd / peak) * 100) : 2;
              const on = activeIndex === i;
              const segments = segmentsFor(p, colours, local);
              const describe = segments.length
                ? segments.map((s) => `${s.label} ${formatUSD(s.usd)}`).join(', ')
                : `${p.tokens_in.toLocaleString()} in, ${p.tokens_out.toLocaleString()} out`;
              return (
                <button
                  key={p.timestamp}
                  type="button"
                  // Focusable as well as hoverable, so the figures are reachable
                  // without a mouse.
                  onMouseEnter={() => setHovered(i)}
                  onFocus={() => setHovered(i)}
                  onBlur={() => setHovered(null)}
                  aria-label={`${formatBucket(p.timestamp, bucketSeconds, true)}: ${formatUSD(p.usd)} — ${describe}`}
                  className={`flex h-full flex-1 flex-col justify-end rounded-t focus:outline-none focus:ring-1 focus:ring-blue-400 ${
                    on ? 'ring-1 ring-white/40' : ''
                  }`}
                  style={{ height: `${h}%` }}
                >
                  {segments.length === 0 ? (
                    // No stored split: one neutral bar, so an unattributed
                    // interval is visibly different from a model's colour
                    // rather than being silently attributed to one.
                    <span
                      className="block h-full w-full rounded-t"
                      style={{ backgroundColor: UNATTRIBUTED_COLOUR }}
                    />
                  ) : (
                    segments.map((s, index) => {
                      const share = p.usd > 0 ? (s.usd / p.usd) * 100 : 0;
                      return (
                        <span
                          key={s.key}
                          className={index === 0 ? 'block w-full rounded-t' : 'block w-full'}
                          // A 2px gap between fills keeps touching segments
                          // readable when two of them are close in hue.
                          style={{
                            height: `${share}%`,
                            backgroundColor: s.colour,
                            marginTop: index === 0 ? 0 : 2,
                            opacity: on ? 1 : 0.85,
                          }}
                        />
                      );
                    })
                  )}
                </button>
              );
            })}
          </div>

          <div className="mt-2 flex justify-between text-xs text-slate-400">
            <span>{points[0] && formatBucket(points[0].timestamp, bucketSeconds, true)}</span>
            <span>{points[points.length - 1] && formatBucket(points[points.length - 1].timestamp, bucketSeconds, true)}</span>
          </div>

          {legend.length > 0 && (
            <ul className="mt-3 flex flex-wrap gap-x-4 gap-y-1 text-xs" aria-label="Models in this chart">
              {legend.map((entry) => (
                <li key={entry.key} className="flex min-w-0 items-center gap-1.5">
                  <span
                    aria-hidden="true"
                    className="h-2 w-2 shrink-0 rounded-sm"
                    style={{ backgroundColor: entry.colour }}
                  />
                  <span className="break-all text-slate-400">{entry.label}</span>
                </li>
              ))}
            </ul>
          )}
        </div>
      )}

      <p className="flex items-start gap-2 border-t border-slate-800 px-4 py-3 text-xs text-slate-400">
        <AlertCircle aria-hidden="true" size={14} className="mt-px shrink-0" />
        {fromPlatform ? (
          <span>
            From Swan Inference’s own earnings records, split by model as the platform recorded it.
            {subscriptionUSD > 0 &&
              ` ${formatUSD(subscriptionUSD)} of it is subscription work, accrued at the full rate and pro-rated when its billing period closes — an upper bound until then.`}
            {proRates.map(([period, r]) => (
              <span key={period}>
                {' '}
                {period}:{' '}
                {r.settled
                  ? `settled at ${(r.ratio * 100).toFixed(1)}%.`
                  : r.determined
                    ? `running at ${(r.ratio * 100).toFixed(1)}%, not final.`
                    : 'ratio not yet known.'}
              </span>
            ))}
          </span>
        ) : (
        <span>
          {data?.platform_error && `Swan Inference’s earnings history could not be read (${data.platform_error}). `}
          {allAuthoritative
            ? 'From Swan Inference’s own earnings figure, sampled and differenced per interval.'
            : authoritativePoints > 0
              ? `${authoritativePoints} of ${points.length} intervals come from Swan Inference’s own figure; the rest are this node’s estimate, priced from stored history at current rates.`
              : 'This node’s own estimate, priced from its stored history at current rates — not the platform’s ledger.'}
          {authoritativePoints > 0 && !data?.model_split_authoritative &&
            ' The split by model is still this node’s share of served tokens: the platform reports no per-model breakdown.'}
          {(data?.restarts ?? 0) > 0 && authoritativePoints < points.length &&
            ` The counters reset ${data?.restarts} time(s) in this window, so estimated intervals are a floor.`}
          {data?.covers && ` History reaches back ${data.covers}.`}
        </span>
        )}
      </p>
    </div>
  );
}
