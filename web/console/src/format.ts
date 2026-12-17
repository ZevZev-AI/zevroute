export const num = (v: number | undefined, digits = 0) =>
  v === undefined || !isFinite(v) ? '–' : v.toLocaleString('en-US', { maximumFractionDigits: digits, minimumFractionDigits: 0 });

export function compact(v: number | undefined): string {
  if (v === undefined || !isFinite(v)) return '–';
  const a = Math.abs(v);
  if (a >= 1e9) return (v / 1e9).toFixed(1).replace(/\.0$/, '') + 'B';
  if (a >= 1e6) return (v / 1e6).toFixed(1).replace(/\.0$/, '') + 'M';
  if (a >= 1e4) return (v / 1e3).toFixed(1).replace(/\.0$/, '') + 'K';
  if (a >= 100) return num(v, 0);
  if (a >= 10) return num(v, 1);
  return num(v, 2);
}

export const pct = (v: number | undefined, digits = 1) =>
  v === undefined || !isFinite(v) ? '–' : (v * 100).toFixed(digits).replace(/\.0+$/, '') + '%';

export function ms(v: number | undefined): string {
  if (v === undefined || !isFinite(v) || v <= 0) return '–';
  if (v >= 10000) return (v / 1000).toFixed(1) + 's';
  if (v >= 1000) return (v / 1000).toFixed(2) + 's';
  return Math.round(v) + 'ms';
}

export function money(c: { currency: string; amount: number }[] | undefined): string {
  if (!c || !c.length) return '–';
  return c.map(x => `${x.currency} ${x.amount < 1 ? x.amount.toFixed(4) : num(x.amount, 2)}`).join(' + ');
}

export function ago(t: string | number | undefined): string {
  if (!t) return '';
  const s = Math.round((Date.now() - new Date(t).getTime()) / 1000);
  if (s < 60) return s + 's 前';
  if (s < 3600) return Math.round(s / 60) + 'm 前';
  if (s < 86400) return Math.round(s / 3600) + 'h 前';
  return Math.round(s / 86400) + 'd 前';
}

export function remaining(t: string | undefined | null): string {
  if (!t) return '永不过期';
  const s = Math.max(0, Math.round((new Date(t).getTime() - Date.now()) / 1000));
  const m = Math.floor(s / 60);
  return m >= 60 ? `${Math.floor(m / 60)}h${m % 60}m` : `${m}m${s % 60}s`;
}

export const time = (t: string | number) => new Date(t).toLocaleString();
export const clock = (unix: number) => {
  const d = new Date(unix * 1000);
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
};

// count rounds extrapolated Prometheus increases to whole requests.
export const count = (v: number | undefined) => (v === undefined || !isFinite(v) ? '–' : compact(Math.round(v)));
// msAxis labels a latency axis (0 included).
export const msAxis = (v: number) => (v === 0 ? '0' : ms(v));
// shortTime drops the date for today.
export function shortTime(t: string | number): string {
  const d = new Date(t);
  return d.toDateString() === new Date().toDateString() ? d.toLocaleTimeString() : d.toLocaleString();
}
