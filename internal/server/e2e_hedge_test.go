package server_test

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const hedgeTmpl = `
schema_version: 1
defaults: {min_start_ms: 50}
providers:
  pa: {dialect: openai, base_url: "{{MOCK}}/v1", fault_domain: da}
  pb: {dialect: openai, base_url: "{{MOCK}}/v1", fault_domain: db}
  pc: {dialect: openai, base_url: "{{MOCK}}/v1", fault_domain: dc}
targets:
  a: {provider: pa, model: m-a}
  b: {provider: pb, model: m-b}
  c: {provider: pc, model: m-c}
scenes:
  hedged:
    budget_ms: 3000
    chain:
      # a is (almost) always first: weights order the pair.
      - {name: s1, pick: hedged, hedge_after_ms: 100, hedge_max_ratio: {{RATIO}}, candidates: [{target: a, weight: 10000}, {target: b, weight: 1}]}
      - {name: s2, candidates: [{target: c}]}
`

func hedgeHarness(t *testing.T, ratio string) *harness {
	return buildHarness(t, nil, nil, state.NewLocal(), hedgeTmpl, "{{RATIO}}", ratio)
}

func hedgeCount(h *harness, result string) float64 {
	return testutil.ToFloat64(h.exec.Metrics.Hedges.WithLabelValues("hedged", "s1", result))
}

// A slow first candidate is raced by the second; the second answers first,
// wins the response and the first is cancelled, not counted as a failure.
func TestHedgeWinsOverSlowPrimary(t *testing.T) {
	h := hedgeHarness(t, "1")
	h.mock.Set("m-a", mockupstream.Behavior{DelayMS: 1500})
	start := time.Now()
	r := h.call("hedged", text)
	expect(t, r, 200, "b", "L4")
	if took := time.Since(start); took > time.Second {
		t.Fatalf("hedge did not cut latency: %v", took)
	}
	if !strings.Contains(r.body, "ok from m-b") {
		t.Fatalf("body = %s", r.body)
	}
	at := r.trace.Attempts
	if len(at) != 2 || at[0].Target != "a" || at[0].Reason != "hedge_lost" || at[0].Outcome != "cancelled" ||
		at[1].Target != "b" || at[1].Outcome != "ok" || !at[1].Hedge || at[1].StartMS < 90 {
		t.Fatalf("attempts = %+v", at)
	}
	if r.header.Get("X-ZR-Fallback") != "1" {
		t.Fatal("a hedged answer is a fallback")
	}
	if hedgeCount(h, "hedge_won") != 1 {
		t.Fatal("hedge_won not counted")
	}
	// The lost attempt does not count against a's breaker.
	if got := testutil.ToFloat64(h.exec.Metrics.Attempts.WithLabelValues("hedged", "s1", "a", "cancelled")); got != 1 {
		t.Fatalf("cancelled attempts = %v", got)
	}
}

// A fast first candidate never starts a hedge.
func TestHedgeNotNeeded(t *testing.T) {
	h := hedgeHarness(t, "1")
	r := h.call("hedged", text)
	expect(t, r, 200, "a", "none")
	if len(r.trace.Attempts) != 1 || h.mock.Calls("m-b") != 0 || hedgeCount(h, "not_needed") != 1 {
		t.Fatalf("attempts = %s, b calls = %d", outcomes(r.trace), h.mock.Calls("m-b"))
	}
}

// A first candidate that fails before the hedge point falls back in order.
func TestHedgeFastFailureFallsBackInOrder(t *testing.T) {
	h := hedgeHarness(t, "1")
	h.mock.Set("m-a", mockupstream.Behavior{Status: 503})
	r := h.call("hedged", text)
	expect(t, r, 200, "b", "L4")
	if len(r.trace.Attempts) != 2 || r.trace.Attempts[1].Hedge {
		t.Fatalf("attempts = %+v", r.trace.Attempts)
	}
}

// When the primary wins after the hedge started, the hedge is the loser.
func TestHedgePrimaryStillWins(t *testing.T) {
	h := hedgeHarness(t, "1")
	h.mock.Set("m-a", mockupstream.Behavior{DelayMS: 200})
	h.mock.Set("m-b", mockupstream.Behavior{DelayMS: 1500})
	r := h.call("hedged", text)
	expect(t, r, 200, "a", "none")
	at := r.trace.Attempts
	if len(at) != 2 || at[0].Target != "a" || at[0].Outcome != "ok" || at[1].Reason != "hedge_lost" || !at[1].Hedge {
		t.Fatalf("attempts = %+v", at)
	}
	if hedgeCount(h, "primary_won") != 1 {
		t.Fatal("primary_won not counted")
	}
}

// Both attempts of a hedge failing moves on to the next stage.
func TestHedgeBothFail(t *testing.T) {
	h := hedgeHarness(t, "1")
	h.mock.Set("m-a", mockupstream.Behavior{DelayMS: 200, Status: 500})
	h.mock.Set("m-b", mockupstream.Behavior{Status: 500, DelayMS: 50})
	r := h.call("hedged", text)
	expect(t, r, 200, "c", "L5")
	if hedgeCount(h, "both_failed") != 1 {
		t.Fatalf("both_failed not counted: %s", outcomes(r.trace))
	}
}

// hedge_max_ratio caps how many requests hedge.
func TestHedgeRatioLimit(t *testing.T) {
	h := hedgeHarness(t, "0.1")
	h.mock.Set("m-a", mockupstream.Behavior{DelayMS: 300})
	h.call("hedged", text) // the one hedge of headroom
	r := h.call("hedged", text)
	expect(t, r, 200, "a", "none")
	if hedgeCount(h, "limited") != 1 || len(r.trace.Attempts) != 1 {
		t.Fatalf("limited = %v, attempts = %s", hedgeCount(h, "limited"), outcomes(r.trace))
	}
}

// Streams hedge too: only the winner's frames reach the caller.
func TestHedgeStream(t *testing.T) {
	h := hedgeHarness(t, "1")
	h.mock.Set("m-a", mockupstream.Behavior{DelayMS: 1500, StreamChunks: 3})
	h.mock.Set("m-b", mockupstream.Behavior{StreamChunks: 3})
	r := h.call("hedged", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	expect(t, r, 200, "b", "L4")
	if !strings.Contains(r.body, "ok from m-b[2]") || strings.Contains(r.body, "m-a") || !strings.HasSuffix(strings.TrimSpace(r.body), "[DONE]") {
		t.Fatalf("stream = %q", r.body)
	}
}

func TestHedgeValidation(t *testing.T) {
	base := `
schema_version: 1
providers:
  pa: {dialect: openai, base_url: "http://x/v1"}
  pq: {dialect: openai, base_url: "http://x/v1", submit_semantics: billed_once}
targets:
  a: {provider: pa, model: m-a}
  b: {provider: pa, model: m-b}
  q: {provider: pq, model: m-q}
scenes:
  s:
    budget_ms: 3000
`
	for _, c := range []struct{ name, scene, want string }{
		{"needs hedge_after_ms", `
    chain: [{name: s1, pick: hedged, candidates: [{target: a}, {target: b}]}]`, "hedge_after_ms"},
		{"needs two candidates", `
    chain: [{name: s1, pick: hedged, hedge_after_ms: 100, candidates: [{target: a}]}]`, "at least two"},
		{"stateless only", `
    chain: [{name: s1, pick: hedged, hedge_after_ms: 100, candidates: [{target: a}, {target: q}]}]`, "stateless"},
		{"replay full only", `
    replay: definite_only
    chain: [{name: s1, pick: hedged, hedge_after_ms: 100, candidates: [{target: a}, {target: b}]}]`, "replay: full"},
		{"rule replay override", `
    rules: [{name: r, match: {caller: [x]}, override: {replay: pre_submit_only}}]
    chain: [{name: s1, pick: hedged, hedge_after_ms: 100, candidates: [{target: a}, {target: b}]}]`, "rule[0]"},
		{"ratio range", `
    chain: [{name: s1, pick: hedged, hedge_after_ms: 100, hedge_max_ratio: 2, candidates: [{target: a}, {target: b}]}]`, "hedge_max_ratio"},
		{"hedge fields need hedged", `
    chain: [{name: s1, hedge_after_ms: 100, candidates: [{target: a}, {target: b}]}]`, "only apply to pick: hedged"},
	} {
		_, err := config.Load([]byte(base+c.scene), "r", 1, "test")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	ok := base + `
    chain: [{name: s1, pick: hedged, hedge_after_ms: 100, candidates: [{target: a}, {target: b}]}]`
	if _, err := config.Load([]byte(ok), "r", 1, "test"); err != nil {
		t.Fatal(err)
	}
}
