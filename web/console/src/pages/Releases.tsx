import { useEffect, useState } from 'react';
import { api, can, Me } from '../api';
import { ago, time } from '../format';
import { useData } from '../hooks';
import { Badge, Card, DiffChange, DiffView, Empty, useAction, useToast } from '../ui';
import { AuditEntry, AuditTable } from './Audit';

interface Instance {
  id: string; version: string; role?: string; release?: string; source?: string; rejected?: { release: string; error: string };
  switches: number; switches_stale?: boolean; updated: string;
}
interface Overview { status: { active: { release: string }; instances: Instance[]; converged: number }; switches: number }
interface ReleaseInfo { id: string; active: boolean; published_at?: string; by?: string; note?: string }

export function Releases({ me }: { me: Me }) {
  const hist = useData<ReleaseInfo[]>('/api/releases', []);
  const ov = useData<Overview>('/api/overview', []);
  const audit = useData<AuditEntry[]>('/api/audit?limit=30', []);
  const [view, setView] = useState<{ title: string; doc?: string; diff?: DiffChange[] } | null>(null);
  const { run } = useAction();
  const toast = useToast();
  const reload = () => { hist.reload(); ov.reload(); audit.reload(); };
  if (!hist.data || !ov.data) return <Empty>{hist.error || ov.error || '加载中…'}</Empty>;
  const st = ov.data.status;
  return (
    <div>
      <h2>Release</h2>
      <Card title={`实例（${st.converged}/${st.instances.length} 已收敛到 ${st.active.release || '无'}）`}>
        <table>
          <thead><tr><th>实例</th><th>角色</th><th>版本</th><th>Release</th><th>来源</th><th className="num">开关</th><th>心跳</th><th>备注</th></tr></thead>
          <tbody>
            {st.instances.map(i => (
              <tr key={i.id}>
                <td className="mono">{i.id}</td>
                <td>{i.role || 'serve'}</td>
                <td>{i.version}</td>
                <td>{i.release === st.active.release ? <Badge status="good">{i.release}</Badge> : <Badge status="warning">{i.release || '-'}</Badge>}</td>
                <td>{i.source || ''}</td>
                <td className="num">{i.switches}{i.switches_stale ? '（过期）' : ''}</td>
                <td>{ago(i.updated)}</td>
                <td>{i.rejected && i.rejected.release !== i.release ? `拒绝 ${i.rejected.release}: ${i.rejected.error}` : ''}</td>
              </tr>
            ))}
            {!st.instances.length && <tr><td colSpan={8} className="hint">没有在线实例</td></tr>}
          </tbody>
        </table>
      </Card>

      <h3 style={{ marginTop: 20 }}>历史</h3>
      <table>
        <thead><tr><th></th><th>Release</th><th>发布时间</th><th>发布人</th><th>备注</th><th></th></tr></thead>
        <tbody>
          {hist.data.map(r => (
            <tr key={r.id}>
              <td>{r.active ? <Badge status="good">活动</Badge> : ''}</td>
              <td className="mono">{r.id}</td>
              <td>{r.published_at ? time(r.published_at) : ''}</td>
              <td>{r.by || ''}</td>
              <td>{r.note || ''}</td>
              <td>
                <div className="actions">
                  <button onClick={() => run(async () => setView({ title: r.id, doc: (await api('GET', `/api/releases/${encodeURIComponent(r.id)}`)).document }))}>查看</button>
                  {!r.active && <button onClick={() => run(async () => setView({ title: `${st.active.release} → ${r.id}`, diff: await api('GET', `/api/diff?to=${encodeURIComponent(r.id)}`) }))}>与当前 diff</button>}
                  {!r.active && can(me, 'admin') && (
                    <button className="danger" onClick={() => run(async () => {
                      if (!confirm(`把活动 Release 切回 ${r.id}？`)) return;
                      const a = await api('POST', '/api/rollback', { to: r.id, note: 'console rollback' });
                      toast(`已回滚到 ${a.release}`);
                      reload();
                    })}>回滚到此</button>
                  )}
                </div>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {view && (
        <div style={{ marginTop: 12 }}>
          <Card title={view.title} extra={<button onClick={() => setView(null)}>关闭</button>}>
            {view.doc !== undefined ? <pre>{view.doc}</pre> : <DiffView changes={view.diff || []} />}
          </Card>
        </div>
      )}

      {can(me, 'admin') && <Editor active={st.active.release} onDone={reload} />}

      <h3 style={{ marginTop: 20 }}>最近审计</h3>
      {audit.data ? <AuditTable entries={audit.data} /> : <Empty>加载中…</Empty>}
    </div>
  );
}

function Editor({ active, onDone }: { active: string; onDone: () => void }) {
  const [doc, setDoc] = useState<string | null>(null);
  const [note, setNote] = useState('');
  const [diff, setDiff] = useState<DiffChange[] | null>(null);
  const { run, busy } = useAction();
  const toast = useToast();
  useEffect(() => {
    if (!active) { setDoc('schema_version: 1\n'); return; }
    api('GET', `/api/releases/${encodeURIComponent(active)}`).then(r => setDoc(r.document), () => setDoc(''));
  }, [active]);
  if (doc === null) return null;
  return (
    <div style={{ marginTop: 16 }}>
      <Card title="编辑配置并发布">
        <p className="hint">以当前活动 Release 为底稿。发布前会做完整校验，并以 CAS 切换活动指针。</p>
        <textarea className="doc" spellCheck={false} value={doc} onChange={e => setDoc(e.target.value)} />
        <div className="row" style={{ marginTop: 8 }}>
          <input placeholder="发布说明" value={note} onChange={e => setNote(e.target.value)} />
          <button disabled={busy} onClick={() => run(async () => setDiff((await api('POST', '/api/releases', { document: doc, dry_run: true })).diff))}>校验并预览 diff</button>
          <button className="primary" disabled={busy} onClick={() => run(async () => {
            const res = await api('POST', '/api/releases', { document: doc, note });
            toast(`已发布 ${res.release}`);
            setDiff(null);
            onDone();
          })}>发布</button>
        </div>
        {diff && <div style={{ marginTop: 10 }}><DiffView changes={diff} /></div>}
      </Card>
    </div>
  );
}
