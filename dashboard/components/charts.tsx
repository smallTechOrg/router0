'use client';
import { useMemo, useState } from 'react';

/**
 * Small SVG charts for the Analytics page (no chart library, like the rest of
 * the dashboard). Categorical colours: a fixed order, validated for the dark
 * surface (CVD and contrast); never cycled. A 9th+ series folds into "Other".
 */
export const SERIES = ['#338ced', '#e76624', '#00a888', '#d28e05', '#e24d8b', '#0aac23', '#9887ef', '#eb6263'];
export const OTHER = '#737373';
const MAX_SERIES = 7; // the 8th slot becomes "Other" when there are more

export const usdFmt = (v: number) =>
  v === 0 ? '$0' : v >= 100 ? `$${v.toFixed(0)}` : v >= 1 ? `$${v.toFixed(2)}` : v >= 0.01 ? `$${v.toFixed(3)}` : `$${v.toFixed(5)}`;
export const numFmt = (v: number) =>
  v >= 1e9 ? `${(v / 1e9).toFixed(1)}B` : v >= 1e6 ? `${(v / 1e6).toFixed(1)}M` : v >= 1e4 ? `${(v / 1e3).toFixed(0)}k` : v >= 1e3 ? `${(v / 1e3).toFixed(1)}k` : `${Math.round(v)}`;
export const msFmt = (v: number | null | undefined) => (v == null ? '—' : v >= 10000 ? `${(v / 1000).toFixed(1)} s` : `${v} ms`);

/** A stable colour per key, by rank of total (top keys first), so a key keeps its colour across charts of one view. */
export function colorMap(keys: string[]): Map<string, string> {
  const m = new Map<string, string>();
  keys.slice(0, MAX_SERIES).forEach((k, i) => m.set(k, SERIES[i]));
  return m;
}

function bucketLabel(iso: string, bucket: 'hour' | 'day') {
  const d = new Date(iso);
  return bucket === 'hour'
    ? d.toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', timeZone: 'UTC' }) + ' UTC'
    : d.toLocaleDateString(undefined, { month: 'short', day: 'numeric', timeZone: 'UTC' });
}

function niceMax(v: number) {
  if (v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
  return 10 * p;
}

export interface StackRow { start: string; key: string; value: number }

/**
 * Stacked bars over time: one bar per bucket, one segment per key (top keys,
 * then "Other"). Hover a bar for its breakdown. `buckets` gives the x axis
 * (zero-filled starts), `rows` the per-key values.
 */
export function StackedBars({
  buckets, rows, bucket, format, label, colors, height = 180,
}: {
  buckets: string[]; rows: StackRow[]; bucket: 'hour' | 'day'; format: (v: number) => string; label: string;
  colors: Map<string, string>; height?: number;
}) {
  const [hover, setHover] = useState<number | null>(null);
  const { stacks, max, keys } = useMemo(() => {
    const idx = new Map(buckets.map((b, i) => [new Date(b).getTime(), i]));
    const stacks: { key: string; value: number }[][] = buckets.map(() => []);
    for (const r of rows) {
      const i = idx.get(new Date(r.start).getTime());
      if (i === undefined || r.value <= 0) continue;
      const k = colors.has(r.key) ? r.key : 'Other';
      const seg = stacks[i].find((s) => s.key === k);
      if (seg) seg.value += r.value; else stacks[i].push({ key: k, value: r.value });
    }
    const order = [...colors.keys(), 'Other'];
    stacks.forEach((s) => s.sort((a, b) => order.indexOf(a.key) - order.indexOf(b.key)));
    const max = niceMax(Math.max(0, ...stacks.map((s) => s.reduce((t, x) => t + x.value, 0))));
    const keys = order.filter((k) => stacks.some((s) => s.some((x) => x.key === k)));
    return { stacks, max, keys };
  }, [buckets, rows, colors]);

  const W = 720, H = height, padL = 52, padB = 22, padT = 8;
  const plotW = W - padL - 8, plotH = H - padB - padT;
  const n = Math.max(1, buckets.length);
  const slot = plotW / n;
  const bw = Math.max(2, Math.min(28, slot - 2));
  const ticks = [0, 0.5, 1].map((f) => f * max);
  const every = Math.ceil(n / 8);
  const total = (i: number) => stacks[i].reduce((t, x) => t + x.value, 0);

  return (
    <figure className="relative">
      <svg viewBox={`0 0 ${W} ${H}`} className="w-full" role="img" aria-label={label} onMouseLeave={() => setHover(null)}>
        {ticks.map((t) => {
          const y = padT + plotH - (t / max) * plotH;
          return (
            <g key={t}>
              <line x1={padL} x2={W - 8} y1={y} y2={y} stroke="#262626" strokeWidth={1} />
              <text x={padL - 6} y={y + 4} textAnchor="end" fontSize={10} fill="#a3a3a3">{format(t)}</text>
            </g>
          );
        })}
        {stacks.map((segs, i) => {
          const x = padL + i * slot + (slot - bw) / 2;
          let y = padT + plotH;
          return (
            <g key={i}>
              {segs.map((s, j) => {
                const h = (s.value / max) * plotH;
                y -= h;
                const top = j === segs.length - 1;
                // 2px surface gap between stacked segments
                const gap = j > 0 ? 1 : 0;
                return (
                  <rect key={s.key} x={x} y={y + gap} width={bw} height={Math.max(0, h - gap)} rx={top ? Math.min(3, bw / 3) : 0}
                    fill={colors.get(s.key) ?? OTHER} opacity={hover === null || hover === i ? 1 : 0.55} />
                );
              })}
              {/* hit target: the whole column */}
              <rect x={padL + i * slot} y={padT} width={slot} height={plotH} fill="transparent"
                onMouseEnter={() => setHover(i)} onFocus={() => setHover(i)} tabIndex={-1} />
              {i % every === 0 && (
                <text x={x + bw / 2} y={H - 6} textAnchor="middle" fontSize={10} fill="#a3a3a3">
                  {bucket === 'hour' ? new Date(buckets[i]).getUTCHours().toString().padStart(2, '0') + 'h' : bucketLabel(buckets[i], 'day')}
                </text>
              )}
            </g>
          );
        })}
      </svg>
      {hover !== null && (
        <div className="pointer-events-none absolute top-0 z-10 min-w-[12rem] rounded-lg border border-neutral-700 bg-neutral-900/95 px-3 py-2 text-xs shadow-lg"
          style={{ left: `min(calc(${((padL + hover * slot) / W) * 100}% + 12px), calc(100% - 13rem))` }}>
          <p className="mb-1 font-medium text-neutral-200">{bucketLabel(buckets[hover], bucket)}</p>
          {stacks[hover].length === 0 && <p className="text-neutral-500">No data</p>}
          {[...stacks[hover]].reverse().map((s) => (
            <p key={s.key} className="flex items-center justify-between gap-3 text-neutral-300">
              <span className="flex items-center gap-1.5 truncate"><Swatch color={colors.get(s.key) ?? OTHER} />{s.key}</span>
              <span className="font-mono">{format(s.value)}</span>
            </p>
          ))}
          {stacks[hover].length > 1 && <p className="mt-1 flex justify-between border-t border-neutral-800 pt-1 text-neutral-200"><span>Total</span><span className="font-mono">{format(total(hover))}</span></p>}
        </div>
      )}
      <Legend keys={keys} colors={colors} />
    </figure>
  );
}

export function Swatch({ color }: { color: string }) {
  return <span aria-hidden className="inline-block h-2.5 w-2.5 shrink-0 rounded-sm" style={{ background: color }} />;
}

export function Legend({ keys, colors }: { keys: string[]; colors: Map<string, string> }) {
  if (keys.length < 2) return null;
  return (
    <ul className="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-xs text-neutral-400" aria-label="Legend">
      {keys.map((k) => <li key={k} className="flex items-center gap-1.5"><Swatch color={colors.get(k) ?? OTHER} />{k}</li>)}
    </ul>
  );
}

/** Single-series line over time (e.g. error rate), with a hover crosshair. */
export function LineSeries({
  buckets, values, bucket, format, label, color = SERIES[7], height = 140, detail,
}: {
  buckets: string[]; values: (number | null)[]; bucket: 'hour' | 'day'; format: (v: number) => string; label: string;
  color?: string; height?: number; detail?: (i: number) => React.ReactNode;
}) {
  const [hover, setHover] = useState<number | null>(null);
  const W = 720, H = height, padL = 52, padB = 22, padT = 8;
  const plotW = W - padL - 8, plotH = H - padB - padT;
  const n = Math.max(1, buckets.length);
  const max = niceMax(Math.max(0, ...values.map((v) => v ?? 0)));
  const xAt = (i: number) => padL + (n === 1 ? plotW / 2 : (i / (n - 1)) * plotW);
  const yAt = (v: number) => padT + plotH - (v / max) * plotH;
  const segs: string[] = [];
  let cur = '';
  values.forEach((v, i) => {
    if (v == null) { if (cur) segs.push(cur); cur = ''; return; }
    cur += `${cur ? 'L' : 'M'}${xAt(i).toFixed(1)},${yAt(v).toFixed(1)}`;
  });
  if (cur) segs.push(cur);
  const every = Math.ceil(n / 8);
  return (
    <figure className="relative">
      <svg viewBox={`0 0 ${W} ${H}`} className="w-full" role="img" aria-label={label}
        onMouseLeave={() => setHover(null)}
        onMouseMove={(e) => {
          const r = (e.currentTarget as SVGSVGElement).getBoundingClientRect();
          const x = ((e.clientX - r.left) / r.width) * W;
          const i = Math.round(((x - padL) / plotW) * (n - 1));
          setHover(Math.max(0, Math.min(n - 1, i)));
        }}>
        {[0, 0.5, 1].map((f) => (
          <g key={f}>
            <line x1={padL} x2={W - 8} y1={yAt(f * max)} y2={yAt(f * max)} stroke="#262626" strokeWidth={1} />
            <text x={padL - 6} y={yAt(f * max) + 4} textAnchor="end" fontSize={10} fill="#a3a3a3">{format(f * max)}</text>
          </g>
        ))}
        {segs.map((d, i) => <path key={i} d={d} fill="none" stroke={color} strokeWidth={2} strokeLinejoin="round" />)}
        {values.map((v, i) => v != null && (n <= 31 || hover === i) && (
          <circle key={i} cx={xAt(i)} cy={yAt(v)} r={hover === i ? 4.5 : 2.5} fill={color} stroke="#171717" strokeWidth={2} />
        ))}
        {hover !== null && <line x1={xAt(hover)} x2={xAt(hover)} y1={padT} y2={padT + plotH} stroke="#525252" strokeDasharray="3 3" />}
        {buckets.map((b, i) => i % every === 0 && (
          <text key={b} x={xAt(i)} y={H - 6} textAnchor="middle" fontSize={10} fill="#a3a3a3">
            {bucket === 'hour' ? new Date(b).getUTCHours().toString().padStart(2, '0') + 'h' : bucketLabel(b, 'day')}
          </text>
        ))}
      </svg>
      {hover !== null && (
        <div className="pointer-events-none absolute top-0 z-10 min-w-[10rem] rounded-lg border border-neutral-700 bg-neutral-900/95 px-3 py-2 text-xs shadow-lg"
          style={{ left: `min(calc(${(xAt(hover) / W) * 100}% + 12px), calc(100% - 11rem))` }}>
          <p className="mb-1 font-medium text-neutral-200">{bucketLabel(buckets[hover], bucket)}</p>
          <p className="flex justify-between gap-3 text-neutral-300"><span>{label}</span><span className="font-mono">{values[hover] == null ? 'no requests' : format(values[hover]!)}</span></p>
          {detail?.(hover)}
        </div>
      )}
    </figure>
  );
}

/** Headline number tile. */
export function StatTile({ label, value, hint, tone }: { label: string; value: React.ReactNode; hint?: React.ReactNode; tone?: 'warn' }) {
  return (
    <div className="rounded-xl border border-neutral-800 bg-neutral-900 p-4">
      <p className="mb-1 text-xs text-neutral-400">{label}</p>
      <p className={`text-2xl font-bold ${tone === 'warn' ? 'text-amber-300' : 'text-white'}`}>{value}</p>
      {hint && <p className="mt-1 text-xs text-neutral-500">{hint}</p>}
    </div>
  );
}
