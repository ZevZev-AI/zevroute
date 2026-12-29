import { useState } from 'react';
import { api } from '../api';
import { breakerLabel, breakerStatus } from '../colors';
import { ms, time } from '../format';
import { useData } from '../hooks';
import { href } from '../router';
import { Badge, Banner, Card, Empty, FleetErrors, useAction } from '../ui';
import { FleetError, StageView } from '../types';

interface PlannedStage extends StageView {
  order: { target: string; provider: string; model: string; reserve_ms?: number }[];
  skipped: { target: string; reason: string }[];
  spills?: { from: string; to: string; weight: number; hop: number }[];
  skip_all?: boolean;
  skip_note?: string;
}
interface PlanResult {
  release: string; scene: string; at: string; rule?: string; variant?: string; schedules: string[]; switches: string[];
  budget_ms: number; priority: string; replay: string; on_exhausted?: { action: string }; first?: string;
  stages: PlannedStage[]; health: Record<string, string>; fleet_errors?: FleetError[];
}

export function Plan({ query }: { query: URLSearchParams }) {
  const scenes = useData<{ scenes: { name: string }[] }>('/api/dashboard/scenes?range=15m', []);
  const [f, setF] = useState({
    scene: query.get('scene') || '', model: '', caller: '', modalities: 'text', stream: false, json: false, tools: false,
    route_key: '', request_id: '', at: '', health: 'live', open: '', switches: true,
  });
  const [res, setRes] = useState<PlanResult | null>(null);
  const { run, busy } = useAction();
  const set = (k: string, v: any) => setF(x => ({ ...x, [k]: v }));
  const list = (s: string) => s.split(',').map(x => x.trim()).filter(Boolean);
  const submit = () =>
    run(async () => {
      const body: any = {
        scene: f.scene, model: f.model || undefined, caller: f.caller || undefined, modalities: list(f.modalities),
        stream: f.stream, json: f.json, tools: f.tools, route_key: f.route_key || undefined, request_id: f.request_id || undefined,
        health: f.health, open: list(f.open), switches: f.switches,
      };
      if (f.at) body.at = new Date(f.at).toISOString();
      setRes(await api<PlanResult>('POST', '/api/dashboard/plan', body));
    });
  const sceneNames = scenes.data?.scenes.map(s => s.name) || [];
  return (
    <div>
      <h2>计划模拟</h2>
      <p className="sub">按活动 Release 和当前健康状态，算出一个请求会走哪条链。不发任何上游请求。</p>
      <form className="card" onSubmit={e => { e.preventDefault(); submit(); }}>
        <div className="form-grid">
          <label className="f">场景
            <select value={f.scene} onChange={e => set('scene', e.target.value)} required>
              <option value="">选择场景</option>
              {sceneNames.map(n => <option key={n}>{n}</option>)}
            </select>
          </label>
          <label className="f">请求模型<input value={f.model} onChange={e => set('model', e.target.value)} placeholder="可选" /></label>
          <label className="f">调用方<input value={f.caller} onChange={e => set('caller', e.target.value)} placeholder="可选" /></label>
          <label className="f">模态（逗号分隔）<input value={f.modalities} onChange={e => set('modalities', e.target.value)} /></label>
          <label className="f">路由键<input value={f.route_key} onChange={e => set('route_key', e.target.value)} placeholder="决定变体与加权选择" /></label>
          <label className="f">请求 ID<input value={f.request_id} onChange={e => set('request_id', e.target.value)} placeholder="可选" /></label>
          <label className="f">时间<input type="datetime-local" value={f.at} onChange={e => set('at', e.target.value)} /></label>
          <label className="f">健康状态
            <select value={f.health} onChange={e => set('health', e.target.value)}>
              <option value="live">实时（取各实例最差）</option>
              <option value="healthy">假设全部健康</option>
            </select>
          </label>
          <label className="f">假设熔断的 Target（逗号分隔）<input value={f.open} onChange={e => set('open', e.target.value)} /></label>
        </div>
        <div className="row" style={{ marginTop: 10 }}>
          <label className="check"><input type="checkbox" checked={f.stream} onChange={e => set('stream', e.target.checked)} />流式</label>
          <label className="check"><input type="checkbox" checked={f.json} onChange={e => set('json', e.target.checked)} />JSON 输出</label>
          <label className="check"><input type="checkbox" checked={f.tools} onChange={e => set('tools', e.target.checked)} />工具调用</label>
          <label className="check"><input type="checkbox" checked={f.switches} onChange={e => set('switches', e.target.checked)} />应用生效中的开关</label>
          <span className="spacer" />
          <button className="primary" disabled={busy || !f.scene}>模拟</button>
        </div>
      </form>
      {res && <PlanView r={res} />}
    </div>
  );
}

function PlanView({ r }: { r: PlanResult }) {
  return (
    <div style={{ marginTop: 16 }}>
      <FleetErrors errors={r.fleet_errors} />
      <p className="sub">
        Release {r.release} · {time(r.at)} · 预算 {ms(r.budget_ms)} · 优先级 {r.priority}
        {r.rule && ` · 规则 ${r.rule}`}{r.variant && ` · 变体 ${r.variant}`}
        {r.schedules.length > 0 && ` · 时段 ${r.schedules.join(', ')}`}
        {' · '}<a href={href('scenes/' + encodeURIComponent(r.scene))}>场景详情</a>
      </p>
      {r.switches.length > 0 && <Banner kind="warning">命中开关：{r.switches.join(', ')}</Banner>}
      {r.first ? <Banner>首选：<b className="mono">{r.first}</b></Banner> : <Banner kind="critical">没有可用的候选，请求会直接走终局兜底（{r.on_exhausted?.action || 'error'}）。</Banner>}
      {Object.keys(r.health).length > 0 && (
        <p className="hint">健康状态：{Object.entries(r.health).map(([t, s]) => `${t} ${s}`).join(' · ')}</p>
      )}
      <div className="grid2">
        {r.stages.map((s, i) => (
          <Card key={s.name} title={`${i + 1}. ${s.name}`} extra={<span className="hint">{s.pick} · 保底 {ms(s.guarantee_ms)} · 单次 {ms(s.attempt_timeout_ms)} · 最多 {s.max_attempts} 次</span>}>
            {s.skip_all && <Banner kind="warning">整个 Stage 被跳过{s.skip_note ? `：${s.skip_note}` : ''}</Banner>}
            {s.order.length > 0 && (
              <table>
                <thead><tr><th>#</th><th>Target</th><th>模型</th><th className="num">留给后续</th></tr></thead>
                <tbody>{s.order.map((c, j) => (
                  <tr key={c.target}>
                    <td>{j + 1}</td>
                    <td className="mono">{c.target}</td>
                    <td className="mono">{c.model}</td>
                    <td className="num">{c.reserve_ms !== undefined && c.reserve_ms !== null ? ms(c.reserve_ms) || '0' : '–'}</td>
                  </tr>
                ))}</tbody>
              </table>
            )}
            {s.skipped.length > 0 && (
              <div style={{ marginTop: 8 }}>
                <div className="hint">发送前剔除（L2）</div>
                {s.skipped.map(k => {
                  const h = s.candidates.find(c => c.target === k.target)?.health;
                  return (
                    <div key={k.target} className="cand row">
                      <Badge status="critical">{k.reason}</Badge>
                      <span className="mono">{k.target}</span>
                      {h && <Badge status={breakerStatus(h.state)}>{breakerLabel[h.state] || h.state}</Badge>}
                    </div>
                  );
                })}
              </div>
            )}
            {s.spills && s.spills.length > 0 && (
              <div style={{ marginTop: 8 }}>
                <div className="hint">份额溢出</div>
                {s.spills.map((sp, j) => (
                  <div key={j} className="cand row">
                    <Badge status="neutral">第 {sp.hop} 跳</Badge>
                    <span className="mono">{sp.from} → {sp.to}</span>
                    {sp.weight > 0 && <span className="hint">份额 {sp.weight}</span>}
                  </div>
                ))}
              </div>
            )}
            {i > 0 && <p className="hint">进入条件：{s.enter_on.join(', ') || '–'}</p>}
          </Card>
        ))}
      </div>
      {!r.stages.length && <Empty>没有 Stage</Empty>}
    </div>
  );
}
