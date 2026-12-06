'use client';
import { useMemo, useState } from 'react';
import Link from 'next/link';
import { useAuth, useLoader } from '@/lib/hooks';
import { getAgentAnalytics, type AgentAnalytics } from '@/lib/api';
import { Card, ErrorBanner, Loading, PageHeader } from '@/components/ui';
import SpendBar from '@/components/SpendBar';
import { colorMap, msFmt, numFmt, StackedBars, StatTile, usdFmt } from '@/components/charts';
import {
  BreakdownTable, emptyFilter, FailuresTable, FilterBar, FinalErrors, LatencyTable, pct, RequestList, toQuery, type FilterState,
} from '@/components/analytics';

type Props = { params: { tokenId: string }; searchParams: Record<string, string | undefined> };

/** Per-agent drilldown: one service token's models, spend trend, budget, errors, slowest and failed requests. */
export default function AgentAnalyticsPage({ params, searchParams }: Props) {
  const { token } = useAuth();
  const initial: FilterState = {
    ...emptyFilter,
    range: searchParams.from ? 'custom' : ((['24h', '7d', '30d'] as const).find((r) => r === searchParams.range) ?? '7d'),
    from: searchParams.from ?? '',
    to: searchParams.to ?? '',
  };
  const [filter, setFilter] = useState<FilterState>(initial);
  const query = { ...toQuery(filter), token_id: undefined };
  const ready = filter.range !== 'custom' || !!filter.from;
  const { data, error, loading, reload } = useLoader(
    ready ? (t) => getAgentAnalytics(t, params.tokenId, query) : null, token, [JSON.stringify(query), params.tokenId]);

  return (
    <div className="space-y-6">
      <PageHeader
        title={data ? `Agent: ${data.token.name}` : 'Agent'}
        subtitle={<><Link href="/dashboard/analytics" className="text-indigo-300 hover:underline">Analytics</Link> · one service token&apos;s usage, spend, budget, errors and latency.</>}
      />
      <Card>
        <FilterBar value={filter} onChange={setFilter} hideToken />
      </Card>
      <ErrorBanner message={error} onRetry={() => reload()} />
      {loading && !data ? <Card><Loading /></Card> : data && <Agent data={data} />}
    </div>
  );
}

function Agent({ data }: { data: AgentAnalytics }) {
  const t = data.totals;
  const buckets = data.series.map((p) => p.start);
  const ranked = useMemo(() => [...data.models].map((m) => m.key?.split(' @ ')[0] ?? '').filter((v, i, a) => a.indexOf(v) === i), [data.models]);
  const colors = useMemo(() => colorMap(ranked), [ranked]);
  const rows = data.series_by_model.map((p) => ({ start: p.start, key: p.key ?? '', value: p.estimated_cost_usd }));
  return (
    <div className="space-y-6">
      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
        <StatTile label="Estimated spend (range)" value={usdFmt(t.estimated_cost_usd)}
          hint={t.unpriced_requests > 0 ? `+${t.unpriced_requests.toLocaleString()} unpriced requests` : 'all requests priced'}
          tone={t.unpriced_requests > 0 ? 'warn' : undefined} />
        <div className="rounded-xl border border-neutral-800 bg-neutral-900 p-4">
          <p className="mb-2 text-xs text-neutral-400">Budget this month</p>
          <SpendBar spend={data.token.month_spend_usd} budget={data.token.monthly_budget_usd} />
          <p className="mt-1 text-xs text-neutral-500" title={data.month.method}>projected {usdFmt(data.month.projected_usd)} by month end</p>
        </div>
        <StatTile label="Requests" value={t.requests.toLocaleString()} hint={`${pct(t.error_rate)} errors · ${t.failover_requests.toLocaleString()} failovers`} />
        <StatTile label="Latency p50 / p95" value={<span className="text-xl">{msFmt(t.latency_ms.p50)} / {msFmt(t.latency_ms.p95)}</span>}
          hint={`TTFT p50 ${msFmt(t.ttft_ms.p50)} · ${numFmt(t.input_tokens)} in / ${numFmt(t.output_tokens)} out tokens`} />
      </div>
      <Card title={`Spend per ${data.bucket} by model`}>
        <div className="p-5">
          <StackedBars buckets={buckets} rows={rows} bucket={data.bucket} format={usdFmt} label="Estimated cost over time by model" colors={colors} />
        </div>
      </Card>
      <Card title="Models used">
        <BreakdownTable rows={data.models} total={t.estimated_cost_usd} label="Model @ provider" />
      </Card>
      <Card title="Latency by model and provider">
        <LatencyTable rows={data.models} />
      </Card>
      <div className="grid gap-6 xl:grid-cols-3">
        <Card title="Failed and skipped attempts" className="xl:col-span-2">
          <FailuresTable rows={data.failures} />
        </Card>
        <Card title="What it received">
          <FinalErrors rows={data.final_errors} />
        </Card>
      </div>
      <div className="grid gap-6 xl:grid-cols-2">
        <Card title="Slowest requests">
          <RequestList rows={data.slowest} empty="No successful requests in this range." />
        </Card>
        <Card title="Most recent failed requests">
          <RequestList rows={data.recent_failed} empty="No failed requests in this range." />
        </Card>
      </div>
    </div>
  );
}
