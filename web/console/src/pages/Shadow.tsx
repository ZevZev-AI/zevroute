import { ms, pct, count } from '../format';
import { usePrefs, useData } from '../hooks';
import { Badge, Card, Empty, FleetErrors, PromNote } from '../ui';
import { FleetError, PromStatus, Trace } from '../types';
import { TraceTable } from './Scenes';

interface ShadowRow {
  scene: string; rule: string; target: string; percent: number; delivery: string; mode: string;
  samples: number; results: Record<string, number>; agreement: Record<string, number>;
  shadow_success_rate: number; primary_success_rate: number; shadow_p50_ms: number; shadow_p95_ms: number;
  primary_p50_ms: number; primary_p95_ms: number; length_ratio_p50: number; length_ratio_p90: number; json_valid_rate: Record<string, number>;
  field_match_rate?: Record<string, number>; similarity_p50?: number; similarity_p10?: number;
}

export function Shadow() {
  const { range } = usePrefs();
  const { data: d, error } = useData<{ prometheus: PromStatus; rules: ShadowRow[]; recent: (Trace & { instance: string })[]; fleet_errors?: FleetError[] }>(`/api/dashboard/shadow?range=${range}`, []);
  if (!d) return <Empty>{error || '加载中…'}</Empty>;
  return (
    <div>
      <h2>影子流量</h2>
      <p className="sub">把一部分真实请求复制给候选 Target，只记录结果，不返回给调用方。用来在切流前比较质量。字段一致率是两边都成功时，按 JSON 路径比较输出、取值相同的比例（缺失和非 JSON 也计入分母）。</p>
      <PromNote prom={d.prometheus} />
      <FleetErrors errors={d.fleet_errors} />
      {d.rules.length ? (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>场景 / 规则</th><th>影子 Target</th><th className="num">比例</th><th>投递</th><th className="num">样本</th>
                <th className="num">成功率 影子 / 主</th><th className="num">P95 影子 / 主</th><th className="num">长度比 P50 / P90</th><th className="num">JSON 合法</th><th>字段一致率</th><th className="num">相似度 P50 / P10</th><th>一致性</th>
              </tr>
            </thead>
            <tbody>
              {d.rules.map(r => {
                const agreeTotal = Object.values(r.agreement).reduce((a, b) => a + b, 0);
                const worse = r.samples > 0 && r.shadow_success_rate < r.primary_success_rate - 0.02;
                return (
                  <tr key={r.scene + '/' + r.rule}>
                    <td>{r.scene} / <span className="mono">{r.rule}</span></td>
                    <td className="mono">{r.target}</td>
                    <td className="num">{r.percent}%</td>
                    <td>{r.delivery}{r.mode ? ` · ${r.mode}` : ''}</td>
                    <td className="num">{count(r.samples)}</td>
                    <td className="num">
                      {worse ? <Badge status="serious">{pct(r.shadow_success_rate)}</Badge> : pct(r.samples ? r.shadow_success_rate : undefined)} / {pct(r.samples ? r.primary_success_rate : undefined)}
                    </td>
                    <td className="num">{ms(r.shadow_p95_ms)} / {ms(r.primary_p95_ms)}</td>
                    <td className="num">{r.length_ratio_p50 ? r.length_ratio_p50.toFixed(2) : '–'} / {r.length_ratio_p90 ? r.length_ratio_p90.toFixed(2) : '–'}</td>
                    <td className="num">{Object.keys(r.json_valid_rate).length ? Object.entries(r.json_valid_rate).map(([k, v]) => `${k} ${pct(v)}`).join(' · ') : '–'}</td>
                    <td className="mono hint">{r.field_match_rate && Object.keys(r.field_match_rate).length ? Object.entries(r.field_match_rate).sort().map(([k, v]) => `${k} ${pct(v)}`).join(' · ') : '–'}</td>
                    <td className="num">{r.similarity_p50 ? `${r.similarity_p50.toFixed(3)} / ${(r.similarity_p10 || 0).toFixed(3)}` : '–'}</td>
                    <td className="hint">{agreeTotal ? Object.entries(r.agreement).map(([k, v]) => `${k} ${pct(v / agreeTotal)}`).join(' · ') : '–'}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : <Empty>活动 Release 里没有影子规则</Empty>}
      <div style={{ marginTop: 12 }}>
        <Card title="最近的影子请求"><TraceTable traces={d.recent} showScene /></Card>
      </div>
    </div>
  );
}
