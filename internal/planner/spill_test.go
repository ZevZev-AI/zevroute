package planner

import (
	"strings"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
)

const spillDoc = `
schema_version: 1
providers:
  p: {dialect: openai, base_url: "http://u/v1"}
targets:
  a: {provider: p, model: m1}
  b: {provider: p, model: m2}
  c: {provider: p, model: m3}
  d: {provider: p, model: m4}
scenes:
  chain:
    budget_ms: 5000
    chain:
      - name: s
        spillover_max_depth: 3
        candidates:
          - {target: a, weight: 60, adaptive: true, spillover: b}
          - {target: b, weight: 20, adaptive: true, spillover: c}
          - {target: c, weight: 20, adaptive: true, spillover: d}
  one-hop:
    budget_ms: 5000
    chain:
      - name: s
        candidates:
          - {target: a, weight: 60, adaptive: true, spillover: b}
          - {target: b, weight: 20, adaptive: true, spillover: c}
          - {target: c, weight: 20}
  lane:
    budget_ms: 5000
    chain:
      - name: s
        pick: lane
        default: skip
        spillover_max_depth: 2
        candidates:
          - {target: a, weight: 40, adaptive: true, spillover: b}
          - {target: b, weight: 0, adaptive: true, spillover: c}
`

func loadSpill(t *testing.T) *config.Snapshot {
	t.Helper()
	snap, err := config.Load([]byte(spillDoc), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestSpilloverChain(t *testing.T) {
	snap := loadSpill(t)
	const n = 20000
	now := time.Now()
	half := health{factor: map[string]float64{"a": 0.5, "b": 0.5}}

	// a keeps 30 and sheds 30 to b. b keeps half of its own 20 (sheds 10
	// to c) and half of the 30 it received (passes 15 on to c).
	got := firstPicks(snap.Scenes["chain"], half, now, n)
	if !near(got["a"], n*30/100, n) || !near(got["b"], n*25/100, n) || !near(got["c"], n*45/100, n) || got["d"] != 0 {
		t.Fatalf("chain split = %v", got)
	}
	p := Build(snap.Scenes["chain"], features(1), half, now)
	var hops []string
	for _, s := range p.Stages[0].Spills {
		hops = append(hops, s.From+">"+s.To+":"+itoa(s.Weight)+"@"+itoa(s.Hop))
	}
	if strings.Join(hops, " ") != "a>b:30@1 b>c:15@2 b>c:10@1" {
		t.Fatalf("spills = %v", hops)
	}

	// The default depth keeps the old behaviour: b gets a's share whole.
	got = firstPicks(snap.Scenes["one-hop"], half, now, n)
	if !near(got["a"], n*30/100, n) || !near(got["b"], n*40/100, n) || !near(got["c"], n*30/100, n) {
		t.Fatalf("one-hop split = %v", got)
	}

	// Open breakers pass the whole share down the chain to d, which is
	// not a candidate of its own.
	open := health{open: map[string]bool{"a": true, "b": true, "c": true}}
	got = firstPicks(snap.Scenes["chain"], open, now, 2000)
	if got["d"] != 2000 {
		t.Fatalf("open chain = %v", got)
	}
	p = Build(snap.Scenes["chain"], features(1), open, now)
	if s := p.Stages[0].Spills; len(s) == 0 || s[len(s)-1].To != "d" {
		t.Fatalf("open spills = %+v", s)
	}
}

func TestSpilloverChainLane(t *testing.T) {
	snap := loadSpill(t)
	now := time.Now()
	// A shed lane request walks past b's open breaker to c.
	open := health{open: map[string]bool{"a": true, "b": true}}
	for i := 0; i < 200; i++ {
		p := Build(snap.Scenes["lane"], features(i), open, now)
		if o := p.Stages[0].Order; len(o) == 1 && o[0].Target.Name != "c" {
			t.Fatalf("lane request %d went to %s", i, o[0].Target.Name)
		}
	}
	got := firstPicks(snap.Scenes["lane"], open, now, 20000)
	if !near(got["c"], 20000*40/100, 20000) {
		t.Fatalf("lane split = %v", got)
	}
}

func TestSpilloverChainValidation(t *testing.T) {
	cases := map[string][2]string{
		"cycle":    {"{target: c, weight: 20, adaptive: true, spillover: d}", "{target: c, weight: 20, adaptive: true, spillover: a}"},
		"too long": {"spillover_max_depth: 3", "spillover_max_depth: 2"},
		"too deep": {"spillover_max_depth: 3", "spillover_max_depth: 5"},
		"default":  {"spillover_max_depth: 3", "spillover_max_depth: 0"}, // depth 1 does not check chains
	}
	for name, c := range cases {
		_, err := config.Load([]byte(strings.Replace(spillDoc, c[0], c[1], 1)), "r", 1, "test")
		want := map[string]string{"cycle": "spillover cycle", "too long": "longer than spillover_max_depth", "too deep": "spillover_max_depth must be"}[name]
		switch {
		case want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: err = %v, want %q", name, err, want)
		}
	}
}
