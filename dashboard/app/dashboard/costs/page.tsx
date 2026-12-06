'use client';
import { useAuth, useLoader } from '@/lib/hooks';
import { getCosts, listKeys, providerLabelFor } from '@/lib/api';
import KeyStateBadge from '@/components/KeyStateBadge';
import SpendBar from '@/components/SpendBar';
import { Card, EmptyState, ErrorBanner, Loading, PageHeader, tdCls, thCls } from '@/components/ui';

// api.md only says: grouped by (provider, canonical model, key label) over the last 30 days.
// The response is parsed defensively: the first array-valued field is treated as the rows.
type Row = Record<string, any>;

function extractRows(d: Record<string, unknown> | null): Row[] {
  if (!d) return [];
  for (const k of ['rows', 'costs', 'items', 'by_key', 'by_provider']) {
    if (Array.isArray(d[k])) return d[k] as Row[];
  }
  const first = Object.values(d).find(Array.isArray);
  return (first as Row[]) ?? [];
}

const num = (v: unknown) => (typeof v === 'number' ? v : Number(v) || 0);

export default function CostsPage() {
  const { token } = useAuth();
  const { data, error, loading, reload } = useLoader((t) => getCosts(t), token);
  const keys = useLoader((t) => listKeys(t), token);
  const month = new Date().toLocaleString(undefined, { month: 'long', year: 'numeric', timeZone: 'UTC' });
  const rows = extractRows(data);
  const total = rows.reduce((s, r) => s + num(r.estimated_cost_usd), 0);
  const requests = rows.reduce((s, r) => s + num(r.request_count ?? r.requests), 0);
  const byToken: Row[] = Array.isArray(data?.by_token) ? (data!.by_token as Row[]) : [];

  return (
    <div className="space-y-6">
      <PageHeader title="Costs" subtitle={<>Estimated spend: this month per key, and the last 30 days by service token and by provider, model and key. Trends, agents and latency are on the <a href="/dashboard/analytics" className="text-indigo-300 hover:underline">Analytics</a> page.</>} />
      <ErrorBanner message={error} onRetry={() => reload()} />
      {loading && !data ? <Card><Loading /></Card> : (
        <>
          <div className="grid gap-4 sm:grid-cols-2">
            <Card className="p-4"><p className="mb-1 text-xs text-neutral-400">Estimated total</p><p className="text-2xl font-bold text-white">${total.toFixed(4)}</p></Card>
            <Card className="p-4"><p className="mb-1 text-xs text-neutral-400">Requests</p><p className="text-2xl font-bold text-white">{requests.toLocaleString()}</p></Card>
          </div>
          <Card title={`This month by key (${month}, UTC)`}>
            <ErrorBanner message={keys.error} onRetry={() => keys.reload()} />
            {keys.loading && !keys.data ? <Loading /> : (keys.data?.keys ?? []).length === 0 ? (
              <EmptyState title="No provider keys" hint="Add keys on the Provider Keys page." />
            ) : (
              <ul className="divide-y divide-neutral-800">
                {(keys.data?.keys ?? []).map((k) => (
                  <li key={k.id} className="flex flex-wrap items-center gap-4 px-5 py-3">
                    <div className="w-48 min-w-0">
                      <p className="truncate text-sm font-medium text-neutral-100">{k.label}</p>
                      <p className="text-xs text-neutral-500">{providerLabelFor(k.provider)}</p>
                    </div>
                    <SpendBar spend={k.month_spend_usd ?? 0} budget={k.monthly_budget_usd} className="flex-1" />
                    <KeyStateBadge keyInfo={k} />
                  </li>
                ))}
              </ul>
            )}
          </Card>
          <Card title="By service token (last 30 days)">
            {byToken.length === 0 ? (
              <EmptyState title="No requests in the last 30 days" />
            ) : (
              <div className="overflow-x-auto">
                <table className="w-full text-sm">
                  <caption className="sr-only">Costs by service token</caption>
                  <thead>
                    <tr className="border-b border-neutral-800">
                      {['Token', 'Requests', 'Errors', 'Est. cost', 'Share'].map((h) => <th key={h} scope="col" className={thCls}>{h}</th>)}
                    </tr>
                  </thead>
                  <tbody>
                    {byToken.map((r, i) => {
                      const cost = num(r.estimated_cost_usd);
                      const share = total > 0 ? (cost / total) * 100 : 0;
                      return (
                        <tr key={r.token_id ?? `none-${i}`} className="border-b border-neutral-800/50">
                          <td className={tdCls}>
                            <span className="font-medium text-neutral-100">{r.token_name ?? 'deleted token'}</span>
                            {r.revoked && <span className="ml-2 text-xs text-neutral-500">(revoked)</span>}
                          </td>
                          <td className={tdCls}>{num(r.request_count).toLocaleString()}</td>
                          <td className={tdCls}>
                            {num(r.error_count).toLocaleString()}
                            {num(r.request_count) > 0 && <span className="ml-1 text-xs text-neutral-500">({((num(r.error_count) / num(r.request_count)) * 100).toFixed(1)}%)</span>}
                          </td>
                          <td className={`${tdCls} font-mono`}>${cost.toFixed(6)}</td>
                          <td className={tdCls}>
                            <div className="flex items-center gap-2">
                              <div className="h-1.5 w-24 overflow-hidden rounded-full bg-neutral-800" aria-hidden="true">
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
            )}
          </Card>
          <Card title="Last 30 days">
            <div className="overflow-x-auto">
              <table className="w-full text-sm">
                <caption className="sr-only">Costs by provider, model and key</caption>
                <thead>
                  <tr className="border-b border-neutral-800">
                    {['Provider', 'Model', 'Key', 'Requests', 'Input tokens', 'Output tokens', 'Est. cost'].map((h) => <th key={h} scope="col" className={thCls}>{h}</th>)}
                  </tr>
                </thead>
                <tbody>
                  {rows.map((r, i) => (
                    <tr key={i} className="border-b border-neutral-800/50">
                      <td className={tdCls}>{r.provider ?? '—'}</td>
                      <td className={`${tdCls} font-mono text-xs`}>{r.canonical_model ?? r.model ?? '—'}</td>
                      <td className={tdCls}>{r.key_label ?? '—'}</td>
                      <td className={tdCls}>{num(r.request_count ?? r.requests).toLocaleString()}</td>
                      <td className={tdCls}>{num(r.input_tokens).toLocaleString()}</td>
                      <td className={tdCls}>{num(r.output_tokens).toLocaleString()}</td>
                      <td className={`${tdCls} font-mono`}>
                        ${num(r.estimated_cost_usd).toFixed(6)}
                        {num(r.unpriced_requests) > 0 && (
                          <span className="ml-1.5 rounded bg-amber-500/10 px-1.5 py-0.5 font-sans text-[11px] text-amber-300" title="Requests with tokens but no known price: their cost is missing, not zero.">
                            +{num(r.unpriced_requests)} unpriced
                          </span>
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
            {!error && rows.length === 0 && <EmptyState title="No cost data yet" hint="Costs appear after requests are served." />}
          </Card>
        </>
      )}
    </div>
  );
}
