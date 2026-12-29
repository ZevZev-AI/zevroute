package server_test

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/internal/usage"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const usageTmpl = `
schema_version: 1
dialects:
  relay:
    extends: openai
    response: {request_id_header: X-Up-Id}
    integrity:
      - {name: empty_answer, when: "usage.output == 0", outcome: unavailable}
providers:
  po: {dialect: openai, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_T_A1"}]}
  pr: {dialect: relay, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_T_A1"}]}
  pg: {dialect: gemini, base_url: "{{MOCK}}/v1beta", credentials: [{ref: "env://ZR_T_GM"}]}
  pan: {dialect: anthropic, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_T_AN"}]}
targets:
  o:  {provider: po, model: m-o, capabilities: {modalities: [image]}, pricing: {input_per_mtok: 2, output_per_mtok: 8, cached_input_per_mtok: 0.5}}
  o2: {provider: po, model: m-o2, capabilities: {modalities: [image]}}
  r:  {provider: pr, model: m-r}
  g:  {provider: pg, model: m-g}
  a:  {provider: pan, model: m-a}
scenes:
  cache-o: {budget_ms: 3000, chain: [{name: s1, candidates: [{target: o}]}]}
  cache-g: {budget_ms: 3000, chain: [{name: s1, candidates: [{target: g}]}]}
  cache-a: {budget_ms: 3000, chain: [{name: s1, candidates: [{target: a}]}]}
  relay:   {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: r}, {target: o2}]}]}
  vision:
    budget_ms: 3000
    integrity:
      - {name: media_ingestion, when: "features.images > 0 && usage.input < features.images * 200"}
    chain: [{name: s1, pick: ordered, candidates: [{target: o}, {target: o2}]}]
`

type usageRecorder struct {
	mu     sync.Mutex
	events []usage.Event
}

func (u *usageRecorder) Emit(e usage.Event) {
	u.mu.Lock()
	u.events = append(u.events, e)
	u.mu.Unlock()
}

func (u *usageRecorder) take() []usage.Event {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := u.events
	u.events = nil
	return out
}

func TestCachedTokens(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), usageTmpl)
	for _, c := range []struct{ scene, target, model string }{{"cache-o", "o", "m-o"}, {"cache-g", "g", "m-g"}, {"cache-a", "a", "m-a"}} {
		h.mock.Set(c.model, mockupstream.Behavior{PromptTokens: 1000, Cached: 800})
		for _, stream := range []bool{false, true} {
			body := text
			if stream {
				body = `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			r := h.call(c.scene, body)
			expect(t, r, 200, c.target, "none")
			tk := r.trace.Attempts[0].Tokens
			if tk == nil || tk.In != 1000 || tk.CachedIn != 800 {
				t.Fatalf("%s stream=%v: tokens %+v", c.scene, stream, tk)
			}
			if !stream {
				// Callers see OpenAI's prompt_tokens_details.cached_tokens.
				var out struct {
					Usage struct {
						Prompt  int `json:"prompt_tokens"`
						Details struct {
							Cached int `json:"cached_tokens"`
						} `json:"prompt_tokens_details"`
					} `json:"usage"`
				}
				json.Unmarshal([]byte(r.body), &out)
				if out.Usage.Prompt != 1000 || out.Usage.Details.Cached != 800 {
					t.Fatalf("%s: client usage %s", c.scene, r.body)
				}
			}
		}
		if got := testutil.ToFloat64(h.exec.Metrics.Tokens.WithLabelValues(c.scene, c.target, "cached_input")); got != 1600 {
			t.Fatalf("%s: cached_input tokens metric %v", c.scene, got)
		}
	}
}

func TestCachedTokensOnCompatSurfaces(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), usageTmpl)
	h.mock.Set("m-o", mockupstream.Behavior{PromptTokens: 1000, Cached: 800})
	r := h.post("/v1/messages", "cache-o", `{"model":"x","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`)
	if r.status != 200 || !strings.Contains(r.body, `"input_tokens":200`) || !strings.Contains(r.body, `"cache_read_input_tokens":800`) {
		t.Fatalf("messages usage: %d %s", r.status, r.body)
	}
	r = h.post("/v1/responses", "cache-o", `{"model":"x","input":"hello"}`)
	if r.status != 200 || !strings.Contains(r.body, `"input_tokens":1000`) || !strings.Contains(r.body, `"cached_tokens":800`) {
		t.Fatalf("responses usage: %d %s", r.status, r.body)
	}
}

func TestIntegrityRules(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), usageTmpl)
	img := `{"messages":[{"role":"user","content":[{"type":"text","text":"look"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]}`
	// Two images but 150 prompt tokens: the upstream did not read them.
	h.mock.Set("m-o", mockupstream.Behavior{PromptTokens: 150})
	h.mock.Set("m-o2", mockupstream.Behavior{PromptTokens: 900})
	r := h.call("vision", img)
	expect(t, r, 200, "o2", "")
	if got := outcomes(r.trace); got != "o:invalid_output o2:ok" || r.trace.Attempts[0].Integrity != "media_ingestion" || r.trace.Attempts[0].Reason != "media_ingestion" {
		t.Fatalf("trace %s %+v", got, r.trace.Attempts[0])
	}
	// Text only: the rule does not apply.
	r = h.call("vision", text)
	expect(t, r, 200, "o", "none")
	// Streams are already delivered: the match is recorded, not retried.
	r = h.call("vision", strings.Replace(img, `{"messages"`, `{"stream":true,"messages"`, 1))
	expect(t, r, 200, "o", "none")
	if a := r.trace.Attempts[0]; a.Outcome != "ok" || a.Integrity != "media_ingestion" {
		t.Fatalf("stream attempt %+v", a)
	}
	if got := testutil.ToFloat64(h.exec.Metrics.Integrity.WithLabelValues("vision", "o", "media_ingestion", "true")); got != 1 {
		t.Fatalf("delivered integrity metric %v", got)
	}
	if got := testutil.ToFloat64(h.exec.Metrics.Integrity.WithLabelValues("vision", "o", "media_ingestion", "false")); got != 1 {
		t.Fatalf("integrity metric %v", got)
	}
	// Dialect rules, with their own outcome.
	h.mock.Set("m-r", mockupstream.Behavior{Body: `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":0}}`})
	r = h.call("relay", text)
	expect(t, r, 200, "o2", "")
	if got := outcomes(r.trace); got != "r:unavailable o2:ok" {
		t.Fatalf("trace %s", got)
	}
}

func TestUsageEvents(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), usageTmpl)
	rec := &usageRecorder{}
	h.exec.Usage = rec
	h.mock.Set("m-r", mockupstream.Behavior{Status: 503, Headers: map[string]string{"X-Up-Id": "up-1"}})
	h.mock.Set("m-o2", mockupstream.Behavior{PromptTokens: 40, Cached: 10})
	r := h.call("relay", text)
	expect(t, r, 200, "o2", "")
	ev := rec.take()
	if len(ev) != 2 {
		t.Fatalf("events %+v", ev)
	}
	if e := ev[0]; e.Target != "r" || e.Provider != "pr" || e.Outcome != "unavailable" || e.UpstreamID != "up-1" || e.Status != 503 || e.Delivered || e.RequestID == "" || e.Scene != "relay" || e.Caller != "svc-test" {
		t.Fatalf("failed attempt event %+v", e)
	}
	if e := ev[1]; e.Target != "o2" || e.Outcome != "ok" || !e.Delivered || e.Tokens.In != 40 || e.Tokens.CachedIn != 10 || e.Tokens.Out != 5 || e.Key == "" {
		t.Fatalf("ok attempt event %+v", e)
	}
	// Skipped candidates send nothing and produce no event.
	h.mock.Set("m-r", mockupstream.Behavior{})
	h.call("relay", `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]}`)
	for _, e := range rec.take() {
		if e.Target == "r" {
			t.Fatalf("event for an ineligible target: %+v", e)
		}
	}
}

func TestUpstreamErrorSummary(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), usageTmpl)
	secretPrompt := "my private medical history is attached here"
	h.mock.Set("m-r", mockupstream.Behavior{Status: 400, ErrorBody: `{"error":{"code":"invalid_value","type":"invalid_request_error","message":"Invalid content '` + secretPrompt +
		`' for key sk-live-abcdefghijklmnop; see https://docs.example.com/errors?token=zzz or mail ops@example.com"}}`})
	r := h.call("relay", `{"messages":[{"role":"user","content":"`+secretPrompt+`"}]}`)
	a := r.trace.Attempts[0]
	if a.Error == nil || a.Error.Code != "invalid_value" || a.Error.Type != "invalid_request_error" {
		t.Fatalf("error summary %+v", a.Error)
	}
	data, _ := json.Marshal(r.trace)
	for _, leak := range []string{secretPrompt, "sk-live-abcdefghijklmnop", "token=zzz", "ops@example.com", "secret-key-one"} {
		if strings.Contains(string(data), leak) {
			t.Fatalf("trace leaks %q: %s", leak, data)
		}
	}
	if !strings.Contains(a.Error.Message, "https://docs.example.com/errors?<redacted>") {
		t.Fatalf("message %q", a.Error.Message)
	}
}
