import { time } from '../format';
import { useData } from '../hooks';
import { Empty } from '../ui';
import { Switch } from '../types';
import { scope } from './Overview';

export interface AuditEntry { at: string; by?: string; action: string; release?: string; from?: string; switch_id?: string; switch?: Switch; note?: string }

export function AuditTable({ entries }: { entries: AuditEntry[] }) {
  if (!entries.length) return <Empty>没有审计记录</Empty>;
  return (
    <table>
      <thead><tr><th>时间</th><th>操作人</th><th>动作</th><th>内容</th><th>备注</th></tr></thead>
      <tbody>
        {entries.map((a, i) => (
          <tr key={i}>
            <td className="num">{time(a.at)}</td>
            <td>{a.by || ''}</td>
            <td>{a.action}</td>
            <td className="mono">{a.release ? `${a.from || '无'} → ${a.release}` : a.switch ? `${a.switch.id} ${a.switch.type} ${scope(a.switch)}` : a.switch_id || ''}</td>
            <td>{a.note || a.switch?.reason || ''}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

export function Audit() {
  const { data, error } = useData<AuditEntry[]>('/api/audit?limit=200', []);
  return (
    <div>
      <h2>审计</h2>
      <p className="sub">发布、回滚、开关和渠道状态变更，按时间倒序。</p>
      {data ? <AuditTable entries={data} /> : <Empty>{error || '加载中…'}</Empty>}
    </div>
  );
}
