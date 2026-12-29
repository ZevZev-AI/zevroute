import { useEffect, useState } from 'react';
import { api, can, Me } from '../api';
import { remaining } from '../format';
import { useData } from '../hooks';
import { go } from '../router';
import { Empty, useAction, useToast } from '../ui';
import { Switch } from '../types';
import { scope } from './Overview';

const switchTypes: Record<string, string[]> = {
  disable_target: ['target', 'scene'],
  disable_provider: ['provider', 'scene'],
  disable_model: ['model', 'provider', 'scene'],
  pause_stage: ['scene', 'stage'],
  force_target: ['scene', 'target', 'exclusive'],
  scale_weight: ['target', 'factor', 'scene'],
  disable_key: ['provider', 'key'],
};
const typeLabel: Record<string, string> = {
  disable_target: '摘除 Target', disable_provider: '摘除渠道', disable_model: '摘除模型', pause_stage: '暂停 Stage', force_target: '强制 Target', scale_weight: '调整权重', disable_key: '禁用 Key',
};
const labels: Record<string, string> = { target: 'Target', provider: '渠道', model: '模型（glob）', scene: '场景（留空为全部）', stage: 'Stage', factor: '权重系数', exclusive: '独占（不兜底）', key: 'Key 别名' };
const ttls = ['15m', '30m', '1h', '2h', '6h', '24h', '72h', '168h', 'none'];

export function Switches({ me, query }: { me: Me; query: URLSearchParams }) {
  const { data, error, reload } = useData<Switch[]>('/api/switches', []);
  const { run } = useAction();
  const toast = useToast();
  const [, setNow] = useState(0);
  useEffect(() => {
    const t = setInterval(() => setNow(x => x + 1), 1000);
    return () => clearInterval(t);
  }, []);
  const del = (s: Switch) =>
    run(async () => {
      if (!confirm(`删除开关 ${s.id}？`)) return;
      await api('DELETE', `/api/switches/${encodeURIComponent(s.id)}`);
      toast('已删除');
      reload();
    });
  return (
    <div>
      <h2>运维开关</h2>
      <p className="sub">开关即时生效，不走发布流程，到期由 etcd 自动删除。用来止损：摘掉坏的 Target、暂停 Stage、强制走某个 Target。网关自动禁用的 Key（操作人为 <span className="mono">zevroute/…</span>、类型为禁用 Key）不会过期，删除开关即恢复该 Key。</p>
      {!data ? <Empty>{error || '加载中…'}</Empty> : (
        <table>
          <thead><tr><th>ID</th><th>类型</th><th>作用范围</th><th>失效模式</th><th className="num">剩余</th><th>操作人</th><th>原因</th><th></th></tr></thead>
          <tbody>
            {data.map(s => (
              <tr key={s.id}>
                <td className="mono">{s.id}</td>
                <td>{typeLabel[s.type] || s.type}</td>
                <td className="mono">{scope(s)}</td>
                <td>{s.fail_mode || (s.type === 'force_target' || s.type === 'scale_weight' ? 'fail_open' : 'fail_closed')}</td>
                <td className="num">{remaining(s.expires_at)}</td>
                <td>{s.by || ''}</td>
                <td>{s.reason}{s.ticket ? ` (${s.ticket})` : ''}</td>
                <td>{can(me, 'operator') && <button className="danger" onClick={() => del(s)}>删除</button>}</td>
              </tr>
            ))}
            {!data.length && <tr><td colSpan={8} className="hint">当前没有生效的开关</td></tr>}
          </tbody>
        </table>
      )}
      {can(me, 'operator') && <SwitchForm me={me} query={query} onDone={reload} />}
    </div>
  );
}

function SwitchForm({ me, query, onDone }: { me: Me; query: URLSearchParams; onDone: () => void }) {
  const init = (k: string) => query.get(k) || '';
  const [f, setF] = useState<Record<string, any>>({
    type: switchTypes[init('type')] ? init('type') : 'disable_target',
    target: init('target'), provider: init('provider'), model: init('model'), scene: init('scene'), stage: init('stage'), key: init('key'),
    factor: '', exclusive: false, fail_mode: '', reason: '', ticket: '', ttl: '2h',
  });
  const { run, busy } = useAction();
  const toast = useToast();
  const set = (k: string, v: any) => setF(x => ({ ...x, [k]: v }));
  const submit = () =>
    run(async () => {
      const body: any = { type: f.type, reason: f.reason.trim(), ticket: f.ticket.trim(), ttl: f.ttl };
      if (f.fail_mode) body.fail_mode = f.fail_mode;
      for (const k of switchTypes[f.type]) {
        if (k === 'exclusive') body.exclusive = f.exclusive;
        else if (k === 'factor') body.factor = parseFloat(f.factor) || 0;
        else if (String(f[k]).trim()) body[k] = String(f[k]).trim();
      }
      const s = await api<Switch>('POST', '/api/switches', body);
      toast(`开关 ${s.id} 已生效`);
      if (query.toString()) go('switches');
      onDone();
    });
  return (
    <form className="card" style={{ marginTop: 16 }} onSubmit={e => { e.preventDefault(); submit(); }}>
      <h3>新建开关</h3>
      <div className="form-grid">
        <label className="f">类型
          <select value={f.type} onChange={e => set('type', e.target.value)}>
            {Object.keys(switchTypes).map(t => <option key={t} value={t}>{typeLabel[t]}（{t}）</option>)}
          </select>
        </label>
        {switchTypes[f.type].map(k =>
          k === 'exclusive' ? (
            <label key={k} className="check"><input type="checkbox" checked={f.exclusive} onChange={e => set('exclusive', e.target.checked)} />{labels[k]}</label>
          ) : (
            <label key={k} className="f">{labels[k]}
              <input value={f[k]} onChange={e => set(k, e.target.value)} type={k === 'factor' ? 'number' : 'text'} step={k === 'factor' ? '0.05' : undefined} min={0} max={k === 'factor' ? 10 : undefined}
                required={k !== 'scene' && !(k === 'provider' && f.type === 'disable_model')} />
            </label>
          ),
        )}
        <label className="f">有效期
          <select value={f.ttl} onChange={e => set('ttl', e.target.value)}>
            {ttls.map(t => <option key={t} value={t} disabled={t === 'none' && !can(me, 'admin')}>{t === 'none' ? '永不过期（admin）' : t}</option>)}
          </select>
        </label>
        <label className="f">失效模式
          <select value={f.fail_mode} onChange={e => set('fail_mode', e.target.value)}>
            <option value="">按类型默认</option><option value="fail_closed">fail_closed</option><option value="fail_open">fail_open</option>
          </select>
        </label>
        <label className="f">原因<input value={f.reason} onChange={e => set('reason', e.target.value)} required placeholder="必填" /></label>
        <label className="f">工单<input value={f.ticket} onChange={e => set('ticket', e.target.value)} /></label>
      </div>
      <div className="row" style={{ marginTop: 10 }}>
        <button className="primary" disabled={busy}>生效</button>
      </div>
    </form>
  );
}

