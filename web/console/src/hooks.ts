import { createContext, useCallback, useContext, useEffect, useRef, useState } from 'react';
import { api } from './api';

export type Range = '15m' | '1h' | '6h' | '24h' | '7d';
export const ranges: Range[] = ['15m', '1h', '6h', '24h', '7d'];

export interface Prefs {
  range: Range;
  setRange: (r: Range) => void;
  live: boolean;
  setLive: (v: boolean) => void;
  tick: number; // increments on every auto refresh
}

export const PrefsContext = createContext<Prefs>({ range: '1h', setRange: () => {}, live: true, setLive: () => {}, tick: 0 });
export const usePrefs = () => useContext(PrefsContext);

// useData loads a GET endpoint and reloads it on auto refresh and when
// deps change. Errors keep the last good data.
export function useData<T>(path: string | null, deps: unknown[] = []) {
  const { tick } = usePrefs();
  const [data, setData] = useState<T | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const seq = useRef(0);
  const load = useCallback(async () => {
    if (!path) return;
    const n = ++seq.current;
    setLoading(true);
    try {
      const d = await api<T>('GET', path);
      if (n === seq.current) {
        setData(d);
        setError(null);
      }
    } catch (e: any) {
      if (n === seq.current) setError(e.message);
    } finally {
      if (n === seq.current) setLoading(false);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [path, ...deps]);
  useEffect(() => {
    load();
  }, [load, tick]);
  return { data, error, loading, reload: load };
}
