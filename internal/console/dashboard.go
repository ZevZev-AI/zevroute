package console

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/breaker"
	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/ops"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/release"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

// The Dashboard (design §10.2) reads three sources: the active release and
// switches in etcd, gateways' admin APIs (live breaker state and traces,
// found through the instance registry) and, when configured, Prometheus for
// time series. Without Prometheus every page still renders from the first
// two.

// pq runs Prometheus queries for one view, keeping the first error.
type pq struct {
	p   *Prometheus
	ctx context.Context
	at  time.Time
	err error
}

func (s *Server) prom(ctx context.Context) *pq {
	if s.Prom == nil {
		return nil
	}
	return &pq{p: s.Prom, ctx: ctx, at: s.now()}
}

func (q *pq) instant(query string, a ...any) []Sample {
	if q == nil || q.err != nil {
		return nil
	}
	out, err := q.p.Query(q.ctx, fmt.Sprintf(query, a...), q.at)
	if err != nil {
		q.err = err
	}
	return out
}

func (q *pq) series(w Window, query string, a ...any) []Series {
	if q == nil || q.err != nil {
		return nil
	}
	out, err := q.p.Range(q.ctx, fmt.Sprintf(query, a...), q.at.Add(-w.Range), q.at, w.Step)
	if err != nil {
		q.err = err
	}
	return out
}

// value returns the single value of an instant query (0 when empty).
func (q *pq) value(query string, a ...any) float64 {
	for _, s := range q.instant(query, a...) {
		return s.Value
	}
	return 0
}

// promStatus tells the UI whether time series are available.
type promStatus struct {
	Enabled bool   `json:"enabled"`
	Error   string `json:"error,omitempty"`
}

func (q *pq) status() promStatus {
	if q == nil {
		return promStatus{}
	}
	st := promStatus{Enabled: true}
	if q.err != nil {
		st.Error = q.err.Error()
	}
	return st
}

func ratio(a, b float64) float64 {
	if b <= 0 {
		return 0
	}
	return a / b
}

// requestStats summarises requests over a window.
type requestStats struct {
	Requests     float64            `json:"requests"`
	QPS          float64            `json:"qps"`
	SuccessRate  float64            `json:"success_rate"`
	FallbackRate float64            `json:"fallback_rate"`
	Layers       map[string]float64 `json:"layers,omitempty"` // share of requests per fallback layer
	Exhausted    float64            `json:"exhausted"`        // static answers after every stage failed
	Failed       float64            `json:"failed"`
	P50MS        float64            `json:"p50_ms"`
	P95MS        float64            `json:"p95_ms"`
}

// statsBy groups zevroute_requests_total increases by label key ("" for
// all requests).
func statsBy(samples []Sample, key string, w Window) map[string]*requestStats {
	out := map[string]*requestStats{}
	for _, s := range samples {
		k := ""
		if key != "" {
			k = s.Labels[key]
		}
		st := out[k]
		if st == nil {
			st = &requestStats{Layers: map[string]float64{}}
			out[k] = st
		}
		st.Requests += s.Value
		switch s.Labels["result"] {
		case "ok":
			st.SuccessRate += s.Value
		case "exhausted_static":
			st.Exhausted += s.Value
			st.Failed += s.Value
		default:
			st.Failed += s.Value
		}
		if l := s.Labels["fallback_layer"]; l != "" && l != "none" {
			st.FallbackRate += s.Value
			st.Layers[l] += s.Value
		}
	}
	for _, st := range out {
		ok, fb := st.SuccessRate, st.FallbackRate
		st.SuccessRate = ratio(ok, st.Requests)
		st.FallbackRate = ratio(fb, st.Requests)
		for l, v := range st.Layers {
			st.Layers[l] = ratio(v, st.Requests)
		}
		st.QPS = st.Requests / w.Range.Seconds()
	}
	return out
}

// cost is an estimate from token counters and target pricing.
type cost struct {
	Currency string  `json:"currency"`
	Amount   float64 `json:"amount"`
}

func costs(tokens []Sample, snap *config.Snapshot, key string) map[string][]cost {
	sums := map[string]map[string]float64{}
	if snap == nil {
		return nil
	}
	for _, s := range tokens {
		t := snap.Targets[s.Labels["target"]]
		if t == nil || t.Spec.Pricing == nil {
			continue
		}
		price := t.Spec.Pricing.InputPerMTok
		if s.Labels["direction"] == "output" {
			price = t.Spec.Pricing.OutputPerMTok
		}
		k := ""
		if key != "" {
			k = s.Labels[key]
		}
		if sums[k] == nil {
			sums[k] = map[string]float64{}
		}
		sums[k][t.Spec.Pricing.Currency] += s.Value * price / 1e6
	}
	out := map[string][]cost{}
	for k, by := range sums {
		for cur, amt := range by {
			out[k] = append(out[k], cost{cur, amt})
		}
		sort.Slice(out[k], func(i, j int) bool { return out[k][i].Currency < out[k][j].Currency })
	}
	return out
}

// ---------------------------------------------------------------- overview

type overviewView struct {
	Range    string              `json:"range"`
	Prom     promStatus          `json:"prometheus"`
	Stats    *requestStats       `json:"stats,omitempty"`
	Cost     []cost              `json:"cost,omitempty"`
	Series   map[string][]Series `json:"series,omitempty"`
	Scenes   []namedStats        `json:"top_scenes,omitempty"`
	Targets  []targetStats       `json:"top_targets,omitempty"`
	Release  release.Status      `json:"release"`
	Switches []ops.Switch        `json:"switches"`
	Live     *liveView           `json:"live,omitempty"`
	Errors   []fleetError        `json:"fleet_errors,omitempty"`
}

type namedStats struct {
	Name string `json:"name"`
	requestStats
}

type targetStats struct {
	Target      string             `json:"target"`
	Attempts    float64            `json:"attempts"`
	FailureRate float64            `json:"failure_rate"`
	Outcomes    map[string]float64 `json:"outcomes"`
}

// liveView is what instances report right now (shown with or without
// Prometheus).
type liveView struct {
	Inflight    int      `json:"inflight"`
	Draining    int      `json:"draining"`
	OpenTargets []string `json:"open_targets"`
	CoolingKeys int      `json:"cooling_keys"`
}

func (s *Server) dashOverview(r *http.Request) (any, error) {
	ctx := r.Context()
	w, rng := parseWindow(r.URL.Query().Get("range"))
	st, err := s.manager().Status(ctx)
	if err != nil {
		return nil, err
	}
	sw, err := ops.List(ctx, s.Store, s.Prefix, s.now())
	if err != nil {
		return nil, err
	}
	out := overviewView{Range: rng, Release: st, Switches: sw}
	if out.Switches == nil {
		out.Switches = []ops.Switch{}
	}
	insts, _ := s.gateways(ctx)
	states, errs := fanout[instanceState](ctx, s, insts, "/admin/state")
	out.Errors = errs
	live := &liveView{OpenTargets: []string{}}
	open := map[string]bool{}
	for _, is := range states {
		live.Inflight += is.Inflight
		if is.Draining {
			live.Draining++
		}
		live.CoolingKeys += len(is.Keys)
		for t, b := range is.Breakers {
			if b.State == breaker.Open {
				open[t] = true
			}
		}
	}
	for t := range open {
		live.OpenTargets = append(live.OpenTargets, t)
	}
	sort.Strings(live.OpenTargets)
	out.Live = live

	q := s.prom(ctx)
	if q != nil {
		snap, _ := s.activeSnapshot(ctx)
		total := fmt.Sprintf(`sum(rate(zevroute_requests_total[%s]))`, w.Rate)
		out.Series = map[string][]Series{
			"qps":           q.series(w, "%s", total),
			"success_rate":  q.series(w, `sum(rate(zevroute_requests_total{result="ok"}[%s])) / %s`, w.Rate, total),
			"fallback_rate": q.series(w, `sum(rate(zevroute_requests_total{fallback_layer!="none"}[%s])) / %s`, w.Rate, total),
			"layers":        q.series(w, `sum by (fallback_layer) (rate(zevroute_requests_total{fallback_layer!="none"}[%s])) / scalar(%s)`, w.Rate, total),
			"p95_ms":        q.series(w, `histogram_quantile(0.95, sum by (le) (rate(zevroute_request_duration_seconds_bucket[%s]))) * 1000`, w.Rate),
		}
		reqs := q.instant(`sum by (scene, result, fallback_layer) (increase(zevroute_requests_total[%s]))`, rng)
		all := statsBy(reqs, "", w)[""]
		if all == nil {
			all = &requestStats{}
		}
		all.P50MS = q.value(`histogram_quantile(0.5, sum by (le) (increase(zevroute_request_duration_seconds_bucket[%s]))) * 1000`, rng)
		all.P95MS = q.value(`histogram_quantile(0.95, sum by (le) (increase(zevroute_request_duration_seconds_bucket[%s]))) * 1000`, rng)
		out.Stats = all
		p95 := map[string]float64{}
		for _, x := range q.instant(`histogram_quantile(0.95, sum by (scene, le) (increase(zevroute_request_duration_seconds_bucket[%s]))) * 1000`, rng) {
			p95[x.Labels["scene"]] = nan0(x.Value)
		}
		for name, st := range statsBy(reqs, "scene", w) {
			st.P95MS = p95[name]
			out.Scenes = append(out.Scenes, namedStats{name, *st})
		}
		// Most failing first, then busiest.
		sort.Slice(out.Scenes, func(i, j int) bool {
			a, b := out.Scenes[i], out.Scenes[j]
			if a.Failed != b.Failed {
				return a.Failed > b.Failed
			}
			return a.Requests > b.Requests
		})
		out.Scenes = head(out.Scenes, 8)
		out.Targets = head(targetOutcomes(q.instant(`sum by (target, outcome) (increase(zevroute_attempts_total[%s]))`, rng)), 8)
		out.Cost = costs(q.instant(`sum by (target, direction) (increase(zevroute_tokens_total[%s]))`, rng), snap, "")[""]
	}
	out.Prom = q.status()
	return out, nil
}

func head[T any](s []T, n int) []T {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// targetOutcomes groups attempts by target, most failing first.
func targetOutcomes(samples []Sample) []targetStats {
	by := map[string]*targetStats{}
	for _, s := range samples {
		t := by[s.Labels["target"]]
		if t == nil {
			t = &targetStats{Target: s.Labels["target"], Outcomes: map[string]float64{}}
			by[t.Target] = t
		}
		t.Attempts += s.Value
		t.Outcomes[s.Labels["outcome"]] += s.Value
	}
	var out []targetStats
	for _, t := range by {
		t.FailureRate = ratio(t.Attempts-t.Outcomes["ok"], t.Attempts)
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		fa, fb := a.Attempts-a.Outcomes["ok"], b.Attempts-b.Outcomes["ok"]
		if fa != fb {
			return fa > fb
		}
		return a.Target < b.Target
	})
	return out
}

// ---------------------------------------------------------------- scenes

type sceneRow struct {
	Name      string        `json:"name"`
	BudgetMS  int64         `json:"budget_ms"`
	Priority  string        `json:"priority"`
	Stages    int           `json:"stages"`
	Targets   []string      `json:"targets"`
	Rules     int           `json:"rules"`
	Variants  int           `json:"variants"`
	Shadow    int           `json:"shadow"`
	Stats     *requestStats `json:"stats,omitempty"`
	BudgetUse float64       `json:"budget_use,omitempty"` // P95 latency / budget
}

func chainTargets(chain []*config.CStage) []string {
	seen := map[string]bool{}
	var out []string
	for _, st := range chain {
		for _, c := range st.Candidates {
			if !seen[c.Target.Name] {
				seen[c.Target.Name] = true
				out = append(out, c.Target.Name)
			}
		}
	}
	return out
}

func (s *Server) dashScenes(r *http.Request) (any, error) {
	ctx := r.Context()
	w, rng := parseWindow(r.URL.Query().Get("range"))
	snap, err := s.activeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	q := s.prom(ctx)
	var stats map[string]*requestStats
	p95 := map[string]float64{}
	if q != nil {
		stats = statsBy(q.instant(`sum by (scene, result, fallback_layer) (increase(zevroute_requests_total[%s]))`, rng), "scene", w)
		for _, x := range q.instant(`histogram_quantile(0.95, sum by (scene, le) (increase(zevroute_request_duration_seconds_bucket[%s]))) * 1000`, rng) {
			if !math.IsNaN(x.Value) {
				p95[x.Labels["scene"]] = x.Value
			}
		}
	}
	rows := []sceneRow{}
	if snap != nil {
		for name, sc := range snap.Scenes {
			row := sceneRow{Name: name, BudgetMS: sc.Budget.Milliseconds(), Priority: sc.Priority, Stages: len(sc.Chain),
				Targets: chainTargets(sc.Chain), Rules: len(sc.Rules), Variants: len(sc.Variants), Shadow: len(sc.Shadow)}
			if st := stats[name]; st != nil {
				st.P95MS = p95[name]
				row.Stats = st
				row.BudgetUse = ratio(st.P95MS, float64(row.BudgetMS))
			}
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	return map[string]any{"range": rng, "prometheus": q.status(), "scenes": rows}, nil
}

type healthView struct {
	State     breaker.State             `json:"state"` // worst across instances
	Factor    float64                   `json:"factor"`
	Instances map[string]breaker.Status `json:"instances"`
}

type candidateView struct {
	Target         string      `json:"target"`
	Provider       string      `json:"provider"`
	ProviderStatus string      `json:"provider_status"`
	Model          string      `json:"model"`
	Weight         int         `json:"weight"`
	Priority       int         `json:"priority,omitempty"`
	Adaptive       bool        `json:"adaptive,omitempty"`
	Spillover      string      `json:"spillover,omitempty"`
	Selected       bool        `json:"selected,omitempty"`
	Health         *healthView `json:"health,omitempty"`
}

type stageView struct {
	Name             string          `json:"name"`
	Pick             string          `json:"pick"`
	GuaranteeMS      int64           `json:"guarantee_ms"`
	AttemptTimeoutMS int64           `json:"attempt_timeout_ms"`
	TTFTTimeoutMS    int64           `json:"ttft_timeout_ms,omitempty"`
	MinStartMS       int64           `json:"min_start_ms"`
	MaxAttempts      int             `json:"max_attempts"`
	MaxPerTarget     int             `json:"max_attempts_per_target"`
	EnterOn          []string        `json:"enter_on"`
	RetryOn          []string        `json:"retry_on"`
	Candidates       []candidateView `json:"candidates"`
}

func classes(m map[outcome.Class]bool) []string {
	out := []string{}
	for c, ok := range m {
		if ok {
			out = append(out, string(c))
		}
	}
	sort.Strings(out)
	return out
}

var stateRank = map[breaker.State]int{breaker.Closed: 0, breaker.Ramping: 1, breaker.HalfOpen: 2, breaker.Open: 3}

// health merges instances' breaker states per target.
func health(states map[string]instanceState) map[string]*healthView {
	out := map[string]*healthView{}
	for id, is := range states {
		for t, b := range is.Breakers {
			h := out[t]
			if h == nil {
				h = &healthView{State: b.State, Factor: b.Factor, Instances: map[string]breaker.Status{}}
				out[t] = h
			}
			if stateRank[b.State] > stateRank[h.State] {
				h.State = b.State
			}
			h.Factor = math.Min(h.Factor, b.Factor)
			h.Instances[id] = b
		}
	}
	return out
}

// targetHealth is the health of t's breaker in scene; scene "" (the
// targets page) takes the worst of a per-scene breaker's scenes.
func targetHealth(hv map[string]*healthView, t *config.CTarget, scene string) *healthView {
	if t.Provider.Breaker.Scope != config.ScopeTargetScene || scene != "" {
		return hv[t.BreakerKey(scene)]
	}
	var worst *healthView
	for k, v := range hv {
		if strings.HasPrefix(k, t.Name+"|") && (worst == nil || stateRank[v.State] > stateRank[worst.State] ||
			stateRank[v.State] == stateRank[worst.State] && v.Factor < worst.Factor) {
			worst = v
		}
	}
	return worst
}

func stagesView(scene string, chain []*config.CStage, hv map[string]*healthView) []stageView {
	var out []stageView
	for _, st := range chain {
		v := stageView{Name: st.Spec.Name, Pick: st.Pick, GuaranteeMS: st.Guarantee.Milliseconds(), AttemptTimeoutMS: st.AttemptTimeout.Milliseconds(),
			TTFTTimeoutMS: st.TTFTTimeout.Milliseconds(), MinStartMS: st.MinStart.Milliseconds(), MaxAttempts: st.MaxAttempts,
			MaxPerTarget: st.MaxAttemptsPerTarget, EnterOn: classes(st.EnterOn), RetryOn: classes(st.RetryOn)}
		for _, c := range st.Candidates {
			cv := candidateView{Target: c.Target.Name, Provider: c.Target.Provider.Name, ProviderStatus: c.Target.Provider.Status,
				Model: c.Target.Model, Weight: c.Weight, Priority: c.Priority, Adaptive: c.Adaptive, Selected: c.Selected, Health: targetHealth(hv, c.Target, scene)}
			if c.Spillover != nil {
				cv.Spillover = c.Spillover.Name
			}
			v.Candidates = append(v.Candidates, cv)
		}
		out = append(out, v)
	}
	return out
}

type funnelStage struct {
	Stage  string  `json:"stage"`
	Served float64 `json:"served"`
	Next   float64 `json:"next"`
	Ended  float64 `json:"ended"`
}

type bucket struct {
	LeMS  float64 `json:"le_ms"` // +Inf as -1
	Count float64 `json:"count"`
}

type sceneDetail struct {
	Name        string              `json:"name"`
	Range       string              `json:"range"`
	Prom        promStatus          `json:"prometheus"`
	BudgetMS    int64               `json:"budget_ms"`
	Priority    string              `json:"priority"`
	Replay      string              `json:"replay"`
	OnExhausted *config.Exhausted   `json:"on_exhausted,omitempty"`
	Rules       []string            `json:"rules"`
	Variants    map[string]float64  `json:"variants"`
	Schedules   []string            `json:"schedules"`
	Shadow      []shadowRuleView    `json:"shadow"`
	Stages      []stageView         `json:"stages"`
	Stats       *requestStats       `json:"stats,omitempty"`
	Funnel      []funnelStage       `json:"funnel,omitempty"`
	Attempts    []Sample            `json:"attempts,omitempty"` // by stage, target, outcome
	Skips       []Sample            `json:"skips,omitempty"`    // by target, reason
	Budget      []bucket            `json:"latency_buckets,omitempty"`
	Series      map[string][]Series `json:"series,omitempty"`
	Failures    []fleetTrace        `json:"failures"`
	Errors      []fleetError        `json:"fleet_errors,omitempty"`
}

type shadowRuleView struct {
	Scene    string  `json:"scene"`
	Rule     string  `json:"rule"`
	Target   string  `json:"target"`
	Percent  float64 `json:"percent"`
	Delivery string  `json:"delivery"`
	Mode     string  `json:"mode"`
}

func shadowRules(scene string, sc *config.CScene) []shadowRuleView {
	out := []shadowRuleView{}
	for _, r := range sc.Shadow {
		out = append(out, shadowRuleView{scene, r.Name, r.Target.Name, float64(r.BasisPoints) / 100, r.Delivery, r.Mode})
	}
	return out
}

func (s *Server) dashScene(r *http.Request) (any, error) {
	ctx := r.Context()
	name := r.PathValue("name")
	w, rng := parseWindow(r.URL.Query().Get("range"))
	snap, err := s.activeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	var sc *config.CScene
	if snap != nil {
		sc = snap.Scenes[name]
	}
	if sc == nil {
		return nil, &httpError{http.StatusNotFound, fmt.Sprintf("scene %q is not in the active release", name)}
	}
	insts, _ := s.gateways(ctx)
	states, errs := fanout[instanceState](ctx, s, insts, "/admin/state")
	out := sceneDetail{Name: name, Range: rng, BudgetMS: sc.Budget.Milliseconds(), Priority: sc.Priority, Replay: string(sc.Replay),
		OnExhausted: sc.OnExhausted, Rules: []string{}, Variants: map[string]float64{}, Schedules: []string{},
		Shadow: shadowRules(name, sc), Stages: stagesView(name, sc.Chain, health(states)), Errors: errs}
	for _, ru := range sc.Rules {
		out.Rules = append(out.Rules, ru.Spec.Name)
	}
	for _, v := range sc.Variants {
		out.Variants[v.Name] = float64(v.BasisPoints) / 100
	}
	for _, sch := range sc.Schedules {
		out.Schedules = append(out.Schedules, sch.Name)
	}
	failures, ferrs, err := s.fleetTraces(ctx, url.Values{"scene": {name}, "degraded": {"1"}}, 20)
	if err != nil {
		return nil, err
	}
	out.Failures, out.Errors = failures, append(out.Errors, ferrs...)
	if out.Failures == nil {
		out.Failures = []fleetTrace{}
	}

	if q := s.prom(ctx); q != nil {
		m := esc(name)
		out.Stats = statsBy(q.instant(`sum by (result, fallback_layer) (increase(zevroute_requests_total{scene=%s}[%s]))`, m, rng), "", w)[""]
		if out.Stats != nil {
			out.Stats.P95MS = q.value(`histogram_quantile(0.95, sum by (le) (increase(zevroute_request_duration_seconds_bucket{scene=%s}[%s]))) * 1000`, m, rng)
			out.Stats.P50MS = q.value(`histogram_quantile(0.5, sum by (le) (increase(zevroute_request_duration_seconds_bucket{scene=%s}[%s]))) * 1000`, m, rng)
		}
		byStage := map[string]*funnelStage{}
		for _, x := range q.instant(`sum by (stage, result) (increase(zevroute_stage_total{scene=%s}[%s]))`, m, rng) {
			f := byStage[x.Labels["stage"]]
			if f == nil {
				f = &funnelStage{Stage: x.Labels["stage"]}
				byStage[f.Stage] = f
			}
			switch x.Labels["result"] {
			case "served":
				f.Served += x.Value
			case "next":
				f.Next += x.Value
			default:
				f.Ended += x.Value
			}
		}
		for _, st := range sc.Chain { // chain order, then stages only rules or variants use
			if f := byStage[st.Spec.Name]; f != nil {
				out.Funnel = append(out.Funnel, *f)
				delete(byStage, st.Spec.Name)
			}
		}
		var rest []string
		for k := range byStage {
			rest = append(rest, k)
		}
		sort.Strings(rest)
		for _, k := range rest {
			out.Funnel = append(out.Funnel, *byStage[k])
		}
		out.Attempts = q.instant(`sum by (stage, target, outcome) (increase(zevroute_attempts_total{scene=%s}[%s]))`, m, rng)
		out.Skips = q.instant(`sum by (target, reason) (increase(zevroute_skips_total{scene=%s}[%s]))`, m, rng)
		for _, x := range q.instant(`sum by (le) (increase(zevroute_request_duration_seconds_bucket{scene=%s}[%s]))`, m, rng) {
			le, err := strconv.ParseFloat(x.Labels["le"], 64)
			if err != nil {
				continue
			}
			b := bucket{LeMS: le * 1000, Count: x.Value}
			if math.IsInf(le, 1) {
				b.LeMS = -1
			}
			out.Budget = append(out.Budget, b)
		}
		sort.Slice(out.Budget, func(i, j int) bool {
			a, b := out.Budget[i].LeMS, out.Budget[j].LeMS
			if a < 0 || b < 0 {
				return b < 0 && a >= 0
			}
			return a < b
		})
		total := fmt.Sprintf(`sum(rate(zevroute_requests_total{scene=%s}[%s]))`, m, w.Rate)
		out.Series = map[string][]Series{
			"qps":           q.series(w, "%s", total),
			"success_rate":  q.series(w, `sum(rate(zevroute_requests_total{scene=%s,result="ok"}[%s])) / %s`, m, w.Rate, total),
			"fallback_rate": q.series(w, `sum(rate(zevroute_requests_total{scene=%s,fallback_layer!="none"}[%s])) / %s`, m, w.Rate, total),
			"stages":        q.series(w, `sum by (stage, result) (rate(zevroute_stage_total{scene=%s}[%s]))`, m, w.Rate),
		}
		out.Prom = q.status()
	}
	return out, nil
}

// ---------------------------------------------------------------- targets

type targetRow struct {
	Name        string             `json:"name"`
	Provider    string             `json:"provider"`
	Status      string             `json:"status"`
	Model       string             `json:"model"`
	FaultDomain string             `json:"fault_domain"`
	Pricing     *config.Pricing    `json:"pricing,omitempty"`
	Health      *healthView        `json:"health,omitempty"`
	Attempts    float64            `json:"attempts"`
	Outcomes    map[string]float64 `json:"outcomes,omitempty"`
	Skips       map[string]float64 `json:"skips,omitempty"`
	P50MS       float64            `json:"p50_ms"`
	P95MS       float64            `json:"p95_ms"`
	TTFTP50MS   float64            `json:"ttft_p50_ms"`
	TTFTP95MS   float64            `json:"ttft_p95_ms"`
	Cost        []cost             `json:"cost,omitempty"`
}

type keyCooling struct {
	Instance string `json:"instance"`
	credential.Cooling
}

func (s *Server) dashTargets(r *http.Request) (any, error) {
	ctx := r.Context()
	w, rng := parseWindow(r.URL.Query().Get("range"))
	snap, err := s.activeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	insts, _ := s.gateways(ctx)
	states, errs := fanout[instanceState](ctx, s, insts, "/admin/state")
	hv := health(states)
	rows := map[string]*targetRow{}
	if snap != nil {
		for name, t := range snap.Targets {
			rows[name] = &targetRow{Name: name, Provider: t.Provider.Name, Status: t.Provider.Status, Model: t.Model,
				FaultDomain: t.Provider.FaultDomain, Pricing: t.Spec.Pricing, Health: targetHealth(hv, t, "")}
		}
	}
	row := func(name string) *targetRow {
		if rows[name] == nil { // in metrics but not in the active release
			rows[name] = &targetRow{Name: name, Status: "removed", Health: hv[name]}
		}
		return rows[name]
	}
	cooling := []keyCooling{}
	ids := make([]string, 0, len(states))
	for id, is := range states {
		ids = append(ids, id)
		for _, k := range is.Keys {
			cooling = append(cooling, keyCooling{id, k})
		}
	}
	sort.Strings(ids)
	q := s.prom(ctx)
	var series map[string][]Series
	if q != nil {
		for _, t := range targetOutcomes(q.instant(`sum by (target, outcome) (increase(zevroute_attempts_total[%s]))`, rng)) {
			tr := row(t.Target)
			tr.Attempts, tr.Outcomes = t.Attempts, t.Outcomes
		}
		for _, x := range q.instant(`sum by (target, reason) (increase(zevroute_skips_total[%s]))`, rng) {
			tr := row(x.Labels["target"])
			if tr.Skips == nil {
				tr.Skips = map[string]float64{}
			}
			tr.Skips[x.Labels["reason"]] += x.Value
		}
		quant := func(metric string, qv float64, set func(*targetRow, float64)) {
			for _, x := range q.instant(`histogram_quantile(%g, sum by (target, le) (increase(%s_bucket[%s]))) * 1000`, qv, metric, rng) {
				if !math.IsNaN(x.Value) {
					set(row(x.Labels["target"]), x.Value)
				}
			}
		}
		quant("zevroute_attempt_duration_seconds", 0.5, func(t *targetRow, v float64) { t.P50MS = v })
		quant("zevroute_attempt_duration_seconds", 0.95, func(t *targetRow, v float64) { t.P95MS = v })
		quant("zevroute_ttft_seconds", 0.5, func(t *targetRow, v float64) { t.TTFTP50MS = v })
		quant("zevroute_ttft_seconds", 0.95, func(t *targetRow, v float64) { t.TTFTP95MS = v })
		for name, c := range costs(q.instant(`sum by (target, direction) (increase(zevroute_tokens_total[%s]))`, rng), snap, "target") {
			row(name).Cost = c
		}
		series = map[string][]Series{
			"failure_rate": q.series(w, `sum by (target) (rate(zevroute_attempts_total{outcome!="ok"}[%[1]s])) / sum by (target) (rate(zevroute_attempts_total[%[1]s]))`, w.Rate),
			"outcomes":     q.series(w, `sum by (outcome) (rate(zevroute_attempts_total[%s]))`, w.Rate),
		}
	}
	list := make([]targetRow, 0, len(rows))
	for _, t := range rows {
		list = append(list, *t)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return map[string]any{"range": rng, "prometheus": q.status(), "targets": list, "instances": ids,
		"cooling_keys": cooling, "series": series, "fleet_errors": errs}, nil
}

// ---------------------------------------------------------------- plan simulator

type planRequest struct {
	Scene      string            `json:"scene"`
	Model      string            `json:"model,omitempty"`
	Caller     string            `json:"caller,omitempty"`
	Modalities []string          `json:"modalities,omitempty"`
	Stream     bool              `json:"stream,omitempty"`
	JSON       bool              `json:"json,omitempty"`
	Tools      bool              `json:"tools,omitempty"`
	Native     map[string]string `json:"native,omitempty"`
	RequestID  string            `json:"request_id,omitempty"`
	RouteKey   string            `json:"route_key,omitempty"`
	At         string            `json:"at,omitempty"` // RFC 3339; default now
	// Health: "live" (breakers as gateways report them, worst instance) or
	// "healthy" (all closed). Open and Factor override per target.
	Health   string             `json:"health,omitempty"`
	Open     []string           `json:"open,omitempty"`
	Factor   map[string]float64 `json:"factor,omitempty"`
	Switches *bool              `json:"switches,omitempty"` // apply live switches (default true)
	Release  string             `json:"release,omitempty"`  // default: active
}

type simHealth struct {
	open   map[string]bool
	factor map[string]float64
}

// Live states are keyed by breaker (see config.CTarget.BreakerKey);
// simulated ones by target name.
func (h simHealth) Allowed(t *config.CTarget, scene string, _ time.Time) bool {
	return !h.open[t.Name] && !h.open[t.BreakerKey(scene)]
}

func (h simHealth) Factor(t *config.CTarget, scene string, _ time.Time) float64 {
	if f, ok := h.factor[t.Name]; ok {
		return f
	}
	if f, ok := h.factor[t.BreakerKey(scene)]; ok {
		return f
	}
	return 1
}

type plannedCandidate struct {
	Target   string `json:"target"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// ReserveMS is the budget this candidate leaves for later fallback.
	ReserveMS *int `json:"reserve_ms,omitempty"`
}

type plannedStage struct {
	stageView
	Order    []plannedCandidate `json:"order"`
	Skipped  []planner.Skip     `json:"skipped"`
	Spills   []planner.Spill    `json:"spills,omitempty"`
	SkipAll  bool               `json:"skip_all,omitempty"`
	SkipNote string             `json:"skip_note,omitempty"`
}

type planResult struct {
	Release     string            `json:"release"`
	Scene       string            `json:"scene"`
	At          time.Time         `json:"at"`
	Rule        string            `json:"rule,omitempty"`
	Variant     string            `json:"variant,omitempty"`
	Schedules   []string          `json:"schedules"`
	Switches    []string          `json:"switches"`
	BudgetMS    int64             `json:"budget_ms"`
	Priority    string            `json:"priority"`
	Replay      string            `json:"replay"`
	OnExhausted *config.Exhausted `json:"on_exhausted,omitempty"`
	First       string            `json:"first,omitempty"`
	Stages      []plannedStage    `json:"stages"`
	Health      map[string]string `json:"health"` // targets treated as open or scaled
	Errors      []fleetError      `json:"fleet_errors,omitempty"`
}

func (s *Server) dashPlan(r *http.Request) (any, error) {
	var in planRequest
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	ctx := r.Context()
	var snap *config.Snapshot
	if in.Release != "" {
		doc, err := s.manager().Document(ctx, in.Release)
		if err != nil {
			return nil, badRequest("%v", err)
		}
		if snap, err = config.Load(doc, in.Release, 0, "console"); err != nil {
			return nil, err
		}
	} else {
		var err error
		if snap, err = s.activeSnapshot(ctx); err != nil {
			return nil, err
		}
		if snap == nil {
			return nil, badRequest("no active release")
		}
	}
	sc := snap.Scenes[in.Scene]
	if sc == nil {
		return nil, badRequest("unknown scene %q", in.Scene)
	}
	at := s.now()
	if in.At != "" {
		t, err := time.Parse(time.RFC3339, in.At)
		if err != nil {
			return nil, badRequest("at: %v", err)
		}
		at = t
	}
	if in.RequestID == "" {
		in.RequestID = "simulated-request"
	}
	f := request.Features{Op: sc.Operation, Model: request.NormalizeModel(in.Model), Caller: in.Caller, Scene: in.Scene, RequestID: in.RequestID,
		RouteKey: in.RouteKey, Modalities: map[string]bool{}, Stream: in.Stream, JSON: in.JSON, Tools: in.Tools, Native: map[string]string{}}
	if len(in.Modalities) == 0 {
		f.Modalities["text"] = true
	}
	for _, m := range in.Modalities {
		f.Modalities[m] = true
	}
	for k, v := range in.Native {
		f.Native[k] = v
	}
	h := simHealth{open: map[string]bool{}, factor: map[string]float64{}}
	out := planResult{Release: snap.Release, Scene: in.Scene, At: at, Health: map[string]string{}}
	var hv map[string]*healthView
	if in.Health != "healthy" {
		insts, _ := s.gateways(ctx)
		states, errs := fanout[instanceState](ctx, s, insts, "/admin/state")
		out.Errors = errs
		hv = health(states)
		for t, v := range hv {
			if v.State == breaker.Open {
				h.open[t] = true
				out.Health[t] = "open (live)"
			} else if v.Factor < 1 {
				h.factor[t] = v.Factor
				out.Health[t] = fmt.Sprintf("factor %.2f (live)", v.Factor)
			}
		}
	}
	for _, t := range in.Open {
		h.open[t] = true
		out.Health[t] = "open (simulated)"
	}
	for t, v := range in.Factor {
		if v < 0 || v > 1 {
			return nil, badRequest("factor for %s must be within [0, 1]", t)
		}
		h.factor[t] = v
		out.Health[t] = fmt.Sprintf("factor %.2f (simulated)", v)
	}
	env := planner.Env{Health: h, Targets: snap.Targets}
	if in.Switches == nil || *in.Switches {
		list, err := ops.List(ctx, s.Store, s.Prefix, at)
		if err != nil {
			return nil, err
		}
		env.Switches = ops.NewView(list, false)
	}
	p := planner.BuildEnv(sc, f, env, at)
	out.Rule, out.Variant, out.Schedules, out.Switches = p.Rule, p.Variant, nonNil(p.Schedules), nonNil(p.Switches)
	out.BudgetMS, out.Priority, out.Replay, out.OnExhausted, out.First = p.Budget.Milliseconds(), p.Priority, string(p.Replay), p.OnExhausted, p.First()
	for _, st := range p.Stages {
		ps := plannedStage{stageView: stagesView(in.Scene, []*config.CStage{st.Stage}, hv)[0], Order: []plannedCandidate{},
			Skipped: st.Skipped, Spills: st.Spills, SkipAll: st.SkipAll, SkipNote: st.SkipNote}
		if ps.Skipped == nil {
			ps.Skipped = []planner.Skip{}
		}
		if !st.SkipAll {
			for _, a := range st.Order {
				pc := plannedCandidate{Target: a.Target.Name, Provider: a.Target.Provider.Name, Model: a.Target.Model}
				if a.Fallback != nil {
					pc.ReserveMS = a.Fallback.ReserveMS
				}
				ps.Order = append(ps.Order, pc)
			}
		}
		out.Stages = append(out.Stages, ps)
	}
	return out, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ---------------------------------------------------------------- traces

func (s *Server) dashTraces(r *http.Request) (any, error) {
	q := r.URL.Query()
	in := url.Values{}
	for _, k := range []string{"request_id", "scene", "result"} {
		if v := strings.TrimSpace(q.Get(k)); v != "" {
			in.Set(k, v)
		}
	}
	for _, k := range []string{"failed", "fallback", "degraded", "shadow"} {
		if q.Get(k) == "1" {
			in.Set(k, "1")
		}
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	traces, errs, err := s.fleetTraces(r.Context(), in, limit)
	if err != nil {
		return nil, err
	}
	if traces == nil {
		traces = []fleetTrace{}
	}
	return map[string]any{"traces": traces, "fleet_errors": errs}, nil
}

// ---------------------------------------------------------------- shadow

type shadowView struct {
	shadowRuleView
	Samples    float64            `json:"samples"`
	Results    map[string]float64 `json:"results"`
	Agreement  map[string]float64 `json:"agreement"`
	ShadowOK   float64            `json:"shadow_success_rate"`
	PrimaryOK  float64            `json:"primary_success_rate"`
	ShadowP50  float64            `json:"shadow_p50_ms"`
	ShadowP95  float64            `json:"shadow_p95_ms"`
	PrimaryP50 float64            `json:"primary_p50_ms"`
	PrimaryP95 float64            `json:"primary_p95_ms"`
	LenP50     float64            `json:"length_ratio_p50"`
	LenP90     float64            `json:"length_ratio_p90"`
	JSONValid  map[string]float64 `json:"json_valid_rate"` // by side
	// Fields is the match rate per compared field (matches / compared
	// samples); Similarity the P50 / P10 cosine similarity.
	Fields        map[string]float64 `json:"field_match_rate,omitempty"`
	SimilarityP50 float64            `json:"similarity_p50,omitempty"`
	SimilarityP10 float64            `json:"similarity_p10,omitempty"`
}

func (s *Server) dashShadow(r *http.Request) (any, error) {
	ctx := r.Context()
	_, rng := parseWindow(r.URL.Query().Get("range"))
	snap, err := s.activeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	rules := map[string]*shadowView{}
	key := func(l map[string]string) string { return l["scene"] + "/" + l["rule"] }
	if snap != nil {
		for name, sc := range snap.Scenes {
			for _, rv := range shadowRules(name, sc) {
				rules[rv.Scene+"/"+rv.Rule] = &shadowView{shadowRuleView: rv, Results: map[string]float64{}, Agreement: map[string]float64{}, JSONValid: map[string]float64{}}
			}
		}
	}
	get := func(l map[string]string) *shadowView {
		k := key(l)
		if rules[k] == nil { // removed from the release but still in metrics
			rules[k] = &shadowView{shadowRuleView: shadowRuleView{Scene: l["scene"], Rule: l["rule"], Target: l["target"]},
				Results: map[string]float64{}, Agreement: map[string]float64{}, JSONValid: map[string]float64{}}
		}
		return rules[k]
	}
	q := s.prom(ctx)
	if q != nil {
		for _, x := range q.instant(`sum by (scene, rule, result) (increase(zevroute_shadow_total[%s]))`, rng) {
			v := get(x.Labels)
			v.Results[x.Labels["result"]] += x.Value
			v.Samples += x.Value
		}
		for _, x := range q.instant(`sum by (scene, rule, kind) (increase(zevroute_shadow_agreement_total[%s]))`, rng) {
			get(x.Labels).Agreement[x.Labels["kind"]] += x.Value
		}
		for _, v := range rules {
			a := v.Agreement
			n := a["both_ok"] + a["primary_only"] + a["shadow_only"] + a["both_failed"]
			v.ShadowOK = ratio(a["both_ok"]+a["shadow_only"], n)
			v.PrimaryOK = ratio(a["both_ok"]+a["primary_only"], n)
		}
		quant := func(query string, set func(*shadowView, float64)) {
			for _, x := range q.instant(query, rng) {
				if !math.IsNaN(x.Value) {
					set(get(x.Labels), x.Value)
				}
			}
		}
		quant(`histogram_quantile(0.5, sum by (scene, rule, le) (increase(zevroute_shadow_duration_seconds_bucket[%s]))) * 1000`, func(v *shadowView, f float64) { v.ShadowP50 = f })
		quant(`histogram_quantile(0.95, sum by (scene, rule, le) (increase(zevroute_shadow_duration_seconds_bucket[%s]))) * 1000`, func(v *shadowView, f float64) { v.ShadowP95 = f })
		quant(`histogram_quantile(0.5, sum by (scene, rule, le) (increase(zevroute_shadow_output_ratio_bucket[%s])))`, func(v *shadowView, f float64) { v.LenP50 = f })
		quant(`histogram_quantile(0.9, sum by (scene, rule, le) (increase(zevroute_shadow_output_ratio_bucket[%s])))`, func(v *shadowView, f float64) { v.LenP90 = f })
		quant(`histogram_quantile(0.5, sum by (scene, rule, le) (increase(zevroute_shadow_similarity_bucket[%s])))`, func(v *shadowView, f float64) { v.SimilarityP50 = f })
		quant(`histogram_quantile(0.1, sum by (scene, rule, le) (increase(zevroute_shadow_similarity_bucket[%s])))`, func(v *shadowView, f float64) { v.SimilarityP10 = f })
		fieldTotals := map[string]map[string][2]float64{} // rule -> field -> [match, total]
		for _, x := range q.instant(`sum by (scene, rule, field, result) (increase(zevroute_shadow_field_total[%s]))`, rng) {
			k := key(x.Labels)
			if fieldTotals[k] == nil {
				fieldTotals[k] = map[string][2]float64{}
			}
			c := fieldTotals[k][x.Labels["field"]]
			if x.Labels["result"] == "match" {
				c[0] += x.Value
			}
			c[1] += x.Value
			fieldTotals[k][x.Labels["field"]] = c
			get(x.Labels)
		}
		for k, fs := range fieldTotals {
			v := rules[k]
			v.Fields = map[string]float64{}
			for f, c := range fs {
				v.Fields[f] = ratio(c[0], c[1])
			}
		}
		primary := map[string][2]float64{}
		for _, x := range q.instant(`histogram_quantile(0.5, sum by (scene, le) (increase(zevroute_request_duration_seconds_bucket[%s]))) * 1000`, rng) {
			p := primary[x.Labels["scene"]]
			p[0] = x.Value
			primary[x.Labels["scene"]] = p
		}
		for _, x := range q.instant(`histogram_quantile(0.95, sum by (scene, le) (increase(zevroute_request_duration_seconds_bucket[%s]))) * 1000`, rng) {
			p := primary[x.Labels["scene"]]
			p[1] = x.Value
			primary[x.Labels["scene"]] = p
		}
		jsonTotals := map[string]map[string][2]float64{} // rule -> side -> [valid, total]
		for _, x := range q.instant(`sum by (scene, rule, side, valid) (increase(zevroute_shadow_json_valid_total[%s]))`, rng) {
			k := key(x.Labels)
			if jsonTotals[k] == nil {
				jsonTotals[k] = map[string][2]float64{}
			}
			c := jsonTotals[k][x.Labels["side"]]
			if x.Labels["valid"] == "true" {
				c[0] += x.Value
			}
			c[1] += x.Value
			jsonTotals[k][x.Labels["side"]] = c
			get(x.Labels)
		}
		for k, v := range rules {
			if p, ok := primary[v.Scene]; ok {
				v.PrimaryP50, v.PrimaryP95 = nan0(p[0]), nan0(p[1])
			}
			for side, c := range jsonTotals[k] {
				v.JSONValid[side] = ratio(c[0], c[1])
			}
		}
	}
	list := make([]shadowView, 0, len(rules))
	for _, v := range rules {
		list = append(list, *v)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Scene+"/"+list[i].Rule < list[j].Scene+"/"+list[j].Rule })
	recent, errs, err := s.fleetTraces(ctx, url.Values{"shadow": {"1"}}, 50)
	if err != nil {
		return nil, err
	}
	if recent == nil {
		recent = []fleetTrace{}
	}
	return map[string]any{"range": rng, "prometheus": q.status(), "rules": list, "recent": recent, "fleet_errors": errs}, nil
}

func nan0(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func sortTraces(t []fleetTrace) {
	sort.Slice(t, func(i, j int) bool { return t[i].Time.After(t[j].Time) })
}
