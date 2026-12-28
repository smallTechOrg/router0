'use client';
import Link from 'next/link';
import clsx from 'clsx';
import type { AnalyticsErrorCause, AnalyticsFailure, AnalyticsFinalError, AnalyticsQuery, AnalyticsStats, RequestKind, RequestLog } from '@/lib/api';
import { REQUEST_KIND_LABELS } from '@/lib/api';
import FailoverTrail from '@/components/FailoverTrail';
import { Swatch, OTHER } from '@/components/charts';
import { errorAction } from '@/lib/errorActions';
import { fmtTime, inputCls, tdCls, thCls } from '@/components/ui';
import { msFmt, numFmt, usdFmt } from '@/components/charts';

/** Cost with its unpriced requests: "$1.23 · 4 unpriced" (unpriced = no known price; not $0). */
export function Cost({ usd, unpriced }: { usd: number; unpriced?: number }) {
  return (
    <span className="whitespace-nowrap font-mono">
      {usdFmt(usd)}
      {!!unpriced && (
        <span className="ml-1.5 rounded bg-amber-500/10 px-1.5 py-0.5 font-sans text-[11px] text-amber-300" title="Requests with tokens but no known price: their cost is missing from this total, not zero.">
          +{numFmt(unpriced)} unpriced
        </span>
      )}
    </span>
  );
}

export const pct = (v: number) => `${(v * 100).toFixed(v > 0 && v < 0.01 ? 2 : 1)}%`;

type Range = '24h' | '7d' | '30d' | 'custom';

export interface FilterState {
  range: Range;
  from: string; // YYYY-MM-DD (custom)
  to: string;
  token_id: string;
  model: string;
  provider: string;
  alias: string;
  kind: '' | RequestKind;
}

export const emptyFilter: FilterState = { range: '7d', from: '', to: '', token_id: '', model: '', provider: '', alias: '', kind: '' };

export function toQuery(f: FilterState): AnalyticsQuery {
  const q: AnalyticsQuery = { token_id: f.token_id, model: f.model, provider: f.provider, alias: f.alias, kind: f.kind };
  if (f.range === 'custom' && f.from) {
    q.from = f.from;
    if (f.to) q.to = f.to;
  } else if (f.range !== 'custom') {
    q.range = f.range;
  }
  return q;
}

/** The filter row: time range (24h, 7d, 30d, custom) plus agent, model, provider, alias and request kind. */
export function FilterBar({
  value, onChange, options, hideToken,
}: {
  value: FilterState; onChange: (f: FilterState) => void; hideToken?: boolean;
  options?: { tokens: { id: string; name: string; revoked: boolean }[]; models: string[]; providers: string[]; aliases: string[] };
}) {
  const set = (patch: Partial<FilterState>) => onChange({ ...value, ...patch });
  const keep = (list: string[] | undefined, cur: string) => (cur && !(list ?? []).includes(cur) ? [cur, ...(list ?? [])] : list ?? []);
  const sel = (id: string, label: string, cur: string, list: { value: string; label: string }[], k: keyof FilterState) => (
    <div>
      <label htmlFor={id} className="mb-1 block text-xs text-neutral-400">{label}</label>
      <select id={id} className={clsx(inputCls, 'min-w-[9rem]')} value={cur} onChange={(e) => set({ [k]: e.target.value } as Partial<FilterState>)}>
        <option value="">All</option>
        {list.map((o) => <option key={o.value} value={o.value}>{o.label}</option>)}
      </select>
    </div>
  );
  const filtered = !!(value.token_id || value.model || value.provider || value.alias || value.kind);
  return (
    <div className="flex flex-wrap items-end gap-3 p-4">
      <div>
        <span className="mb-1 block text-xs text-neutral-400" id="range-label">Time range</span>
        <div role="group" aria-labelledby="range-label" className="flex overflow-hidden rounded-lg border border-neutral-700">
          {(['24h', '7d', '30d', 'custom'] as Range[]).map((r) => (
            <button key={r} type="button" aria-pressed={value.range === r}
              className={clsx('px-3 py-2 text-sm', value.range === r ? 'bg-indigo-600 text-white' : 'bg-neutral-800 text-neutral-300 hover:bg-neutral-700')}
              onClick={() => set({ range: r })}>
              {r === 'custom' ? 'Custom' : r}
            </button>
          ))}
        </div>
      </div>
      {value.range === 'custom' && (
        <>
          <div>
            <label htmlFor="f-from" className="mb-1 block text-xs text-neutral-400">From (UTC)</label>
            <input id="f-from" type="date" className={inputCls} value={value.from} onChange={(e) => set({ from: e.target.value })} />
          </div>
          <div>
            <label htmlFor="f-to" className="mb-1 block text-xs text-neutral-400">To (UTC, inclusive)</label>
            <input id="f-to" type="date" className={inputCls} value={value.to} onChange={(e) => set({ to: e.target.value })} />
          </div>
        </>
      )}
      {!hideToken && sel('f-agent', 'Agent (token)', value.token_id,
        (options?.tokens ?? []).map((t) => ({ value: t.id, label: t.name + (t.revoked ? ' (revoked)' : '') })), 'token_id')}
      {sel('f-model', 'Model', value.model, keep(options?.models, value.model).map((m) => ({ value: m, label: m })), 'model')}
      {sel('f-provider', 'Provider', value.provider, keep(options?.providers, value.provider).map((m) => ({ value: m, label: m })), 'provider')}
      {sel('f-alias', 'Alias', value.alias, keep(options?.aliases, value.alias).map((m) => ({ value: m, label: m })), 'alias')}
      {sel('f-kind', 'Request kind', value.kind, Object.entries(REQUEST_KIND_LABELS).map(([value, label]) => ({ value, label })), 'kind')}
      {filtered && (
        <button type="button" className="pb-2.5 text-xs text-neutral-400 underline hover:text-white"
          onClick={() => onChange({ ...value, token_id: hideToken ? value.token_id : '', model: '', provider: '', alias: '', kind: '' })}>
          Clear filters
        </button>
      )}
    </div>
  );
}

/** Breakdown table: requests, errors, tokens, cost (with unpriced) and share of cost. */
export function BreakdownTable({
  rows, total, label, link,
}: { rows: AnalyticsStats[]; total: number; label: string; link?: (key: string) => string | null }) {
  if (rows.length === 0) return <p className="px-5 py-6 text-sm text-neutral-500">No requests.</p>;
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm">
        <caption className="sr-only">{label}</caption>
        <thead>
          <tr className="border-b border-neutral-800">
            {[label, 'Requests', 'Errors', 'Tokens in / out', 'Est. cost', 'Share'].map((h) => <th key={h} scope="col" className={thCls}>{h}</th>)}
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => {
            const share = total > 0 ? (r.estimated_cost_usd / total) * 100 : 0;
            const href = link?.(r.key ?? '') ?? null;
            return (
              <tr key={r.key} className="border-b border-neutral-800/50">
                <td className={`${tdCls} max-w-[16rem] truncate font-mono text-xs`} title={r.key}>
                  {href ? <Link href={href} className="text-indigo-300 hover:text-white hover:underline">{r.key}</Link> : r.key}
                </td>
                <td className={tdCls}>{r.requests.toLocaleString()}</td>
                <td className={tdCls}>
                  {r.errors.toLocaleString()}
                  {r.errors > 0 && <span className="ml-1 text-xs text-neutral-500">({pct(r.error_rate)})</span>}
                </td>
                <td className={`${tdCls} whitespace-nowrap`}>{numFmt(r.input_tokens)} / {numFmt(r.output_tokens)}</td>
                <td className={tdCls}><Cost usd={r.estimated_cost_usd} unpriced={r.unpriced_requests} /></td>
                <td className={tdCls}>
                  <div className="flex items-center gap-2">
                    <div className="h-1.5 w-20 overflow-hidden rounded-full bg-neutral-800" aria-hidden="true">
                      <div className="h-full rounded-full bg-indigo-500" style={{ width: `${share}%` }} />
                    </div>
                    <span className="text-xs text-neutral-400">{share.toFixed(0)}%</span>
                  </div>
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

/** Latency per model and provider: p50/p95 end-to-end and time to first token (streamed requests). */
export function LatencyTable({ rows }: { rows: AnalyticsStats[] }) {
  const shown = rows.filter((r) => r.latency_ms.p50 != null);
  if (shown.length === 0) return <p className="px-5 py-6 text-sm text-neutral-500">No successful requests.</p>;
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm">
        <caption className="sr-only">Latency by model and provider</caption>
        <thead>
          <tr className="border-b border-neutral-800">
            {['Model @ provider', 'Requests', 'Latency p50', 'Latency p95', 'TTFT p50', 'TTFT p95', 'Streamed'].map((h) => <th key={h} scope="col" className={thCls}>{h}</th>)}
          </tr>
        </thead>
        <tbody>
          {shown.map((r) => (
            <tr key={r.key} className="border-b border-neutral-800/50">
              <td className={`${tdCls} font-mono text-xs`}>{r.key}</td>
              <td className={tdCls}>{r.requests.toLocaleString()}</td>
              <td className={`${tdCls} font-mono`}>{msFmt(r.latency_ms.p50)}</td>
              <td className={`${tdCls} font-mono`}>{msFmt(r.latency_ms.p95)}</td>
              <td className={`${tdCls} font-mono`}>{msFmt(r.ttft_ms.p50)}</td>
              <td className={`${tdCls} font-mono`}>{msFmt(r.ttft_ms.p95)}</td>
              <td className={tdCls}>{r.streamed_requests.toLocaleString()}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

/** Failed and skipped upstream attempts: which provider/model failed, with what. */
export function FailuresTable({ rows }: { rows: AnalyticsFailure[] }) {
  if (rows.length === 0) return <p className="px-5 py-6 text-sm text-neutral-500">No failed or skipped attempts.</p>;
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm">
        <caption className="sr-only">Failed and skipped attempts</caption>
        <thead>
          <tr className="border-b border-neutral-800">
            {['Provider', 'Model', 'Outcome', 'Error', 'HTTP', 'Provider code', 'Provider message', 'Attempts', 'Recovered', 'Last'].map((h) => <th key={h} scope="col" className={thCls}>{h}</th>)}
          </tr>
        </thead>
        <tbody>
          {rows.map((r, i) => (
            <tr key={i} className="border-b border-neutral-800/50">
              <td className={tdCls}>{r.provider}</td>
              <td className={`${tdCls} font-mono text-xs`}>{r.model}</td>
              <td className={tdCls}>{r.outcome}</td>
              <td className={`${tdCls} font-mono text-xs`}>{r.error_type}</td>
              <td className={tdCls}>{r.http_status ?? '—'}</td>
              <td className={`${tdCls} max-w-[12rem] truncate font-mono text-xs`} title={r.provider_error_code ?? ''}>{r.provider_error_code ?? '—'}</td>
              <td className={`${tdCls} max-w-[24rem] truncate text-xs`} title={r.error_message ?? ''}>{r.error_message ?? '—'}</td>
              <td className={tdCls}>{r.count.toLocaleString()}</td>
              <td className={tdCls} title="Requests a later attempt still served">{r.recovered.toLocaleString()} / {r.requests.toLocaleString()}</td>
              <td className={`${tdCls} whitespace-nowrap text-xs`}>{fmtTime(r.last_at)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

export function FinalErrors({ rows }: { rows: AnalyticsFinalError[] }) {
  if (rows.length === 0) return <p className="px-5 py-6 text-sm text-neutral-500">No failed requests.</p>;
  return (
    <ul className="divide-y divide-neutral-800">
      {rows.map((e) => (
        <li key={`${e.error_code}-${e.http_status}`} className="flex items-center justify-between px-5 py-2.5 text-sm">
          <span className="font-mono text-xs text-neutral-200">{e.http_status ? `${e.http_status} ` : ''}{e.error_code}</span>
          <span className="text-neutral-300">{e.count.toLocaleString()}</span>
        </li>
      ))}
    </ul>
  );
}

/** Marks a request that is not a chat: "embeddings" or "web search". */
export function KindBadge({ kind, className }: { kind?: RequestKind; className?: string }) {
  if (!kind || kind === 'chat') return null;
  return <span className={clsx('whitespace-nowrap rounded bg-sky-900/60 px-1.5 py-0.5 font-sans text-sky-200', className)}>{REQUEST_KIND_LABELS[kind].toLowerCase()}</span>;
}

/** Compact request list with each request's failover trail. */
export function RequestList({ rows, empty }: { rows: RequestLog[]; empty: string }) {
  if (rows.length === 0) return <p className="px-5 py-6 text-sm text-neutral-500">{empty}</p>;
  return (
    <ul className="divide-y divide-neutral-800">
      {rows.map((r) => (
        <li key={r.request_id} className="space-y-1.5 px-5 py-3">
          <p className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-neutral-400">
            <span>{fmtTime(r.created_at)}</span>
            <span className="text-neutral-200">{r.token_name ?? '—'}</span>
            <span className="font-mono text-neutral-200">{r.canonical_model ?? '—'}</span>
            <KindBadge kind={r.kind} />
            {r.alias && <span className="font-mono">alias {r.alias}{r.alias_step != null ? ` · step ${r.alias_step}` : ''}</span>}
            <span className={r.status === 'success' ? 'text-emerald-400' : 'text-red-400'}>
              {r.http_status ?? '—'}{r.error_code ? ` ${r.error_code}` : ''}
            </span>
            <span>{msFmt(r.latency_ms)}</span>
            {r.ttft_ms != null && <span>TTFT {msFmt(r.ttft_ms)}</span>}
            <span className="font-mono text-neutral-500">{r.request_id}</span>
          </p>
          <FailoverTrail trail={r.trail} />
        </li>
      ))}
    </ul>
  );
}

/** A short label for a cause (chart legend and tooltip). */
export function causeLabel(c: AnalyticsErrorCause): string {
  if (c.key === 'other') return 'Other causes';
  const msg = c.error_message?.replace(/^The model returned the following errors:\s*/i, '');
  const what = msg ? (msg.length > 48 ? `${msg.slice(0, 47)}…` : msg) : c.error_code;
  return `${c.agent ? `${c.agent} · ` : ''}${c.model} · ${what}`;
}

/**
 * Failed requests ranked by cause, with each cause's share of failures and the
 * error-rate points it adds (so the rows sum to the error rate).
 */
export function ErrorCausesTable({ rows, colors }: { rows: AnalyticsErrorCause[]; colors?: Map<string, string> }) {
  if (rows.length === 0) return <p className="px-5 py-6 text-sm text-neutral-500">No failed requests.</p>;
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm">
        <caption className="sr-only">Error causes</caption>
        <thead>
          <tr className="border-b border-neutral-800">
            {['Cause', 'Agent', 'Model', 'Returned', 'Failed', 'Of errors', 'Adds to error rate', 'What to do', 'Last'].map((h) => <th key={h} scope="col" className={thCls}>{h}</th>)}
          </tr>
        </thead>
        <tbody>
          {rows.map((c) => {
            const a = errorAction(c.error_code, c.error_message);
            const label = causeLabel(c);
            return (
              <tr key={c.key} className="border-b border-neutral-800/50 align-top">
                <td className={`${tdCls} max-w-[26rem]`}>
                  <div className="flex items-start gap-2">
                    {colors && <span className="mt-1"><Swatch color={colors.get(label) ?? OTHER} /></span>}
                    <div className="min-w-0">
                      <p className="line-clamp-2 text-xs text-neutral-200" title={c.error_message ?? ''}>{c.error_message ?? (c.key === 'other' ? 'Smaller causes, merged' : 'Refused before reaching a provider')}</p>
                      {c.provider && <p className="mt-0.5 font-mono text-[11px] text-neutral-500">{c.provider}{c.provider_error_code ? ` · ${c.provider_error_code}` : ''}</p>}
                    </div>
                  </div>
                </td>
                <td className={`${tdCls} whitespace-nowrap text-xs text-neutral-200`}>{c.agent ?? '—'}</td>
                <td className={`${tdCls} font-mono text-xs`}>{c.model}</td>
                <td className={`${tdCls} whitespace-nowrap font-mono text-xs`}>{c.http_status ? `${c.http_status} ` : ''}{c.error_code}</td>
                <td className={tdCls}>{c.count.toLocaleString()}</td>
                <td className={tdCls}>
                  <div className="flex items-center gap-2">
                    <span className="h-1.5 w-16 overflow-hidden rounded-full bg-neutral-800" aria-hidden>
                      <span className="block h-full rounded-full bg-red-400" style={{ width: `${Math.min(100, c.share * 100)}%` }} />
                    </span>
                    <span className="text-xs">{pct(c.share)}</span>
                  </div>
                </td>
                <td className={`${tdCls} font-mono text-xs`} title="Percentage points of the error rate from this cause">+{pct(c.rate_contribution)}</td>
                <td className={`${tdCls} max-w-[20rem] text-xs text-neutral-400`}>
                  {a.text}{a.href && <> <Link href={a.href} className="text-indigo-400 hover:underline">Open</Link></>}
                </td>
                <td className={`${tdCls} whitespace-nowrap text-xs`}>{fmtTime(c.last_at)}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
