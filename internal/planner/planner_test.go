package planner

import (
	"fmt"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

const doc = `
schema_version: 1
providers:
  p: {dialect: openai, base_url: "http://u/v1"}
targets:
  relay: {provider: p, model: m1}
  quota: {provider: p, model: m2}
  official: {provider: p, model: m3}
  canary: {provider: p, model: m4}
chains:
  canary-chain: [{name: c, candidates: [{target: canary}]}]
scenes:
  weighted:
    budget_ms: 5000
    chain:
      - name: discount
        candidates:
          - {target: relay, weight: 70, adaptive: true, spillover: quota}
          - {target: quota, weight: 30}
      - {name: official, candidates: [{target: official}]}
  lanes:
    budget_ms: 5000
    chain:
      - name: lane
        pick: lane
        default: skip
        candidates:
          - {target: relay, weight: 40, adaptive: true, spillover: quota}
      - {name: official, candidates: [{target: official}]}
  busy:
    budget_ms: 5000
    schedules:
      - {name: evening, tz: Asia/Tokyo, busy: "18:00-02:00", days: [fri], stage: discount, weights: {relay: 0, quota: 100}}
    chain:
      - name: discount
        candidates: [{target: relay, weight: 100}, {target: quota, weight: 0}]
  ab:
    budget_ms: 5000
    variants:
      - {name: canary, percent: 12.5, chain_ref: canary-chain}
    rules:
      - {name: pinned, match: {model: [pinned]}, chain_ref: canary-chain}
    chain:
      - {name: main, candidates: [{target: official}]}
`

type health struct {
	open   map[string]bool
	factor map[string]float64
}

func (h health) Allowed(t *config.CTarget, _ string, _ time.Time) bool { return !h.open[t.Name] }
func (h health) Factor(t *config.CTarget, _ string, _ time.Time) float64 {
	if f, ok := h.factor[t.Name]; ok {
		return f
	}
	return 1
}

func load(t *testing.T) *config.Snapshot {
	t.Helper()
	snap, err := config.Load([]byte(doc), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func features(i int) request.Features {
	return request.Features{RequestID: fmt.Sprintf("req-%d", i), Modalities: map[string]bool{"text": true}, Native: map[string]string{}}
}

// firstPicks counts the first planned target over n requests.
func firstPicks(scene *config.CScene, h Health, now time.Time, n int) map[string]int {
	out := map[string]int{}
	for i := 0; i < n; i++ {
		p := Build(scene, features(i), h, now)
		if len(p.Stages[0].Order) == 0 {
			out["(next stage)"]++
			continue
		}
		out[p.Stages[0].Order[0].Target.Name]++
	}
	return out
}

func near(got, want, n int) bool { return got > want-n/25 && got < want+n/25 }

func TestAdaptiveShareSpillsToDeclaredTarget(t *testing.T) {
	snap := load(t)
	const n = 20000
	now := time.Now()
	full := firstPicks(snap.Scenes["weighted"], health{}, now, n)
	if !near(full["relay"], n*70/100, n) {
		t.Fatalf("healthy split = %v", full)
	}
	ramp := firstPicks(snap.Scenes["weighted"], health{factor: map[string]float64{"relay": 0.1}}, now, n)
	// relay keeps ceil(70*0.1)=7 of 100; quota gets 30+63.
	if !near(ramp["relay"], n*7/100, n) || !near(ramp["quota"], n*93/100, n) {
		t.Fatalf("ramping split = %v", ramp)
	}
	open := Build(snap.Scenes["weighted"], features(1), health{open: map[string]bool{"relay": true}}, now)
	if got := open.Stages[0].Order; len(got) != 1 || got[0].Target.Name != "quota" {
		t.Fatalf("open breaker order = %v", got)
	}
}

func TestAdaptiveLaneSpillover(t *testing.T) {
	snap := load(t)
	const n = 20000
	now := time.Now()
	healthy := firstPicks(snap.Scenes["lanes"], health{}, now, n)
	if !near(healthy["relay"], n*40/100, n) || healthy["quota"] != 0 {
		t.Fatalf("healthy lanes = %v", healthy)
	}
	ramp := firstPicks(snap.Scenes["lanes"], health{factor: map[string]float64{"relay": 0.25}}, now, n)
	// The lane keeps a quarter of its 40%; the rest of the lane spills to
	// quota, and the 60% outside the lane still skips the stage.
	if !near(ramp["relay"], n*10/100, n) || !near(ramp["quota"], n*30/100, n) || !near(ramp["(next stage)"], n*60/100, n) {
		t.Fatalf("ramping lanes = %v", ramp)
	}
	// Sticky: a request in the kept part of the lane stays on relay at
	// every larger factor.
	for i := 0; i < 2000; i++ {
		f := features(i)
		small := Build(snap.Scenes["lanes"], f, health{factor: map[string]float64{"relay": 0.25}}, now)
		big := Build(snap.Scenes["lanes"], f, health{factor: map[string]float64{"relay": 0.5}}, now)
		if len(small.Stages[0].Order) == 1 && small.Stages[0].Order[0].Target.Name == "relay" &&
			big.Stages[0].Order[0].Target.Name != "relay" {
			t.Fatal("raising the share must not move requests off the lane")
		}
	}
	open := Build(snap.Scenes["lanes"], features(3), health{open: map[string]bool{"relay": true}}, now)
	if len(open.Stages[0].Order) == 1 && open.Stages[0].Order[0].Target.Name != "quota" {
		t.Fatalf("open lane order = %v", open.Stages[0].Order)
	}
}

func TestScheduleOverridesWeightsInBusyHours(t *testing.T) {
	snap := load(t)
	scene := snap.Scenes["busy"]
	tokyo, _ := time.LoadLocation("Asia/Tokyo")
	cases := []struct {
		at   time.Time
		want string
	}{
		{time.Date(2026, 12, 18, 19, 0, 0, 0, tokyo), "quota"}, // Friday evening
		{time.Date(2026, 12, 19, 1, 30, 0, 0, tokyo), "quota"}, // Friday's window after midnight
		{time.Date(2026, 12, 19, 2, 0, 0, 0, tokyo), "relay"},  // window ended
		{time.Date(2026, 12, 17, 19, 0, 0, 0, tokyo), "relay"}, // Thursday
		{time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC), "quota"},
	}
	for _, c := range cases {
		p := Build(scene, features(1), health{}, c.at)
		if got := p.Stages[0].Order[0].Target.Name; got != c.want {
			t.Errorf("%s: first = %s, want %s (schedules %v)", c.at, got, c.want, p.Schedules)
		}
	}
}

func TestVariantsSplitDefaultChain(t *testing.T) {
	snap := load(t)
	scene := snap.Scenes["ab"]
	const n = 40000
	canary := 0
	for i := 0; i < n; i++ {
		p := Build(scene, features(i), health{}, time.Now())
		if p.Variant == "canary" {
			canary++
			if p.Stages[0].Order[0].Target.Name != "canary" {
				t.Fatal("variant must use its chain")
			}
		}
	}
	if !near(canary, n/8, n) {
		t.Fatalf("canary share = %d/%d, want 12.5%%", canary, n)
	}
	for i := 0; i < 200; i++ {
		f := features(i)
		f.Model = "pinned"
		if p := Build(scene, f, health{}, time.Now()); p.Variant != "" || p.Rule != "pinned" {
			t.Fatal("a rule chain is not split by variants")
		}
	}
}
