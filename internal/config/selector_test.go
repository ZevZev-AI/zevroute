package config

import (
	"strings"
	"testing"
)

const selectorDoc = `
schema_version: 1
providers:
  offi: {dialect: openai, base_url: "http://u/v1", tags: [official], priority: 10}
  r1:   {dialect: openai, base_url: "http://u/v1", tags: [discount], weight: 60}
  r2:   {dialect: openai, base_url: "http://u/v1", tags: [discount], weight: 40, status: enabled}
  new:  {dialect: openai, base_url: "http://u/v1", tags: [discount], weight: 50, status: canary}
  test: {dialect: openai, base_url: "http://u/v1", tags: [discount], status: testing}
  gone: {dialect: openai, base_url: "http://u/v1", tags: [discount], status: disabled}
targets:
  off-flash:  {provider: offi, model: flash-3}
  r1-flash:   {provider: r1, model: flash-3}
  r2-flash:   {provider: r2, model: flash-3}
  r2-pro:     {provider: r2, model: pro-3}
  new-flash:  {provider: new, model: flash-3}
  test-flash: {provider: test, model: flash-3}
  gone-flash: {provider: gone, model: flash-3}
  x-flash:    {provider: r1, model: flash-3, tags: [experimental]}
scenes:
  s:
    budget_ms: 3000
    chain:
      - name: discount
        select: {model: flash-3, tags: [discount]}
        weights: {x-flash: 5}
      - name: any
        candidates: [{target: r2-pro}]
        select: {model: "flash-*"}
`

func TestSelectorExpansion(t *testing.T) {
	snap, err := Load([]byte(selectorDoc), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	st := snap.Scenes["s"].Chain[0]
	got := map[string]int{}
	for _, c := range st.Candidates {
		got[c.Target.Name] = c.Weight
		if !c.Selected {
			t.Fatal("selected flag missing")
		}
	}
	// testing/disabled excluded; canary new capped to 5% of 105 normal
	// weight units (scaled by 100): 5/95*10500 = 552.
	want := map[string]int{"r1-flash": 6000, "r2-flash": 4000, "x-flash": 500, "new-flash": 552}
	if len(got) != len(want) {
		t.Fatalf("candidates = %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s weight = %d, want %d (all: %v)", k, got[k], v, got)
		}
	}
	share := float64(got["new-flash"]) / float64(got["r1-flash"]+got["r2-flash"]+got["x-flash"]+got["new-flash"])
	if share > 0.0501 || share < 0.049 {
		t.Fatalf("canary share = %.4f", share)
	}

	// Mixed explicit + select: explicit stays, selector adds the rest; the
	// high-priority provider sorts first.
	any := snap.Scenes["s"].Chain[1]
	if any.Candidates[0].Target.Name != "r2-pro" {
		t.Fatalf("explicit candidate moved: %v", any.Candidates[0].Target.Name)
	}
	if any.Candidates[1].Target.Name != "off-flash" || any.Candidates[1].Priority != 10 {
		t.Fatalf("priority order: %s/%d", any.Candidates[1].Target.Name, any.Candidates[1].Priority)
	}
}

func TestSelectorRejections(t *testing.T) {
	cases := map[string]struct{ from, to, want string }{
		"bad status":     {`status: canary}`, `status: live}`, "status must be one of"},
		"bad tag":        {`tags: [official]`, `tags: ["Bad Tag"]`, "invalid tag"},
		"select testing": {`select: {model: flash-3, tags: [discount]}`, `select: {status: [testing]}`, "does not receive live traffic"},
		"lane select":    {"- name: discount\n", "- name: discount\n        pick: lane\n        default: skip\n", "not supported with pick: lane"},
		"weights alone":  {`select: {model: "flash-*"}`, `weights: {r2-pro: 1}`, "weights only apply"},
		"unknown weight": {`weights: {x-flash: 5}`, `weights: {nope: 5}`, "unknown target"},
		"bad provider":   {`select: {model: "flash-*"}`, `select: {providers: [nope]}`, "select provider"},
	}
	for name, c := range cases {
		doc := strings.Replace(selectorDoc, c.from, c.to, 1)
		if doc == selectorDoc {
			t.Fatalf("%s: replacement did not apply", name)
		}
		_, err := Load([]byte(doc), "r", 1, "test")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}
