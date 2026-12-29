package console

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/breaker"
	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/instance"
	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/internal/release"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

const dashDoc = `
schema_version: 1
providers:
  pa: {dialect: openai, base_url: "http://a/v1"}
  pb: {dialect: openai, base_url: "http://b/v1"}
targets:
  a: {provider: pa, model: m-a, pricing: {input_per_mtok: 1, output_per_mtok: 4}}
  b: {provider: pb, model: m-b, pricing: {input_per_mtok: 2, output_per_mtok: 8, currency: CNY}}
scenes:
  chat:
    budget_ms: 4000
    shadow: [{name: eval-b, target: b, percent: 5}]
    chain:
      - {name: primary, candidates: [{target: a}]}
      - {name: backup, candidates: [{target: b}]}
`

// fakeProm answers by the first registered substring found in the query.
type fakeProm struct {
	mu      sync.Mutex
	queries []string
	answers []struct {
		match string
		rows  []Sample
	}
}

func (f *fakeProm) on(match string, rows ...Sample) {
	f.answers = append(f.answers, struct {
		match string
		rows  []Sample
	}{match, rows})
}

func row(v float64, kv ...string) Sample {
	l := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		l[kv[i]] = kv[i+1]
	}
	return Sample{Labels: l, Value: v}
}

func (f *fakeProm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("query")
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.mu.Unlock()
	var rows []Sample
	for _, a := range f.answers {
		if strings.Contains(q, a.match) {
			rows = a.rows
			break
		}
	}
	type res struct {
		Metric map[string]string `json:"metric"`
		Value  []any             `json:"value,omitempty"`
		Values [][]any           `json:"values,omitempty"`
	}
	out := []res{}
	rangeQ := strings.HasSuffix(r.URL.Path, "query_range")
	for _, s := range rows {
		v := fmt.Sprint(s.Value)
		if rangeQ {
			out = append(out, res{Metric: s.Labels, Values: [][]any{{1700000000.0, v}, {1700000030.0, v}}})
		} else {
			out = append(out, res{Metric: s.Labels, Value: []any{1700000000.0, v}})
		}
	}
	typ := "vector"
	if rangeQ {
		typ = "matrix"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": typ, "result": out}})
}

// fakeGateway serves /admin/state and /admin/traces.
func fakeGateway(t *testing.T, st instanceState, traces []telemetry.Trace) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/state":
			_ = json.NewEncoder(w).Encode(st)
		case "/admin/traces":
			var out []telemetry.Trace
			for _, tr := range traces {
				if s := r.URL.Query().Get("scene"); s != "" && tr.Scene != s {
					continue
				}
				if r.URL.Query().Get("failed") == "1" && tr.Result == "ok" {
					continue
				}
				if r.URL.Query().Get("degraded") == "1" && tr.Result == "ok" && tr.FallbackLayer == "none" {
					continue
				}
				out = append(out, tr)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"traces": out})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func register(t *testing.T, mem *kv.Mem, id, admin string) {
	info := instance.Info{ID: id, Admin: strings.TrimPrefix(admin, "http://"), Release: "r-dash", Updated: time.Now(), Started: time.Now()}
	data, _ := json.Marshal(info)
	if err := mem.Put(context.Background(), prefix+instance.Prefix+id, data); err != nil {
		t.Fatal(err)
	}
}

func dashSetup(t *testing.T, prom *fakeProm) (client, *kv.Mem) {
	t.Helper()
	_, mem := setup(t)
	m := &release.Manager{Store: mem, Prefix: prefix}
	if _, err := m.Publish(context.Background(), release.PublishInput{Release: "r-dash", Document: []byte(dashDoc)}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	g1 := fakeGateway(t, instanceState{Inflight: 3, Release: "r-dash",
		Breakers: map[string]breaker.Status{"a": {State: breaker.Closed, Factor: 1}, "b": {State: breaker.Ramping, Factor: 0.25}},
		Keys:     []credential.Cooling{{Provider: "pa", Key: "k1", Until: now.Add(time.Minute)}}},
		[]telemetry.Trace{{RequestID: "r1", Scene: "chat", Result: "ok", FallbackLayer: "none", Time: now.Add(-3 * time.Second)},
			{RequestID: "r2", Scene: "chat", Result: "unavailable", Time: now.Add(-2 * time.Second)}})
	g2 := fakeGateway(t, instanceState{Inflight: 1, Release: "r-dash",
		Breakers: map[string]breaker.Status{"a": {State: breaker.Open, Factor: 0}}},
		[]telemetry.Trace{{RequestID: "r3", Scene: "chat", Result: "timeout", Time: now.Add(-1 * time.Second)}})
	register(t, mem, "gw-1", g1)
	register(t, mem, "gw-2", g2)
	srv := &Server{Store: mem, Prefix: prefix, Users: []User{{Name: "vera", Token: viewerTok, Role: Viewer}}}
	if prom != nil {
		ps := httptest.NewServer(prom)
		t.Cleanup(ps.Close)
		srv.Prom = &Prometheus{URL: ps.URL}
	}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	return client{t, hs.URL}, mem
}

func get[T any](t *testing.T, c client, path string) T {
	t.Helper()
	req, _ := http.NewRequest("GET", c.url+path, nil)
	req.Header.Set("Authorization", "Bearer "+viewerTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var e map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&e)
		t.Fatalf("GET %s: %d %v", path, resp.StatusCode, e)
	}
	var v T
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func near(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }

func TestDashboardOverview(t *testing.T) {
	prom := &fakeProm{}
	prom.on("sum by (scene, result, fallback_layer) (increase(zevroute_requests_total[1h]))",
		row(70, "scene", "chat", "result", "ok", "fallback_layer", "none"),
		row(20, "scene", "chat", "result", "ok", "fallback_layer", "L4"),
		row(10, "scene", "chat", "result", "unavailable", "fallback_layer", "L4"))
	prom.on("sum by (target, direction) (increase(zevroute_tokens_total", row(1e6, "target", "a", "direction", "input"),
		row(5e5, "target", "a", "direction", "output"), row(1e6, "target", "b", "direction", "output"))
	prom.on("histogram_quantile(0.95", row(900))
	prom.on("histogram_quantile(0.5", row(120))
	c, _ := dashSetup(t, prom)

	o := get[overviewView](t, c, "/api/dashboard/overview?range=1h")
	if !o.Prom.Enabled || o.Prom.Error != "" {
		t.Fatalf("prometheus %+v", o.Prom)
	}
	s := o.Stats
	if s.Requests != 100 || !near(s.SuccessRate, 0.9) || !near(s.FallbackRate, 0.3) || !near(s.Layers["L4"], 0.3) || s.Failed != 10 || s.P95MS != 900 || s.P50MS != 120 {
		t.Fatalf("stats %+v", s)
	}
	// a: 1M in × 1 + 0.5M out × 4 = 3 USD; b: 1M out × 8 = 8 CNY.
	if len(o.Cost) != 2 || o.Cost[0] != (cost{"CNY", 8}) || o.Cost[1] != (cost{"USD", 3}) {
		t.Fatalf("cost %+v", o.Cost)
	}
	if o.Live.Inflight != 4 || o.Live.CoolingKeys != 1 || len(o.Live.OpenTargets) != 1 || o.Live.OpenTargets[0] != "a" {
		t.Fatalf("live %+v", o.Live)
	}
	if len(o.Scenes) != 1 || o.Scenes[0].Name != "chat" || len(o.Release.Instances) != 2 {
		t.Fatalf("scenes %+v release %+v", o.Scenes, o.Release)
	}
	if o.Series["qps"] == nil {
		t.Fatal("no qps series")
	}
}

func TestDashboardScene(t *testing.T) {
	prom := &fakeProm{}
	prom.on("zevroute_stage_total{scene=\"chat\"}[1h]",
		row(80, "stage", "primary", "result", "served"), row(20, "stage", "primary", "result", "next"),
		row(15, "stage", "backup", "result", "served"), row(5, "stage", "backup", "result", "ended"))
	prom.on("sum by (le) (increase(zevroute_request_duration_seconds_bucket{scene=\"chat\"}",
		row(60, "le", "0.5"), row(100, "le", "+Inf"), row(90, "le", "1"))
	c, _ := dashSetup(t, prom)

	d := get[sceneDetail](t, c, "/api/dashboard/scenes/chat")
	if len(d.Funnel) != 2 || d.Funnel[0] != (funnelStage{"primary", 80, 20, 0}) || d.Funnel[1] != (funnelStage{"backup", 15, 0, 5}) {
		t.Fatalf("funnel %+v", d.Funnel)
	}
	if len(d.Budget) != 3 || d.Budget[0].LeMS != 500 || d.Budget[2].LeMS != -1 {
		t.Fatalf("buckets %+v", d.Budget)
	}
	a := d.Stages[0].Candidates[0]
	if a.Target != "a" || a.Health == nil || a.Health.State != breaker.Open || len(a.Health.Instances) != 2 {
		t.Fatalf("health of a: %+v", a.Health)
	}
	// Degraded requests from both instances, newest first, clean ones left out.
	if len(d.Failures) != 2 || d.Failures[0].RequestID != "r3" || d.Failures[0].Instance != "gw-2" || d.Failures[1].RequestID != "r2" {
		t.Fatalf("failures %+v", d.Failures)
	}
	if len(d.Shadow) != 1 || d.Shadow[0].Percent != 5 {
		t.Fatalf("shadow rules %+v", d.Shadow)
	}
	for _, q := range prom.queries {
		if strings.Contains(q, "scene=") && !strings.Contains(q, `scene="chat"`) {
			t.Fatalf("unescaped scene matcher: %s", q)
		}
	}
	if code, _, _ := c.do(viewerTok, "GET", "/api/dashboard/scenes/nope", nil); code != 404 {
		t.Fatalf("unknown scene: %d", code)
	}
}

func TestDashboardPlan(t *testing.T) {
	c, _ := dashSetup(t, nil)
	post := func(body map[string]any) planResult {
		t.Helper()
		code, obj, _ := c.do(viewerTok, "POST", "/api/dashboard/plan", body)
		if code != 200 {
			t.Fatalf("plan: %d %v", code, obj)
		}
		data, _ := json.Marshal(obj)
		var p planResult
		_ = json.Unmarshal(data, &p)
		return p
	}
	// Live health: a is open on gw-2, so the plan starts at b.
	p := post(map[string]any{"scene": "chat"})
	if p.First != "b" || len(p.Stages) != 2 || len(p.Stages[0].Order) != 0 || p.Stages[0].Skipped[0].Target != "a" || p.Health["a"] != "open (live)" {
		t.Fatalf("live plan %+v", p)
	}
	// All closed: a first.
	p = post(map[string]any{"scene": "chat", "health": "healthy"})
	if p.First != "a" || p.Stages[0].MinStartMS != 1000 || len(p.Health) != 0 {
		t.Fatalf("healthy plan %+v", p)
	}
	if code, _, _ := c.do(viewerTok, "POST", "/api/dashboard/plan", map[string]any{"scene": "nope"}); code != 400 {
		t.Fatalf("unknown scene: %d", code)
	}
}

func TestDashboardWithoutPrometheus(t *testing.T) {
	c, _ := dashSetup(t, nil)
	o := get[overviewView](t, c, "/api/dashboard/overview")
	if o.Prom.Enabled || o.Stats != nil || o.Live == nil || o.Live.Inflight != 4 {
		t.Fatalf("overview without prometheus: %+v", o)
	}
	sc := get[map[string]any](t, c, "/api/dashboard/scenes")
	if len(sc["scenes"].([]any)) != 1 {
		t.Fatalf("scenes %v", sc)
	}
	tg := get[map[string]any](t, c, "/api/dashboard/targets")
	if len(tg["targets"].([]any)) != 2 || len(tg["cooling_keys"].([]any)) != 1 {
		t.Fatalf("targets %v", tg)
	}
	tr := get[map[string]any](t, c, "/api/dashboard/traces?scene=chat")
	if len(tr["traces"].([]any)) != 3 {
		t.Fatalf("traces %v", tr)
	}
	sh := get[map[string]any](t, c, "/api/dashboard/shadow")
	if len(sh["rules"].([]any)) != 1 {
		t.Fatalf("shadow %v", sh)
	}
}

func TestDashboardPrometheusDown(t *testing.T) {
	c, mem := setup(t)
	srv := &Server{Store: mem, Prefix: prefix, Users: []User{{Name: "vera", Token: viewerTok, Role: Viewer}}, Prom: &Prometheus{URL: "http://127.0.0.1:1"}}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	c.url = hs.URL
	o := get[overviewView](t, c, "/api/dashboard/overview")
	if !o.Prom.Enabled || o.Prom.Error == "" {
		t.Fatalf("an unreachable Prometheus must be reported, not fail the page: %+v", o.Prom)
	}
}

func TestCostsWithCachedTokens(t *testing.T) {
	cached := 0.5
	snap := &config.Snapshot{Targets: map[string]*config.CTarget{
		"t": {Name: "t", Spec: config.Target{Pricing: &config.Pricing{InputPerMTok: 2, OutputPerMTok: 8, CachedInputPerMTok: &cached, Currency: "USD"}}},
	}}
	tokens := []Sample{
		{Labels: map[string]string{"target": "t", "direction": "input"}, Value: 1e6},
		{Labels: map[string]string{"target": "t", "direction": "cached_input"}, Value: 4e5},
		{Labels: map[string]string{"target": "t", "direction": "output"}, Value: 1e5},
	}
	// 0.6M uncached at 2 + 0.4M cached at 0.5 + 0.1M output at 8.
	got := costs(tokens, snap, "")[""]
	if len(got) != 1 || got[0].Amount < 2.199999 || got[0].Amount > 2.200001 {
		t.Fatalf("costs %+v", got)
	}
}
