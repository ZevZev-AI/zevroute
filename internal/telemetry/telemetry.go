// Package telemetry owns Prometheus metrics and the per-request attempt trace.
// Labels only use configuration-bounded values; request IDs, prompts and
// credentials never become labels or log fields.
package telemetry

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ZevZev-AI/zevroute/internal/schema"
)

// Attempt is one hop in the trace.
type Attempt struct {
	Stage   string `json:"stage"`
	Target  string `json:"target"`
	Key     string `json:"key,omitempty"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	Status  int    `json:"status,omitempty"`
	// StartMS is when the attempt was sent (or skipped), from the start of
	// the request.
	StartMS int64 `json:"start_ms"`
	MS      int64 `json:"ms,omitempty"`
	TTFTMS  int64 `json:"ttft_ms,omitempty"`
	Probe   bool  `json:"probe,omitempty"`
	// UpstreamID is the upstream's own request id, for vendor support.
	UpstreamID string `json:"upstream_id,omitempty"`
	// AbandonedAfterSubmit marks an attempt that was given up locally after
	// it may have reached the upstream (cost reconciliation).
	AbandonedAfterSubmit bool `json:"abandoned_after_submit,omitempty"`
	// Hedge marks the second, concurrent attempt of a hedged stage.
	Hedge bool `json:"hedge,omitempty"`
	// Schema is the output schema check (scene output.schema), free of
	// output values.
	Schema *schema.Report `json:"schema,omitempty"`
	// Tokens are the upstream's token counts, when it reported them.
	Tokens *Tokens `json:"tokens,omitempty"`
	// Integrity names the integrity rule that matched this attempt.
	Integrity string `json:"integrity,omitempty"`
	// Error summarizes an upstream error response, redacted (status,
	// code, type and a short message; never the request).
	Error *ErrorSummary `json:"error,omitempty"`
	// Tier is the priority tier value sent upstream; TrafficType the
	// traffic type the upstream reported.
	Tier        string `json:"tier,omitempty"`
	TrafficType string `json:"traffic_type,omitempty"`
}

// Tokens are one attempt's token counts; In includes CachedIn and
// CacheWrite.
type Tokens struct {
	In         int `json:"in,omitempty"`
	Out        int `json:"out,omitempty"`
	CachedIn   int `json:"cached_in,omitempty"`
	CacheWrite int `json:"cache_write,omitempty"`
}

// ErrorSummary is the redacted gist of an upstream error body.
type ErrorSummary struct {
	Code    string `json:"code,omitempty"`
	Type    string `json:"type,omitempty"`
	Message string `json:"message,omitempty"`
}

// Trace is the full record of one request.
type Trace struct {
	RequestID  string    `json:"request_id"`
	Time       time.Time `json:"time"`
	Scene      string    `json:"scene"`
	Rule       string    `json:"rule,omitempty"`
	Variant    string    `json:"variant,omitempty"`
	Schedules  []string  `json:"schedules,omitempty"`
	Switches   []string  `json:"switches,omitempty"`
	Caller     string    `json:"caller,omitempty"`
	Release    string    `json:"release"`
	Model      string    `json:"model,omitempty"`
	Modalities []string  `json:"modalities"`
	Stream     bool      `json:"stream"`
	// Operation is set for non-chat requests (embeddings).
	Operation string `json:"operation,omitempty"`
	// Priority is the effective priority level (after X-ZR-Priority).
	Priority string `json:"priority,omitempty"`
	// Mode is set when the gateway runs in plan-only or mirror mode.
	Mode          string    `json:"mode,omitempty"`
	DeadlineMS    int64     `json:"deadline_ms"`
	Result        string    `json:"result"`
	FallbackLayer string    `json:"fallback_layer"`
	TotalMS       int64     `json:"total_ms"`
	Attempts      []Attempt `json:"attempts"`
	// Shadow is set on traces of shadow calls (Mode "shadow").
	Shadow *ShadowInfo `json:"shadow,omitempty"`
}

// ShadowInfo describes one shadow call and its comparison.
type ShadowInfo struct {
	Rule       string         `json:"rule"`
	ID         string         `json:"id"`
	Generation int            `json:"generation"`
	Delivery   string         `json:"delivery"`
	Primary    *ShadowSummary `json:"primary,omitempty"`
	Result     ShadowSummary  `json:"result"`
	Agreement  string         `json:"agreement,omitempty"`
	// Fields are the compared JSON fields (path -> match, mismatch,
	// missing, not_json) and Similarity the outputs' cosine similarity,
	// when the rule compares them and both sides succeeded.
	Fields     map[string]string `json:"fields,omitempty"`
	Similarity *float64          `json:"similarity,omitempty"`
}

// ShadowSummary is what a comparison looks at for one side.
type ShadowSummary struct {
	Target      string `json:"target,omitempty"`
	OK          bool   `json:"ok"`
	Class       string `json:"class"`
	Status      int    `json:"status,omitempty"`
	MS          int64  `json:"ms"`
	OutputChars int    `json:"output_chars"`
	// JSONValid is set when the request asked for JSON output.
	JSONValid *bool `json:"json_valid,omitempty"`
}

// Metrics is the metric set.
type Metrics struct {
	Registry      *prometheus.Registry
	Requests      *prometheus.CounterVec
	RequestDur    *prometheus.HistogramVec
	Attempts      *prometheus.CounterVec
	AttemptDur    *prometheus.HistogramVec
	TTFT          *prometheus.HistogramVec
	Skips         *prometheus.CounterVec
	Fallbacks     *prometheus.CounterVec
	Admission     *prometheus.CounterVec
	Inflight      *prometheus.GaugeVec
	Tokens        *prometheus.CounterVec
	ReleaseInfo   *prometheus.GaugeVec
	ConfigRejects prometheus.Counter
	StateErrors   *prometheus.CounterVec
	Secrets       *prometheus.GaugeVec
	Switches      prometheus.Gauge
	SwitchesStale prometheus.Gauge
	// Shadow traffic (design §7).
	ShadowJobs      *prometheus.CounterVec
	ShadowDur       *prometheus.HistogramVec
	ShadowAgreement *prometheus.CounterVec
	ShadowLenRatio  *prometheus.HistogramVec
	ShadowJSON      *prometheus.CounterVec
	ShadowQueue     prometheus.Gauge
	ShadowFields    *prometheus.CounterVec
	ShadowSimilar   *prometheus.HistogramVec
	// OutputSchema counts output schema checks by result.
	OutputSchema *prometheus.CounterVec
	// Integrity counts integrity rule matches; UsageEvents usage event
	// deliveries by sink and result (ok, failed, dropped).
	Integrity   *prometheus.CounterVec
	UsageEvents *prometheus.CounterVec
	// ContextCache counts context cache decisions per target.
	ContextCache *prometheus.CounterVec
	// Preprocess counts preprocessing runs by backend and result.
	Preprocess    *prometheus.CounterVec
	PreprocessDur *prometheus.HistogramVec
	// Stages counts, per stage a request entered, how it left: served,
	// next (moved to a later stage) or ended (failed there).
	Stages *prometheus.CounterVec
	// PluginCalls counts WebAssembly plugin hook calls.
	PluginCalls *prometheus.CounterVec
	PluginDur   *prometheus.HistogramVec
	// Hedges counts hedged-stage decisions: primary_won, hedge_won,
	// both_failed, limited (ratio cap reached) or not_needed.
	Hedges *prometheus.CounterVec
	// KeysDisabled counts keys this instance disabled after repeated
	// authentication failures; KeysSpared counts last usable keys it kept.
	KeysDisabled *prometheus.CounterVec
	KeysSpared   *prometheus.CounterVec
}

// NewMetrics registers all metrics on a fresh registry.
func NewMetrics() *Metrics {
	r := prometheus.NewRegistry()
	r.MustRegister(prometheus.NewGoCollector(), prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}))
	durBuckets := []float64{.05, .1, .25, .5, 1, 2, 4, 8, 15, 30, 60, 120, 300}
	m := &Metrics{
		Registry:      r,
		Requests:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_requests_total"}, []string{"scene", "variant", "result", "fallback_layer"}),
		RequestDur:    prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "zevroute_request_duration_seconds", Buckets: durBuckets}, []string{"scene", "result"}),
		Attempts:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_attempts_total"}, []string{"scene", "stage", "target", "outcome"}),
		AttemptDur:    prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "zevroute_attempt_duration_seconds", Buckets: durBuckets}, []string{"target", "outcome"}),
		TTFT:          prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "zevroute_ttft_seconds", Buckets: durBuckets}, []string{"scene", "target"}),
		Skips:         prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_skips_total"}, []string{"scene", "target", "reason"}),
		Fallbacks:     prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_fallback_total"}, []string{"scene", "from_stage", "to_stage"}),
		Admission:     prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_admission_rejected_total"}, []string{"scene", "reason"}),
		Inflight:      prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "zevroute_inflight"}, []string{"scene"}),
		Tokens:        prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_tokens_total"}, []string{"scene", "target", "direction"}),
		ReleaseInfo:   prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "zevroute_config_release_info"}, []string{"release", "source"}),
		ConfigRejects: prometheus.NewCounter(prometheus.CounterOpts{Name: "zevroute_config_rejected_total"}),
		StateErrors:   prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_state_store_errors_total"}, []string{"op"}),
		Secrets:       prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "zevroute_secrets"}, []string{"state"}),
		Switches:      prometheus.NewGauge(prometheus.GaugeOpts{Name: "zevroute_switches", Help: "operational switches held by this instance"}),
		SwitchesStale: prometheus.NewGauge(prometheus.GaugeOpts{Name: "zevroute_switches_stale", Help: "1 when the switch store has not been reached within --switch-stale-after"}),
		ShadowJobs: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_shadow_total",
			Help: "shadow samples by result: an outcome class, or dropped, size_skip, expired, stale_generation, enqueue_failed, similarity_failed, or a skip reason"}, []string{"scene", "rule", "target", "result"}),
		ShadowDur: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "zevroute_shadow_duration_seconds", Buckets: durBuckets}, []string{"scene", "rule", "target"}),
		ShadowAgreement: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_shadow_agreement_total",
			Help: "primary vs shadow success: both_ok, primary_only, shadow_only, both_failed"}, []string{"scene", "rule", "target", "kind"}),
		ShadowLenRatio: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "zevroute_shadow_output_ratio",
			Help: "shadow output length / primary output length when both succeeded", Buckets: []float64{0.25, 0.5, 0.75, 0.9, 1.1, 1.25, 1.5, 2, 4}}, []string{"scene", "rule", "target"}),
		ShadowJSON:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_shadow_json_valid_total"}, []string{"scene", "rule", "target", "side", "valid"}),
		ShadowQueue: prometheus.NewGauge(prometheus.GaugeOpts{Name: "zevroute_shadow_queue", Help: "inline shadow jobs waiting"}),
		ShadowFields: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_shadow_field_total",
			Help: "compared output fields when both sides succeeded: match, mismatch, missing, not_json"}, []string{"scene", "rule", "target", "field", "result"}),
		ShadowSimilar: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "zevroute_shadow_similarity",
			Help: "cosine similarity of primary and shadow output embeddings", Buckets: []float64{0.5, 0.6, 0.7, 0.8, 0.85, 0.9, 0.95, 0.98, 0.99, 1}}, []string{"scene", "rule", "target"}),
		OutputSchema: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_output_schema_total",
			Help: "output schema checks: ok, mismatch, not_json, unsupported, skipped"}, []string{"scene", "target", "result"}),
		ContextCache: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_context_cache_total",
			Help: "hit, miss, pending, negative, marker, too_small, created, create_failed, invalidated, registry_error"}, []string{"target", "result"}),
		Preprocess: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_preprocess_total",
			Help: "preprocessing runs: ok, failed, or the overflow condition that ended them"}, []string{"pipeline", "backend", "result"}),
		PreprocessDur: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "zevroute_preprocess_duration_seconds", Buckets: durBuckets}, []string{"pipeline", "backend"}),
		Stages: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_stage_total",
			Help: "requests leaving a stage: served, next or ended"}, []string{"scene", "stage", "result"}),
		PluginCalls: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_plugin_calls_total",
			Help: "WebAssembly plugin hook calls by result (ok, error)"}, []string{"plugin", "hook", "result"}),
		PluginDur: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "zevroute_plugin_duration_seconds",
			Buckets: []float64{.0001, .0005, .001, .005, .01, .05, .1, .5, 1}}, []string{"plugin", "hook"}),
		Hedges: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_hedge_total",
			Help: "hedged stages: not_needed, limited, primary_won, hedge_won, both_failed"}, []string{"scene", "stage", "result"}),
		KeysDisabled: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_key_auto_disabled_total",
			Help: "keys disabled (disable_key switch) after repeated upstream_auth results"}, []string{"provider", "key"}),
		KeysSpared: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_key_auto_disable_spared_total",
			Help: "times a failing key was kept because it was the provider's last usable key"}, []string{"provider", "key"}),
		Integrity: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_integrity_total",
			Help: "integrity rule matches; delivered is true for streams, which are recorded but not retried"}, []string{"scene", "target", "rule", "delivered"}),
		UsageEvents: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "zevroute_usage_events_total",
			Help: "usage events by sink and result (ok, failed, dropped)"}, []string{"sink", "result"}),
	}
	r.MustRegister(m.Requests, m.RequestDur, m.Attempts, m.AttemptDur, m.TTFT, m.Skips, m.Fallbacks,
		m.Admission, m.Inflight, m.Tokens, m.ReleaseInfo, m.ConfigRejects, m.StateErrors, m.Secrets, m.Switches, m.SwitchesStale,
		m.ShadowJobs, m.ShadowDur, m.ShadowAgreement, m.ShadowLenRatio, m.ShadowJSON, m.ShadowQueue, m.ShadowFields, m.ShadowSimilar, m.OutputSchema, m.ContextCache, m.Preprocess, m.PreprocessDur, m.PluginCalls, m.PluginDur, m.Stages, m.Hedges,
		m.KeysDisabled, m.KeysSpared, m.Integrity, m.UsageEvents)
	return m
}

// Ring keeps recent traces, preferring to retain failures and fallbacks.
type Ring struct {
	mu       sync.Mutex
	normal   []Trace
	notable  []Trace
	capacity int
}

// NewRing creates a ring; half of the capacity is reserved for notable traces.
func NewRing(capacity int) *Ring { return &Ring{capacity: capacity} }

// Add records a trace.
func (r *Ring) Add(t Trace) {
	r.mu.Lock()
	defer r.mu.Unlock()
	half := r.capacity / 2
	if t.Result != "ok" || t.FallbackLayer != "none" {
		r.notable = appendBounded(r.notable, t, half)
		return
	}
	r.normal = appendBounded(r.normal, t, r.capacity-half)
}

func appendBounded(list []Trace, t Trace, max int) []Trace {
	if max <= 0 {
		return list
	}
	if len(list) >= max {
		copy(list, list[1:])
		list = list[:len(list)-1]
	}
	return append(list, t)
}

// Filter selects traces.
type Filter struct {
	RequestID    string
	Scene        string
	Result       string
	OnlyFallback bool
	// OnlyFailed keeps requests whose result is not ok.
	OnlyFailed bool
	// OnlyDegraded keeps requests that failed or fell back.
	OnlyDegraded bool
	Limit        int
}

// Query returns newest-first traces matching f.
func (r *Ring) Query(f Filter) []Trace {
	r.mu.Lock()
	all := make([]Trace, 0, len(r.normal)+len(r.notable))
	all = append(all, r.normal...)
	all = append(all, r.notable...)
	r.mu.Unlock()
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 100
	}
	var out []Trace
	// Merge-free: sort by time descending with a simple selection pass.
	used := make([]bool, len(all))
	for len(out) < f.Limit {
		best := -1
		for i, t := range all {
			if used[i] || !match(t, f) {
				continue
			}
			if best < 0 || t.Time.After(all[best].Time) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		used[best] = true
		out = append(out, all[best])
	}
	return out
}

func match(t Trace, f Filter) bool {
	if f.RequestID != "" && t.RequestID != f.RequestID {
		return false
	}
	if f.Scene != "" && t.Scene != f.Scene {
		return false
	}
	if f.Result != "" && t.Result != f.Result {
		return false
	}
	if f.OnlyFallback && t.FallbackLayer == "none" {
		return false
	}
	if f.OnlyFailed && t.Result == "ok" {
		return false
	}
	if f.OnlyDegraded && t.Result == "ok" && t.FallbackLayer == "none" {
		return false
	}
	return true
}
