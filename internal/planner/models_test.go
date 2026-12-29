package planner

import (
	"strings"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

const modelsDoc = `
schema_version: 1
providers:
  official: {dialect: openai, base_url: "https://official.example.com/v1"}
  relay:    {dialect: openai, base_url: "https://relay.example.com/v1"}
targets:
  flash@official: {provider: official, model: flash}
  flash@relay:    {provider: relay, model: flash}
  pro@official:   {provider: official, model: pro}
model_rules:
  - {model: "flash-3.8", targets: ["flash@official"]}
  - {model: "flash-*", targets: ["flash@*"]}
unknown_model: {targets: ["*@official"]}
scenes:
  s:
    budget_ms: 1000
    chain:
      - {name: s1, pick: ordered, candidates: [{target: flash@relay}, {target: flash@official}, {target: pro@official}]}
`

func planFor(t *testing.T, snap *config.Snapshot, model string) (order []string, skipped map[string]string) {
	t.Helper()
	p := BuildEnv(snap.Scenes["s"], request.Features{Model: model, Modalities: map[string]bool{"text": true}}, Env{Health: health{}}, time.Now())
	skipped = map[string]string{}
	for _, st := range p.Stages {
		for _, a := range st.Order {
			order = append(order, a.Target.Name)
		}
		for _, sk := range st.Skipped {
			skipped[sk.Target] = sk.Reason
		}
	}
	return order, skipped
}

func TestModelRules(t *testing.T) {
	snap, err := config.Load([]byte(modelsDoc), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		model, order string
		skips        map[string]string
	}{
		// The first matching rule wins: flash-3.8 only on the official target.
		{"flash-3.8", "flash@official", map[string]string{"flash@relay": "ineligible:model_rule", "pro@official": "ineligible:model_rule"}},
		{"flash-3.9", "flash@relay flash@official", map[string]string{"pro@official": "ineligible:model_rule"}},
		// A model no rule names stays on the official provider.
		{"new-model", "flash@official pro@official", map[string]string{"flash@relay": "ineligible:unknown_model"}},
		// Requests without a model are not restricted.
		{"", "flash@relay flash@official pro@official", map[string]string{}},
	}
	for _, c := range cases {
		order, skipped := planFor(t, snap, c.model)
		if strings.Join(order, " ") != c.order {
			t.Errorf("%q: order = %v, want %s", c.model, order, c.order)
		}
		for target, reason := range c.skips {
			if skipped[target] != reason {
				t.Errorf("%q: %s skipped for %q, want %q", c.model, target, skipped[target], reason)
			}
		}
	}

	// Without unknown_model, unknown models are unrestricted.
	snap, err = config.Load([]byte(strings.Replace(modelsDoc, "unknown_model: {targets: [\"*@official\"]}\n", "", 1)), "r", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	if order, _ := planFor(t, snap, "new-model"); len(order) != 3 {
		t.Fatalf("unrestricted unknown model: %v", order)
	}
}

func TestModelRulesRejected(t *testing.T) {
	for name, c := range map[string]struct{ from, to, want string }{
		"no target":  {`targets: ["flash@official"]`, `targets: ["flash@nowhere"]`, `"flash@nowhere" matches no target`},
		"empty":      {`targets: ["flash@official"]`, `targets: []`, "targets is required"},
		"no model":   {`model: "flash-3.8", `, ``, "model is required"},
		"bad glob":   {`model: "flash-3.8"`, `model: "["`, "bad model glob"},
		"duplicate":  {`model: "flash-*"`, `model: "FLASH-3.8"`, "already ruled"},
		"bad target": {`["*@official"]`, `["["]`, "bad target glob"},
	} {
		doc := strings.Replace(modelsDoc, c.from, c.to, 1)
		if _, err := config.Load([]byte(doc), "r", 1, "test"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}
