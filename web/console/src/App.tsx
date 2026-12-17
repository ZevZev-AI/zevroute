import { useEffect, useState } from 'react';
import { api, Me, setToken, setUnauthorizedHandler, token } from './api';
import { PrefsContext, Range, ranges } from './hooks';
import { href, useRoute } from './router';
import { Seg, ToastProvider } from './ui';
import { Overview } from './pages/Overview';
import { Scenes, SceneDetail } from './pages/Scenes';
import { Targets } from './pages/Targets';
import { Plan } from './pages/Plan';
import { Requests } from './pages/Requests';
import { Shadow } from './pages/Shadow';
import { Audit } from './pages/Audit';
import { Channels } from './pages/Channels';
import { Switches } from './pages/Switches';
import { Releases } from './pages/Releases';


const nav: { group: string; items: [string, string][] }[] = [
  { group: '观测', items: [['overview', '总览'], ['scenes', '场景'], ['targets', 'Target'], ['requests', '请求'], ['shadow', '影子流量']] },
  { group: '诊断', items: [['plan', '计划模拟']] },
  { group: '操作', items: [['switches', '运维开关'], ['channels', '渠道'], ['releases', 'Release'], ['audit', '审计']] },
];

const rangeLabel: Record<Range, string> = { '15m': '15 分钟', '1h': '1 小时', '6h': '6 小时', '24h': '24 小时', '7d': '7 天' };

export function App() {
  const [me, setMe] = useState<Me | null>(null);
  const [needLogin, setNeedLogin] = useState(!token());
  useEffect(() => {
    setUnauthorizedHandler(() => {
      setMe(null);
      setNeedLogin(true);
    });
  }, []);
  useEffect(() => {
    if (needLogin) return;
    api<Me>('GET', '/api/me').then(m => {
      
      setMe(m);
    }, () => {});
  }, [needLogin]);
  if (needLogin) return <Login onDone={() => setNeedLogin(false)} />;
  if (!me) return <div className="empty">加载中…</div>;
  return (
    <ToastProvider>
      <Shell me={me} onLogout={() => { setToken(null); setMe(null); setNeedLogin(true); }} />
    </ToastProvider>
  );
}

function Login({ onDone }: { onDone: () => void }) {
  const [v, setV] = useState('');
  return (
    <form className="card login" onSubmit={e => { e.preventDefault(); setToken(v); onDone(); }}>
      <h2>登录 ZevRoute Console</h2>
      <label className="f">
        访问令牌
        <input type="password" autoComplete="current-password" value={v} onChange={e => setV(e.target.value)} autoFocus />
      </label>
      <div className="row" style={{ marginTop: 12 }}>
        <button className="primary">登录</button>
      </div>
    </form>
  );
}

function Shell({ me, onLogout }: { me: Me; onLogout: () => void }) {
  const route = useRoute();
  const page = route.path[0] || 'overview';
  const [range, setRange] = useState<Range>(() => (localStorage.getItem('zr-range') as Range) || '1h');
  const [live, setLive] = useState(true);
  const [tick, setTick] = useState(0);
  const [status, setStatus] = useState('');
  useEffect(() => { localStorage.setItem('zr-range', range); }, [range]);
  useEffect(() => {
    if (!live) return;
    const t = setInterval(() => { if (!document.hidden) setTick(x => x + 1); }, 15000);
    return () => clearInterval(t);
  }, [live]);
  useEffect(() => {
    api('GET', '/api/overview').then(o => {
      const st = o.status;
      setStatus(`Release ${st.active.release || '无'} · 实例 ${st.converged}/${st.instances.length} 已收敛 · 开关 ${o.switches}`);
    }, () => {});
  }, [tick, page]);
  let body;
  switch (page) {
    case 'scenes': body = route.path[1] ? <SceneDetail name={route.path[1]} /> : <Scenes />; break;
    case 'targets': body = <Targets />; break;
    case 'plan': body = <Plan query={route.query} />; break;
    case 'requests': body = <Requests query={route.query} />; break;
    case 'shadow': body = <Shadow />; break;
    case 'audit': body = <Audit />; break;
    case 'channels': body = <Channels me={me} />; break;
    case 'switches': body = <Switches me={me} query={route.query} />; break;
    case 'releases': body = <Releases me={me} />; break;
    default: body = <Overview />;
  }
  return (
    <PrefsContext.Provider value={{ range, setRange, live, setLive, tick }}>
      <div className="shell">
        <nav className="side">
          <div className="brand">ZevRoute</div>
          {nav.map(g => (
            <div key={g.group}>
              <h6>{g.group}</h6>
              {g.items.map(([k, label]) => (
                <a key={k} href={href(k)} className={page === k ? 'active' : ''}>{label}</a>
              ))}
            </div>
          ))}
        </nav>
        <div className="main">
          <header className="topbar">
            <Seg value={range} options={ranges} onChange={setRange} labels={rangeLabel} />
            <label className="check">
              <input type="checkbox" checked={live} onChange={e => setLive(e.target.checked)} />
              每 15 秒刷新
            </label>
            <button type="button" onClick={() => setTick(x => x + 1)}>刷新</button>
            <span className="status">{status}</span>
            <span className="who">
              {me.name}（{me.role}）
              <button type="button" onClick={onLogout}>退出</button>
            </span>
          </header>
          <main className="content" key={page + (route.path[1] || '')}>{body}</main>
        </div>
      </div>
    </PrefsContext.Provider>
  );
}
