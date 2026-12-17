package planner

import (
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
)

const onboardDoc = `
schema_version: 1
providers:
  official: {dialect: openai, base_url: "http://u/v1", tags: [official], priority: 10, weight: 1}
  r1:       {dialect: openai, base_url: "http://u/v1", tags: [discount], priority: 5, weight: 50}
  r2:       {dialect: openai, base_url: "http://u/v1", tags: [discount], priority: 5, weight: 50}
  trial:    {dialect: openai, base_url: "http://u/v1", status: testing}
targets:
  o:  {provider: official, model: flash}
  a:  {provider: r1, model: flash}
  b:  {provider: r2, model: flash}
  t:  {provider: trial, model: flash}
scenes:
  s:
    budget_ms: 3000
    chain:
      - name: pool
        candidates: [{target: t}]
        select: {model: flash}
`

func TestPriorityGroupsAndStatus(t *testing.T) {
	snap, err := config.Load([]byte(onboardDoc), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	scene := snap.Scenes["s"]
	now := time.Now()
	seconds := map[string]int{}
	for i := 0; i < 2000; i++ {
		p := Build(scene, features(i), nil, now)
		st := p.Stages[0]
		got := names(st)
		if len(got) != 3 || got[0] != "o" {
			t.Fatalf("order = %v (priority 10 must lead)", got)
		}
		seconds[got[1]]++
		if skipReason(st, "t") != "provider_testing" {
			t.Fatalf("testing provider not skipped: %v", st.Skipped)
		}
	}
	// Within the priority-5 group a and b split by weight.
	if !near(seconds["a"], 1000, 2000) || !near(seconds["b"], 1000, 2000) {
		t.Fatalf("group split = %v", seconds)
	}
}
