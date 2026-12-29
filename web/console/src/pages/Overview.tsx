import { LineChart, StackBar } from '../charts';
import { groupOutcomes, layerColor, layerLabel, layers, outcomeColor, outcomeGroups, outcomeLabel, slot } from '../colors';
import { compact, ms, money, pct, remaining, count, msAxis } from '../format';
import { usePrefs, useData } from '../hooks';
import { href } from '../router';
import { Badge, Card, Empty, FleetErrors, PromNote, Stat } from '../ui';
import { Cost, FleetError, PromStatus, RequestStats, Series, Switch } from '../types';

interface OverviewData {
  range: string;
  prometheus: PromStatus;
  stats?: RequestStats;
  cost?: Cost[];
  series?: Record<string, Series[]>;
  top_scenes?: (RequestStats & { name: string })[];
  top_targets?: { target: string; attempts: number; failure_rate: number; outcomes: Record<string, number> }[];
  release: { active: { release: string; at?: string; by?: string }; instances: any[]; converged: number };
  switches: Switch[];
  live?: { inflight: number; draining: number; open_targets: string[]; cooling_keys: number };
  fleet_errors?: FleetError[];
}

export const one = (s?: Series[]) => (s && s[0] ? s[0].points : []);
export const lastPoint = (s?: Series[]) => {
  const p = one(s);
  return p.length ? p[p.length - 1][1] : undefined;
};

export function successStatus(v: number | undefined) {
  if (v === undefined) return undefined;
  return v >= 0.995 ? 'good' : v >= 0.98 ? 'warning' : v >= 0.95 ? 'serious' : 'critical';
}

export function Overview() {
  const { range } = usePrefs();
  const { data: d, error } = useData<OverviewData>(`/api/dashboard/overview?range=${range}`, []);
  if (!d) return error ? <Empty>{error}</Empty> : <Empty>加载中…</Empty>;
  const st = d.stats;
  const live = d.live;
  const s = d.series || {};
  const insts = d.release.instances.length;
  return (
    <div>
      <h2>总览</h2>
      <p className="sub">最近 {d.range} · Release {d.release.active.release || '无'}</p>
      <PromNote prom={d.prometheus} />
      <FleetErrors errors={d.fleet_errors} />
      <div className="cards">
        <Stat label="请求" value={count(st?.requests)} note={st ? `当前 ${compact(lastPoint(s.qps) ?? st.qps)} QPS` : undefined} />
        <Stat label="成功率" value={pct(st?.success_rate, 2)} note={st ? `失败 ${count(st.failed)}` : undefined} status={successStatus(st?.success_rate) as any} />
        <Stat label="兜底率" value={pct(st?.fallback_rate)} note={st && st.exhausted ? `静态兜底 ${count(st.exhausted)}` : '经过 L2 及以后的兜底'} />
        <Stat label="P95 耗时" value={ms(st?.p95_ms)} note={st ? `P50 ${ms(st.p50_ms)}` : undefined} />
        <Stat label="成本" value={money(d.cost)} note="按 Target 定价估算" />
        <Stat label="进行中" value={live ? live.inflight : '–'} note={`${insts} 个实例${live && live.draining ? `，${live.draining} 个排空中` : ''}`} />
        <Stat
          label="熔断中的 Target"
          value={live ? live.open_targets.length : '–'}
          note={live && live.open_targets.length ? live.open_targets.join(', ') : '全部正常'}
          status={live ? (live.open_targets.length ? 'critical' : 'good') : undefined}
        />
        <Stat label="冷却中的 Key" value={live ? live.cooling_keys : '–'} note={<a href={href('targets')}>查看 Target</a>} />
      </div>

      {d.prometheus.enabled && (
        <div className="grid2" style={{ marginTop: 12 }}>
          <Card title="QPS"><LineChart title="QPS" series={[{ name: 'QPS', color: slot(0), points: one(s.qps) }]} yFormat={compact} area /></Card>
          <Card title="成功率">
            <LineChart title="成功率" series={[{ name: '成功率', color: slot(0), points: one(s.success_rate) }]} yFormat={v => pct(v)} yMax={1} />
          </Card>
          <Card title="兜底层占比（占全部请求）">
            <LineChart
              title="兜底层"
              series={layers
                .map(l => ({ name: layerLabel[l], color: layerColor(l), points: (s.layers || []).find(x => x.labels.fallback_layer === l)?.points || [] }))
                .filter(x => x.points.length)}
              yFormat={v => pct(v)}
            />
          </Card>
          <Card title="P95 耗时"><LineChart title="P95" series={[{ name: 'P95', color: slot(0), points: one(s.p95_ms) }]} yFormat={msAxis} /></Card>
        </div>
      )}

      <div className="grid2" style={{ marginTop: 12 }}>
        <Card title="场景（按请求量）" extra={<a href={href('scenes')}>全部场景</a>}>
          {d.top_scenes && d.top_scenes.length ? (
            <table>
              <thead><tr><th>场景</th><th className="num">请求</th><th className="num">成功率</th><th className="num">兜底率</th><th className="num">P95</th></tr></thead>
              <tbody>
                {d.top_scenes.map(x => (
                  <tr key={x.name} className="click" onClick={() => (location.hash = href('scenes/' + encodeURIComponent(x.name)))}>
                    <td><a href={href('scenes/' + encodeURIComponent(x.name))}>{x.name}</a></td>
                    <td className="num">{count(x.requests)}</td>
                    <td className="num">{pct(x.success_rate, 2)}</td>
                    <td className="num">{pct(x.fallback_rate)}</td>
                    <td className="num">{ms(x.p95_ms)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          ) : <Empty>{d.prometheus.enabled ? '没有流量' : '需要 Prometheus'}</Empty>}
        </Card>
        <Card title="Target（按失败率）" extra={<a href={href('targets')}>全部 Target</a>}>
          {d.top_targets && d.top_targets.length ? (
            <OutcomeTable rows={d.top_targets.map(t => ({ name: t.target, attempts: t.attempts, failure_rate: t.failure_rate, outcomes: t.outcomes }))} />
          ) : <Empty>{d.prometheus.enabled ? '没有尝试' : '需要 Prometheus'}</Empty>}
        </Card>
      </div>

      <div style={{ marginTop: 12 }}>
        <Card title={`生效中的开关（${d.switches.length}）`} extra={<a href={href('switches')}>管理开关</a>}>
          {d.switches.length ? (
            <table>
              <thead><tr><th>类型</th><th>作用范围</th><th>原因</th><th className="num">剩余</th></tr></thead>
              <tbody>
                {d.switches.map(x => (
                  <tr key={x.id}><td>{x.type}</td><td className="mono">{scope(x)}</td><td>{x.reason}</td><td className="num">{remaining(x.expires_at)}</td></tr>
                ))}
              </tbody>
            </table>
          ) : <Empty>没有生效的开关</Empty>}
        </Card>
      </div>
    </div>
  );
}

export const scope = (s: Switch) => {
  const out = (['scene', 'stage', 'target', 'provider', 'key', 'model'] as const).filter(k => s[k]).map(k => `${k}=${s[k]}`);
  if (s.factor) out.push('factor=' + s.factor);
  if (s.exclusive) out.push('exclusive');
  return out.join(' ');
};

// OutcomeTable: per-target outcome mix as stacked bars plus a failure rate column.
export function OutcomeTable({ rows, onPick }: { rows: { name: string; attempts: number; failure_rate: number; outcomes: Record<string, number> }[]; onPick?: (n: string) => void }) {
  const used = outcomeGroups.filter(g => rows.some(r => (groupOutcomes(r.outcomes)[g] || 0) > 0));
  return (
    <div>
      <div className="legend">
        {used.map(g => <span className="key" key={g}><span className="sw" style={{ background: outcomeColor(g) }} />{outcomeLabel[g]}</span>)}
      </div>
      <table>
        <thead><tr><th>Target</th><th className="num">尝试</th><th className="num">失败率</th><th style={{ width: '45%' }}>结果构成</th></tr></thead>
        <tbody>
          {rows.map(r => {
            const g = groupOutcomes(r.outcomes);
            return (
              <tr key={r.name} className={onPick ? 'click' : ''} onClick={() => onPick?.(r.name)}>
                <td className="mono">{r.name}</td>
                <td className="num">{count(r.attempts)}</td>
                <td className="num">{r.failure_rate > 0.05 ? <Badge status="critical">{pct(r.failure_rate)}</Badge> : pct(r.failure_rate)}</td>
                <td>
                  <StackBar
                    parts={outcomeGroups.map(k => ({ key: k, value: g[k] || 0, color: outcomeColor(k), label: outcomeLabel[k] }))}
                    tip={p => <div className="r">{p.label}<b>{count(p.value)}（{pct(p.value / (r.attempts || 1))}）</b></div>}
                  />
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
