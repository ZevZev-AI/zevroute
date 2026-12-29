package server_test

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const schemaTmpl = `
schema_version: 1
defaults: {min_start_ms: 50}
providers:
  ps1: {dialect: openai, base_url: "{{MOCK}}/v1"}
  ps2: {dialect: openai, base_url: "{{MOCK}}/v1"}
  psg: {dialect: lowered-gemini, base_url: "{{MOCK}}/v1beta", credentials: [{ref: "env://ZR_T_GM"}]}
  psj: {dialect: lowered-gemini-json, base_url: "{{MOCK}}/v1beta", credentials: [{ref: "env://ZR_T_GM"}]}
dialects:
  lowered-gemini:
    extends: gemini
    schema_lowering: {field: responseSchema, ops: [drop_unique_items, nullable_union, numeric_enum_to_range]}
  lowered-gemini-json:
    extends: gemini
    schema_lowering: {ops: [drop_unique_items]}
targets:
  s1: {provider: ps1, model: m-s1, capabilities: {json: true}}
  s2: {provider: ps2, model: m-s2, capabilities: {json: true}}
  sg: {provider: psg, model: gem-s, capabilities: {json: true}}
  sj: {provider: psj, model: gem-j, capabilities: {json: true}}
scenes:
  enforce:
    budget_ms: 3000
    output: {schema: enforce, max_errors: 2}
    chain:
      - {name: first, candidates: [{target: s1}]}
      - {name: second, candidates: [{target: s2}]}
  observe:
    budget_ms: 3000
    output: {schema: observe}
    chain:
      - {name: first, candidates: [{target: s1}]}
      - {name: second, candidates: [{target: s2}]}
  lowered:
    budget_ms: 3000
    output: {schema: enforce}
    chain:
      - {name: g, candidates: [{target: sg}]}
  shadowed:
    budget_ms: 3000
    output: {schema: enforce}
    shadow:
      - {name: cand, target: s2, percent: 100}
    chain:
      - {name: first, candidates: [{target: s1}]}
  lowered-json:
    budget_ms: 3000
    chain:
      - {name: g, candidates: [{target: sj}]}
`

const schemaReq = `{"messages":[{"role":"user","content":"who"}],
 "response_format":{"type":"json_schema","json_schema":{"name":"person","strict":true,"schema":
  {"type":"object","required":["name","age"],"properties":{"name":{"type":"string"},
   "age":{"type":"integer"},"nick":{"type":["string","null"]},
   "tags":{"type":"array","items":{"type":"string"},"uniqueItems":true},
   "level":{"enum":[1,2,3]}}}}}}`

func TestOutputSchemaEnforce(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), schemaTmpl)
	h.mock.Set("m-s1", mockupstream.Behavior{Content: `{"name":"secret-name"}`})
	h.mock.Set("m-s2", mockupstream.Behavior{Content: `{"name":"b","age":3}`})

	r := h.call("enforce", schemaReq)
	expect(t, r, 200, "s2", "")
	if got := outcomes(r.trace); got != "s1:schema_mismatch s2:ok" {
		t.Fatalf("trace = %s", got)
	}
	a := r.trace.Attempts[0]
	if a.Reason != "schema_mismatch" || a.Schema == nil || a.Schema.Result != "mismatch" ||
		len(a.Schema.Errors) != 1 || a.Schema.Errors[0].Keyword != "required" || a.Schema.Errors[0].Missing[0] != "age" {
		t.Fatalf("attempt = %+v schema=%+v", a, a.Schema)
	}
	if ok := r.trace.Attempts[1].Schema; ok == nil || ok.Result != "ok" {
		t.Fatalf("second attempt schema = %+v", ok)
	}
	m := h.exec.Metrics
	if v := testutil.ToFloat64(m.OutputSchema.WithLabelValues("enforce", "s1", "mismatch")); v != 1 {
		t.Fatalf("mismatch metric = %v", v)
	}
	if v := testutil.ToFloat64(m.Attempts.WithLabelValues("enforce", "first", "s1", "schema_mismatch")); v != 1 {
		t.Fatalf("attempt metric = %v", v)
	}

	// Not JSON at all also falls back under enforce.
	h.mock.Set("m-s1", mockupstream.Behavior{Content: "sure, here you go"})
	r = h.call("enforce", schemaReq)
	expect(t, r, 200, "s2", "")
	if a := r.trace.Attempts[0]; a.Outcome != "schema_mismatch" || a.Reason != "schema_not_json" {
		t.Fatalf("attempt = %+v", a)
	}

	// Every candidate mismatching ends with 502.
	h.mock.Set("m-s2", mockupstream.Behavior{Content: `{"name":1,"age":"x"}`})
	r = h.call("enforce", schemaReq)
	if r.status != 502 || !strings.Contains(r.body, "schema_mismatch") {
		t.Fatalf("status %d body %s", r.status, r.body)
	}
	if s := r.trace.Attempts[1].Schema; s == nil || len(s.Errors) != 2 {
		t.Fatalf("max_errors: %+v", s)
	}

	// Streams are not checked; the attempt records why.
	h.mock.Set("m-s1", mockupstream.Behavior{Content: `{"name":"a"}`, StreamChunks: 2})
	r = h.call("enforce", strings.Replace(schemaReq, `"messages"`, `"stream":true,"messages"`, 1))
	if r.status != 200 || r.header.Get("X-ZR-Target") != "s1" {
		t.Fatalf("stream status %d target %s", r.status, r.header.Get("X-ZR-Target"))
	}
	if s := r.trace.Attempts[0].Schema; s == nil || s.Result != "skipped" || s.Reason != "stream" {
		t.Fatalf("stream schema = %+v", s)
	}

	// Requests without a schema are untouched.
	h.mock.Set("m-s1", mockupstream.Behavior{Content: "plain"})
	r = h.call("enforce", text)
	expect(t, r, 200, "s1", "")
	if r.trace.Attempts[0].Schema != nil {
		t.Fatalf("schema-less request checked: %+v", r.trace.Attempts[0].Schema)
	}
}

func TestOutputSchemaObserve(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), schemaTmpl)
	h.mock.Set("m-s1", mockupstream.Behavior{Content: `{"name":"a"}`})
	r := h.call("observe", schemaReq)
	expect(t, r, 200, "s1", "")
	if a := r.trace.Attempts[0]; a.Outcome != "ok" || a.Schema == nil || a.Schema.Result != "mismatch" {
		t.Fatalf("attempt = %+v", a)
	}
	if !strings.Contains(r.body, `{\"name\":\"a\"}`) {
		t.Fatalf("observe changed the answer: %s", r.body)
	}
	if v := testutil.ToFloat64(h.exec.Metrics.OutputSchema.WithLabelValues("observe", "s1", "mismatch")); v != 1 {
		t.Fatalf("metric = %v", v)
	}

	// A schema the gateway cannot compile is recorded, not enforced.
	bad := strings.Replace(schemaReq, `"type":"object"`, `"type":"object","$ref":"https://example.com/x.json"`, 1)
	r = h.call("observe", bad)
	expect(t, r, 200, "s1", "")
	if s := r.trace.Attempts[0].Schema; s == nil || s.Result != "unsupported" {
		t.Fatalf("unsupported = %+v", s)
	}
}

func TestOutputSchemaLowering(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), schemaTmpl)
	// The upstream sees the lowered schema in responseSchema; the answer is
	// still checked against the caller's schema (tags must be unique).
	h.mock.Set("gem-s", mockupstream.Behavior{Content: `{"name":"a","age":1,"tags":["x","x"]}`})
	r := h.call("lowered", schemaReq)
	if r.status != 502 {
		t.Fatalf("status %d body %s", r.status, r.body)
	}
	if s := r.trace.Attempts[0].Schema; s == nil || s.Errors[0].Keyword != "uniqueItems" {
		t.Fatalf("schema = %+v", s)
	}
	b := decode(t, h.mock.LastBody("gem-s"))
	gen := get(t, b, "generationConfig").(map[string]any)
	if gen["responseJsonSchema"] != nil {
		t.Fatalf("schema sent in responseJsonSchema: %v", gen)
	}
	props := get(t, gen, "responseSchema", "properties").(map[string]any)
	if n := props["nick"].(map[string]any); n["type"] != "string" || n["nullable"] != true {
		t.Fatalf("nick = %v", n)
	}
	if tg := props["tags"].(map[string]any); tg["uniqueItems"] != nil {
		t.Fatalf("tags = %v", tg)
	}
	if lv := props["level"].(map[string]any); lv["enum"] != nil || lv["maximum"] != 3.0 {
		t.Fatalf("level = %v", lv)
	}

	// additionalProperties forces responseJsonSchema.
	ap := strings.Replace(schemaReq, `"type":"object","required"`, `"type":"object","additionalProperties":false,"required"`, 1)
	h.mock.Set("gem-s", mockupstream.Behavior{Content: `{"name":"a","age":1}`})
	expect(t, h.call("lowered", ap), 200, "sg", "")
	gen = get(t, decode(t, h.mock.LastBody("gem-s")), "generationConfig").(map[string]any)
	if gen["responseSchema"] != nil || gen["responseJsonSchema"] == nil {
		t.Fatalf("additionalProperties schema went to %v", gen)
	}

	// Default field: responseJsonSchema, lowered, no output check configured.
	h.mock.Set("gem-j", mockupstream.Behavior{Content: `{"name":"a"}`})
	r = h.call("lowered-json", schemaReq)
	expect(t, r, 200, "sj", "")
	tags := get(t, decode(t, h.mock.LastBody("gem-j")), "generationConfig", "responseJsonSchema", "properties", "tags").(map[string]any)
	if tags["uniqueItems"] != nil || r.trace.Attempts[0].Schema != nil {
		t.Fatalf("tags = %v schema=%+v", tags, r.trace.Attempts[0].Schema)
	}
}

func TestOutputSchemaShadow(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), schemaTmpl)
	h.mock.Set("m-s1", mockupstream.Behavior{Content: `{"name":"a","age":1}`})
	h.mock.Set("m-s2", mockupstream.Behavior{Content: `{"name":"a"}`})
	expect(t, h.call("shadowed", schemaReq, "X-ZR-Request-Id", "sch-1"), 200, "s1", "none")
	tr := h.shadowTrace("sch-1", "cand")
	if tr.Shadow.Agreement != "primary_only" || tr.Result != "schema_mismatch" {
		t.Fatalf("shadow = %+v result=%s", tr.Shadow, tr.Result)
	}
	if s := tr.Attempts[0].Schema; s == nil || s.Result != "mismatch" || s.Errors[0].Missing[0] != "age" {
		t.Fatalf("shadow schema = %+v", s)
	}
}
