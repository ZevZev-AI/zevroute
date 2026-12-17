import { useState } from 'react';
import { LineChart } from '../charts';
import { breakerLabel, breakerStatus, outcomeColor, outcomeGroup, outcomeGroups, outcomeLabel, slot } from '../colors';
import { compact, ms, money, pct, remaining, count } from '../format';
import { usePrefs, useData } from '../hooks';
import { href } from '../router';
import { Badge, Card, Empty, FleetErrors, PromNote } from '../ui';
import { Cost, FleetError, HealthView, PromStatus, Series } from '../types';
import { OutcomeTable } from './Overview';

interface TargetRow {
  name: string; provider: string; status: string; model: string; fault_domain: string;
  pricing?: { input_per_mtok: number; output_per_mtok: number; currency: string };
  health?: HealthView; attempts: number; outcomes?: Record<string, number>; skips?: Record<string, number>;
  p50_ms: number; p95_ms: number; ttft_p50_ms: number; ttft_p95_ms: number; cost?: Cost[];
}
interface TargetsData {
  range: string; prometheus: PromStatus; targets: TargetRow[]; instances: string[];
  cooling_keys: { instance: string; provider: string; key: string; until: string }[];
  series?: Record<string, Series[]>; fleet_errors?: FleetError[];
}

const providerStatus = (s: string) => (s === 'enabled' ? 'good' : s === 'canary' ? 'warning' : s === 'disabled' || s === 'removed' ? 'critical' : 'neutral');

export function Targets() {
  const { range } = usePrefs();
  const { data: d, error } = useData<TargetsData>(`/api/dashboard/targets?range=${range}`, []);
  const [sel, setSel] = useState<string | null>(null);
  if (!d) return <Empty>{error || '加载中…'}</Empty>;
  const fr = d.series?.failure_rate || [];
  const shown = sel ? fr.filter(s => s.labels.target === sel) : fr.slice().sort((a, b) => last(b) - last(a)).slice(0, 8);
  const outcomeSeries = outcomeGroups.map(g => {
    const pts = new Map<number, number>();
    for (const s of d.series?.outcomes || []) if (outcomeGroup(s.labels.outcome) === g) for (const [t, v] of s.points) pts.set(t, (pts.get(t) || 0) + v);
    return { name: outcomeLabel[g], color: outcomeColor(g), points: [...pts.entries()].sort((a, b) => a[0] - b[0]) as [number, number][] };
  }).filter(s => s.points.length);
  return (
    <div>
      <h2>Target</h2>
      <p className="sub">Target = 渠道 × 模型。健康状态取所有实例里最差的一个。</p>
      <PromNote prom={d.prometheus} />
      <FleetErrors errors={d.fleet_errors} />
      <div className="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Target</th><th>渠道</th><th>模型</th><th>渠道状态</th><th>熔断</th>
              <th className="num">尝试</th><th className="num">失败率</th><th className="num">P50 / P95</th><th className="num">首字 P95</th><th className="num">成本</th><th>剔除</th><th></th>
            </tr>
          </thead>
          <tbody>
            {d.targets.map(t => {
              const fail = t.attempts ? 1 - (t.outcomes?.ok || 0) / t.attempts : undefined;
              return (
                <tr key={t.name} className={'click' + (sel === t.name ? ' sel' : '')} onClick={() => setSel(sel === t.name ? null : t.name)}>
                  <td className="mono">{t.name}</td>
                  <td>{t.provider}</td>
                  <td className="mono">{t.model}</td>
                  <td><Badge status={providerStatus(t.status) as any}>{t.status}</Badge></td>
                  <td>
                    {t.health ? <Badge status={breakerStatus(t.health.state)}>{breakerLabel[t.health.state] || t.health.state}{t.health.factor < 1 ? ` ×${t.health.factor.toFixed(2)}` : ''}</Badge> : '–'}
                  </td>
                  <td className="num">{count(t.attempts)}</td>
                  <td className="num">{fail !== undefined && fail > 0.05 ? <Badge status="critical">{pct(fail)}</Badge> : pct(fail)}</td>
                  <td className="num">{ms(t.p50_ms)} / {ms(t.p95_ms)}</td>
                  <td className="num">{ms(t.ttft_p95_ms)}</td>
                  <td className="num">{money(t.cost)}</td>
                  <td className="hint">{Object.entries(t.skips || {}).map(([k, v]) => `${k} ${compact(v)}`).join(' · ')}</td>
                  <td><a href={href('switches', { type: 'disable_target', target: t.name })} onClick={e => e.stopPropagation()}>摘除</a></td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>

      {d.prometheus.enabled && (
        <div className="grid2" style={{ marginTop: 12 }}>
          <Card title={sel ? `失败率：${sel}` : '失败率（当前最高的 8 个，点击表格行只看一个）'}>
            <LineChart title="失败率" series={shown.map(s => ({ name: s.labels.target, color: slot(d.targets.findIndex(t => t.name === s.labels.target)), points: s.points }))} yFormat={v => pct(v)} />
          </Card>
          <Card title="全部尝试的结果（每秒）">
            <LineChart title="结果" series={outcomeSeries} yFormat={compact} />
          </Card>
        </div>
      )}

      {d.prometheus.enabled && (
        <div style={{ marginTop: 12 }}>
          <Card title="结果构成">
            <OutcomeTable
              rows={d.targets.filter(t => t.attempts > 0).map(t => ({ name: t.name, attempts: t.attempts, failure_rate: 1 - (t.outcomes?.ok || 0) / t.attempts, outcomes: t.outcomes || {} }))}
              onPick={n => setSel(n)}
            />
          </Card>
        </div>
      )}

      {sel && <InstanceHealth t={d.targets.find(t => t.name === sel)} instances={d.instances} />}

      <div style={{ marginTop: 12 }}>
        <Card title={`冷却中的 Key（${d.cooling_keys.length}）`}>
          {d.cooling_keys.length ? (
            <table>
              <thead><tr><th>实例</th><th>渠道</th><th>Key</th><th className="num">剩余</th></tr></thead>
              <tbody>{d.cooling_keys.map((k, i) => (
                <tr key={i}><td className="mono">{k.instance}</td><td>{k.provider}</td><td className="mono">{k.key}</td><td className="num">{remaining(k.until)}</td></tr>
              ))}</tbody>
            </table>
          ) : <Empty>没有冷却中的 Key</Empty>}
        </Card>
      </div>
    </div>
  );
}

const last = (s: Series) => (s.points.length ? s.points[s.points.length - 1][1] : 0);

function InstanceHealth({ t, instances }: { t?: TargetRow; instances: string[] }) {
  if (!t) return null;
  return (
    <div style={{ marginTop: 12 }}>
      <Card title={`${t.name} 在各实例上的熔断状态`}>
        <table>
          <thead><tr><th>实例</th><th>状态</th><th>本地</th><th>共享</th><th className="num">放量系数</th></tr></thead>
          <tbody>
            {instances.map(i => {
              const h = t.health?.instances[i];
              return (
                <tr key={i}>
                  <td className="mono">{i}</td>
                  <td>{h ? <Badge status={breakerStatus(h.state)}>{breakerLabel[h.state] || h.state}</Badge> : '–'}</td>
                  <td>{h?.local || '–'}</td>
                  <td>{h?.shared || '–'}</td>
                  <td className="num">{h ? h.factor.toFixed(2) : '–'}</td>
                </tr>
              );
            })}
          </tbody>
        </table>
        {t.pricing && <p className="hint">定价：输入 {t.pricing.currency} {t.pricing.input_per_mtok}/M tokens · 输出 {t.pricing.currency} {t.pricing.output_per_mtok}/M tokens</p>}
      </Card>
    </div>
  );
}
