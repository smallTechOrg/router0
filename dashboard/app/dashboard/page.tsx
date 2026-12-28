'use client';
import Link from 'next/link';
import { useAuth, useLoader } from '@/lib/hooks';
import { useMemo } from 'react';
import { getAnalytics, listKeys, listTokens, type AnalyticsOverview } from '@/lib/api';
import { useApiBase } from '@/lib/useApiBase';
import KeyAlerts from '@/components/KeyAlerts';
import { Card, CopyButton, ErrorBanner, Loading, PageHeader } from '@/components/ui';
import { colorMap, msFmt, StackedBars, StatTile, usdFmt } from '@/components/charts';
import { BreakdownTable, pct } from '@/components/analytics';
import { errorAction } from '@/lib/errorActions';

const snippetFor = (base: string) => `curl ${base}/chat/completions \\
  -H "Authorization: Bearer r0-sk-..." \\
  -H "Content-Type: application/json" \\
  -d '{"model":"llama-3.3-70b","messages":[{"role":"user","content":"hi"}]}'`;

// Embeddings: an embedding model from GET /v1/models (router0.kind "embedding") or an embedding alias.
const embedSnippetFor = (base: string) => `curl ${base}/embeddings \\
  -H "Authorization: Bearer r0-sk-..." \\
  -H "Content-Type: application/json" \\
  -d '{"model":"mistralai/mistral-embed","input":["first text","second text"]}'`;

// Web search: the common search API format; needs a key of a search provider (Tavily).
const searchSnippetFor = (base: string) => `curl ${base}/search \\
  -H "Authorization: Bearer r0-sk-..." \\
  -H "Content-Type: application/json" \\
  -d '{"query":"Bengaluru metro","search_recency_filter":"week","max_results":5}'`;

export default function OverviewPage() {
  const { token, me, meError } = useAuth();
  const apiBase = useApiBase();
  const snippet = snippetFor(apiBase);
  const embedSnippet = embedSnippetFor(apiBase);
  const searchSnippet = searchSnippetFor(apiBase);
  const tokens = useLoader((t) => listTokens(t), token);
  const keys = useLoader((t) => listKeys(t), token);
  const stats = useLoader((t) => getAnalytics(t, { range: '7d', group_by: 'token' }), token);

  const liveTokens = tokens.data?.tokens.filter((t) => !t.revoked_at).length ?? 0;
  const activeKeys = (keys.data?.keys ?? []).filter((k) => k.status === 'active');
  const byProvider: Record<string, number> = {};
  activeKeys.forEach((k) => { byProvider[k.provider] = (byProvider[k.provider] || 0) + 1; });

  const loading = tokens.loading || keys.loading;
  const error = meError || tokens.error || keys.error || stats.error;

  return (
    <div className="space-y-6">
      <PageHeader title="Overview" subtitle={me ? `Organization: ${me.org.name}` : undefined} />
      <ErrorBanner message={error} />

      {!tokens.loading && !tokens.error && liveTokens === 0 && (
        <div className="rounded-xl border border-indigo-500/30 bg-indigo-500/10 p-5">
          <p className="text-sm font-medium text-indigo-200">Create your first service token</p>
          <p className="mt-1 text-sm text-neutral-400">Service tokens let your backend call router0 at /v1.</p>
          <Link href="/dashboard/tokens" className="mt-3 inline-block rounded-lg bg-indigo-600 px-4 py-2 text-sm font-semibold text-white hover:bg-indigo-500">
            Go to Tokens
          </Link>
        </div>
      )}

      {keys.data && <KeyAlerts keys={keys.data.keys} />}

      {loading ? (
        <Loading />
      ) : (
        <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
          <Stat label="Live tokens" value={String(liveTokens)} />
          <Stat label="Service tokens with traffic (7 d)" value={stats.data ? String(stats.data.breakdown.token.length) : '…'} />
          <Stat label="Models used (7 d)" value={stats.data ? String(stats.data.breakdown.model.length) : '…'} />
          <Card className="p-4">
            <p className="mb-1 text-xs text-neutral-400">Active keys</p>
            {Object.keys(byProvider).length === 0 ? (
              <p className="text-sm text-neutral-500">None yet. <Link className="text-indigo-400 hover:text-indigo-300" href="/dashboard/keys">Add a key</Link></p>
            ) : (
              <ul className="text-sm text-neutral-200">
                {Object.entries(byProvider).map(([p, n]) => <li key={p}>{p}: {n}</li>)}
              </ul>
            )}
          </Card>
        </div>
      )}

      {stats.data ? <UsageSummary data={stats.data} /> : stats.loading && <Card><Loading /></Card>}

      <Card title="Quick start" actions={<CopyButton text={snippet} />}>
        <pre className="overflow-x-auto px-5 py-4 text-xs text-neutral-300"><code>{snippet}</code></pre>
      </Card>
      <Card title="Quick start: embeddings" actions={<CopyButton text={embedSnippet} />}>
        <pre className="overflow-x-auto px-5 py-4 text-xs text-neutral-300"><code>{embedSnippet}</code></pre>
        <p className="px-5 pb-4 text-xs text-neutral-500">
          OpenAI-compatible: <code>input</code> is a string or an array; optional <code>dimensions</code> and <code>encoding_format</code> (float or base64).
          Embedding models are listed by <code>GET /v1/models</code> with <code>router0.kind</code> &quot;embedding&quot;; embedding aliases are set up on the{' '}
          <Link className="text-indigo-400 hover:text-indigo-300" href="/dashboard/aliases">Aliases</Link> page.
        </p>
      </Card>
      <Card title="Quick start: web search" actions={<CopyButton text={searchSnippet} />}>
        <pre className="overflow-x-auto px-5 py-4 text-xs text-neutral-300"><code>{searchSnippet}</code></pre>
        <p className="px-5 pb-4 text-xs text-neutral-500">
          Needs a Tavily key: add one on the{' '}
          <Link className="text-indigo-400 hover:text-indigo-300" href="/dashboard/keys">Provider Keys</Link> page.
        </p>
      </Card>
    </div>
  );
}

function Stat({ label, value }: { label: string; value: string }) {
  return (
    <Card className="p-4">
      <p className="mb-1 text-xs text-neutral-400">{label}</p>
      <p className="text-2xl font-bold text-white">{value}</p>
    </Card>
  );
}

/** Last 7 days at a glance; the Analytics page has the full breakdowns and filters. */
function UsageSummary({ data }: { data: AnalyticsOverview }) {
  const t = data.totals;
  const m = data.month;
  const buckets = data.series.map((p) => p.start);
  const top = data.breakdown.token.slice(0, 6).map((r) => r.key ?? '');
  const topKey = top.join('|');
  const colors = useMemo(() => colorMap(topKey ? topKey.split('|') : []), [topKey]);
  const rows = data.series_by_group.map((p) => ({ start: p.start, key: p.key ?? '', value: p.estimated_cost_usd }));
  const tokenIdByName = new Map(data.options.tokens.map((x) => [x.name, x.id]));
  const more = (
    <Link href="/dashboard/analytics" className="text-xs font-medium text-indigo-400 hover:text-indigo-300">Open analytics →</Link>
  );
  return (
    <div className="space-y-4">
      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
        <StatTile label="Estimated spend (7 d)" value={usdFmt(t.estimated_cost_usd)}
          hint={t.unpriced_requests > 0 ? `+${t.unpriced_requests.toLocaleString()} unpriced requests` : 'all requests priced'}
          tone={t.unpriced_requests > 0 ? 'warn' : undefined} />
        <StatTile label={`Month to date (${m.month})`} value={usdFmt(m.spend_usd)} hint={`projected ${usdFmt(m.projected_usd)} by month end`} />
        <StatTile label="Requests (7 d)" value={t.requests.toLocaleString()}
          hint={`${pct(t.error_rate)} errors · ${t.failover_requests.toLocaleString()} failovers`}
          tone={t.error_rate > 0.05 ? 'warn' : undefined} />
        <StatTile label="Latency p50 / p95 (7 d)" value={<span className="text-xl">{msFmt(t.latency_ms.p50)} / {msFmt(t.latency_ms.p95)}</span>} hint="successful requests" />
      </div>
      <ErrorsNeedingAction data={data} />
      <div className="grid gap-6 xl:grid-cols-2">
        <Card title="Daily spend by agent (7 d)" actions={more}>
          <div className="p-5">
            <StackedBars buckets={buckets} rows={rows} bucket={data.bucket} format={usdFmt} label="Daily spend by agent" colors={colors} />
          </div>
        </Card>
        <Card title="Top agents by spend (7 d)" actions={more}>
          <BreakdownTable rows={data.breakdown.token.slice(0, 6)} total={t.estimated_cost_usd} label="Agent"
            link={(k) => (tokenIdByName.has(k) ? `/dashboard/analytics/agents/${tokenIdByName.get(k)}?range=7d` : null)} />
        </Card>
      </div>
    </div>
  );
}

/**
 * The error rate and the causes behind it, each with what to do. Causes are
 * ranked by how many failed requests they explain (see Analytics for all).
 */
function ErrorsNeedingAction({ data }: { data: AnalyticsOverview }) {
  const t = data.totals;
  const today = data.series[data.series.length - 1];
  const todayRate = today && today.requests > 0 ? today.errors / today.requests : null;
  const causes = (data.error_causes ?? []).filter((c) => c.key !== 'other').slice(0, 4);
  const tone = t.error_rate > 0.05 ? 'text-red-400' : t.error_rate > 0.01 ? 'text-amber-400' : 'text-emerald-400';
  return (
    <Card title="Errors and actions needed (7 d)" actions={
      <Link href="/dashboard/analytics" className="text-xs font-medium text-indigo-400 hover:text-indigo-300">Error breakdown →</Link>
    }>
      <div className="flex flex-wrap items-baseline gap-x-6 gap-y-1 px-5 pt-4">
        <p className="text-sm text-neutral-400">Error rate <span className={`ml-1 text-2xl font-bold ${tone}`}>{pct(t.error_rate)}</span></p>
        <p className="text-xs text-neutral-500">{t.errors.toLocaleString()} of {t.requests.toLocaleString()} requests failed</p>
        {todayRate !== null && <p className="text-xs text-neutral-500">today (UTC): {pct(todayRate)} of {today.requests.toLocaleString()}</p>}
      </div>
      {causes.length === 0 ? (
        <p className="px-5 py-4 text-sm text-neutral-500">No failed requests in the last 7 days. Nothing to do.</p>
      ) : (
        <ol className="divide-y divide-neutral-800 pb-1 pt-2">
          {causes.map((c, i) => {
            const a = errorAction(c.error_code, c.error_message);
            return (
              <li key={c.key} className="flex flex-col gap-1 px-5 py-3 sm:flex-row sm:items-start sm:gap-4">
                <span className="w-5 shrink-0 text-xs text-neutral-500">{i + 1}</span>
                <div className="min-w-0 flex-1">
                  <p className="text-sm text-neutral-200">
                    {c.agent && <><span className="text-xs font-medium">{c.agent}</span><span className="mx-1.5 text-neutral-600">·</span></>}
                    <span className="font-mono text-xs">{c.model}</span>
                    <span className="mx-1.5 text-neutral-600">·</span>
                    <span className="font-mono text-xs text-neutral-400">{c.http_status ? `${c.http_status} ` : ''}{c.error_code}</span>
                  </p>
                  {c.error_message && <p className="mt-0.5 line-clamp-2 text-xs text-neutral-400" title={c.error_message}>{c.error_message}</p>}
                  <p className="mt-1 text-xs text-neutral-300">
                    → {a.text}{a.href && <> <Link href={a.href} className="text-indigo-400 hover:underline">Open</Link></>}
                  </p>
                </div>
                <div className="shrink-0 text-right text-xs text-neutral-400">
                  <p><span className="text-neutral-200">{c.count.toLocaleString()}</span> failed · {pct(c.share)} of errors</p>
                  <p className="font-mono">+{pct(c.rate_contribution)} error rate</p>
                </div>
              </li>
            );
          })}
        </ol>
      )}
    </Card>
  );
}
