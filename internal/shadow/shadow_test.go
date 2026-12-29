package shadow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/internal/mapping"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

const doc = `
schema_version: 1
providers:
  p: {dialect: openai, base_url: "http://127.0.0.1:1/v1"}
targets:
  t: {provider: p, model: m}
  u: {provider: p, model: m2}
scenes:
  s:
    budget_ms: 3000
    shadow_generation: 4
    shadow:
      - {name: ten, target: u, percent: 10}
      - {name: half, target: u, percent: 50, hash: {mode: compat, input: "{request_id}"}}
    chain: [{name: a, candidates: [{target: t}]}]
`

func snap(t *testing.T) *config.Snapshot {
	t.Helper()
	s, err := config.Load([]byte(doc), "r", 0, "t")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSampleRates(t *testing.T) {
	sc := snap(t).Scenes["s"]
	hits := map[string]int{}
	for i := 0; i < 20000; i++ {
		for _, r := range Sample(sc, request.Features{RequestID: fmt.Sprintf("r-%d", i)}) {
			hits[r.Name]++
		}
	}
	if h := hits["ten"]; h < 1800 || h > 2200 {
		t.Fatalf("10%% rule hit %d/20000", h)
	}
	if h := hits["half"]; h < 9600 || h > 10400 {
		t.Fatalf("50%% compat rule hit %d/20000", h)
	}
	// Deterministic per request id.
	a := Sample(sc, request.Features{RequestID: "fixed"})
	b := Sample(sc, request.Features{RequestID: "fixed"})
	if len(a) != len(b) {
		t.Fatal("sampling is not deterministic")
	}
}

func runner(t *testing.T, s *config.Snapshot) *Runner {
	return &Runner{Client: dialect.NewClient(), Keys: credential.NewPools(), State: state.NewLocal(),
		Snapshot: func() *config.Snapshot { return s }, Metrics: telemetry.NewMetrics(), Traces: telemetry.NewRing(10), Now: time.Now}
}

func TestRunnerDropsStaleAndExpiredJobs(t *testing.T) {
	s := snap(t)
	r := runner(t, s)
	body := []byte(`{"messages":[{"role":"user","content":"x"}]}`)
	job := Job{Scene: "s", Rule: "ten", Target: "u", Generation: 3, Body: body, Expires: time.Now().Add(time.Minute)}
	if got := r.Run(context.Background(), job); got.Class != "stale_generation" {
		t.Fatalf("class = %s", got.Class)
	}
	job.Generation, job.Expires = 4, time.Now().Add(-time.Second)
	if got := r.Run(context.Background(), job); got.Class != "expired" {
		t.Fatalf("class = %s", got.Class)
	}
	job.Expires, job.Target = time.Now().Add(time.Minute), "nope"
	if got := r.Run(context.Background(), job); got.Class != "target_unavailable" {
		t.Fatalf("class = %s", got.Class)
	}
	if n := testutil.ToFloat64(r.Metrics.ShadowJobs.WithLabelValues("s", "ten", "u", "stale_generation")); n != 1 {
		t.Fatalf("stale count = %v", n)
	}
}

func TestInlineDropsWhenFull(t *testing.T) {
	r := runner(t, snap(t))
	in := &Inline{q: make(chan Job, 1), runner: r, metrics: r.Metrics} // no workers
	if !in.Submit(Job{}) || in.Submit(Job{}) {
		t.Fatal("bounded queue did not drop")
	}
}

func TestSummarize(t *testing.T) {
	body := []byte(`{"choices":[{"message":{"content":"","tool_calls":[{"function":{"arguments":"{\"a\":1}"}}]}}]}`)
	s := Summarize(true, "ok", 200, body, false, true)
	if s.OutputChars != 7 || s.JSONValid == nil || !*s.JSONValid {
		t.Fatalf("summary = %+v", s)
	}
	sse := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"héllo\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\" w\"}}]}\n\ndata: [DONE]\n\n")
	if s := Summarize(true, "ok", 200, sse, true, false); s.OutputChars != 7 || s.JSONValid != nil {
		t.Fatalf("stream summary = %+v", s)
	}
	if s := Summarize(false, "timeout", 0, nil, false, true); s.OK || s.JSONValid != nil {
		t.Fatalf("failed summary = %+v", s)
	}
}

func TestCompareFields(t *testing.T) {
	var fields []config.CShadowField
	for _, f := range []string{"$.a", "$.n", "$.list[*].id", "$.gone"} {
		p, err := mapping.ParsePath(f, true)
		if err != nil {
			t.Fatal(err)
		}
		fields = append(fields, config.CShadowField{Name: f, Path: p})
	}
	got := CompareFields(fields, `{"a":"x","n":1.0,"list":[{"id":1},{"id":2}]}`, "```json\n{\"a\":\"x\",\"n\":1,\"list\":[{\"id\":1},{\"id\":3}]}\n```")
	want := map[string]string{"$.a": "match", "$.n": "match", "$.list[*].id": "mismatch", "$.gone": "missing"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if got := CompareFields(fields[:1], `{"a":"x"}`, "not json"); got["$.a"] != "not_json" {
		t.Errorf("prose = %v", got)
	}
}

func TestCosine(t *testing.T) {
	if v, err := Cosine([]float64{1, 0}, []float64{1, 0}); err != nil || v != 1 {
		t.Fatalf("same = %v %v", v, err)
	}
	if v, err := Cosine([]float64{1, 0}, []float64{0, 2}); err != nil || v != 0 {
		t.Fatalf("orthogonal = %v %v", v, err)
	}
	for _, c := range [][2][]float64{{{1}, {1, 2}}, {{0, 0}, {1, 1}}, {nil, nil}} {
		if _, err := Cosine(c[0], c[1]); err == nil {
			t.Errorf("%v accepted", c)
		}
	}
}

func TestJobCarriesPrimaryText(t *testing.T) {
	data, _ := json.Marshal(Job{ID: "x", PrimaryText: `{"a":1}`})
	var j Job
	if err := json.Unmarshal(data, &j); err != nil || j.PrimaryText != `{"a":1}` {
		t.Fatalf("round trip = %+v %v", j, err)
	}
	if data, _ := json.Marshal(Job{ID: "x"}); strings.Contains(string(data), "primary_text") {
		t.Fatal("primary_text sent without comparisons")
	}
}
