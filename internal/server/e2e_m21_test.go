package server_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const m21Tmpl = `
schema_version: 1
dialects:
  tiered:
    extends: openai
    priority: {header: X-Up-Tier, values: {batch: flex}, traffic_header: X-Up-Traffic}
  gm-empty:
    extends: gemini
    request:
      - {op: set, path: "$.systemInstruction", value: {parts: [{text: ""}]}}
providers:
  po: {dialect: openai, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_T_A1"}], priority_values: {critical: priority, batch: flex}}
  pt: {dialect: tiered, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_T_A1"}]}
  pg: {dialect: gemini, base_url: "{{MOCK}}/v1beta", credentials: [{ref: "env://ZR_T_GM"}]}
  pge: {dialect: gm-empty, base_url: "{{MOCK}}/v1beta", credentials: [{ref: "env://ZR_T_GM"}]}
  pk:
    dialect: openai
    base_url: "{{MOCK}}/v1"
    key_base_url_hosts: ["{{MOCK2HOST}}"]
    credentials: [{ref: "env://ZR_T_KB"}]
  pbad:
    dialect: openai
    base_url: "{{MOCK}}/v1"
    key_base_url_hosts: ["{{MOCK2HOST}}"]
    credentials: [{ref: "env://ZR_T_KBAD"}]
  pmix:
    dialect: openai
    base_url: "{{MOCK}}/v1"
    key_base_url_hosts: ["{{MOCK2HOST}}"]
    credentials: [{ref: "env://ZR_T_KBAD", alias: bad}, {ref: "env://ZR_T_A1", alias: plain}]
targets:
  o:   {provider: po, model: m-o}
  t:   {provider: pt, model: m-t}
  t2:  {provider: pt, model: m-t2, priority_values: {batch: dedicated-batch}}
  g:   {provider: pg, model: m-g}
  ge:  {provider: pge, model: m-ge}
  k:   {provider: pk, model: m-k}
  kb:  {provider: pbad, model: m-kb}
  km:  {provider: pmix, model: m-km}
scenes:
  up:      {budget_ms: 3000, chain: [{name: s1, candidates: [{target: o}]}]}
  logical: {budget_ms: 3000, response: {model: logical}, chain: [{name: s1, candidates: [{target: o}]}]}
  logical-g: {budget_ms: 3000, response: {model: logical}, chain: [{name: s1, candidates: [{target: g}]}]}
  crit:    {budget_ms: 3000, max_priority: critical, chain: [{name: s1, candidates: [{target: o}]}]}
  hdr:     {budget_ms: 3000, chain: [{name: s1, candidates: [{target: t}]}]}
  hdr2:    {budget_ms: 3000, chain: [{name: s1, candidates: [{target: t2}]}]}
  gempty:  {budget_ms: 3000, chain: [{name: s1, candidates: [{target: ge}]}]}
  keyurl:  {budget_ms: 3000, chain: [{name: s1, candidates: [{target: k}]}]}
  keybad:  {budget_ms: 3000, chain: [{name: s1, candidates: [{target: kb}]}]}
  keymix:  {budget_ms: 3000, chain: [{name: s1, candidates: [{target: km}]}]}
`

func m21Harness(t *testing.T) (*harness, *mockupstream.Server) {
	t.Helper()
	mock2 := mockupstream.New()
	ms2 := httptest.NewServer(mock2.Handler())
	t.Cleanup(ms2.Close)
	host := strings.TrimPrefix(ms2.URL, "http://")
	t.Setenv("ZR_T_KB", `{"key":"key-b","base_url":"`+ms2.URL+`/v1"}`)
	t.Setenv("ZR_T_KBAD", `{"key":"key-x","base_url":"http://elsewhere.invalid/v1"}`)
	return buildHarness(t, nil, nil, state.NewLocal(), m21Tmpl, "{{MOCK2HOST}}", host), mock2
}

func modelOf(t *testing.T, body string) string {
	t.Helper()
	var v struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("body %q: %v", body, err)
	}
	return v.Model
}

func TestResponseModel(t *testing.T) {
	h, _ := m21Harness(t)
	asked := `{"model":"my-alias","messages":[{"role":"user","content":"hi"}]}`

	r := h.call("up", asked)
	expect(t, r, 200, "o", "none")
	if m := modelOf(t, r.body); m != "m-o" {
		t.Fatalf("default model = %q, want the upstream's", m)
	}
	if got := r.header.Get("X-ZR-Upstream-Model"); got != "m-o" {
		t.Fatalf("X-ZR-Upstream-Model = %q", got)
	}

	for _, scene := range []string{"logical", "logical-g"} {
		r = h.call(scene, asked)
		if r.status != 200 || modelOf(t, r.body) != "my-alias" {
			t.Fatalf("%s: %d %s", scene, r.status, r.body)
		}
		if r.header.Get("X-ZR-Upstream-Model") == "" || r.header.Get("X-ZR-Upstream-Model") == "my-alias" {
			t.Fatalf("%s: X-ZR-Upstream-Model = %q", scene, r.header.Get("X-ZR-Upstream-Model"))
		}
		// Streams: every chunk carries the logical name.
		r = h.call(scene, `{"model":"my-alias","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		if r.status != 200 || strings.Contains(r.body, `"model":"m-`) || !strings.Contains(r.body, `"model":"my-alias"`) {
			t.Fatalf("%s stream: %s", scene, r.body)
		}
	}

	// Without a model in the request the upstream name stays.
	r = h.call("logical", text)
	if m := modelOf(t, r.body); m != "m-o" {
		t.Fatalf("no model asked: %q", m)
	}

	// Compatible surfaces follow the chat answer.
	r = h.post("/v1/messages", "logical", `{"model":"my-alias","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if r.status != 200 || modelOf(t, r.body) != "my-alias" {
		t.Fatalf("messages surface: %d %s", r.status, r.body)
	}
}

func TestPriorityTiers(t *testing.T) {
	h, _ := m21Harness(t)
	tier := func(model string) string {
		var v struct {
			ServiceTier string `json:"service_tier"`
		}
		_ = json.Unmarshal(h.mock.LastBody(model), &v)
		return v.ServiceTier
	}

	// No header: the scene's priority; standard has no tier value.
	r := h.call("up", text)
	expect(t, r, 200, "o", "none")
	if tier("m-o") != "" || r.header.Get("X-ZR-Priority-Effective") != "standard" || r.trace.Priority != "standard" {
		t.Fatalf("default: tier %q, effective %q", tier("m-o"), r.header.Get("X-ZR-Priority-Effective"))
	}
	// Lowering is always allowed.
	r = h.call("up", text, "X-ZR-Priority", "batch")
	if tier("m-o") != "flex" || r.header.Get("X-ZR-Priority-Effective") != "batch" || r.trace.Attempts[0].Tier != "flex" {
		t.Fatalf("batch: tier %q, effective %q, attempt %+v", tier("m-o"), r.header.Get("X-ZR-Priority-Effective"), r.trace.Attempts[0])
	}
	// Raising past the scene's priority is capped...
	r = h.call("up", text, "X-ZR-Priority", "critical")
	if tier("m-o") != "" || r.header.Get("X-ZR-Priority-Effective") != "standard" {
		t.Fatalf("capped: tier %q, effective %q", tier("m-o"), r.header.Get("X-ZR-Priority-Effective"))
	}
	// ...unless max_priority allows it.
	r = h.call("crit", text, "X-ZR-Priority", "critical")
	if tier("m-o") != "priority" || r.header.Get("X-ZR-Priority-Effective") != "critical" {
		t.Fatalf("critical: tier %q, effective %q", tier("m-o"), r.header.Get("X-ZR-Priority-Effective"))
	}
	if r = h.call("up", text, "X-ZR-Priority", "urgent"); r.status != 400 {
		t.Fatalf("unknown level: %d", r.status)
	}

	// The traffic type comes back from the body (built-in openai dialect).
	h.mock.Set("m-o", mockupstream.Behavior{Body: `{"id":"x","object":"chat.completion","model":"m-o","service_tier":"flex","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`})
	r = h.call("up", text, "X-ZR-Priority", "batch")
	if r.header.Get("X-ZR-Upstream-Traffic-Type") != "flex" || r.trace.Attempts[0].TrafficType != "flex" {
		t.Fatalf("traffic field: %q %+v", r.header.Get("X-ZR-Upstream-Traffic-Type"), r.trace.Attempts[0])
	}

	// A header dialect, its traffic header, and a target's own values.
	h.mock.Set("m-t", mockupstream.Behavior{Headers: map[string]string{"X-Up-Traffic": "shared"}})
	r = h.call("hdr", text, "X-ZR-Priority", "batch")
	expect(t, r, 200, "t", "none")
	if got := h.mock.LastHeader("m-t").Get("X-Up-Tier"); got != "flex" {
		t.Fatalf("tier header = %q", got)
	}
	if r.header.Get("X-ZR-Upstream-Traffic-Type") != "shared" {
		t.Fatalf("traffic header = %q", r.header.Get("X-ZR-Upstream-Traffic-Type"))
	}
	h.call("hdr2", text, "X-ZR-Priority", "batch")
	if got := h.mock.LastHeader("m-t2").Get("X-Up-Tier"); got != "dedicated-batch" {
		t.Fatalf("target tier = %q", got)
	}
	h.call("hdr", text)
	if got := h.mock.LastHeader("m-t").Get("X-Up-Tier"); got != "" {
		t.Fatalf("standard sent tier %q", got)
	}
}

func TestGeminiEmptyParts(t *testing.T) {
	h, _ := m21Harness(t)
	r := h.call("gempty", `{"messages":[{"role":"user","content":"hi"}]}`)
	expect(t, r, 200, "ge", "none")
	body := string(h.mock.LastBody("m-ge"))
	if strings.Contains(body, "systemInstruction") || strings.Contains(body, `"text":""`) || !strings.Contains(body, `"text":"hi"`) {
		t.Fatalf("upstream body: %s", body)
	}
}

func TestKeyBaseURL(t *testing.T) {
	h, mock2 := m21Harness(t)
	r := h.call("keyurl", text)
	expect(t, r, 200, "k", "none")
	if mock2.Calls("m-k") != 1 || h.mock.Calls("m-k") != 0 {
		t.Fatalf("calls: key address %d, provider address %d", mock2.Calls("m-k"), h.mock.Calls("m-k"))
	}
	if a := mock2.Auths("m-k"); len(a) != 1 || a[0] != "key-b" {
		t.Fatalf("auth = %v", a)
	}

	// An address outside the allowed hosts makes the key unusable.
	r = h.call("keybad", text)
	if r.status == 200 || h.mock.Calls("m-kb") != 0 {
		t.Fatalf("disallowed host: %d", r.status)
	}
	if n := len(r.trace.Attempts); n == 0 || r.trace.Attempts[0].Reason != "no_credential" {
		t.Fatalf("attempts %+v", r.trace.Attempts)
	}
	// The rest of the pool still serves.
	r = h.call("keymix", text)
	expect(t, r, 200, "km", "none")
	if r.trace.Attempts[0].Key != "plain" || h.mock.Calls("m-km") != 1 {
		t.Fatalf("mixed pool: %+v", r.trace.Attempts[0])
	}
}
