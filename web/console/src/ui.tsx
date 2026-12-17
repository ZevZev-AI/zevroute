import { createContext, ReactNode, useCallback, useContext, useState } from 'react';
import { Status, statusIcon } from './colors';

export function Badge({ status = 'neutral', children, title }: { status?: Status; children: ReactNode; title?: string }) {
  return (
    <span className={'badge ' + status} title={title}>
      <span aria-hidden>{statusIcon[status]}</span>
      {children}
    </span>
  );
}

export function Stat({ label, value, note, status }: { label: string; value: ReactNode; note?: ReactNode; status?: Status }) {
  return (
    <div className="card stat">
      <div className="label">{label}</div>
      <div className="value">{value}</div>
      {note !== undefined && <div className="note">{status ? <Badge status={status}>{note}</Badge> : note}</div>}
    </div>
  );
}

export function Card({ title, children, extra }: { title?: ReactNode; children: ReactNode; extra?: ReactNode }) {
  return (
    <div className="card">
      {(title || extra) && (
        <div className="row" style={{ marginBottom: 8 }}>
          {title && <h3 style={{ margin: 0 }}>{title}</h3>}
          <span className="spacer" />
          {extra}
        </div>
      )}
      {children}
    </div>
  );
}

export function Banner({ kind = 'info', children }: { kind?: 'info' | 'warning' | 'critical'; children: ReactNode }) {
  return <div className={'banner ' + kind}>{children}</div>;
}

export function Empty({ children }: { children: ReactNode }) {
  return <div className="empty">{children}</div>;
}

// PromNote explains missing history.
export function PromNote({ prom }: { prom?: { enabled: boolean; error?: string } }) {
  if (!prom) return null;
  if (!prom.enabled) return <Banner>未配置 Prometheus（console --prometheus URL），只显示实例当前状态，没有历史趋势。</Banner>;
  if (prom.error) return <Banner kind="warning">Prometheus 查询失败：{prom.error}</Banner>;
  return null;
}

export function FleetErrors({ errors }: { errors?: { instance: string; error: string }[] }) {
  if (!errors || !errors.length) return null;
  return (
    <Banner kind="warning">
      {errors.length} 个实例没有响应：{errors.map(e => `${e.instance}（${e.error}）`).join('；')}。下面的实时状态不完整。
    </Banner>
  );
}

export function Seg<T extends string>({ value, options, onChange, labels }: { value: T; options: readonly T[]; onChange: (v: T) => void; labels?: Record<string, string> }) {
  return (
    <span className="seg">
      {options.map(o => (
        <button key={o} type="button" className={o === value ? 'on' : ''} onClick={() => onChange(o)}>
          {labels?.[o] ?? o}
        </button>
      ))}
    </span>
  );
}

// Toasts
type ToastFn = (msg: string, error?: boolean) => void;
const ToastContext = createContext<ToastFn>(() => {});
export const useToast = () => useContext(ToastContext);

export function ToastProvider({ children }: { children: ReactNode }) {
  const [t, setT] = useState<{ msg: string; error: boolean; id: number } | null>(null);
  const show = useCallback<ToastFn>((msg, error = false) => {
    const id = Date.now();
    setT({ msg, error, id });
    setTimeout(() => setT(cur => (cur && cur.id === id ? null : cur)), error ? 9000 : 4000);
  }, []);
  return (
    <ToastContext.Provider value={show}>
      {children}
      {t && (
        <div className={'toast' + (t.error ? ' error' : '')} role="status" onClick={() => setT(null)}>
          {t.msg}
        </div>
      )}
    </ToastContext.Provider>
  );
}

// useAction runs an async action and reports its error as a toast.
export function useAction() {
  const toast = useToast();
  const [busy, setBusy] = useState(false);
  const run = useCallback(
    async <T,>(fn: () => Promise<T>): Promise<T | undefined> => {
      setBusy(true);
      try {
        return await fn();
      } catch (e: any) {
        toast(e.message, true);
        return undefined;
      } finally {
        setBusy(false);
      }
    },
    [toast],
  );
  return { run, busy };
}

export interface DiffChange {
  path: string;
  kind: string;
  from?: string;
  to?: string;
}
export function DiffView({ changes }: { changes: DiffChange[] }) {
  if (!changes.length) return <pre>没有变化</pre>;
  return (
    <pre className="diff">
      {changes.map((c, i) =>
        c.kind === 'added' ? (
          <div key={i} className="add">+ {c.path}: {c.to}</div>
        ) : c.kind === 'removed' ? (
          <div key={i} className="del">- {c.path}: {c.from}</div>
        ) : (
          <div key={i} className="chg">~ {c.path}: {c.from} → {c.to}</div>
        ),
      )}
    </pre>
  );
}
