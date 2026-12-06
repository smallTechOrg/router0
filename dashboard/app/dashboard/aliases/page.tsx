'use client';
import { useMemo, useState } from 'react';
import clsx from 'clsx';
import { useAuth, useLoader } from '@/lib/hooks';
import {
  ApiError, createAlias, deleteAlias, errorMessage, getProviderModels, listAliases, providerLabelFor, updateAlias,
  type Alias, type AliasCapability, type AliasInput, type AliasStep, type ProviderModelOption, type ProviderModelsResponse,
} from '@/lib/api';
import {
  btnDanger, btnGhost, btnPrimary, Card, EmptyState, ErrorBanner, fmtTime, inputCls, Loading, Notice, PageHeader, tdCls, thCls,
} from '@/components/ui';

/** Capabilities of a chat alias (an embedding alias declares only "embedding"). */
const CAPS: { id: AliasCapability; label: string; hint: string }[] = [
  { id: 'chat', label: 'Chat', hint: 'Chat completions (always on for a chat alias)' },
  { id: 'vision', label: 'Vision', hint: 'Requests with image_url parts' },
  { id: 'tools', label: 'Tools', hint: 'Requests with tools or functions' },
  { id: 'json', label: 'JSON', hint: 'response_format json_object or json_schema' },
];
type AliasKind = 'chat' | 'embedding';
const kindOf = (caps: AliasCapability[]): AliasKind => (caps.includes('embedding') && !caps.includes('chat') ? 'embedding' : 'chat');
const CHECKED_CAPS = ['vision', 'tools', 'json'] as const;
type CheckedCap = (typeof CHECKED_CAPS)[number];

const STRATEGY_HELP: Record<string, string> = {
  ordered: 'Try the steps in order; later steps are fallbacks.',
  round_robin: 'Each request starts at the next step in turn; the rest follow as fallbacks.',
  weighted: 'Pick the first step at random by weight; the rest follow by weight. Weight 0 = fallback only.',
};

const blankDraft = (): AliasInput & { alias: string } => ({
  alias: '', description: '', capabilities: ['chat'], strategy: 'ordered', steps: [{ provider: null, model: '', weight: 1 }],
});

/** Server errors with a hint on what to change. */
function saveError(e: unknown): string {
  if (e instanceof ApiError) {
    if (e.status === 409) return 'An alias with that name already exists. Choose another name or edit the existing one.';
    if (e.code === 'alias_shadows_model') return 'That name is a real model in your catalog. An alias cannot hide a real model; choose another name.';
    if (e.code === 'invalid_alias') return 'Names are 1-64 characters of a-z, 0-9, ".", "_", ":" and "-".';
  }
  return errorMessage(e);
}

type Flag = boolean | null | undefined;

/** Combined flag of a model for a capability across the given provider options. */
function combined(opts: ProviderModelOption[], cap: CheckedCap): Flag {
  if (opts.length === 0) return undefined;
  if (opts.some((o) => o.capabilities[cap] === true)) return true;
  if (opts.every((o) => o.capabilities[cap] === false)) return false;
  return null;
}

function stepSummary(a: Alias): string {
  return a.steps
    .map((s) => `${s.provider ? s.provider : 'any'}: ${s.model}${a.strategy === 'weighted' ? ` (${s.weight})` : ''}`)
    .join(' → ');
}

function CapChips({ caps }: { caps: string[] }) {
  return (
    <div className="flex flex-wrap gap-1">
      {caps.map((c) => (
        <span key={c} className="rounded-md border border-neutral-700 bg-neutral-800 px-1.5 py-0.5 text-[11px] text-neutral-300">{c}</span>
      ))}
    </div>
  );
}

export default function AliasesPage() {
  const { token, canWrite } = useAuth();
  const aliases = useLoader((t) => listAliases(t), token);
  const options = useLoader((t) => getProviderModels(t), token);

  const [draft, setDraft] = useState<(AliasInput & { alias: string }) | null>(null);
  const [editing, setEditing] = useState<string | null>(null); // alias being edited (null = creating)
  const [busy, setBusy] = useState(false);
  const [formErr, setFormErr] = useState('');
  const [notice, setNotice] = useState('');
  const [warnings, setWarnings] = useState<{ alias: string; items: string[] } | null>(null);
  const [confirmDelete, setConfirmDelete] = useState<string | null>(null);
  const [error, setError] = useState('');

  function startCreate() {
    setDraft(blankDraft()); setEditing(null); setFormErr(''); setWarnings(null);
  }
  function startEdit(a: Alias) {
    setDraft({
      alias: a.alias, description: a.description, strategy: a.strategy,
      // An alias is either chat or embedding (an old alias may list both: it is a chat alias).
      capabilities: kindOf(a.capabilities) === 'embedding' ? ['embedding'] : a.capabilities.filter((c) => c !== 'embedding'),
      steps: a.steps.map((s) => ({ ...s })),
    });
    setEditing(a.alias); setFormErr(''); setWarnings(null);
  }

  async function onSave(e: React.FormEvent) {
    e.preventDefault();
    if (!token || !draft) return;
    setBusy(true); setFormErr('');
    const body: AliasInput = {
      description: draft.description.trim(), capabilities: draft.capabilities, strategy: draft.strategy,
      steps: draft.steps.map((s) => ({ provider: s.provider, model: s.model, weight: draft.strategy === 'weighted' ? s.weight : 1 })),
    };
    try {
      const saved = editing
        ? await updateAlias(token, editing, body)
        : await createAlias(token, { ...body, alias: draft.alias.trim().toLowerCase() });
      setNotice(`Alias "${saved.alias}" ${editing ? 'updated' : 'created'}.`);
      setWarnings(saved.warnings && saved.warnings.length ? { alias: saved.alias, items: saved.warnings } : null);
      setDraft(null); setEditing(null);
      await aliases.reload(true);
    } catch (err) {
      setFormErr(saveError(err));
    } finally {
      setBusy(false);
    }
  }

  async function onDelete(alias: string) {
    if (!token) return;
    setError('');
    try {
      await deleteAlias(token, alias);
      setNotice(`Alias "${alias}" deleted.`);
      setConfirmDelete(null);
      if (editing === alias) { setDraft(null); setEditing(null); }
      await aliases.reload(true);
    } catch (err) {
      setError(errorMessage(err));
    }
  }

  const list = aliases.data?.aliases ?? [];

  return (
    <div className="space-y-6">
      <PageHeader
        title="Aliases"
        subtitle="Named routes your services call as the model. Each alias tries its steps (a model on a provider, or on any provider) with a strategy and fails over between them."
        actions={canWrite && !draft ? <button className={btnPrimary} onClick={startCreate}>New alias</button> : undefined}
      />
      <ErrorBanner message={aliases.error || options.error} onRetry={() => { aliases.reload(); options.reload(); }} />
      <ErrorBanner message={error} />
      <Notice message={notice} />
      {warnings && (
        <div role="status" className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-4 py-3 text-sm text-amber-200">
          <p className="font-medium">Saved &quot;{warnings.alias}&quot; with warnings:</p>
          <ul className="mt-1 list-disc space-y-0.5 pl-5 text-amber-200/90">
            {warnings.items.map((w) => <li key={w}>{w}</li>)}
          </ul>
          <button className="mt-2 text-xs text-amber-300 underline hover:text-white" onClick={() => setWarnings(null)}>Dismiss</button>
        </div>
      )}

      {draft && canWrite && (
        <AliasEditor
          draft={draft}
          setDraft={setDraft}
          editing={editing}
          options={options.data}
          optionsLoading={options.loading}
          busy={busy}
          error={formErr}
          onSubmit={onSave}
          onCancel={() => { setDraft(null); setEditing(null); setFormErr(''); }}
        />
      )}

      <Card title="Aliases">
        {aliases.loading && !aliases.data ? (
          <Loading />
        ) : list.length === 0 ? (
          <EmptyState
            title="No aliases yet"
            hint={canWrite ? 'Create one to give services a stable model name with failover across providers and models.' : 'An org owner or admin can create aliases.'}
            action={canWrite && !draft ? <button className={btnPrimary} onClick={startCreate}>New alias</button> : undefined}
          />
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <caption className="sr-only">Model aliases</caption>
              <thead className="border-b border-neutral-800">
                <tr>
                  <th scope="col" className={thCls}>Name</th>
                  <th scope="col" className={thCls}>Strategy</th>
                  <th scope="col" className={thCls}>Capabilities</th>
                  <th scope="col" className={thCls}>Steps</th>
                  <th scope="col" className={thCls}>Updated</th>
                  {canWrite && <th scope="col" className={thCls}><span className="sr-only">Actions</span></th>}
                </tr>
              </thead>
              <tbody className="divide-y divide-neutral-800">
                {list.map((a) => (
                  <tr key={a.alias} className="align-top">
                    <td className={tdCls}>
                      <p className="font-mono text-neutral-100">{a.alias}</p>
                      {a.description && <p className="mt-0.5 max-w-xs text-xs text-neutral-500">{a.description}</p>}
                    </td>
                    <td className={`${tdCls} whitespace-nowrap`}>{a.strategy.replace('_', ' ')}</td>
                    <td className={tdCls}><CapChips caps={a.capabilities} /></td>
                    <td className={tdCls}>
                      <p className="text-neutral-200">{a.steps.length}</p>
                      <p className="mt-0.5 max-w-md break-words font-mono text-xs text-neutral-500">{stepSummary(a)}</p>
                    </td>
                    <td className={`${tdCls} whitespace-nowrap text-neutral-500`}>{fmtTime(a.updated_at || a.created_at)}</td>
                    {canWrite && (
                      <td className={`${tdCls} whitespace-nowrap text-right`}>
                        {confirmDelete === a.alias ? (
                          <span className="inline-flex items-center gap-2" role="group" aria-label={`Confirm deleting ${a.alias}`}>
                            <span className="text-xs text-red-300">Delete? Callers get 404.</span>
                            <button className={btnDanger} onClick={() => onDelete(a.alias)}>Delete</button>
                            <button className={btnGhost} onClick={() => setConfirmDelete(null)}>Cancel</button>
                          </span>
                        ) : (
                          <span className="inline-flex gap-2">
                            <button className={btnGhost} onClick={() => startEdit(a)} aria-label={`Edit alias ${a.alias}`}>Edit</button>
                            <button className={btnDanger} onClick={() => setConfirmDelete(a.alias)} aria-label={`Delete alias ${a.alias}`}>Delete</button>
                          </span>
                        )}
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Card>
    </div>
  );
}

function AliasEditor({
  draft, setDraft, editing, options, optionsLoading, busy, error, onSubmit, onCancel,
}: {
  draft: AliasInput & { alias: string };
  setDraft: (d: AliasInput & { alias: string }) => void;
  editing: string | null;
  options: ProviderModelsResponse | null;
  optionsLoading: boolean;
  busy: boolean;
  error: string;
  onSubmit: (e: React.FormEvent) => void;
  onCancel: () => void;
}) {
  const kind = kindOf(draft.capabilities);
  // Only models of the alias's kind can be steps: chat models for a chat alias,
  // embedding models for an embedding alias. Providers without any are hidden
  // (unless a step already uses them).
  const providers = useMemo(
    () => (options?.providers ?? [])
      .map((p) => ({ ...p, models: p.models.filter((o) => (o.kind ?? 'chat') === kind) }))
      .filter((p) => p.models.length > 0 || draft.steps.some((s) => s.provider === p.provider)),
    [options, kind, draft.steps],
  );
  const strategies = options?.strategies?.length ? options.strategies : ['ordered', 'round_robin', 'weighted'];
  const declared = CHECKED_CAPS.filter((c) => draft.capabilities.includes(c));
  const weighted = draft.strategy === 'weighted';

  // model -> provider options, for "Any provider" steps.
  const byModel = useMemo(() => {
    const m = new Map<string, ProviderModelOption[]>();
    for (const p of providers) for (const o of p.models) m.set(o.model, [...(m.get(o.model) ?? []), o]);
    return m;
  }, [providers]);

  const set = (patch: Partial<AliasInput & { alias: string }>) => setDraft({ ...draft, ...patch });
  const setStep = (i: number, patch: Partial<AliasStep>) =>
    set({ steps: draft.steps.map((s, j) => (j === i ? { ...s, ...patch } : s)) });
  const move = (i: number, d: number) => {
    const steps = [...draft.steps];
    const [s] = steps.splice(i, 1);
    steps.splice(i + d, 0, s);
    set({ steps });
  };

  function toggleCap(c: AliasCapability, on: boolean) {
    let caps = on ? Array.from(new Set([...draft.capabilities, c])) : draft.capabilities.filter((x) => x !== c);
    if (!caps.includes('chat')) caps = ['chat', ...caps];
    set({ capabilities: CAPS.map((x) => x.id).filter((x) => caps.includes(x)) });
  }

  /** Switching between a chat and an embedding alias resets the step models (they must be of the new kind). */
  function setKind(k: AliasKind) {
    if (k === kind) return;
    set({
      capabilities: k === 'embedding' ? ['embedding'] : ['chat'],
      steps: draft.steps.map((s) => ({ ...s, provider: null, model: '' })),
    });
  }

  /** Options for a step's provider, each with its combined capability flags. */
  function modelOptions(provider: string | null): { model: string; id: string; flags: Record<CheckedCap, Flag>; available: boolean }[] {
    if (provider) {
      const p = providers.find((x) => x.provider === provider);
      return (p?.models ?? []).map((o) => ({
        model: o.model, id: o.provider_model_id, available: o.available,
        flags: { vision: o.capabilities.vision, tools: o.capabilities.tools, json: o.capabilities.json },
      }));
    }
    return Array.from(byModel.entries())
      .sort(([a], [b]) => a.localeCompare(b))
      .map(([model, opts]) => ({
        model, id: opts.map((o) => o.provider_model_id).join(', '), available: opts.some((o) => o.available),
        flags: { vision: combined(opts, 'vision'), tools: combined(opts, 'tools'), json: combined(opts, 'json') },
      }));
  }

  return (
    <Card title={editing ? `Edit alias "${editing}"` : 'New alias'}>
      <form onSubmit={onSubmit} className="space-y-5 p-5">
        <div className="grid gap-4 md:grid-cols-2">
          <div>
            <label htmlFor="al-name" className="mb-1.5 block text-sm font-medium text-neutral-300">Name</label>
            <input
              id="al-name" className={`${inputCls} font-mono`} value={draft.alias} disabled={!!editing} required
              onChange={(e) => set({ alias: e.target.value })} placeholder="smart-chat" aria-describedby="al-name-help"
            />
            <p id="al-name-help" className="mt-1 text-xs text-neutral-500">
              {editing ? 'Names cannot be changed. Create a new alias to rename.' : 'What services send as "model". a-z, 0-9, ".", "_", ":", "-".'}
            </p>
          </div>
          <div>
            <label htmlFor="al-desc" className="mb-1.5 block text-sm font-medium text-neutral-300">Description</label>
            <input id="al-desc" className={inputCls} value={draft.description} maxLength={500}
              onChange={(e) => set({ description: e.target.value })} placeholder="Fast chat for support agents" />
          </div>
        </div>

        <fieldset>
          <legend className="mb-1.5 text-sm font-medium text-neutral-300">Type</legend>
          <div className="flex flex-wrap gap-x-5 gap-y-2">
            <label className="flex items-center gap-2 text-sm text-neutral-300">
              <input type="radio" name="al-kind" checked={kind === 'chat'} onChange={() => setKind('chat')} />
              Chat <span className="text-xs text-neutral-500">(POST /v1/chat/completions)</span>
            </label>
            <label className="flex items-center gap-2 text-sm text-neutral-300">
              <input type="radio" name="al-kind" checked={kind === 'embedding'} onChange={() => setKind('embedding')} />
              Embeddings <span className="text-xs text-neutral-500">(POST /v1/embeddings)</span>
            </label>
          </div>
          <p className="mt-1 text-xs text-neutral-500">
            {kind === 'embedding'
              ? 'Steps are embedding models. Chat requests to this alias are rejected with 400. Keep every step on the same embedding model family and dimensions: vectors from different models cannot be compared.'
              : 'Steps are chat models. Embeddings requests to this alias are rejected with 400.'}
          </p>
        </fieldset>

        {kind === 'chat' && (
          <fieldset>
            <legend className="mb-1.5 text-sm font-medium text-neutral-300">Capabilities</legend>
            <p className="mb-2 text-xs text-neutral-500">Requests that need a capability the alias does not declare are rejected with 400. Models known to lack a declared capability cannot be added.</p>
            <div className="flex flex-wrap gap-x-5 gap-y-2">
              {CAPS.map((c) => (
                <label key={c.id} className="flex items-center gap-2 text-sm text-neutral-300" title={c.hint}>
                  <input type="checkbox" checked={draft.capabilities.includes(c.id)} disabled={c.id === 'chat'}
                    onChange={(e) => toggleCap(c.id, e.target.checked)} />
                  {c.label}
                </label>
              ))}
            </div>
          </fieldset>
        )}

        <div className="max-w-md">
          <label htmlFor="al-strategy" className="mb-1.5 block text-sm font-medium text-neutral-300">Strategy</label>
          <select id="al-strategy" className={inputCls} value={draft.strategy} onChange={(e) => set({ strategy: e.target.value })}>
            {strategies.map((s) => <option key={s} value={s}>{s.replace('_', ' ')}</option>)}
          </select>
          <p className="mt-1 text-xs text-neutral-500">{STRATEGY_HELP[draft.strategy] ?? ''}</p>
        </div>

        <fieldset>
          <legend className="mb-1.5 text-sm font-medium text-neutral-300">Steps</legend>
          <p className="mb-3 text-xs text-neutral-500">
            Each step calls a model on one provider with that provider&apos;s keys, or on any provider in your routing order.
            Steps are numbered from 0, as in the X-Router0-Alias-Step header.
          </p>
          {optionsLoading && !options ? <Loading label="Loading models…" /> : (
            <ol className="space-y-3">
              {draft.steps.map((s, i) => {
                const opts = modelOptions(s.provider);
                const shown = opts.filter((o) => o.model === s.model || declared.every((c) => o.flags[c] !== false));
                const cur = opts.find((o) => o.model === s.model);
                const unknown = cur ? declared.filter((c) => cur.flags[c] === null || cur.flags[c] === undefined) : [];
                const lacking = cur ? declared.filter((c) => cur.flags[c] === false) : [];
                return (
                  <li key={i} className="rounded-lg border border-neutral-800 bg-neutral-950/40 p-3">
                    <div className="flex flex-wrap items-end gap-3">
                      <span className="pb-2.5 font-mono text-xs text-neutral-500">#{i}</span>
                      <div className="min-w-[10rem]">
                        <label htmlFor={`st-p-${i}`} className="mb-1 block text-xs text-neutral-400">Provider</label>
                        <select id={`st-p-${i}`} className={inputCls} value={s.provider ?? ''}
                          onChange={(e) => setStep(i, { provider: e.target.value || null, model: '' })}>
                          <option value="">Any provider</option>
                          {providers.map((p) => <option key={p.provider} value={p.provider}>{providerLabelFor(p.provider)}</option>)}
                        </select>
                      </div>
                      <div className="min-w-[14rem] flex-1">
                        <label htmlFor={`st-m-${i}`} className="mb-1 block text-xs text-neutral-400">Model</label>
                        <select id={`st-m-${i}`} className={`${inputCls} font-mono`} value={s.model} required
                          onChange={(e) => setStep(i, { model: e.target.value })}>
                          <option value="" disabled>Choose a model…</option>
                          {s.model && !cur && <option value={s.model}>{s.model} (not offered now)</option>}
                          {shown.map((o) => {
                            const unk = declared.filter((c) => o.flags[c] === null || o.flags[c] === undefined);
                            return (
                              <option key={o.model} value={o.model}>
                                {o.model}{unk.length ? ` (unknown: ${unk.join(', ')})` : ''}{o.available ? '' : ' (unavailable)'}
                              </option>
                            );
                          })}
                        </select>
                      </div>
                      {weighted && (
                        <div className="w-24">
                          <label htmlFor={`st-w-${i}`} className="mb-1 block text-xs text-neutral-400">Weight</label>
                          <input id={`st-w-${i}`} type="number" min={0} step={1} className={inputCls} value={s.weight}
                            onChange={(e) => setStep(i, { weight: Math.max(0, Math.floor(Number(e.target.value) || 0)) })} />
                        </div>
                      )}
                      <div className="flex gap-1.5 pb-1">
                        <button type="button" className={btnGhost} onClick={() => move(i, -1)} disabled={i === 0} aria-label={`Move step ${i} up`}>↑</button>
                        <button type="button" className={btnGhost} onClick={() => move(i, 1)} disabled={i === draft.steps.length - 1} aria-label={`Move step ${i} down`}>↓</button>
                        <button type="button" className={btnDanger} onClick={() => set({ steps: draft.steps.filter((_, j) => j !== i) })}
                          disabled={draft.steps.length === 1} aria-label={`Remove step ${i}`}>Remove</button>
                      </div>
                    </div>
                    {(unknown.length > 0 || lacking.length > 0) && (
                      <p className={clsx('mt-2 text-xs', lacking.length ? 'text-red-300' : 'text-amber-300/90')}>
                        {lacking.length > 0 && `This model does not support ${lacking.join(', ')}; saving will be refused. `}
                        {unknown.length > 0 && `Support for ${unknown.join(', ')} is unknown; requests needing it will still be sent here.`}
                      </p>
                    )}
                  </li>
                );
              })}
            </ol>
          )}
          <button type="button" className={`${btnGhost} mt-3`} disabled={draft.steps.length >= 10}
            onClick={() => set({ steps: [...draft.steps, { provider: null, model: '', weight: 1 }] })}>
            Add step
          </button>
          {weighted && draft.steps.every((s) => s.weight <= 0) && (
            <p className="mt-2 text-xs text-red-300">A weighted alias needs at least one step with a weight above 0.</p>
          )}
          {providers.length === 0 && !optionsLoading && (
            <p className="mt-2 text-xs text-amber-300/90">
              {kind === 'embedding'
                ? 'No provider with an active key offers an embedding model router0 can call (Mesh API does). Add a key on the Provider Keys page first.'
                : 'No provider has an active key. Add one on the Provider Keys page first.'}
            </p>
          )}
        </fieldset>

        {error && <p role="alert" className="text-sm text-red-300">{error}</p>}
        <div className="flex gap-2">
          <button type="submit" className={btnPrimary} disabled={busy || draft.steps.some((s) => !s.model)}>
            {busy ? 'Saving…' : editing ? 'Save changes' : 'Create alias'}
          </button>
          <button type="button" className={btnGhost} onClick={onCancel}>Cancel</button>
        </div>
      </form>
    </Card>
  );
}
