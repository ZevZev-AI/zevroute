package server_test

import (
	"math"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/internal/shadow"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const shadowCompareTmpl = `
schema_version: 1
providers:
  pm: {dialect: openai, base_url: "{{MOCK}}/v1"}
targets:
  prim: {provider: pm, model: m-prim}
  cand: {provider: pm, model: m-cand}
  emb:  {provider: pm, model: m-emb, capabilities: {embedding: true}}
scenes:
  cmp:
    budget_ms: 3000
    shadow:
      - name: fields
        target: cand
        percent: 100
        compare:
          fields: ["$.label", "$.score", "$.tags[*]", "$.absent"]
          similarity: {target: emb}
    chain:
      - {name: s1, candidates: [{target: prim}]}
  cmp-concurrent:
    budget_ms: 3000
    shadow:
      - {name: conc, target: cand, percent: 100, mode: concurrent, compare: {fields: ["$.label"]}}
    chain:
      - {name: s1, candidates: [{target: prim}]}
`

func TestShadowComparesFieldsAndSimilarity(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), shadowCompareTmpl)
	const primary = `{"label":"spam","score":0.9,"tags":["a","b"]}`
	const cand = `{"label":"spam","score":0.7,"tags":["a","b"]}`
	h.mock.Set("m-prim", mockupstream.Behavior{Content: primary})
	h.mock.Set("m-cand", mockupstream.Behavior{Content: "```json\n" + cand + "\n```"})
	r := h.call("cmp", text, "X-ZR-Request-Id", "cmp-1")
	expect(t, r, 200, "prim", "none")
	sh := h.shadowTrace("cmp-1", "fields").Shadow
	want := map[string]string{"$.label": "match", "$.score": "mismatch", "$.tags[*]": "match", "$.absent": "missing"}
	for f, v := range want {
		if sh.Fields[f] != v {
			t.Errorf("field %s = %q, want %q (all: %v)", f, sh.Fields[f], v, sh.Fields)
		}
		if testutil.ToFloat64(h.exec.Metrics.ShadowFields.WithLabelValues("cmp", "fields", "cand", f, v)) != 1 {
			t.Errorf("field metric %s/%s not counted", f, v)
		}
	}
	// The mock embeds input i as [i+1, len(text), 0.5, 0.5].
	candText := "```json\n" + cand + "\n```"
	exp, _ := shadow.Cosine([]float64{1, float64(len(primary)), .5, .5}, []float64{2, float64(len(candText)), .5, .5})
	if sh.Similarity == nil || math.Abs(*sh.Similarity-exp) > 1e-9 {
		t.Fatalf("similarity = %v, want %v", sh.Similarity, exp)
	}
	if h.mock.Calls("m-emb") != 1 {
		t.Fatalf("embedding calls = %d", h.mock.Calls("m-emb"))
	}
	if testutil.CollectAndCount(h.exec.Metrics.ShadowSimilar) != 1 {
		t.Fatal("similarity not observed")
	}

	// Prose on one side: every field is not_json. A failing embedding
	// target is counted and leaves no similarity.
	h.mock.Set("m-cand", mockupstream.Behavior{Content: "it is spam"})
	h.mock.Set("m-emb", mockupstream.Behavior{Status: 500})
	expect(t, h.call("cmp", text, "X-ZR-Request-Id", "cmp-2"), 200, "prim", "none")
	sh = h.shadowTrace("cmp-2", "fields").Shadow
	if sh.Fields["$.label"] != "not_json" || sh.Fields["$.score"] != "not_json" || sh.Similarity != nil {
		t.Fatalf("prose shadow = %+v", sh)
	}
	waitFor(t, func() bool { return shadowCount(h, "cmp", "fields", "cand", "similarity_failed") == 1 })

	// A failed shadow call is not compared at all.
	h.mock.Set("m-cand", mockupstream.Behavior{Status: 500})
	expect(t, h.call("cmp", text, "X-ZR-Request-Id", "cmp-3"), 200, "prim", "none")
	if sh = h.shadowTrace("cmp-3", "fields").Shadow; sh.Fields != nil || sh.Similarity != nil {
		t.Fatalf("failed shadow compared: %+v", sh)
	}
}

func TestConcurrentShadowComparesFields(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), shadowCompareTmpl)
	h.mock.Set("m-prim", mockupstream.Behavior{Content: `{"label":"ham"}`, DelayMS: 100})
	h.mock.Set("m-cand", mockupstream.Behavior{Content: `{"label":"spam"}`})
	start := time.Now()
	expect(t, h.call("cmp-concurrent", text, "X-ZR-Request-Id", "cmp-c"), 200, "prim", "none")
	tr := h.shadowTrace("cmp-c", "conc")
	if !tr.Time.Before(start.Add(80*time.Millisecond)) || tr.Shadow.Fields["$.label"] != "mismatch" {
		t.Fatalf("concurrent shadow = %+v (started %v)", tr.Shadow, tr.Time.Sub(start))
	}
}
