import { Fragment } from 'react';
import { LatencyHistogram, LineChart, StackBar } from '../charts';
import { breakerLabel, breakerStatus, groupOutcomes, layerLabel, outcomeColor, outcomeGroups, outcomeLabel, slot } from '../colors';
import { compact, ms, pct, shortTime, count } from '../format';
import { usePrefs, useData } from '../hooks';
import { href } from '../router';
import { Badge, Card, Empty, FleetErrors, PromNote } from '../ui';
import { Candidate, FleetError, PromStatus, RequestStats, Sample, Series, StageView, Switch, Trace } from '../types';
import { one, OutcomeTable, successStatus } from './Overview';

interface SceneRow {
  name: string; budget_ms: number; priority: string; stages: number; targets: string[]; rules: number; variants: number; shadow: number;
  stats?: RequestStats; budget_use?: number;
}

export function Scenes() {
  const { range } = usePrefs();
  const { data: d, error } = useData<{ range: string; prometheus: PromStatus; scenes: SceneRow[] }>(`/api/dashboard/scenes?range=${range}`, []);
  if (!d) return <Empty>{error || '加载中…'}</Empty>;
  return (
    <div>
      <h2>场景</h2>
      <p className="sub">每个场景一条兜底链。点击查看链路、漏斗和失败请求。</p>
      <PromNote prom={d.prometheus} />
      {d.scenes.length ? (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>场景</th><th>优先级</th><th className="num">预算</th><th className="num">Stage</th><th className="num">Target</th>
                <th className="num">请求</th><th className="num">成功率</th><th className="num">兜底率</th><th className="num">P95</th><th className="num">P95/预算</th><th>规则 · 变体 · 影子</th>
              </tr>
            </thead>
            <tbody>
              {d.scenes.map(s => {
                const st = s.stats;
                const ss = successStatus(st?.requests ? st.success_rate : undefined);
                return (
                  <tr key={s.name} className="click" onClick={() => (location.hash = href('scenes/' + encodeURIComponent(s.name)))}>
                    <td><a href={href('scenes/' + encodeURIComponent(s.name))}>{s.name}</a></td>
                    <td>{s.priority}</td>
                    <td className="num">{ms(s.budget_ms)}</td>
                    <td className="num">{s.stages}</td>
                    <td className="num">{s.targets.length}</td>
                    <td className="num">{count(st?.requests)}</td>
                    <td className="num">{ss && ss !== 'good' ? <Badge status={ss as any}>{pct(st!.success_rate, 2)}</Badge> : pct(st?.requests ? st.success_rate : undefined, 2)}</td>
                    <td className="num">{pct(st?.requests ? st.fallback_rate : undefined)}</td>
                    <td className="num">{ms(st?.p95_ms)}</td>
                    <td className="num">{s.budget_use ? (s.budget_use > 0.9 ? <Badge status="serious">{pct(s.budget_use, 0)}</Badge> : pct(s.budget_use, 0)) : '–'}</td>
                    <td className="hint">{s.rules} · {s.variants} · {s.shadow}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : <Empty>活动 Release 里没有场景</Empty>}
    </div>
  );
}

interface FunnelStage { stage: string; served: number; next: number; ended: number }
interface SceneDetailData {
  name: string; range: string; prometheus: PromStatus; budget_ms: number; priority: string; replay: string;
  on_exhausted?: { action: string; status?: number; body?: unknown };
  rules: string[]; variants: Record<string, number>; schedules: string[];
  shadow: { rule: string; target: string; percent: number; delivery: string; mode: string }[];
  stages: StageView[]; stats?: RequestStats; funnel?: FunnelStage[]; attempts?: Sample[]; skips?: Sample[];
  latency_buckets?: { le_ms: number; count: number }[]; series?: Record<string, Series[]>; failures: (Trace & { instance: string })[];
  fleet_errors?: FleetError[];
}

export function SceneDetail({ name }: { name: string }) {
  const { range } = usePrefs();
  const { data: d, error } = useData<SceneDetailData>(`/api/dashboard/scenes/${encodeURIComponent(name)}?range=${range}`, [name]);
  const switches = useData<Switch[]>('/api/switches', []);
  if (!d) return <Empty>{error || '加载中…'}</Empty>;
  const st = d.stats;
  const instances = [...new Set(d.stages.flatMap(s => s.candidates.flatMap(c => Object.keys(c.health?.instances || {}))))].sort();
  // attempts by target
  const byTarget: Record<string, Record<string, number>> = {};
  for (const a of d.attempts || []) {
    const t = a.labels.target;
    byTarget[t] = byTarget[t] || {};
    byTarget[t][a.labels.outcome] = (byTarget[t][a.labels.outcome] || 0) + a.value;
  }
  const targetRows = Object.entries(byTarget).map(([t, o]) => {
    const total = Object.values(o).reduce((a, b) => a + b, 0);
    return { name: t, attempts: total, failure_rate: total ? 1 - (o.ok || 0) / total : 0, outcomes: o };
  }).sort((a, b) => b.attempts - a.attempts);
  const stageSeries = d.series?.stages || [];
  return (
    <div>
      <p className="sub"><a href={href('scenes')}>场景</a> /</p>
      <h2>{d.name}</h2>
      <p className="sub">
        预算 {ms(d.budget_ms)} · 优先级 {d.priority} · 重放 {d.replay} · 终局兜底 {d.on_exhausted?.action || 'error'}
        {d.rules.length > 0 && ` · 规则 ${d.rules.join(', ')}`}
        {Object.keys(d.variants).length > 0 && ` · 变体 ${Object.entries(d.variants).map(([k, v]) => `${k} ${v}%`).join(', ')}`}
        {d.schedules.length > 0 && ` · 时段 ${d.schedules.join(', ')}`}
        {' · '}<a href={href('plan', { scene: d.name })}>模拟计划</a>
        {' · '}<a href={href('requests', { scene: d.name })}>请求</a>
      </p>
      <PromNote prom={d.prometheus} />
      <FleetErrors errors={d.fleet_errors} />

      <div className="cards">
        <div className="card stat"><div className="label">请求</div><div className="value">{count(st?.requests)}</div><div className="note">{st ? compact(st.qps) + ' QPS' : ''}</div></div>
        <div className="card stat"><div className="label">成功率</div><div className="value">{pct(st?.requests ? st.success_rate : undefined, 2)}</div></div>
        <div className="card stat"><div className="label">兜底率</div><div className="value">{pct(st?.requests ? st.fallback_rate : undefined)}</div>
          <div className="note">{st?.layers && Object.entries(st.layers).sort().map(([l, v]) => `${l} ${pct(v)}`).join(' · ')}</div></div>
        <div className="card stat"><div className="label">P95 / 预算</div><div className="value">{ms(st?.p95_ms)}</div><div className="note">预算 {ms(d.budget_ms)}</div></div>
      </div>

      <h3 style={{ marginTop: 20 }}>兜底链</h3>
      <div className="chain">
        {d.stages.map((s, i) => (
          <Fragment key={s.name}>
            {i > 0 && <div className="arrow" title={`进入条件：${s.enter_on.join(', ')}`}>→</div>}
            <div className="stage">
              {stageSwitch(switches.data, d.name, s.name) && (
                <Badge status="critical" title={stageSwitch(switches.data, d.name, s.name)!.reason}>开关暂停 {stageSwitch(switches.data, d.name, s.name)!.id}</Badge>
              )}
              <div className="row"><b>{s.name}</b><span className="spacer" /><span className="hint">{s.pick}</span></div>
              <div className="hint" style={{ marginBottom: 6 }}>
                保底 {ms(s.guarantee_ms)} · 单次超时 {ms(s.attempt_timeout_ms)} · 最多 {s.max_attempts} 次
                {i > 0 && <><br /><span title={s.enter_on.join(', ')}>上一 Stage {s.enter_on.length} 类失败时进入</span></>}
              </div>
              {s.candidates.map(c => {
                const status = breakerStatus(c.health?.state);
                const sw = targetSwitch(switches.data, d.name, c);
                return (
                  <div className="cand" key={c.target}>
                    {sw ? (
                      <Badge status={sw.type === 'force_target' || sw.type === 'scale_weight' ? 'warning' : 'critical'} title={`${sw.id}：${sw.reason}`}>
                        {sw.type === 'force_target' ? '开关强制' : sw.type === 'scale_weight' ? `权重 ×${sw.factor}` : '开关摘除'}
                      </Badge>
                    ) : (
                      <Badge status={c.provider_status === 'disabled' ? 'critical' : status}>
                        {c.provider_status === 'disabled' ? '已下架' : breakerLabel[c.health?.state || ''] || '未知'}
                      </Badge>
                    )}
                    <span className="mono">{c.target}</span>
                    <span className="spacer" />
                    <span className="hint">{s.pick === 'priority' ? `P${c.priority ?? 0}` : `w${c.weight}`}{c.health && c.health.factor < 1 ? ` ×${c.health.factor.toFixed(2)}` : ''}</span>
                    <a className="hint nowrap" href={href('switches', { type: 'disable_target', target: c.target, scene: d.name })} title="在这个场景里摘掉这个 Target">摘除</a>
                  </div>
                );
              })}
            </div>
          </Fragment>
        ))}
        {d.on_exhausted && d.on_exhausted.action !== 'error' && (
          <>
            <div className="arrow">→</div>
            <div className="stage"><b>L6 终局兜底</b><div className="hint">{d.on_exhausted.action}{d.on_exhausted.status ? ` · HTTP ${d.on_exhausted.status}` : ''}</div>
              {d.on_exhausted.body !== undefined && <div className="mono hint">{JSON.stringify(d.on_exhausted.body)}</div>}</div>
          </>
        )}
      </div>

      <div className="grid2" style={{ marginTop: 16 }}>
        <Card title="兜底漏斗（每个 Stage 的去向）">
          <Funnel stages={d.funnel} enabled={d.prometheus.enabled} />
        </Card>
        <Card title="耗时分布">
          {d.latency_buckets ? <LatencyHistogram buckets={d.latency_buckets} budgetMS={d.budget_ms} /> : <Empty>需要 Prometheus</Empty>}
        </Card>
      </div>

      {d.prometheus.enabled && (
        <div className="grid2" style={{ marginTop: 12 }}>
          <Card title="成功率与兜底率">
            <LineChart
              title="成功率与兜底率"
              series={[
                { name: '成功率', color: slot(0), points: one(d.series?.success_rate) },
                { name: '兜底率', color: slot(1), points: one(d.series?.fallback_rate) },
              ]}
              yFormat={v => pct(v)}
              yMax={1}
            />
          </Card>
          <Card title="各 Stage 服务量（每秒）">
            <LineChart
              title="Stage 服务量"
              series={d.stages.map((s, i) => ({
                name: s.name,
                color: slot(i),
                points: stageSeries.find(x => x.labels.stage === s.name && x.labels.result === 'served')?.points || [],
              })).filter(x => x.points.length)}
              yFormat={compact}
            />
          </Card>
        </div>
      )}

      <div className="grid2" style={{ marginTop: 12 }}>
        <Card title="Target 结果">
          {targetRows.length ? <OutcomeTable rows={targetRows} /> : <Empty>{d.prometheus.enabled ? '没有尝试' : '需要 Prometheus'}</Empty>}
        </Card>
        <Card title="发送前剔除（L2）">
          {d.skips && d.skips.length ? (
            <table>
              <thead><tr><th>Target</th><th>原因</th><th className="num">次数</th></tr></thead>
              <tbody>{d.skips.slice().sort((a, b) => b.value - a.value).map((s, i) => (
                <tr key={i}><td className="mono">{s.labels.target}</td><td>{s.labels.reason}</td><td className="num">{count(s.value)}</td></tr>
              ))}</tbody>
            </table>
          ) : <Empty>没有剔除</Empty>}
        </Card>
      </div>

      {instances.length > 0 && (
        <div style={{ marginTop: 12 }}>
          <Card title="熔断状态（Target × 实例）">
            <div className="table-wrap">
              <table className="matrix">
                <thead><tr><th>Target</th>{instances.map(i => <th key={i} className="mono">{i}</th>)}</tr></thead>
                <tbody>
                  {[...new Map(d.stages.flatMap(s => s.candidates).map(c => [c.target, c])).values()].map(c => (
                    <tr key={c.target}>
                      <td className="mono">{c.target}</td>
                      {instances.map(i => {
                        const h = c.health?.instances[i];
                        return <td key={i} className="cell">{h ? <Badge status={breakerStatus(h.state)}>{breakerLabel[h.state] || h.state}{h.factor < 1 ? ` ×${h.factor.toFixed(2)}` : ''}</Badge> : '–'}</td>;
                      })}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </Card>
        </div>
      )}

      <div style={{ marginTop: 12 }}>
        <Card title="最近失败或兜底的请求" extra={<a href={href('requests', { scene: d.name, degraded: '1' })}>全部</a>}>
          <TraceTable traces={d.failures} />
        </Card>
      </div>
    </div>
  );
}

export function Funnel({ stages, enabled }: { stages?: FunnelStage[]; enabled: boolean }) {
  if (!enabled) return <Empty>需要 Prometheus</Empty>;
  if (!stages || !stages.length || stages.every(s => s.served + s.next + s.ended === 0)) return <Empty>这个时间范围内没有请求</Empty>;
  const top = Math.max(...stages.map(s => s.served + s.next + s.ended));
  const parts = [
    { key: 'served', label: '在此服务', status: 'good' as const, color: 'var(--good)' },
    { key: 'next', label: '转下一 Stage', status: 'warning' as const, color: 'var(--warning)' },
    { key: 'ended', label: '在此结束（失败）', status: 'critical' as const, color: 'var(--critical)' },
  ];
  return (
    <div>
      <div className="legend">
        {parts.map(p => <span className="key" key={p.key}><span className="sw" style={{ background: p.color }} />{p.label}</span>)}
      </div>
      {stages.map((s, i) => {
        const total = s.served + s.next + s.ended;
        return (
          <Fragment key={s.stage}>
            {i > 0 && <div className="funnel-flow">↓ {count(stages[i - 1].next)} 转入</div>}
            <div className="funnel-stage">
              <div><b>{s.stage}</b><div className="hint">进入 {count(total)}</div></div>
              <div style={{ width: `${Math.max(4, (total / top) * 100)}%` }}>
                <StackBar
                  height={20}
                  parts={parts.map(p => ({ key: p.key, value: (s as any)[p.key], color: p.color, label: p.label }))}
                  tip={p => <div className="r">{p.label}<b>{count(p.value)}（{pct(p.value / (total || 1))}）</b></div>}
                />
              </div>
              <div className="row" style={{ gap: 4 }}>
                <Badge status="good">{pct(s.served / (total || 1))}</Badge>
                {s.next > 0 && <Badge status="warning">→ {pct(s.next / total)}</Badge>}
                {s.ended > 0 && <Badge status="critical">{pct(s.ended / total)}</Badge>}
              </div>
            </div>
          </Fragment>
        );
      })}
    </div>
  );
}

export const resultStatus = (r: string) => (r === 'ok' ? 'good' : r === 'exhausted_static' || r === 'handoff' ? 'warning' : r === 'cancelled' ? 'neutral' : 'critical');

export function TraceTable({ traces, showScene = false }: { traces: (Trace & { instance?: string })[]; showScene?: boolean }) {
  if (!traces.length) return <Empty>没有记录</Empty>;
  return (
    <div className="table-wrap">
      <table>
        <thead><tr><th>时间</th>{showScene && <th>场景</th>}<th>结果</th><th>兜底</th><th className="num">耗时</th><th>尝试链</th><th>请求 ID</th></tr></thead>
        <tbody>
          {traces.map(t => (
            <tr key={t.request_id + (t.instance || '')} className="click" onClick={() => (location.hash = href('requests', { id: t.request_id }))}>
              <td className="num">{shortTime(t.time)}</td>
              {showScene && <td>{t.scene}</td>}
              <td><Badge status={resultStatus(t.result) as any}>{t.result}</Badge></td>
              <td title={layerLabel[t.fallback_layer]}>{t.fallback_layer === 'none' ? '–' : t.fallback_layer}</td>
              <td className="num">{t.total_ms < 1 ? '<1ms' : ms(t.total_ms)}</td>
              <td className="mono">
                {t.attempts.map((a, i) => (
                  <span key={i} className="nowrap" title={a.outcome + (a.reason ? ' · ' + a.reason : '')}>
                    {i > 0 && <span className="hint"> → </span>}
                    <span className="dot" style={{ background: a.outcome === 'skipped' ? 'var(--axis)' : outcomeColor(a.outcome), marginRight: 3 }} />
                    {a.target}
                  </span>
                ))}
              </td>
              <td className="mono">{t.request_id}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

export { groupOutcomes, outcomeGroups, outcomeLabel };

const inScene = (s: Switch, scene: string) => !s.scene || s.scene === scene;
const glob = (pat: string, v: string) => new RegExp('^' + pat.replace(/[.+^${}()|[\]\\]/g, '\\$&').replace(/\*/g, '.*').replace(/\?/g, '.') + '$').test(v);

// targetSwitch finds the live switch that changes how a candidate is used in this scene.
export function targetSwitch(list: Switch[] | null, scene: string, c: Candidate): Switch | undefined {
  return (list || []).find(s => inScene(s, scene) && (
    (s.type === 'disable_target' && s.target === c.target) ||
    (s.type === 'disable_provider' && s.provider === c.provider) ||
    (s.type === 'disable_model' && !!s.model && glob(s.model, c.model) && (!s.provider || s.provider === c.provider)) ||
    (s.type === 'force_target' && s.target === c.target) ||
    (s.type === 'scale_weight' && s.target === c.target)));
}

export function stageSwitch(list: Switch[] | null, scene: string, stage: string): Switch | undefined {
  return (list || []).find(s => s.type === 'pause_stage' && s.scene === scene && s.stage === stage);
}
