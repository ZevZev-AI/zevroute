// Categorical slots in the validated fixed order. Colour follows the
// entity (an outcome class, a layer), never its rank.
export const slot = (i: number) => `var(--s${(i % 8) + 1})`;

// Outcome classes folded to eight categories, in a fixed order.
export const outcomeGroups = ['ok', 'overloaded', 'unavailable', 'timeout', 'invalid_output', 'connect_failed', 'upstream_auth', 'other'] as const;
export const outcomeLabel: Record<string, string> = {
  ok: '成功', overloaded: '过载', unavailable: '不可用', timeout: '超时', connect_failed: '连接失败',
  invalid_output: '输出无效', upstream_auth: '鉴权', other: '其他',
};
// Classes that share another class's slot.
const outcomeAlias: Record<string, string> = { schema_mismatch: 'invalid_output' };
export function outcomeGroup(c: string): string {
  c = outcomeAlias[c] || c;
  return (outcomeGroups as readonly string[]).includes(c) ? c : 'other';
}
export const outcomeColor = (c: string) => slot(outcomeGroups.indexOf(outcomeGroup(c) as any));

export function groupOutcomes(m: Record<string, number> | undefined): Record<string, number> {
  const out: Record<string, number> = {};
  for (const [k, v] of Object.entries(m || {})) {
    const g = outcomeGroup(k);
    out[g] = (out[g] || 0) + v;
  }
  return out;
}

// Fallback layers, fixed slots.
export const layers = ['L2', 'L3', 'L4', 'L5', 'L6'];
export const layerLabel: Record<string, string> = {
  L2: 'L2 发送前剔除', L3: 'L3 渠道内恢复', L4: 'L4 同层切换', L5: 'L5 跨层降级', L6: 'L6 终局兜底',
};
export const layerColor = (l: string) => slot(Math.max(0, layers.indexOf(l)));

// Status (reserved): breaker state and stage results.
export type Status = 'good' | 'warning' | 'serious' | 'critical' | 'neutral';
export const breakerStatus = (s: string | undefined): Status =>
  s === 'open' ? 'critical' : s === 'half_open' ? 'serious' : s === 'ramping' ? 'warning' : s === 'closed' ? 'good' : 'neutral';
export const breakerLabel: Record<string, string> = { closed: '正常', ramping: '恢复中', half_open: '半开', open: '熔断' };
export const statusIcon: Record<Status, string> = { good: '●', warning: '◐', serious: '◑', critical: '✕', neutral: '○' };
