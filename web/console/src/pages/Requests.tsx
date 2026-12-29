import { useState } from 'react';
import { layerLabel, outcomeColor, outcomeGroup, outcomeLabel } from '../colors';
import { ms, time } from '../format';
import { useData } from '../hooks';
import { go, href } from '../router';
import { Badge, Card, Empty, FleetErrors } from '../ui';
import { Attempt, FleetError, Trace } from '../types';
import { resultStatus, TraceTable } from './Scenes';

type FT = Trace & { instance: string };

export function Requests({ query }: { query: URLSearchParams }) {
  const id = query.get('id') || '';
  const [form, setForm] = useState({ scene: query.get('scene') || '', result: query.get('result') || '', failed: query.get('failed') === '1', fallback: query.get('fallback') === '1', id });
  const qs = new URLSearchParams();
  if (id) qs.set('request_id', id);
  for (const k of ['scene', 'result']) if (query.get(k)) qs.set(k, query.get(k)!);
  for (const k of ['failed', 'fallback', 'degraded', 'shadow']) if (query.get(k) === '1') qs.set(k, '1');
  qs.set('limit', '200');
  const { data: d, error } = useData<{ traces: FT[]; fleet_errors?: FleetError[] }>(`/api/dashboard/traces?${qs}`, []);
  const apply = () =>
    go('requests', { id: form.id || undefined, scene: form.scene || undefined, result: form.result || undefined, failed: form.failed ? '1' : undefined, fallback: form.fallback ? '1' : undefined });
  return (
    <div>
      <h2>请求</h2>
      <p className="sub">各实例内存中保留的最近请求轨迹（不含请求内容）。重启后清空。</p>
      <form className="card row" onSubmit={e => { e.preventDefault(); apply(); }}>
        <input placeholder="请求 ID" value={form.id} onChange={e => setForm({ ...form, id: e.target.value })} />
        <input placeholder="场景" value={form.scene} onChange={e => setForm({ ...form, scene: e.target.value })} />
        <input placeholder="结果，如 overloaded" value={form.result} onChange={e => setForm({ ...form, result: e.target.value })} />
        <label className="check"><input type="checkbox" checked={form.failed} onChange={e => setForm({ ...form, failed: e.target.checked })} />只看失败</label>
        <label className="check"><input type="checkbox" checked={form.fallback} onChange={e => setForm({ ...form, fallback: e.target.checked })} />只看兜底</label>
        <button className="primary">筛选</button>
        <a href={href('requests')}>清除</a>
      </form>
      {!d ? <Empty>{error || '加载中…'}</Empty> : (
        <>
          <FleetErrors errors={d.fleet_errors} />
          {id && d.traces.length > 0 ? d.traces.map(t => <TraceDetail key={t.instance + t.request_id} t={t} />) : (
            <div style={{ marginTop: 12 }}><TraceTable traces={d.traces} showScene /></div>
          )}
          {id && !d.traces.length && <Empty>没有找到 {id}，可能已被新请求挤出缓冲区</Empty>}
        </>
      )}
    </div>
  );
}

function TraceDetail({ t }: { t: FT }) {
  const end = Math.max(t.deadline_ms, t.total_ms, ...t.attempts.map(a => a.start_ms + (a.ms || 0)), 1);
  const x = (v: number) => `${(v / end) * 100}%`;
  return (
    <div style={{ marginTop: 12 }}>
      <Card title={<span className="mono">{t.request_id}</span>} extra={<Badge status={resultStatus(t.result) as any}>{t.result}</Badge>}>
        <p className="sub">
          {time(t.time)} · 场景 <a href={href('scenes/' + encodeURIComponent(t.scene))}>{t.scene}</a> · 实例 {t.instance} · Release {t.release}
          {t.rule && ` · 规则 ${t.rule}`}{t.variant && ` · 变体 ${t.variant}`}{t.caller && ` · 调用方 ${t.caller}`}{t.model && ` · 模型 ${t.model}`}
          {' · '}{t.modalities.join('+')}{t.stream ? ' · 流式' : ''}{t.mode ? ` · ${t.mode}` : ''}
        </p>
        <p className="sub">
          {t.operation === 'embeddings' && 'Embedding · '}总耗时 {t.total_ms < 1 ? '<1ms' : ms(t.total_ms)} / 预算 {ms(t.deadline_ms)} · 兜底 {t.fallback_layer === 'none' ? '无' : layerLabel[t.fallback_layer] || t.fallback_layer}
          {t.switches && t.switches.length > 0 && ` · 命中开关 ${t.switches.join(', ')}`}
        </p>
        <div className="legend">
          {[...new Set(t.attempts.map(a => a.outcome))].map(o => (
            <span className="key" key={o}><span className="sw" style={{ background: o === 'skipped' ? 'var(--axis)' : outcomeColor(o) }} />{o === 'skipped' ? '跳过' : outcomeLabel[outcomeGroup(o)]}</span>
          ))}
          <span className="key"><span className="sw" style={{ background: 'var(--critical)', width: 2 }} />预算截止</span>
        </div>
        <div className="wf">
          {t.attempts.map((a, i) => (
            <Row key={i} label={<><span className="hint">{a.stage}</span> <span className="mono">{a.target}</span>{a.key ? <span className="hint"> · {a.key}</span> : null}{a.hedge ? <span className="hint"> · 对冲</span> : null}</>}>
              <div className="lane">
                <div
                  title={`${a.outcome}${a.reason ? ' · ' + a.reason : ''}${a.status ? ' · HTTP ' + a.status : ''} · 开始 ${a.start_ms}ms${a.ms ? ' · 耗时 ' + a.ms + 'ms' : ''}${a.ttft_ms ? ' · 首字 ' + a.ttft_ms + 'ms' : ''}${attemptExtra(a)}`}
                  style={{ left: x(a.start_ms), width: x(a.ms || 0), background: a.outcome === 'skipped' ? 'var(--axis)' : outcomeColor(a.outcome) }}
                />
                {a.ttft_ms ? <div style={{ left: x(a.start_ms + a.ttft_ms), width: 2, background: 'var(--ink)' }} title={`首字 ${a.ttft_ms}ms`} /> : null}
                <div className="deadline" style={{ left: x(t.deadline_ms) }} />
              </div>
              <span className="hint">{a.outcome === 'skipped' ? `跳过：${a.reason}` : a.reason === 'hedge_lost' ? `对冲落败，已取消 ${a.ms ? ms(a.ms) : '<1ms'}` : `${a.outcome}${a.status ? ' ' + a.status : ''} ${a.ms ? ms(a.ms) : '<1ms'}`}</span>
            </Row>
          ))}
        </div>
        {!t.attempts.length && <Empty>没有尝试</Empty>}
        {t.shadow && (
          <p className="hint" style={{ marginTop: 10 }}>
            影子：规则 {t.shadow.rule} · {t.shadow.delivery} · 结果 {t.shadow.result.class} {ms(t.shadow.result.ms)}
            {t.shadow.agreement && ` · 一致性 ${t.shadow.agreement}`}
          </p>
        )}
      </Card>
    </div>
  );
}

function Row({ label, children }: { label: React.ReactNode; children: React.ReactNode[] }) {
  return (
    <>
      <div>{label}</div>
      {children}
    </>
  );
}

// attemptExtra is the tooltip tail: tokens, integrity rule, upstream error.
function attemptExtra(a: Attempt): string {
  const parts: string[] = [];
  if (a.tokens) {
    const t = a.tokens;
    parts.push(`token 入 ${t.in ?? 0} / 出 ${t.out ?? 0}${t.cached_in ? ' / 缓存命中 ' + t.cached_in : ''}${t.cache_write ? ' / 写缓存 ' + t.cache_write : ''}`);
  }
  if (a.integrity) parts.push(`完整性规则 ${a.integrity}`);
  if (a.tier || a.traffic_type) parts.push(`档位 ${a.tier || '—'}${a.traffic_type ? ' / 上游流量类型 ' + a.traffic_type : ''}`);
  if (a.error) parts.push(`上游错误 ${[a.error.code, a.error.type, a.error.message].filter(Boolean).join(' ')}`);
  return parts.map(p => ' · ' + p).join('');
}
