export interface PromStatus { enabled: boolean; error?: string }
export interface FleetError { instance: string; error: string }
export interface Series { labels: Record<string, string>; points: [number, number][] }
export interface Sample { labels: Record<string, string>; value: number }
export interface Cost { currency: string; amount: number }
export interface RequestStats {
  requests: number; qps: number; success_rate: number; fallback_rate: number;
  layers?: Record<string, number>; exhausted: number; failed: number; p50_ms: number; p95_ms: number;
}
export interface BreakerStatus { state: string; local: string; shared?: string; factor: number }
export interface HealthView { state: string; factor: number; instances: Record<string, BreakerStatus> }
export interface Switch {
  id: string; type: string; scene?: string; stage?: string; target?: string; provider?: string; model?: string; key?: string;
  factor?: number; exclusive?: boolean; fail_mode?: string; reason: string; ticket?: string; by?: string;
  created_at: string; expires_at?: string;
}
export interface Attempt {
  stage: string; target: string; key?: string; outcome: string; reason?: string; status?: number;
  start_ms: number; ms?: number; ttft_ms?: number; probe?: boolean; upstream_id?: string; abandoned_after_submit?: boolean;
  hedge?: boolean; integrity?: string; tier?: string; traffic_type?: string;
  tokens?: { in?: number; out?: number; cached_in?: number; cache_write?: number };
  error?: { code?: string; type?: string; message?: string };
}
export interface ShadowSummary { target?: string; ok: boolean; class: string; status?: number; ms: number; output_chars: number; json_valid?: boolean }
export interface Trace {
  instance?: string; request_id: string; time: string; scene: string; rule?: string; variant?: string;
  schedules?: string[]; switches?: string[]; caller?: string; release: string; model?: string; modalities: string[];
  stream: boolean; operation?: string; mode?: string; deadline_ms: number; result: string; fallback_layer: string; total_ms: number;
  attempts: Attempt[];
  shadow?: { rule: string; id: string; generation: number; delivery: string; primary?: ShadowSummary; result: ShadowSummary; agreement?: string; fields?: Record<string, string>; similarity?: number };
}
export interface Candidate {
  target: string; provider: string; provider_status: string; model: string; weight: number; priority?: number;
  adaptive?: boolean; spillover?: string; selected?: boolean; health?: HealthView;
}
export interface StageView {
  name: string; pick: string; guarantee_ms: number; attempt_timeout_ms: number; ttft_timeout_ms?: number;
  min_start_ms: number; max_attempts: number; max_attempts_per_target: number; enter_on: string[]; retry_on: string[];
  candidates: Candidate[];
}
