// API client. The token lives in sessionStorage (cleared with the tab).

export class ApiError extends Error {
  constructor(message: string, public status: number) {
    super(message);
  }
}

let onUnauthorized: () => void = () => {};
export function setUnauthorizedHandler(f: () => void) {
  onUnauthorized = f;
}

export function token(): string | null {
  try {
    return sessionStorage.getItem('zr-token');
  } catch {
    return null;
  }
}

export function setToken(t: string | null) {
  try {
    if (t) sessionStorage.setItem('zr-token', t);
    else sessionStorage.removeItem('zr-token');
  } catch {
    /* storage unavailable: the token lasts for this page only */
  }
  memToken = t;
}

let memToken: string | null = null;

export async function api<T = any>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch(path, {
    method,
    headers: {
      Authorization: 'Bearer ' + (token() ?? memToken ?? ''),
      ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}),
    },
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  if (res.status === 401) {
    setToken(null);
    onUnauthorized();
    throw new ApiError('请重新登录', 401);
  }
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new ApiError((data as any).error || res.statusText, res.status);
  return data as T;
}

export type Role = 'viewer' | 'operator' | 'admin';
export interface Me {
  name: string;
  role: Role;
}
const rank: Record<Role, number> = { viewer: 1, operator: 2, admin: 3 };
export const can = (me: Me | null, role: Role) => !!me && rank[me.role] >= rank[role];
