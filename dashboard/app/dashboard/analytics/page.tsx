'use client';
import { useMemo, useState } from 'react';
import clsx from 'clsx';
import { useAuth, useLoader } from '@/lib/hooks';
import { getAnalytics, type AnalyticsGroup, type AnalyticsOverview } from '@/lib/api';
import { Card, ErrorBanner, Loading, PageHeader } from '@/components/ui';
import { colorMap, LineSeries, msFmt, numFmt, StackedBars, StatTile, usdFmt } from '@/components/charts';
import {
  BreakdownTable, causeLabel, emptyFilter, ErrorCausesTable, FailuresTable, FilterBar, FinalErrors, LatencyTable, pct, RequestList, toQuery, type FilterState,
} from '@/components/analytics';

const GROUPS: { id: AnalyticsGroup; label: string }[] = [
  { id: 'token', label: 'Agent' }, { id: 'model', label: 'Model' }, { id: 'provider', label: 'Provider' }, { id: 'alias', label: 'Alias' },
  { id: 'kind', label: 'Kind' },
];

export default function AnalyticsPage() {
  const { token } = useAuth();
  const [filter, setFilter] = useState<FilterState>(emptyFilter);
  const [group, setGroup] = useState<AnalyticsGroup>('token');
  const query = { ...toQuery(filter), group_by: group };
  const key = JSON.stringify(query);
  const ready = filter.range !== 'custom' || !!filter.from;
  const { data, error, loading, reload } = useLoader(ready ? (t) => getAnalytics(t, query) : null, token, [key]);

  return (
    <div className="space-y-6">
      <PageHeader
        title="Analytics"
        subtitle="Spend, tokens, reliability and latency from the request log (UTC). Costs are estimates: the provider's reported cost, else its list price, else router0's price table. Unpriced requests had no known price."
      />
      <Card>
        <FilterBar value={filter} onChange={setFilter} options={data?.options} />
      </Card>
      <ErrorBanner message={error} onRetry={() => reload()} />
      {!ready ? <Card><p className="px-5 py-6 text-sm text-neutral-500">Pick a start date for the custom range.</p></Card>
        : loading && !data ? <Card><Loading /></Card>
        : data && <Overview data={data} group={group} setGroup={setGroup} loading={loading} filter={filter} />}
    </div>
  );
}

function Overview({ data, group, setGroup, loading, filter }: {
  data: AnalyticsOverview; group: AnalyticsGroup; setGroup: (g: AnalyticsGroup) => void; loading: boolean; filter: FilterState;
}) {
  const t = data.totals;
  const buckets = data.series.map((p) => p.start);
  // Colours follow the key ranked by cost (then requests) in this view.
  const ranked = useMemo(() => {
    const tot = new Map<string, number>();
    for (const p of data.series_by_group) tot.set(p.key ?? '', (tot.get(p.key ?? '') ?? 0) + p.estimated_cost_usd * 1e6 + p.input_tokens + p.output_tokens);
    return [...tot.entries()].sort((a, b) => b[1] - a[1]).map(([k]) => k);
  }, [data.series_by_group]);
  const colors = useMemo(() => colorMap(ranked), [ranked]);
  const costRows = data.series_by_group.map((p) => ({ start: p.start, key: p.key ?? '', value: p.estimated_cost_usd }));
  const tokenRows = data.series_by_group.map((p) => ({ start: p.start, key: p.key ?? '', value: p.input_tokens + p.output_tokens }));
  const errRate = data.series.map((p) => (p.requests > 0 ? p.errors / p.requests : null));
  const causes = data.error_causes ?? [];
  const causeName = new Map(causes.map((c) => [c.key, causeLabel(c)]));
  const causeColors = useMemo(() => colorMap(causes.filter((c) => c.key !== 'other').map(causeLabel)), [causes]);
  const causeRows = (data.error_series_by_cause ?? []).map((p) => ({ start: p.start, key: causeName.get(p.key) ?? 'Other', value: p.errors }));
  const tokenIdByName = new Map(data.options.tokens.map((x) => [x.name, x.id]));
  const rangeQS = filter.range === 'custom' ? `from=${filter.from}${filter.to ? `&to=${filter.to}` : ''}` : `range=${filter.range}`;
  const groupLabel = GROUPS.find((g) => g.id === group)?.label ?? group;
  const m = data.month;

  return (
    <div className={clsx('space-y-6', loading && 'opacity-70')}>
      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-6">
        <StatTile label="Estimated spend" value={usdFmt(t.estimated_cost_usd)}
          hint={t.unpriced_requests > 0 ? `+${t.unpriced_requests.toLocaleString()} unpriced requests` : 'all requests priced'}
          tone={t.unpriced_requests > 0 ? 'warn' : undefined} />
        <StatTile label={`Month to date (${m.month})`} value={usdFmt(m.spend_usd)}
          hint={<span title={m.method}>projected {usdFmt(m.projected_usd)} by month end</span>} />
        <StatTile label="Requests" value={t.requests.toLocaleString()} hint={`${pct(t.error_rate)} errors · ${t.failover_requests.toLocaleString()} failovers`} />
        <StatTile label="Tokens in / out" value={`${numFmt(t.input_tokens)} / ${numFmt(t.output_tokens)}`} />
        <StatTile label="Latency p50 / p95" value={<span className="text-xl">{msFmt(t.latency_ms.p50)} / {msFmt(t.latency_ms.p95)}</span>} hint="successful requests" />
        <StatTile label="Time to first token p50 / p95" value={<span className="text-xl">{msFmt(t.ttft_ms.p50)} / {msFmt(t.ttft_ms.p95)}</span>}
          hint={`${t.streamed_requests.toLocaleString()} streamed requests`} />
      </div>

      <Card title={`Spend and tokens per ${data.bucket} by ${groupLabel.toLowerCase()}`} actions={
        <div role="group" aria-label="Break down by" className="flex overflow-hidden rounded-lg border border-neutral-700 text-xs">
          {GROUPS.map((g) => (
            <button key={g.id} type="button" aria-pressed={group === g.id} onClick={() => setGroup(g.id)}
              className={clsx('px-2.5 py-1.5', group === g.id ? 'bg-indigo-600 text-white' : 'bg-neutral-800 text-neutral-300 hover:bg-neutral-700')}>
              {g.label}
            </button>
          ))}
        </div>
      }>
        <div className="grid gap-6 p-5 lg:grid-cols-2">
          <div>
            <p className="mb-2 text-xs font-medium text-neutral-400">Estimated cost (USD)</p>
            <StackedBars buckets={buckets} rows={costRows} bucket={data.bucket} format={usdFmt} label="Estimated cost over time" colors={colors} />
          </div>
          <div>
            <p className="mb-2 text-xs font-medium text-neutral-400">Tokens (input + output)</p>
            <StackedBars buckets={buckets} rows={tokenRows} bucket={data.bucket} format={numFmt} label="Tokens over time" colors={colors} />
          </div>
        </div>
      </Card>

      <Card title={`Error rate per ${data.bucket} and what causes it`}>
        <div className="p-5">
          <LineSeries buckets={buckets} values={errRate} bucket={data.bucket} format={(v) => pct(v)} label="Error rate"
            detail={(i) => {
              const p = data.series[i];
              return (
                <>
                  <p className="flex justify-between gap-3 text-neutral-400"><span>Requests</span><span className="font-mono">{p.requests}</span></p>
                  <p className="flex justify-between gap-3 text-neutral-400"><span>Errors</span><span className="font-mono">{p.errors}</span></p>
                  <p className="flex justify-between gap-3 text-neutral-400"><span>Failovers</span><span className="font-mono">{p.failover_requests}</span></p>
                </>
              );
            }} />
          {causes.length > 0 && (
            <div className="mt-6">
              <p className="mb-2 text-xs font-medium text-neutral-400">Failed requests by cause</p>
              <StackedBars buckets={buckets} rows={causeRows} bucket={data.bucket} format={numFmt} label="Failed requests by cause over time" colors={causeColors} height={150} />
            </div>
          )}
        </div>
        {causes.length > 0 && (
          <div className="border-t border-neutral-800">
            <p className="px-5 pt-4 text-xs text-neutral-500">
              What makes up the {pct(t.error_rate)} error rate: each cause&apos;s share of failed requests and the points it adds to the rate.
            </p>
            <ErrorCausesTable rows={causes} colors={causeColors} />
          </div>
        )}
      </Card>

      <div className="grid gap-6 xl:grid-cols-2">
        <Card title="By agent (service token)">
          <BreakdownTable rows={data.breakdown.token} total={t.estimated_cost_usd} label="Agent"
            link={(k) => (tokenIdByName.has(k) ? `/dashboard/analytics/agents/${tokenIdByName.get(k)}?${rangeQS}` : null)} />
        </Card>
        <Card title="By model">
          <BreakdownTable rows={data.breakdown.model} total={t.estimated_cost_usd} label="Model" />
        </Card>
        <Card title="By provider">
          <BreakdownTable rows={data.breakdown.provider} total={t.estimated_cost_usd} label="Provider" />
        </Card>
        <Card title="By alias">
          <BreakdownTable rows={data.breakdown.alias} total={t.estimated_cost_usd} label="Alias" />
        </Card>
        <Card title="By request kind (chat, embeddings or web search)">
          <BreakdownTable rows={data.breakdown.kind ?? []} total={t.estimated_cost_usd} label="Kind" />
        </Card>
      </div>

      <Card title="Latency by model and provider">
        <LatencyTable rows={data.latency} />
      </Card>

      <div className="grid gap-6 xl:grid-cols-3">
        <Card title="Failed and skipped attempts (failovers)" className="xl:col-span-2">
          <FailuresTable rows={data.failures} />
        </Card>
        <Card title="What callers received">
          <FinalErrors rows={data.final_errors} />
        </Card>
      </div>

      <Card title="Recent requests that failed over">
        <RequestList rows={data.recent_failovers} empty="No request needed more than one attempt." />
      </Card>
      <p className="text-xs text-neutral-500">
        Spend counts successful requests. &quot;Unpriced&quot; requests had tokens but no known price, so their cost is missing from the totals (it is not $0).
      </p>
    </div>
  );
}
