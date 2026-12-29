package server_test

import (
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const timingTmpl = `
schema_version: 1
defaults: {min_start_ms: 50}
providers:
  pt1: {dialect: openai, base_url: "{{MOCK}}/v1"}
  pt2: {dialect: openai, base_url: "{{MOCK}}/v1"}
  pt3: {dialect: openai, base_url: "{{MOCK}}/v1"}
  ptf: {dialect: openai, base_url: "{{MOCK}}/v1"}
  pscene: {dialect: openai, base_url: "{{DEAD}}/v1", breaker: {fast_trip_count: 1, cooldown_ms: 60000, scope: target_scene}}
  pprov: {dialect: openai, base_url: "{{DEAD}}/v1", breaker: {fast_trip_count: 1, cooldown_ms: 60000, scope: provider}}
  pcount: {dialect: openai, base_url: "{{DEAD}}/v1", breaker: {fast_trip_count: 1, min_samples: 1, cooldown_ms: 60000, count_on: [unavailable, timeout]}}
targets:
  t1: {provider: pt1, model: m-t1}
  t2: {provider: pt2, model: m-t2}
  t3: {provider: pt3, model: m-t3}
  tf: {provider: ptf, model: m-tf}
  ds: {provider: pscene, model: m-ds}
  dp1: {provider: pprov, model: m-dp1}
  dp2: {provider: pprov, model: m-dp2}
  dc: {provider: pcount, model: m-dc}
scenes:
  peer-fast:
    budget_ms: 5000
    chain:
      - name: first
        pick: ordered
        candidates: [{target: t1, fallback: {max_elapsed_ms: 200}}, {target: t2}]
      - {name: final, candidates: [{target: tf}]}
  stage-fast:
    budget_ms: 5000
    chain:
      - {name: primary, candidates: [{target: t1}]}
      - {name: peer, enter_on: [unavailable, "elapsed<200"], candidates: [{target: t2}]}
      - {name: slow, enter_on: ["elapsed>=200"], candidates: [{target: t3}]}
      - {name: final, candidates: [{target: tf}]}
  hops:
    budget_ms: 5000
    max_peer_hops: 1
    chain:
      - {name: first, pick: ordered, candidates: [{target: t1}, {target: t2}, {target: t3}]}
      - {name: final, candidates: [{target: tf}]}
  scene-a:
    budget_ms: 3000
    chain: [{name: s, candidates: [{target: ds}]}]
  scene-b:
    budget_ms: 3000
    chain: [{name: s, candidates: [{target: ds}]}]
  prov:
    budget_ms: 3000
    chain: [{name: s, pick: ordered, candidates: [{target: dp1}, {target: dp2}]}]
  count:
    budget_ms: 3000
    chain: [{name: s, candidates: [{target: dc}]}]
`

func TestCandidateMaxElapsed(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), timingTmpl)
	h.mock.Set("m-t1", mockupstream.Behavior{Status: 503})
	r := h.call("peer-fast", text)
	expect(t, r, 200, "t2", "")
	if got := outcomes(r.trace); got != "t1:unavailable t2:ok" {
		t.Fatalf("fast failure: %s", got)
	}

	// A slow failure skips the peer and goes to the next stage.
	h.mock.Set("m-t1", mockupstream.Behavior{Status: 503, DelayMS: 400})
	r = h.call("peer-fast", text)
	expect(t, r, 200, "tf", "")
	if got := outcomes(r.trace); got != "t1:unavailable t2:skipped(elapsed_exceeded) tf:ok" {
		t.Fatalf("slow failure: %s", got)
	}
}

func TestEnterOnElapsed(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), timingTmpl)
	h.mock.Set("m-t1", mockupstream.Behavior{Status: 503})
	r := h.call("stage-fast", text)
	expect(t, r, 200, "t2", "")
	if got := outcomes(r.trace); got != "t1:unavailable t2:ok" {
		t.Fatalf("fast failure: %s", got)
	}

	// Slow: the peer stage is passed by, the slow stage takes it.
	h.mock.Set("m-t1", mockupstream.Behavior{Status: 503, DelayMS: 400})
	r = h.call("stage-fast", text)
	expect(t, r, 200, "t3", "")
	if got := outcomes(r.trace); got != "t1:unavailable t2:skipped(elapsed_exceeded) t3:ok" {
		t.Fatalf("slow failure: %s", got)
	}

	// A fast failure of the peer passes the slow stage by for the final.
	h.mock.Set("m-t1", mockupstream.Behavior{Status: 503})
	h.mock.Set("m-t2", mockupstream.Behavior{Status: 503})
	r = h.call("stage-fast", text)
	expect(t, r, 200, "tf", "")
	if got := outcomes(r.trace); got != "t1:unavailable t2:unavailable t3:skipped(elapsed_below) tf:ok" {
		t.Fatalf("peer failure: %s", got)
	}
}

func TestMaxPeerHops(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), timingTmpl)
	h.mock.Set("m-t1", mockupstream.Behavior{Status: 503})
	h.mock.Set("m-t2", mockupstream.Behavior{Status: 503})
	r := h.call("hops", text)
	expect(t, r, 200, "tf", "")
	if got := outcomes(r.trace); got != "t1:unavailable t2:unavailable t3:skipped(peer_hops_exceeded) tf:ok" {
		t.Fatalf("hops: %s", got)
	}
	if h.mock.Calls("m-t3") != 0 {
		t.Fatal("t3 was called")
	}
}

func TestBreakerScopes(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), timingTmpl)

	// target_scene: a dead target trips only in the scene that saw it.
	if got := outcomes(h.call("scene-a", text).trace); got != "ds:connect_failed" {
		t.Fatalf("scene-a first: %s", got)
	}
	if got := outcomes(h.call("scene-a", text).trace); got != "ds:skipped(breaker_open)" {
		t.Fatalf("scene-a second: %s", got)
	}
	if got := outcomes(h.call("scene-b", text).trace); got != "ds:connect_failed" {
		t.Fatalf("scene-b is not isolated: %s", got)
	}

	// provider: one target tripping opens the breaker of its siblings.
	if got := outcomes(h.call("prov", text).trace); got != "dp1:connect_failed dp2:skipped(breaker_open)" {
		t.Fatalf("provider scope: %s", got)
	}
	snap := h.exec.Breakers.Snapshot(h.srv.Now())
	if _, ok := snap["provider:pprov"]; !ok {
		t.Fatalf("snapshot keys = %v", snap)
	}
	if _, ok := snap["ds|scene-a"]; !ok {
		t.Fatalf("snapshot keys = %v", snap)
	}

	// count_on without connect_failed: a dead endpoint never trips it.
	for i := 0; i < 3; i++ {
		if got := outcomes(h.call("count", text).trace); got != "dc:connect_failed" {
			t.Fatalf("count_on request %d: %s", i, got)
		}
	}
}
