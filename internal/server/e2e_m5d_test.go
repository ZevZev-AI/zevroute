package server_test

import (
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const m5dTmpl = `
schema_version: 1
preprocessors:
  pii:  {kind: text, redact: {builtins: [email, phone], patterns: [{name: order, regex: "ORD-[0-9]{6}"}]}}
  tiny: {kind: text, trim: {max_chars: 100}}
providers:
  pm:  {dialect: openai, base_url: "{{MOCK}}/v1"}
  pds: {dialect: deepseek, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_T_A1", alias: k1}, {ref: "env://ZR_T_A2", alias: k2}]}
  pzp: {dialect: zhipu, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_T_A1"}]}
  pgn: {dialect: plain-api, base_url: "{{MOCK}}", credentials: [{ref: "env://ZR_T_GM"}]}
targets:
  red:  {provider: pm, model: m-red, preprocess: {pipelines: [pii]}}
  trm:  {provider: pm, model: m-trm, preprocess: {pipelines: [pii, tiny]}}
  raw:  {provider: pm, model: m-raw, capabilities: {tools: true}}
  ds:   {provider: pds, model: ds-chat}
  zp:   {provider: pzp, model: glm-x}
  gen:  {provider: pgn, model: g-1, capabilities: {tools: true}}
dialects:
  plain-api:
    family: generic_json
    endpoint: {path: "/generic/{model}"}
    request:
      - {op: copy, from: "$.zr_input.prompt", to: "$.input.prompt"}
      - {op: copy, from: "$.zr_input.system", to: "$.input.system"}
      - {op: set, path: "$.options.source", value: "zevroute"}
    response:
      text: "$.output.segments[*].text"
      finish_reason: "$.output.stop"
      finish_map: {END: stop}
      usage: {input: "$.meter.in", output: "$.meter.out"}
scenes:
  redact:
    budget_ms: 3000
    shadow:
      - {name: eval-red, target: red, percent: 100}
    chain:
      - {name: s1, candidates: [{target: raw}]}
  redact-primary:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: red}]}
  trim:
    budget_ms: 3000
    chain:
      - {name: s1, pick: ordered, candidates: [{target: trm}, {target: raw}]}
  deepseek:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: ds}]}
  zhipu:
    budget_ms: 3000
    on_content_filter: next
    chain:
      - {name: s1, pick: ordered, candidates: [{target: zp}, {target: raw}]}
  generic:
    budget_ms: 3000
    chain:
      - {name: s1, pick: ordered, candidates: [{target: gen}, {target: raw}]}
`

const piiBody = `{"messages":[{"role":"system","content":"ops@corp.example runs this"},{"role":"user","content":"I am li@mail.example, phone 13812345678, order ORD-123456"}]}`

func TestTextRedactionReachesUpstream(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), m5dTmpl)
	r := h.call("redact-primary", piiBody)
	expect(t, r, 200, "red", "none")
	got := string(h.mock.LastBody("m-red"))
	// Every role is redacted by default, system prompts included.
	if !strings.Contains(got, "I am [email], phone [phone], order [order]") || !strings.Contains(got, "[email] runs this") {
		t.Fatalf("upstream body = %s", got)
	}
}

func TestShadowCallIsRedacted(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), m5dTmpl)
	r := h.call("redact", piiBody, "X-ZR-Request-Id", "m5d-sh")
	expect(t, r, 200, "raw", "none")
	if tr := h.shadowTrace("m5d-sh", "eval-red"); !tr.Shadow.Result.OK {
		t.Fatalf("shadow = %+v", tr.Shadow)
	}
	if got := string(h.mock.LastBody("m-raw")); !strings.Contains(got, "li@mail.example") {
		t.Fatalf("primary body = %s", got)
	}
	if got := string(h.mock.LastBody("m-red")); strings.Contains(got, "li@mail.example") || !strings.Contains(got, "[email]") {
		t.Fatalf("shadow body = %s", got)
	}
}

func TestTrimFailureFallsThrough(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), m5dTmpl)
	// Fits after trimming: the oldest turn is dropped, the target answers.
	long := strings.Repeat("a", 95)
	body := `{"messages":[{"role":"user","content":"` + long + `"},{"role":"assistant","content":"ok"},{"role":"user","content":"mail x@y.io"}]}`
	r := h.call("trim", body)
	expect(t, r, 200, "trm", "none")
	if got := string(h.mock.LastBody("m-trm")); strings.Contains(got, long) || !strings.Contains(got, "mail [email]") {
		t.Fatalf("trimmed body = %s", got)
	}
	// Too large even after trimming: the target is skipped, not sent.
	huge := `{"messages":[{"role":"user","content":"` + strings.Repeat("b", 300) + `"}]}`
	r = h.call("trim", huge)
	expect(t, r, 200, "raw", "L2")
	if got := outcomes(r.trace); got != "trm:skipped(preprocess_failed) raw:ok" || h.mock.Calls("m-trm") != 1 {
		t.Fatalf("trace = %s, trm calls = %d", got, h.mock.Calls("m-trm"))
	}
}

func TestGenericJSONDialect(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), m5dTmpl)
	r := h.call("generic", `{"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello"}]}`)
	expect(t, r, 200, "gen", "none")
	b := decode(t, []byte(r.body))
	if get(t, b, "choices", 0, "message", "content") != "generic g-1: hello" ||
		get(t, b, "choices", 0, "finish_reason") != "stop" ||
		get(t, b, "usage", "prompt_tokens") != 7.0 || get(t, b, "usage", "completion_tokens") != 3.0 {
		t.Fatalf("answer = %s", r.body)
	}
	up := decode(t, h.mock.LastBody("g-1"))
	if get(t, up, "input", "system") != "be brief" || get(t, up, "options", "source") != "zevroute" || up["messages"] != nil || up["model"] != nil {
		t.Fatalf("upstream body = %s", h.mock.LastBody("g-1"))
	}
	if got := h.mock.LastHeader("g-1").Get("Authorization"); got != "Bearer gemini-key" {
		t.Fatalf("auth = %q", got)
	}

	// generic_json does not stream: the target is ineligible, not tried.
	r = h.call("generic", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	expect(t, r, 200, "raw", "L2")
	if h.mock.Calls("g-1") != 1 || r.trace.Attempts[0].Reason != "ineligible:stream" {
		t.Fatalf("trace = %+v", r.trace.Attempts)
	}
	// Nor tools, even when the target claims the capability.
	r = h.call("generic", `{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}`)
	expect(t, r, 200, "raw", "L2")
	if got := outcomes(r.trace); got != "gen:skipped(ineligible:tools) raw:ok" {
		t.Fatalf("trace = %s", got)
	}

}

func TestDeepSeekExhaustedKeyRotates(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), m5dTmpl)
	h.mock.Set("ds-chat", mockupstream.Behavior{
		KeyStatus: map[string]int{"secret-key-one": 402},
		ErrorBody: `{"error":{"message":"Insufficient Balance","type":"unknown_error"}}`,
	})
	r := h.call("deepseek", text)
	expect(t, r, 200, "ds", "L3")
	if a := r.trace.Attempts[0]; a.Key != "k1" || a.Reason != "key_exhausted" {
		t.Fatalf("first attempt = %+v", a)
	}
	// Key one cools for an hour.
	r = h.call("deepseek", text)
	expect(t, r, 200, "ds", "none")
	if got := h.mock.Auths("ds-chat"); got[len(got)-1] != "secret-key-two" {
		t.Fatalf("auths = %v", got)
	}
}

func TestZhipuSensitiveContentIsAFilter(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), m5dTmpl)
	h.mock.Set("glm-x", mockupstream.Behavior{
		Status:    400,
		ErrorBody: `{"error":{"code":"1301","message":"sensitive content"}}`,
	})
	r := h.call("zhipu", text)
	expect(t, r, 200, "raw", "L4")
	if a := r.trace.Attempts[0]; a.Outcome != "content_filtered" || a.Reason != "sensitive_content" {
		t.Fatalf("first attempt = %+v", a)
	}
}
