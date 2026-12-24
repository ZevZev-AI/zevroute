import { useState } from 'react';
import { api, can, Me } from '../api';
import { ago } from '../format';
import { useData } from '../hooks';
import { Badge, Card, DiffChange, DiffView, Empty, useAction, useToast } from '../ui';

interface ProbeResult { item: string; pass: boolean; skipped?: boolean; ms: number; detail?: string }
interface ProbeReport { target: string; model: string; pass: boolean; results: ProbeResult[]; at?: string }
interface Provider {
  name: string; status: string; dialect: string; base_url: string; tags?: string[]; priority?: number; weight?: number; keys: number;
  targets: { name: string; model: string; capabilities: { modalities?: string[]; json?: boolean; tools?: boolean; no_stream?: boolean }; probe?: ProbeReport }[];
}

interface ModelCandidate { id: string; target?: string; library?: string; modalities?: string[]; json?: boolean; tools?: boolean; embedding?: boolean }

const statusOf = (s: string) => (s === 'enabled' ? 'good' : s === 'canary' ? 'warning' : s === 'disabled' ? 'critical' : 'neutral');

export function Channels({ me }: { me: Me }) {
  const { data, error, reload } = useData<Provider[]>('/api/providers', []);
  const dialects = useData<string[]>('/api/dialects', []);
  const [probe, setProbe] = useState<{ name: string; reports?: ProbeReport[] } | null>(null);
  const [models, setModels] = useState<{ name: string; status: string; list?: ModelCandidate[] } | null>(null);
  const { run, busy } = useAction();
  const toast = useToast();
  const test = (name: string) =>
    run(async () => {
      setProbe({ name });
      const reports = await api<ProbeReport[]>('POST', `/api/providers/${encodeURIComponent(name)}/test`, {});
      setProbe({ name, reports });
      reload();
    });
  const listModels = (p: Provider) =>
    run(async () => {
      setModels({ name: p.name, status: p.status });
      const list = await api<ModelCandidate[]>('POST', `/api/providers/${encodeURIComponent(p.name)}/models`, {});
      setModels({ name: p.name, status: p.status, list });
    });
  const setStatus = (name: string, status: string) =>
    run(async () => {
      const path = `/api/providers/${encodeURIComponent(name)}/status`;
      let force = false;
      let preview: any;
      try {
        preview = await api('POST', path, { status, dry_run: true });
      } catch (e: any) {
        if (!can(me, 'admin') || !/probe it first/.test(e.message)) throw e;
        if (!confirm(`探测未通过，无法直接置为 ${status}：\n\n${e.message}\n\n仍要强制吗？（会记入审计）`)) return;
        force = true;
        preview = await api('POST', path, { status, dry_run: true, force });
      }
      const notes = (preview.notes || []).join('\n');
      if (!confirm(`将 ${name} 置为 ${status}${force ? '（强制）' : ''}，基于 ${preview.base} 生成新 Release：\n\n` +
        preview.diff.map((c: DiffChange) => `${c.kind} ${c.path}: ${c.from || ''} → ${c.to || ''}`).join('\n') + (notes ? '\n\n' + notes : '') + '\n\n确认发布？')) return;
      const res = await api('POST', path, { status, force });
      toast(`已发布 ${res.release}`);
      reload();
    });
  if (!data) return <Empty>{error || '加载中…'}</Empty>;
  return (
    <div>
      <h2>渠道</h2>
      <p className="sub">渠道 = 一个上游接入点。状态：testing（不接流量）→ canary（灰度）→ enabled；disabled 为下架。状态变更会生成新 Release。</p>
      <div className="table-wrap">
        <table>
          <thead><tr><th>渠道</th><th>状态</th><th>方言 / 地址</th><th>标签</th><th className="num">Key</th><th>Target · 能力 · 探测</th><th>操作</th></tr></thead>
          <tbody>
            {data.map(p => (
              <tr key={p.name}>
                <td><b>{p.name}</b></td>
                <td><Badge status={statusOf(p.status) as any}>{p.status}</Badge></td>
                <td>{p.dialect}<div className="hint">{p.base_url}</div></td>
                <td>{(p.tags || []).join(', ')}{p.priority ? ` · 优先级 ${p.priority}` : ''}{p.weight ? ` · 权重 ${p.weight}` : ''}</td>
                <td className="num">{p.keys}</td>
                <td>
                  {p.targets.map(t => {
                    const caps = [...(t.capabilities.modalities || ['text'])];
                    if (t.capabilities.json) caps.push('json');
                    if (t.capabilities.tools) caps.push('tools');
                    if (t.capabilities.no_stream) caps.push('no-stream');
                    return (
                      <div key={t.name}>
                        <span className="mono">{t.name}</span> <span className="hint">({t.model}) {caps.join(',')}</span>{' '}
                        {t.probe ? (
                          <span title={t.probe.results.map(r => `${r.item}: ${r.pass ? 'ok' : 'FAIL'} ${r.detail || ''}`).join('\n')}>
                            <Badge status={t.probe.pass ? 'good' : 'critical'}>{t.probe.pass ? '探测通过' : '探测失败'} · {ago(t.probe.at)}</Badge>
                          </span>
                        ) : <span className="hint">未探测</span>}
                      </div>
                    );
                  })}
                </td>
                <td>
                  {can(me, 'operator') && (
                    <div className="actions">
                      <button disabled={busy} onClick={() => test(p.name)}>探测</button>
                      <button disabled={busy} onClick={() => listModels(p)}>模型</button>
                      {can(me, 'admin') && p.status !== 'canary' && p.status !== 'enabled' && <button disabled={busy} onClick={() => setStatus(p.name, 'canary')}>灰度</button>}
                      {can(me, 'admin') && p.status !== 'enabled' && <button disabled={busy} onClick={() => setStatus(p.name, 'enabled')}>启用</button>}
                      {p.status !== 'disabled' && <button className="danger" disabled={busy} onClick={() => setStatus(p.name, 'disabled')}>下架</button>}
                    </div>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {models && <ModelList me={me} state={models} onDone={() => { setModels(null); reload(); }} />}
      {probe && (
        <div style={{ marginTop: 12 }}>
          <Card title={`探测 ${probe.name}`}>
            {!probe.reports ? <Empty>正在探测（会产生真实上游调用）…</Empty> : probe.reports.map(r => (
              <div key={r.target} style={{ marginBottom: 10 }}>
                <div className="row"><b>{r.target}</b><span className="hint">({r.model})</span><Badge status={r.pass ? 'good' : 'critical'}>{r.pass ? 'PASS' : 'FAIL'}</Badge></div>
                <table>
                  <tbody>{r.results.map(x => (
                    <tr key={x.item}>
                      <td>{x.item}</td>
                      <td><Badge status={x.skipped ? 'neutral' : x.pass ? 'good' : 'critical'}>{x.skipped ? 'skip' : x.pass ? 'ok' : 'FAIL'}</Badge></td>
                      <td className="num">{x.ms}ms</td>
                      <td>{x.detail || ''}</td>
                    </tr>
                  ))}</tbody>
                </table>
              </div>
            ))}
          </Card>
        </div>
      )}
      {can(me, 'operator') && <AddProvider dialects={dialects.data || []} onDone={reload} />}
    </div>
  );
}

function AddProvider({ dialects, onDone }: { dialects: string[]; onDone: () => void }) {
  const [f, setF] = useState({ name: '', dialect: 'openai', base_url: '', models: '', tags: '', weight: '', priority: '', fault_domain: '', keys: '' });
  const [diff, setDiff] = useState<DiffChange[] | null>(null);
  const { run, busy } = useAction();
  const toast = useToast();
  const set = (k: string, v: string) => setF(x => ({ ...x, [k]: v }));
  const list = (s: string) => s.split(',').map(x => x.trim()).filter(Boolean);
  const body = (dry: boolean) => ({
    name: f.name.trim(), dialect: f.dialect, base_url: f.base_url.trim(), models: list(f.models), tags: list(f.tags),
    weight: +f.weight || 0, priority: +f.priority || 0, fault_domain: f.fault_domain.trim(),
    keys: f.keys.split('\n').map(x => x.trim()).filter(Boolean), dry_run: dry,
  });
  const field = (k: keyof typeof f, label: string, extra: any = {}) => (
    <label className="f">{label}<input value={f[k]} onChange={e => set(k, e.target.value)} {...extra} /></label>
  );
  return (
    <form className="card" style={{ marginTop: 16 }} onSubmit={e => e.preventDefault()}>
      <h3>新建渠道</h3>
      <div className="form-grid">
        {field('name', '名称', { required: true, placeholder: 'acme', pattern: '[a-z0-9][a-z0-9_-]*' })}
        <label className="f">方言
          <select value={f.dialect} onChange={e => set('dialect', e.target.value)}>{dialects.map(d => <option key={d}>{d}</option>)}</select>
        </label>
        {field('base_url', 'Base URL', { required: true, placeholder: 'https://api.example.com/v1' })}
        {field('models', '模型（逗号分隔，可留空）', { placeholder: '留空则创建后点「模型」拉取上游列表' })}
        {field('tags', '标签', { placeholder: 'discount' })}
        {field('weight', '权重', { type: 'number', min: 0, max: 10000 })}
        {field('priority', '优先级', { type: 'number', min: -1000, max: 1000 })}
        {field('fault_domain', '故障域', { placeholder: '默认为渠道名' })}
      </div>
      <label className="f" style={{ marginTop: 10 }}>API Keys
        <textarea rows={3} value={f.keys} onChange={e => set('keys', e.target.value)} autoComplete="off" placeholder="每行一把 Key；密封后存入密钥库，Console 之后无法再读出" />
      </label>
      <div className="row" style={{ marginTop: 10 }}>
        <button type="button" disabled={busy} onClick={() => run(async () => setDiff((await api('POST', '/api/providers', body(true))).diff))}>预览 diff</button>
        <button type="button" className="primary" disabled={busy} onClick={() => run(async () => {
          const res = await api('POST', '/api/providers', body(false));
          set('keys', '');
          setDiff(null);
          toast(`已发布 ${res.release}；渠道处于 testing，不接流量。下一步：探测`);
          onDone();
        })}>创建并发布</button>
        <span className="hint">新渠道默认 testing，不接收真实流量</span>
      </div>
      {diff && <div style={{ marginTop: 10 }}><DiffView changes={diff} /></div>}
    </form>
  );
}

function ModelList({ me, state, onDone }: { me: Me; state: { name: string; status: string; list?: ModelCandidate[] }; onDone: () => void }) {
  const [picked, setPicked] = useState<Record<string, boolean>>({});
  const { run, busy } = useAction();
  const toast = useToast();
  const live = state.status === 'enabled' || state.status === 'canary' || state.status === '';
  const chosen = Object.keys(picked).filter(k => picked[k]);
  const add = () =>
    run(async () => {
      const path = `/api/providers/${encodeURIComponent(state.name)}/models/add`;
      const force = live;
      if (force && !confirm(`${state.name} 正在接流量（${state.status}）：新 Target 可能在探测前就被标签选择器选中。仍要添加吗？（会记入审计）`)) return;
      const preview = await api('POST', path, { models: chosen, force, dry_run: true });
      const notes = (preview.notes || []).join('\n');
      if (!confirm(`为 ${state.name} 添加 ${chosen.length} 个 Target，基于 ${preview.base} 生成新 Release：\n\n` +
        preview.diff.map((c: DiffChange) => `${c.kind} ${c.path}`).join('\n') + (notes ? '\n\n' + notes : '') + '\n\n确认发布？')) return;
      const res = await api('POST', path, { models: chosen, force });
      toast(`已发布 ${res.release}；下一步：探测新 Target`);
      onDone();
    });
  return (
    <div style={{ marginTop: 12 }}>
      <Card title={`上游模型 ${state.name}`}>
        {!state.list ? <Empty>正在通过网关拉取模型列表…</Empty> : state.list.length === 0 ? <Empty>上游没有返回模型</Empty> : (
          <>
            <div className="table-wrap">
              <table>
                <thead><tr><th></th><th>模型</th><th>已有 Target</th><th>能力库</th><th>能力（预填）</th></tr></thead>
                <tbody>
                  {state.list.map(m => {
                    const caps = [...(m.modalities || [])];
                    if (m.json) caps.push('json');
                    if (m.tools) caps.push('tools');
                    if (m.embedding) caps.push('embedding');
                    return (
                      <tr key={m.id}>
                        <td><input type="checkbox" aria-label={`选择 ${m.id}`} disabled={!!m.target} checked={!!picked[m.id]} onChange={e => setPicked(x => ({ ...x, [m.id]: e.target.checked }))} /></td>
                        <td className="mono">{m.id}</td>
                        <td>{m.target ? <span className="mono">{m.target}</span> : <span className="hint">—</span>}</td>
                        <td>{m.library || <span className="hint">未收录（按纯文本预填）</span>}</td>
                        <td className="hint">{caps.join(', ') || 'text'}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
            <div className="row" style={{ marginTop: 10 }}>
              <button className="primary" disabled={busy || chosen.length === 0 || (live && !can(me, 'admin'))} onClick={add}>添加选中（{chosen.length}）</button>
              <span className="hint">{live ? '渠道正在接流量：需要管理员确认' : '新 Target 随渠道处于 ' + state.status + '，不接流量；添加后再探测'}</span>
            </div>
          </>
        )}
      </Card>
    </div>
  );
}
