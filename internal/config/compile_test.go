package config

import (
	"strings"
	"testing"
)

const valid = `
schema_version: 1
providers:
  p: {dialect: openai, base_url: "https://up.example.com/v1"}
targets:
  t: {provider: p, model: m}
scenes:
  s:
    budget_ms: 1000
    chain: [{name: s1, candidates: [{target: t}]}]
`

func TestValidDocument(t *testing.T) {
	snap, err := Load([]byte(valid), "r1", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	st := snap.Scenes["s"].Chain[0]
	if st.MaxAttempts != 1 || st.MaxAttemptsPerTarget != 1 || st.MinStart.Milliseconds() != 1000 || !st.EnterOn["timeout"] {
		t.Fatalf("defaults not applied: %+v", st)
	}
}

func TestRejections(t *testing.T) {
	cases := map[string]struct{ from, to, want string }{
		"unknown field":      {"budget_ms: 1000", "budget_ms: 1000\n    surprise: 1", "unknown field"},
		"schema version":     {"schema_version: 1", "schema_version: 2", "unsupported schema_version"},
		"unknown target":     {"{target: t}", "{target: nope}", "unknown target"},
		"secret header":      {`base_url: "https://up.example.com/v1"}`, `base_url: "https://up.example.com/v1", headers: {Authorization: x}}`, "must come from credentials"},
		"userinfo url":       {"https://up.example.com", "https://u:p@up.example.com", "base_url"},
		"inline credential":  {`base_url: "https://up.example.com/v1"}`, `base_url: "https://up.example.com/v1", credentials: [{ref: "sk-plain"}]}`, "env:// or file://"},
		"guarantee > budget": {"candidates: [{target: t}]}", "candidates: [{target: t}], guarantee_ms: 5000}", "guarantee_ms exceeds"},
		"bad replay":         {"budget_ms: 1000", "budget_ms: 1000\n    replay: sometimes", "unknown replay"},
		"terminal enter_on":  {"candidates: [{target: t}]}", "candidates: [{target: t}], enter_on: [cancelled]}", "invalid outcome"},
		"lane without total": {"{name: s1, candidates: [{target: t}]}", "{name: s1, pick: lane, candidates: [{target: t, weight: 30}]}", "lane weights"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			doc := strings.Replace(valid, c.from, c.to, 1)
			if doc == valid {
				t.Fatalf("replacement did not apply")
			}
			_, err := Load([]byte(doc), "r", 1, "test")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}
