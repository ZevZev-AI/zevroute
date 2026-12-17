// ZevRoute Console: Channels, Switches, Releases. Plain ES module, no build
// step. Every dynamic value goes through textContent (see h()).

const main = document.getElementById('main');
let me = null;

// h builds an element; strings become text nodes, never HTML.
function h(tag, attrs = {}, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k === 'class') el.className = v;
    else el.setAttribute(k, v === true ? '' : v);
  }
  for (const c of children.flat()) {
    if (c === null || c === undefined || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

function toast(msg, error = false) {
  const t = document.getElementById('toast');
  t.textContent = msg;
  t.className = 'toast' + (error ? ' error' : '');
  t.hidden = false;
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => { t.hidden = true; }, error ? 9000 : 4000);
}

async function api(method, path, body) {
  const token = sessionStorage.getItem('zr-token');
  const res = await fetch(path, {
    method,
    headers: { 'Authorization': 'Bearer ' + token, ...(body ? { 'Content-Type': 'application/json' } : {}) },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (res.status === 401) { sessionStorage.removeItem('zr-token'); login(); throw new Error('请重新登录'); }
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}

// guard runs an action and reports its error.
async function guard(fn) {
  try { return await fn(); } catch (e) { toast(e.message, true); }
}

const can = role => ({ viewer: 1, operator: 2, admin: 3 }[me?.role] || 0) >= ({ viewer: 1, operator: 2, admin: 3 }[role]);

function ago(t) {
  const s = Math.round((Date.now() - new Date(t)) / 1000);
  if (s < 60) return s + 's 前';
  if (s < 3600) return Math.round(s / 60) + 'm 前';
  return Math.round(s / 3600) + 'h 前';
}

function remaining(t) {
  if (!t) return '永不过期';
  const s = Math.max(0, Math.round((new Date(t) - Date.now()) / 1000));
  const m = Math.floor(s / 60);
  return m >= 60 ? `${Math.floor(m / 60)}h${m % 60}m` : `${m}m${s % 60}s`;
}

function diffView(changes) {
  if (!changes.length) return h('pre', {}, '没有变化');
  return h('pre', { class: 'diff' }, changes.map(c => {
    if (c.kind === 'added') return h('div', { class: 'add' }, `+ ${c.path}: ${c.to}`);
    if (c.kind === 'removed') return h('div', { class: 'del' }, `- ${c.path}: ${c.from}`);
    return h('div', { class: 'chg' }, `~ ${c.path}: ${c.from} → ${c.to}`);
  }));
}

async function refreshStatus() {
  const o = await api('GET', '/api/overview');
  const st = o.status;
  const n = st.instances.length;
  document.getElementById('status').textContent =
    `活动 Release ${st.active.release || '无'} · 实例 ${st.converged}/${n} 已收敛 · 开关 ${o.switches}`;
  return o;
}

// ---------- Channels ----------

async function channels() {
  const [providers, dialects] = await Promise.all([api('GET', '/api/providers'), api('GET', '/api/dialects')]);
  const out = h('div');
  out.append(h('h2', {}, '渠道'));
  const table = h('table', {},
    h('tr', {}, ['渠道', '状态', '方言 / 地址', '标签', 'Key', 'Target · 能力 · 探测', '操作'].map(t => h('th', {}, t))));
  for (const p of providers) {
    const targets = h('div', {}, p.targets.map(t => {
      const caps = [...(t.capabilities.modalities || ['text'])];
      if (t.capabilities.json) caps.push('json');
      if (t.capabilities.tools) caps.push('tools');
      if (t.capabilities.no_stream) caps.push('no-stream');
      const probe = t.probe
        ? h('span', { class: 'badge ' + (t.probe.pass ? 'pass' : 'fail'), title: t.probe.results.map(r => `${r.item}: ${r.pass ? 'ok' : 'FAIL'} ${r.detail || ''}`).join('\n') },
          (t.probe.pass ? '探测通过' : '探测失败') + ' · ' + ago(t.probe.at))
        : h('span', { class: 'cap' }, '未探测');
      return h('div', {}, t.name, ' ', h('span', { class: 'cap' }, `(${t.model}) ${caps.join(',')}`), ' ', probe);
    }));
    const actions = h('div', { class: 'actions' });
    if (can('operator')) {
      actions.append(h('button', { onclick: () => testProvider(p.name) }, '探测'));
      if (can('admin') && p.status !== 'canary' && p.status !== 'enabled') actions.append(h('button', { onclick: () => setStatus(p.name, 'canary') }, '灰度'));
      if (can('admin') && p.status !== 'enabled') actions.append(h('button', { onclick: () => setStatus(p.name, 'enabled') }, '启用'));
      if (p.status !== 'disabled') actions.append(h('button', { class: 'danger', onclick: () => setStatus(p.name, 'disabled') }, '下架'));
    }
    table.append(h('tr', {},
      h('td', {}, h('b', {}, p.name)),
      h('td', {}, h('span', { class: 'badge ' + p.status }, p.status)),
      h('td', {}, p.dialect, h('div', { class: 'cap' }, p.base_url)),
      h('td', {}, (p.tags || []).join(', ') + (p.priority ? ` · 优先级 ${p.priority}` : '') + (p.weight ? ` · 权重 ${p.weight}` : '')),
      h('td', { class: 'num' }, p.keys),
      h('td', {}, targets),
      h('td', {}, actions)));
  }
  out.append(table);
  out.append(h('div', { id: 'probe-out' }));
  if (can('operator')) out.append(addProviderForm(dialects));
  return out;
}

async function testProvider(name) {
  const box = document.getElementById('probe-out');
  box.replaceChildren(h('div', { class: 'panel' }, `正在探测 ${name}（会产生真实上游调用）…`));
  await guard(async () => {
    const reports = await api('POST', `/api/providers/${encodeURIComponent(name)}/test`, {});
    const report = h('div', { class: 'panel' }, reports.map(r => h('div', {},
      h('h2', {}, `${r.target} (${r.model}) `, h('span', { class: 'badge ' + (r.pass ? 'pass' : 'fail') }, r.pass ? 'PASS' : 'FAIL')),
      h('table', {}, r.results.map(x => h('tr', {},
        h('td', {}, x.item),
        h('td', {}, h('span', { class: 'badge ' + (x.skipped ? '' : x.pass ? 'pass' : 'fail') }, x.skipped ? 'skip' : x.pass ? 'ok' : 'FAIL')),
        h('td', { class: 'num' }, x.ms + 'ms'),
        h('td', {}, x.detail || '')))))));
    await route();
    // route() rebuilt the page; put the report into the fresh container.
    document.getElementById('probe-out')?.replaceChildren(report);
  });
}

async function setStatus(name, status) {
  await guard(async () => {
    const path = `/api/providers/${encodeURIComponent(name)}/status`;
    let force = false;
    let preview;
    try {
      preview = await api('POST', path, { status, dry_run: true });
    } catch (e) {
      // The probe gate refused. Admins may override, knowingly.
      if (!can('admin') || !/probe it first/.test(e.message)) throw e;
      if (!confirm(`探测未通过，无法直接置为 ${status}：\n\n${e.message}\n\n仍要强制吗？（会记入审计）`)) return;
      force = true;
      preview = await api('POST', path, { status, dry_run: true, force });
    }
    const notes = (preview.notes || []).join('\n');
    if (!confirm(`将 ${name} 置为 ${status}${force ? '（强制）' : ''}，基于 ${preview.base} 生成新 Release：\n\n` +
      preview.diff.map(c => `${c.kind} ${c.path}: ${c.from || ''} → ${c.to || ''}`).join('\n') + (notes ? '\n\n' + notes : '') + '\n\n确认发布？')) return;
    const res = await api('POST', path, { status, force });
    toast(`已发布 ${res.release}`);
    route();
  });
}

function addProviderForm(dialects) {
  const preview = h('div');
  const field = (label, input) => h('label', {}, label, input);
  const f = {
    name: h('input', { required: true, placeholder: 'acme', pattern: '[a-z0-9][a-z0-9_-]*' }),
    dialect: h('select', {}, dialects.map(d => h('option', { value: d, selected: d === 'openai' }, d))),
    base_url: h('input', { required: true, placeholder: 'https://api.example.com/v1' }),
    models: h('input', { required: true, placeholder: 'gpt-4o-mini, vendor-large' }),
    tags: h('input', { placeholder: 'discount' }),
    weight: h('input', { type: 'number', min: 0, max: 10000 }),
    priority: h('input', { type: 'number', min: -1000, max: 1000 }),
    fault_domain: h('input', { placeholder: '默认为渠道名' }),
    keys: h('textarea', { rows: 3, placeholder: '每行一把 Key；密封后存入密钥库，Console 之后无法再读出', autocomplete: 'off' }),
  };
  const list = s => s.split(',').map(x => x.trim()).filter(Boolean);
  const body = dry => ({
    name: f.name.value.trim(), dialect: f.dialect.value, base_url: f.base_url.value.trim(),
    models: list(f.models.value), tags: list(f.tags.value),
    weight: +f.weight.value || 0, priority: +f.priority.value || 0, fault_domain: f.fault_domain.value.trim(),
    keys: f.keys.value.split('\n').map(x => x.trim()).filter(Boolean), dry_run: dry,
  });
  const form = h('form', { class: 'panel', onsubmit: e => e.preventDefault() },
    h('h2', {}, '新建渠道'),
    h('div', { class: 'grid' },
      field('名称', f.name), field('方言', f.dialect), field('Base URL', f.base_url), field('模型（逗号分隔）', f.models),
      field('标签', f.tags), field('权重', f.weight), field('优先级', f.priority), field('故障域', f.fault_domain)),
    h('label', {}, 'API Keys', f.keys),
    h('div', { class: 'row' },
      h('button', { onclick: () => guard(async () => preview.replaceChildren(diffView((await api('POST', '/api/providers', body(true))).diff))) }, '预览 diff'),
      h('button', { class: 'primary', onclick: () => guard(async () => {
        const res = await api('POST', '/api/providers', body(false));
        f.keys.value = '';
        toast(`已发布 ${res.release}；渠道处于 testing，不接流量。下一步：探测`);
        route();
      }) }, '创建并发布'),
      h('span', { class: 'hint' }, '新渠道默认 testing，不接收真实流量')),
    preview);
  return form;
}

// ---------- Switches ----------

const switchTypes = {
  disable_target: ['target', 'scene'],
  disable_provider: ['provider', 'scene'],
  disable_model: ['model', 'provider', 'scene'],
  pause_stage: ['scene', 'stage'],
  force_target: ['scene', 'target', 'exclusive'],
  scale_weight: ['target', 'factor', 'scene'],
};

async function switches() {
  const list = await api('GET', '/api/switches');
  const out = h('div', {}, h('h2', {}, '运维开关'));
  const table = h('table', {}, h('tr', {}, ['ID', '类型', '作用范围', '失效模式', '剩余', '操作人', '原因', ''].map(t => h('th', {}, t))));
  for (const s of list) {
    const scope = ['scene', 'stage', 'target', 'provider', 'model'].filter(k => s[k]).map(k => `${k}=${s[k]}`);
    if (s.factor) scope.push('factor=' + s.factor);
    if (s.exclusive) scope.push('exclusive');
    table.append(h('tr', {},
      h('td', {}, s.id), h('td', {}, s.type), h('td', {}, scope.join(' ')),
      h('td', {}, s.fail_mode || (s.type === 'force_target' || s.type === 'scale_weight' ? 'fail_open' : 'fail_closed')),
      h('td', { class: 'num', 'data-expires': s.expires_at || '' }, remaining(s.expires_at)),
      h('td', {}, s.by || ''), h('td', {}, s.reason + (s.ticket ? ` (${s.ticket})` : '')),
      h('td', {}, can('operator') ? h('button', { class: 'danger', onclick: () => guard(async () => {
        if (!confirm(`删除开关 ${s.id}？`)) return;
        await api('DELETE', `/api/switches/${encodeURIComponent(s.id)}`);
        toast('已删除'); route();
      }) }, '删除') : '')));
  }
  if (!list.length) table.append(h('tr', {}, h('td', { colspan: 8, class: 'hint' }, '当前没有生效的开关')));
  out.append(table);
  if (can('operator')) out.append(switchForm());
  return out;
}

function switchForm() {
  const inputs = {
    type: h('select', {}, Object.keys(switchTypes).map(t => h('option', { value: t }, t))),
    target: h('input'), provider: h('input'), model: h('input', { placeholder: 'glob，如 gpt-4o*' }),
    scene: h('input'), stage: h('input'), factor: h('input', { type: 'number', step: '0.05', min: 0, max: 10 }),
    exclusive: h('input', { type: 'checkbox' }),
    fail_mode: h('select', {}, ['', 'fail_closed', 'fail_open'].map(m => h('option', { value: m }, m || '按类型默认'))),
    reason: h('input', { required: true, placeholder: '必填' }), ticket: h('input'),
    ttl: h('select', {}, ['15m', '30m', '1h', '2h', '6h', '24h', '72h', '168h', 'none'].map(t => h('option', { value: t, selected: t === '2h' }, t === 'none' ? '永不过期（admin）' : t))),
  };
  const labels = { target: 'Target', provider: 'Provider', model: '模型', scene: '场景', stage: 'Stage', factor: '权重系数', exclusive: '独占（不兜底）' };
  const dyn = h('div', { class: 'grid' });
  const render = () => {
    dyn.replaceChildren(...switchTypes[inputs.type.value].map(k => h('label', {}, labels[k], inputs[k])));
  };
  inputs.type.addEventListener('change', render);
  render();
  return h('form', { class: 'panel', onsubmit: e => e.preventDefault() },
    h('h2', {}, '新建开关'),
    h('div', { class: 'grid' },
      h('label', {}, '类型', inputs.type), h('label', {}, '有效期', inputs.ttl), h('label', {}, '失效模式', inputs.fail_mode),
      h('label', {}, '原因', inputs.reason), h('label', {}, '工单', inputs.ticket)),
    dyn,
    h('div', { class: 'row' }, h('button', { class: 'primary', onclick: () => guard(async () => {
      const body = { type: inputs.type.value, reason: inputs.reason.value.trim(), ticket: inputs.ticket.value.trim(), ttl: inputs.ttl.value };
      if (inputs.fail_mode.value) body.fail_mode = inputs.fail_mode.value;
      for (const k of switchTypes[body.type]) {
        if (k === 'exclusive') body.exclusive = inputs.exclusive.checked;
        else if (k === 'factor') body.factor = parseFloat(inputs.factor.value) || 0;
        else if (inputs[k].value.trim()) body[k] = inputs[k].value.trim();
      }
      const s = await api('POST', '/api/switches', body);
      toast(`开关 ${s.id} 已生效`); route();
    }) }, '生效'), h('span', { class: 'hint' }, '开关不走发布流程，到期由 etcd 自动删除')));
}

// ---------- Releases ----------

async function releases() {
  const [hist, overview, audit] = await Promise.all([api('GET', '/api/releases'), refreshStatus(), api('GET', '/api/audit?limit=30')]);
  const st = overview.status;
  const out = h('div');
  out.append(h('h2', {}, '实例'));
  const inst = h('table', {}, h('tr', {}, ['实例', '版本', 'Release', '来源', '开关', '心跳', '备注'].map(t => h('th', {}, t))));
  for (const i of st.instances) {
    const note = i.rejected && i.rejected.release !== i.release ? `拒绝 ${i.rejected.release}: ${i.rejected.error}` : '';
    inst.append(h('tr', {}, h('td', {}, i.id), h('td', {}, i.version), h('td', {}, i.release || '-',
      i.release === st.active.release ? ' ✓' : ''), h('td', {}, i.source || ''),
      h('td', {}, i.switches + (i.switches_stale ? '（过期）' : '')), h('td', {}, ago(i.updated)), h('td', {}, note)));
  }
  if (!st.instances.length) inst.append(h('tr', {}, h('td', { colspan: 7, class: 'hint' }, '没有在线实例')));
  out.append(inst);

  out.append(h('h2', {}, 'Release 历史'));
  const view = h('div');
  const table = h('table', {}, h('tr', {}, ['', 'Release', '发布时间', '发布人', '备注', ''].map(t => h('th', {}, t))));
  for (const r of hist) {
    const actions = h('div', { class: 'actions' },
      h('button', { onclick: () => guard(async () => view.replaceChildren(h('h2', {}, r.id), h('pre', {}, (await api('GET', `/api/releases/${encodeURIComponent(r.id)}`)).document))) }, '查看'),
      !r.active && h('button', { onclick: () => guard(async () => view.replaceChildren(h('h2', {}, `${st.active.release} → ${r.id}`), diffView(await api('GET', `/api/diff?to=${encodeURIComponent(r.id)}`)))) }, '与当前 diff'),
      !r.active && can('admin') && h('button', { class: 'danger', onclick: () => guard(async () => {
        if (!confirm(`把活动 Release 切回 ${r.id}？`)) return;
        const a = await api('POST', '/api/rollback', { to: r.id, note: 'console rollback' });
        toast(`已回滚到 ${a.release}`); route();
      }) }, '回滚到此'));
    table.append(h('tr', {}, h('td', {}, r.active ? '●' : ''), h('td', {}, r.id),
      h('td', {}, r.published_at ? new Date(r.published_at).toLocaleString() : ''), h('td', {}, r.by || ''), h('td', {}, r.note || ''), h('td', {}, actions)));
  }
  out.append(table, view);

  if (can('admin')) out.append(await editor(st.active.release));

  out.append(h('h2', {}, '审计'));
  const at = h('table', {}, h('tr', {}, ['时间', '操作人', '动作', '内容', '备注'].map(t => h('th', {}, t))));
  for (const a of audit) {
    const detail = a.release ? `${a.from || '无'} → ${a.release}` : a.switch ? `${a.switch.id} ${a.switch.type}` : a.switch_id || '';
    at.append(h('tr', {}, h('td', {}, new Date(a.at).toLocaleString()), h('td', {}, a.by || ''), h('td', {}, a.action), h('td', {}, detail), h('td', {}, a.note || '')));
  }
  out.append(at);
  return out;
}

async function editor(active) {
  const doc = active ? (await api('GET', `/api/releases/${encodeURIComponent(active)}`)).document : 'schema_version: 1\n';
  const ta = h('textarea', { class: 'doc', spellcheck: 'false' });
  ta.value = doc;
  const note = h('input', { placeholder: '发布说明' });
  const preview = h('div');
  return h('div', { class: 'panel' },
    h('h2', {}, '编辑配置并发布'),
    h('p', { class: 'hint' }, '以当前活动 Release 为底稿。发布前会做完整校验，并以 CAS 切换活动指针。'),
    ta,
    h('div', { class: 'row' }, note,
      h('button', { onclick: () => guard(async () => preview.replaceChildren(diffView((await api('POST', '/api/releases', { document: ta.value, dry_run: true })).diff))) }, '校验并预览 diff'),
      h('button', { class: 'primary', onclick: () => guard(async () => {
        const res = await api('POST', '/api/releases', { document: ta.value, note: note.value });
        toast(`已发布 ${res.release}`); route();
      }) }, '发布')),
    preview);
}

// ---------- shell ----------

function login() {
  document.getElementById('who').textContent = '';
  const input = h('input', { type: 'password', placeholder: 'Console token', autocomplete: 'current-password' });
  main.replaceChildren(h('form', { class: 'panel login', onsubmit: async e => {
    e.preventDefault();
    sessionStorage.setItem('zr-token', input.value);
    await start();
  } }, h('h2', {}, '登录 ZevRoute Console'), h('label', {}, '访问令牌', input), h('div', { class: 'row' }, h('button', { class: 'primary' }, '登录'))));
}

const pages = { channels, switches, releases };

async function route() {
  const name = (location.hash.replace('#/', '') || 'channels');
  for (const a of document.querySelectorAll('nav a')) a.classList.toggle('active', a.getAttribute('href') === '#/' + name);
  await guard(async () => {
    const page = await (pages[name] || channels)();
    main.replaceChildren(page);
    await refreshStatus();
  });
}

async function start() {
  if (!sessionStorage.getItem('zr-token')) return login();
  try {
    me = await api('GET', '/api/me');
  } catch { return; }
  document.getElementById('who').replaceChildren(`${me.name}（${me.role}） `,
    h('button', { onclick: () => { sessionStorage.removeItem('zr-token'); login(); } }, '退出'));
  await route();
}

window.addEventListener('hashchange', route);
setInterval(() => {
  for (const td of document.querySelectorAll('[data-expires]')) td.textContent = remaining(td.dataset.expires || null);
}, 1000);
start();
