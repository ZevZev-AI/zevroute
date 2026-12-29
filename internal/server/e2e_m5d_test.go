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
  pgs: {dialect: plain-stream, base_url: "{{MOCK}}", credentials: [{ref: "env://ZR_T_GM"}]}
  pnd: {dialect: openai-ndjson, base_url: "{{MOCK}}/v1"}
targets:
  red:  {provider: pm, model: m-red, preprocess: {pipelines: [pii]}}
  trm:  {provider: pm, model: m-trm, preprocess: {pipelines: [pii, tiny]}}
  raw:  {provider: pm, model: m-raw, capabilities: {tools: true}}
  ds:   {provider: pds, model: ds-chat}
  zp:   {provider: pzp, model: glm-x}
  gen:  {provider: pgn, model: g-1, capabilities: {tools: true}}
  gst:  {provider: pgs, model: g-2}
  nd:   {provider: pnd, model: m-nd}
dialects:
  plain-stream:
    extends: plain-api
    request:
      - {op: copy, from: "$.zr_input.stream", to: "$.stream"}
    stream:
      format: ndjson
      text: "$.delta.text"
      finish_reason: "$.stop"
      usage: {input: "$.meter.in", output: "$.meter.out"}
      done_when: "event.done == true"
  openai-ndjson:
    extends: openai
    stream: {format: ndjson}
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
  generic-stream:
    budget_ms: 3000
    chain:
      - {name: s1, pick: ordered, candidates: [{target: gst}, {target: raw}]}
  ndjson:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: nd}]}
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

	// plain-api declares no stream paths: the target is ineligible, not tried.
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

// sseData returns the data payloads of an SSE body, without [DONE].
func sseData(body string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		if d, ok := strings.CutPrefix(line, "data: "); ok && d != "[DONE]" {
			out = append(out, d)
		}
	}
	return out
}

// streamedText joins the delta content of chat.completion chunks.
func streamedText(t *testing.T, body string) (string, map[string]any) {
	t.Helper()
	var text string
	var last map[string]any
	for _, d := range sseData(body) {
		c := decode(t, []byte(d))
		last = c
		if ch, _ := c["choices"].([]any); len(ch) > 0 {
			if s, ok := ch[0].(map[string]any)["delta"].(map[string]any)["content"].(string); ok {
				text += s
			}
		}
	}
	return text, last
}

func TestGenericJSONStreamsNDJSON(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), m5dTmpl)
	r := h.call("generic-stream", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	expect(t, r, 200, "gst", "none")
	text, last := streamedText(t, r.body)
	if text != "generic g-2: hi[0]generic g-2: hi[1]generic g-2: hi[2]" || !strings.HasSuffix(strings.TrimSpace(r.body), "data: [DONE]") {
		t.Fatalf("stream = %s", r.body)
	}
	if get(t, last, "choices", 0, "finish_reason") != "stop" || get(t, last, "usage", "prompt_tokens") != 7.0 || get(t, last, "usage", "completion_tokens") != 3.0 {
		t.Fatalf("last chunk = %v", last)
	}
	if up := decode(t, h.mock.LastBody("g-2")); up["stream"] != true {
		t.Fatalf("upstream body = %s", h.mock.LastBody("g-2"))
	}
	if got := h.mock.LastHeader("g-2").Get("Accept"); got != "application/x-ndjson" {
		t.Fatalf("accept = %q", got)
	}
	// Without stream the same dialect answers from the response paths.
	r = h.call("generic-stream", `{"messages":[{"role":"user","content":"hi"}]}`)
	expect(t, r, 200, "gst", "none")
	if get(t, decode(t, []byte(r.body)), "choices", 0, "message", "content") != "generic g-2: hi" {
		t.Fatalf("answer = %s", r.body)
	}

	// A stream that ends before done_when is broken once committed.
	h.mock.Set("g-2", mockupstream.Behavior{StreamRaw: `{"delta":{"text":"par"},"done":false}` + "\n" + `{"delta":{"text":"tial"}}`})
	r = h.call("generic-stream", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if text, last := streamedText(t, r.body); r.status != 200 || text != "partial" || get(t, last, "error", "code") != "stream_broken" {
		t.Fatalf("truncated stream = %d %s %+v", r.status, r.body, r.trace.Attempts)
	}
	if r.trace.Attempts[0].Outcome != "stream_broken" {
		t.Fatalf("trace = %s", outcomes(r.trace))
	}
	// Garbage instead of JSON is invalid output and falls back.
	h.mock.Set("g-2", mockupstream.Behavior{StreamRaw: "not json\n"})
	r = h.call("generic-stream", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	expect(t, r, 200, "raw", "")
	if got := outcomes(r.trace); got != "gst:invalid_output raw:ok" || r.trace.Attempts[0].Reason != "malformed_event" {
		t.Fatalf("trace = %s %+v", got, r.trace.Attempts[0])
	}
	// An error event before any text falls back (and cools the only key).
	h.mock.Set("g-2", mockupstream.Behavior{StreamRaw: `{"error":{"message":"rate limit exceeded"}}` + "\n"})
	r = h.call("generic-stream", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	expect(t, r, 200, "raw", "")
	if got := outcomes(r.trace); got != "gst:overloaded raw:ok" || r.trace.Attempts[0].Reason != "stream_error_event" {
		t.Fatalf("trace = %s %+v", got, r.trace.Attempts[0])
	}
}

func TestFamilyStreamOverNDJSON(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), m5dTmpl)
	h.mock.Set("m-nd", mockupstream.Behavior{NDJSON: true, Content: "nd"})
	r := h.call("ndjson", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	expect(t, r, 200, "nd", "none")
	if text, _ := streamedText(t, r.body); text != "nd[0]nd[1]nd[2]" {
		t.Fatalf("stream = %s", r.body)
	}
	// An SSE answer to an ndjson dialect is not the declared framing.
	h.mock.Set("m-nd", mockupstream.Behavior{})
	r = h.call("ndjson", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if r.status == 200 || r.trace.Attempts[0].Reason != "not_event_stream" {
		t.Fatalf("sse answer = %d %s", r.status, outcomes(r.trace))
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
