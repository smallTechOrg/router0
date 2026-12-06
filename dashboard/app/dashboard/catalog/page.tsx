'use client';
import { useEffect, useState } from 'react';
import { useAuth, useLoader } from '@/lib/hooks';
import Link from 'next/link';
import {
  errorMessage, getCatalog, providerLabelFor, refreshCatalog,
  type CatalogKind, type CatalogRefresh,
} from '@/lib/api';
import ProviderChip from '@/components/ProviderChip';
import {
  btnPrimary, Card, EmptyState, ErrorBanner, fmtTime, inputCls, Loading, Notice, PageHeader, tdCls, thCls,
} from '@/components/ui';

const KINDS: (CatalogKind | 'all')[] = ['all', 'chat', 'image', 'audio', 'embedding', 'other'];

export default function CatalogPage() {
  const { token, canWrite } = useAuth();
  const [kind, setKind] = useState<CatalogKind | 'all'>('chat');
  const [qInput, setQInput] = useState('');
  const [q, setQ] = useState('');
  useEffect(() => {
    const t = setTimeout(() => setQ(qInput.trim()), 300);
    return () => clearTimeout(t);
  }, [qInput]);

  const catalog = useLoader((t) => getCatalog(t, { q, kind: kind === 'all' ? '' : kind }), token, [q, kind]);

  const [refreshes, setRefreshes] = useState<CatalogRefresh[] | null>(null);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');

  const shownRefreshes = refreshes ?? catalog.data?.refreshes ?? [];

  async function onRefresh() {
    if (!token) return;
    setRefreshing(true); setError('');
    try {
      const r = await refreshCatalog(token);
      setRefreshes(r.refreshes);
      setNotice('Catalog refresh finished.');
      await catalog.reload(true);
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setRefreshing(false);
    }
  }

  const models = catalog.data?.models ?? [];
  const notServed = kind !== 'chat' && kind !== 'embedding';

  return (
    <div className="space-y-6">
      <PageHeader
        title="Model catalog"
        subtitle="Canonical models available through your provider keys. Request any canonical name or alias in the model field."
        actions={canWrite ? (
          <button className={btnPrimary} onClick={onRefresh} disabled={refreshing}>{refreshing ? 'Refreshing…' : 'Refresh now'}</button>
        ) : undefined}
      />
      <ErrorBanner message={catalog.error} onRetry={() => catalog.reload()} />
      <ErrorBanner message={error} />
      <Notice message={notice} />

      {shownRefreshes.length > 0 && (
        <Card title="Provider refresh status">
          <ul className="divide-y divide-neutral-800">
            {shownRefreshes.map((r) => (
              <li key={r.provider} className="flex flex-wrap items-center gap-x-4 gap-y-1 px-5 py-2.5 text-sm">
                <span className="w-44 font-medium text-neutral-100">{providerLabelFor(r.provider)}</span>
                <span className={r.last_status === 'ok' ? 'text-emerald-400' : r.last_status === 'in_progress' ? 'text-amber-400' : 'text-red-400'}>
                  {r.last_status || 'unknown'}
                </span>
                <span className="text-neutral-400">{r.model_count} models</span>
                <span className="text-neutral-500">{r.last_refreshed_at ? fmtTime(r.last_refreshed_at) : 'never refreshed'}</span>
              </li>
            ))}
          </ul>
        </Card>
      )}

      <Card title="Models">
        <div className="flex flex-col gap-3 border-b border-neutral-800 p-4 sm:flex-row sm:items-end">
          <div className="flex-1">
            <label htmlFor="c-q" className="mb-1.5 block text-sm font-medium text-neutral-300">Search</label>
            <input id="c-q" type="search" className={inputCls} value={qInput} onChange={(e) => setQInput(e.target.value)} placeholder="llama" />
          </div>
          <div>
            <label htmlFor="c-kind" className="mb-1.5 block text-sm font-medium text-neutral-300">Kind</label>
            <select id="c-kind" className={inputCls} value={kind} onChange={(e) => setKind(e.target.value as CatalogKind | 'all')}>
              {KINDS.map((k) => <option key={k} value={k}>{k}</option>)}
            </select>
          </div>
        </div>
        {notServed && (
          <p className="border-b border-neutral-800 px-5 py-2.5 text-xs text-amber-300/90">
            Only chat and embedding models are served by router0; other kinds are shown for visibility only.
          </p>
        )}
        {kind === 'embedding' && (
          <p className="border-b border-neutral-800 px-5 py-2.5 text-xs text-neutral-400">
            Embedding models are served by POST /v1/embeddings on providers router0 has an embeddings adapter for (Mesh API).
          </p>
        )}
        {catalog.loading && !catalog.data ? (
          <Loading />
        ) : models.length === 0 ? (
          <EmptyState
            title="No models found"
            hint={q || kind !== 'chat' ? 'Try a different search or kind.' : canWrite ? 'Add a provider key, then click "Refresh now".' : 'Ask an org owner or admin to add a provider key.'}
          />
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <caption className="sr-only">Canonical models and the providers serving them</caption>
              <thead className="border-b border-neutral-800">
                <tr>
                  <th scope="col" className={thCls}>Model</th>
                  <th scope="col" className={thCls}>Kind</th>
                  <th scope="col" className={thCls}>Providers</th>
                  <th scope="col" className={thCls}>Last seen</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-neutral-800">
                {models.map((m) => {
                  const lastSeen = m.providers.map((p) => p.last_seen_at).filter(Boolean).sort().pop();
                  return (
                    <tr key={m.canonical} className="align-top">
                      <td className={`${tdCls} font-mono text-neutral-100`}>{m.canonical}</td>
                      <td className={tdCls}>{m.kind}</td>
                      <td className={tdCls}>
                        <div className="flex flex-wrap gap-1.5">
                          {m.providers.map((p) => (
                            <ProviderChip key={`${p.provider}/${p.provider_model_id}`} provider={p.provider} modelId={p.provider_model_id} available={p.available} />
                          ))}
                        </div>
                      </td>
                      <td className={`${tdCls} whitespace-nowrap text-neutral-500`}>{fmtTime(lastSeen)}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </Card>

      <Card title="Aliases" actions={<Link href="/dashboard/aliases" className="text-xs font-medium text-indigo-300 hover:text-white">Manage aliases →</Link>}>
        {(catalog.data?.aliases ?? []).length === 0 ? (
          <EmptyState title="No aliases" hint="An alias is a name services call as the model; it routes through one or more steps with failover." />
        ) : (
          <ul className="divide-y divide-neutral-800">
            {catalog.data!.aliases.map((a) => (
              <li key={a.alias} className="flex flex-wrap items-center gap-3 px-5 py-3 text-sm">
                <span className="font-mono text-neutral-100">{a.alias}</span>
                <span aria-label="routes to" className="text-neutral-500">→</span>
                <span className="min-w-0 flex-1 truncate font-mono text-neutral-300">
                  {(a.steps ?? []).map((st) => `${st.provider ?? 'any'}: ${st.model}`).join(' → ') || a.canonical_model}
                </span>
                <span className="text-xs text-neutral-500">{(a.strategy ?? 'ordered').replace('_', ' ')}</span>
              </li>
            ))}
          </ul>
        )}
      </Card>
    </div>
  );
}
