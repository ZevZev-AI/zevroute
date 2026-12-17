package shadow

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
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
