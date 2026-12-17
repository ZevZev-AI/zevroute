import { ReactNode, useEffect, useMemo, useRef, useState } from 'react';
import { clock } from './format';
import { usePrefs } from './hooks';

const rangeSeconds: Record<string, number> = { '15m': 900, '1h': 3600, '6h': 21600, '24h': 86400, '7d': 604800 };

function useWidth<T extends HTMLElement>(): [React.RefObject<T>, number] {
  const ref = useRef<T>(null);
  const [w, setW] = useState(600);
  useEffect(() => {
    if (!ref.current) return;
    const ro = new ResizeObserver(e => setW(Math.max(200, Math.floor(e[0].contentRect.width))));
    ro.observe(ref.current);
    return () => ro.disconnect();
  }, []);
  return [ref, w];
}

export interface LineSeries {
  name: string;
  color: string;
  points: [number, number][];
}

function niceMax(v: number): number {
  if (v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
  return 10 * p;
}

export function Legend({ items }: { items: { name: string; color: string }[] }) {
  if (items.length < 2) return null;
  return (
    <div className="legend">
      {items.map(i => (
        <span className="key" key={i.name}>
          <span className="sw" style={{ background: i.color }} />
          {i.name}
        </span>
      ))}
    </div>
  );
}

// LineChart: time series on one y axis, crosshair + tooltip on hover.
export function LineChart({ series, height = 180, yFormat = (v: number) => String(v), yMax, area = false, title }: {
  series: LineSeries[];
  height?: number;
  yFormat?: (v: number) => string;
  yMax?: number;
  area?: boolean;
  title?: string;
}) {
  const [ref, width] = useWidth<HTMLDivElement>();
  const [hover, setHover] = useState<number | null>(null);
  const { range } = usePrefs();
  const pad = { l: 48, r: 12, t: 8, b: 22 };
  const times = useMemo(() => {
    const s = new Set<number>();
    series.forEach(x => x.points.forEach(p => s.add(p[0])));
    return [...s].sort((a, b) => a - b);
  }, [series]);
  if (!times.length) {
    return <div className="empty">{title ? title + '：' : ''}这个时间范围内没有数据</div>;
  }
  // The x axis spans the selected range, so a fresh series reads as "just started".
  const t1 = Math.max(times[times.length - 1], Math.floor(Date.now() / 1000));
  const t0 = Math.min(times[0], t1 - (rangeSeconds[range] || 3600));
  const max = yMax ?? niceMax(Math.max(0, ...series.flatMap(s => s.points.map(p => p[1]))));
  const iw = width - pad.l - pad.r, ih = height - pad.t - pad.b;
  const x = (t: number) => pad.l + (t1 === t0 ? iw / 2 : ((t - t0) / (t1 - t0)) * iw);
  const y = (v: number) => pad.t + ih - (Math.min(v, max) / max) * ih;
  const ticks = [0, 0.25, 0.5, 0.75, 1].map(f => f * max);
  const xticks = Array.from({ length: 5 }, (_, i) => t0 + ((t1 - t0) * i) / 4);
  const xlabel = (t: number) => (t1 - t0 > 86400 ? `${new Date(t * 1000).getMonth() + 1}/${new Date(t * 1000).getDate()} ${clock(t)}` : clock(t));
  const path = (pts: [number, number][]) => pts.map((p, i) => `${i ? 'L' : 'M'}${x(p[0]).toFixed(1)},${y(p[1]).toFixed(1)}`).join('');
  const onMove = (e: React.MouseEvent) => {
    const r = (e.currentTarget as SVGElement).getBoundingClientRect();
    const px = e.clientX - r.left;
    let best = 0;
    for (let i = 1; i < times.length; i++) if (Math.abs(x(times[i]) - px) < Math.abs(x(times[best]) - px)) best = i;
    setHover(best);
  };
  const ht = hover !== null ? times[hover] : null;
  return (
    <div className="chart" ref={ref}>
      <Legend items={series} />
      <svg width={width} height={height} onMouseMove={onMove} onMouseLeave={() => setHover(null)} role="img" aria-label={title}>
        <g className="grid">
          {ticks.map(v => <line key={v} x1={pad.l} x2={width - pad.r} y1={y(v)} y2={y(v)} />)}
        </g>
        {ticks.map(v => <text key={v} x={pad.l - 6} y={y(v) + 4} textAnchor="end">{yFormat(v)}</text>)}
        {xticks.map((t, i) => <text key={i} x={x(t)} y={height - 6} textAnchor={i === 0 ? 'start' : i === 4 ? 'end' : 'middle'}>{xlabel(t)}</text>)}
        <line className="axis" x1={pad.l} x2={width - pad.r} y1={y(0)} y2={y(0)} />
        {series.map(s => (
          <g key={s.name}>
            {area && s.points.length > 1 && (
              <path d={`${path(s.points)}L${x(s.points[s.points.length - 1][0])},${y(0)}L${x(s.points[0][0])},${y(0)}Z`} fill={s.color} opacity={0.1} />
            )}
            <path d={path(s.points)} fill="none" stroke={s.color} strokeWidth={2} strokeLinejoin="round" strokeLinecap="round" />
            {s.points.length === 1 && <circle cx={x(s.points[0][0])} cy={y(s.points[0][1])} r={4} fill={s.color} />}
          </g>
        ))}
        {ht !== null && (
          <g>
            <line x1={x(ht)} x2={x(ht)} y1={pad.t} y2={pad.t + ih} stroke="var(--axis)" />
            {series.map(s => {
              const p = s.points.find(p => p[0] === ht);
              return p ? <circle key={s.name} cx={x(ht)} cy={y(p[1])} r={4} fill={s.color} stroke="var(--surface)" strokeWidth={2} /> : null;
            })}
          </g>
        )}
        <rect x={pad.l} y={pad.t} width={iw} height={ih} fill="transparent" />
      </svg>
      {ht !== null && (
        <div className="tip" style={{ left: Math.min(x(ht) + 12, width - 180), top: 24 }}>
          <div className="t">{new Date(ht * 1000).toLocaleTimeString()}</div>
          {series.map(s => {
            const p = s.points.find(p => p[0] === ht);
            return (
              <div className="r" key={s.name}>
                <span className="dot" style={{ background: s.color }} />
                {s.name}
                <b>{p ? yFormat(p[1]) : '–'}</b>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}

// StackBar: one horizontal stacked bar (segments separated by 2px gaps).
export function StackBar({ parts, total, height = 14, tip }: {
  parts: { key: string; value: number; color: string; label: string }[];
  total?: number;
  height?: number;
  tip?: (p: { key: string; value: number; label: string }) => ReactNode;
}) {
  const [hover, setHover] = useState<string | null>(null);
  const sum = total ?? parts.reduce((a, p) => a + p.value, 0);
  const shown = parts.filter(p => p.value > 0);
  if (sum <= 0 || !shown.length) return <div className="bar-track" style={{ height }}><div style={{ flex: 1, background: 'var(--surface-2)' }} /></div>;
  const h = shown.find(p => p.key === hover);
  return (
    <div className="chart" onMouseLeave={() => setHover(null)}>
      <div className="bar-track" style={{ height }}>
        {shown.map(p => (
          <div key={p.key} style={{ flex: `${p.value} 0 0`, background: p.color }} onMouseEnter={() => setHover(p.key)} />
        ))}
      </div>
      {h && <div className="tip" style={{ top: height + 6, left: 0 }}>{tip ? tip(h) : <div className="r">{h.label}<b>{h.value.toLocaleString()}</b></div>}</div>}
    </div>
  );
}

// Histogram of latency buckets (cumulative le counts) with a budget marker.
export function LatencyHistogram({ buckets, budgetMS, height = 160 }: { buckets: { le_ms: number; count: number }[]; budgetMS: number; height?: number }) {
  const [ref, width] = useWidth<HTMLDivElement>();
  const [hover, setHover] = useState<number | null>(null);
  const bins = useMemo(() => {
    const out: { from: number; to: number; count: number }[] = [];
    let prevLe = 0, prevCount = 0;
    for (const b of buckets) {
      const c = Math.max(0, b.count - prevCount);
      out.push({ from: prevLe, to: b.le_ms, count: c });
      prevLe = b.le_ms < 0 ? prevLe : b.le_ms;
      prevCount = b.count;
    }
    return out;
  }, [buckets]);
  if (!bins.length || bins.every(b => b.count === 0)) return <div className="empty">这个时间范围内没有请求</div>;
  const pad = { l: 40, r: 8, t: 10, b: 34 };
  const iw = width - pad.l - pad.r, ih = height - pad.t - pad.b;
  const max = niceMax(Math.max(...bins.map(b => b.count)));
  const bw = iw / bins.length;
  const thick = Math.min(24, bw - 2);
  const label = (b: { from: number; to: number }) => (b.to < 0 ? `>${fmt(b.from)}` : `≤${fmt(b.to)}`);
  const budgetIdx = bins.findIndex(b => b.to >= budgetMS || b.to < 0);
  return (
    <div className="chart" ref={ref}>
      <svg width={width} height={height} onMouseLeave={() => setHover(null)}>
        <g className="grid">{[0.5, 1].map(f => <line key={f} x1={pad.l} x2={width - pad.r} y1={pad.t + ih - f * ih} y2={pad.t + ih - f * ih} />)}</g>
        {[0, 0.5, 1].map(f => <text key={f} x={pad.l - 6} y={pad.t + ih - f * ih + 4} textAnchor="end">{Math.round(f * max).toLocaleString()}</text>)}
        {bins.map((b, i) => {
          const hgt = (b.count / max) * ih;
          const cx = pad.l + bw * i + bw / 2;
          const over = budgetIdx >= 0 && i > budgetIdx;
          return (
            <g key={i} onMouseEnter={() => setHover(i)}>
              <rect x={cx - bw / 2} y={pad.t} width={bw} height={ih} fill="transparent" />
              {hgt > 0 && <path d={roundTop(cx - thick / 2, pad.t + ih - hgt, thick, hgt)} fill={over ? 'var(--critical)' : 'var(--seq)'} />}
              {(i % Math.ceil(bins.length / 8) === 0 || i === bins.length - 1) && (
                <text x={cx} y={height - 18} textAnchor="middle">{label(b)}</text>
              )}
            </g>
          );
        })}
        <line className="axis" x1={pad.l} x2={width - pad.r} y1={pad.t + ih} y2={pad.t + ih} />
        {budgetIdx >= 0 && (
          <g>
            <line x1={pad.l + bw * (budgetIdx + 1)} x2={pad.l + bw * (budgetIdx + 1)} y1={pad.t - 4} y2={pad.t + ih} stroke="var(--critical)" strokeWidth={2} />
            <text x={pad.l + bw * (budgetIdx + 1) + 4} y={pad.t + 8}>预算 {fmt(budgetMS)}</text>
          </g>
        )}
        <text x={pad.l} y={height - 2}>耗时分布（红色为超出预算）</text>
      </svg>
      {hover !== null && (
        <div className="tip" style={{ left: Math.min(pad.l + bw * hover + bw, width - 140), top: 10 }}>
          <div className="t">{bins[hover].to < 0 ? `> ${fmt(bins[hover].from)}` : `${fmt(bins[hover].from)} – ${fmt(bins[hover].to)}`}</div>
          <div className="r">请求<b>{Math.round(bins[hover].count).toLocaleString()}</b></div>
        </div>
      )}
    </div>
  );
}

const fmt = (v: number) => (v >= 1000 ? `${+(v / 1000).toFixed(2)}s` : `${Math.round(v)}ms`);

// A bar with a 4px rounded data end and a square baseline.
function roundTop(x: number, y: number, w: number, h: number): string {
  const r = Math.min(4, w / 2, h);
  return `M${x},${y + h}V${y + r}Q${x},${y} ${x + r},${y}H${x + w - r}Q${x + w},${y} ${x + w},${y + r}V${y + h}Z`;
}
