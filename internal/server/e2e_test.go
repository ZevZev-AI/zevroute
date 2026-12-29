package server_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/admission"
	"github.com/ZevZev-AI/zevroute/internal/breaker"
	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/ctxcache"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/internal/executor"
	"github.com/ZevZev-AI/zevroute/internal/plugin"
	"github.com/ZevZev-AI/zevroute/internal/preprocess"
	"github.com/ZevZev-AI/zevroute/internal/server"
	"github.com/ZevZev-AI/zevroute/internal/shadow"
	"github.com/ZevZev-AI/zevroute/internal/spool"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const token = "test-caller-token-0123456789"

var sharedPlugins = &plugin.Host{}

const configTmpl = `
schema_version: 1
defaults: {min_start_ms: 50}
providers:
  pa: {dialect: openai, base_url: "{{MOCK}}/v1", fault_domain: da, credentials: [{ref: "env://ZR_T_A1", alias: key1}, {ref: "env://ZR_T_A2", alias: key2}]}
  pb: {dialect: openai, base_url: "{{MOCK}}/v1", fault_domain: db}
  pc: {dialect: openai, base_url: "{{MOCK}}/v1", fault_domain: dc}
  pq: {dialect: openai, base_url: "{{MOCK}}/v1", submit_semantics: billed_once}
  pd: {dialect: openai, base_url: "{{DEAD}}/v1", breaker: {fast_trip_count: 1, cooldown_ms: 60000}}
  pqs: {dialect: openai, base_url: "{{MOCK}}/v1", limits: {window_quota: {requests: 3, window_ms: 3600000, scope: provider_scene}}}
  paz: {dialect: azure-openai, base_url: "{{MOCK}}", dialect_vars: {api_version: "2025-01-01"}, credentials: [{ref: "env://ZR_T_AN"}]}
  prl: {dialect: relay-gemini, base_url: "{{MOCK}}", credentials: [{ref: "env://ZR_T_A1", alias: rk1}, {ref: "env://ZR_T_A2", alias: rk2}]}
  pst: {dialect: openai-compatible-strict, base_url: "{{MOCK}}/v1"}
  pqa: {dialect: query-auth, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_T_GM"}]}
  pan: {dialect: anthropic, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_T_AN"}]}
  pgm: {dialect: gemini, base_url: "{{MOCK}}/v1beta", credentials: [{ref: "env://ZR_T_GM"}]}
  psec: {dialect: openai, base_url: "{{MOCK}}/v1", credentials: [{ref: "secret://relay-s1", alias: s1}, {ref: "secret://relay-s2", alias: s2}]}
targets:
  sec: {provider: psec, model: m-sec}
  a:  {provider: pa, model: m-a, capabilities: {json: true}}
  a2: {provider: pa, model: m-a2}
  b:  {provider: pb, model: m-b, capabilities: {json: true}}
  c:  {provider: pc, model: m-c, capabilities: {json: true}}
  q:  {provider: pq, model: m-q}
  d:  {provider: pd, model: m-d}
  v:  {provider: pb, model: m-v, capabilities: {modalities: [image, video]}}
  qs: {provider: pqs, model: m-qs}
  az: {provider: paz, model: gpt-deploy, capabilities: {json: true}}
  rl: {provider: prl, model: flash, native: {media_resolution: []}}
  st: {provider: pst, model: m-st}
  qa: {provider: pqa, model: m-qa}
  an: {provider: pan, model: claude-x, capabilities: {json: true, tools: true, modalities: [image, audio, file]}, native: {thinking_budget: []}}
  gm: {provider: pgm, model: gem-x, capabilities: {json: true, tools: true, modalities: [image, audio, video, file]}, native: {thinking_budget: [], media_resolution: []}}
dialects:
  relay-gemini:
    extends: gemini
    endpoint:
      path: "/v1beta/models/{model}:generateContent"
      stream_path: "/v1beta/models/{model}:streamGenerateContent?alt=sse"
    auth: {type: header, name: X-Relay-Key, prefix: "rk "}
    headers: {X-Client: zevroute, X-Region: "{region}"}
    vars: {region: tokyo}
    model: {template: "relay-{model}", map: {flash: gem-flash}}
    request:
      - {op: move, from: "$.zr_native.media_resolution", to: "$.generationConfig.mediaResolution", map: {medium: MEDIA_RESOLUTION_MEDIUM}}
      - {op: default, path: "$.generationConfig.maxOutputTokens", value: 8192}
      - {op: set, path: "$.labels.scene", value: "dialects"}
    response:
      usage: {input: "$.usage.in", output: "$.usage.out"}
      request_id_header: X-Relay-Request-Id
    errors:
      - {when: "status == 400 && body.contains('quota_spent')", outcome: overloaded, key_cooldown_ms: 600000, retry_after_header: x-relay-retry, detail: relay_quota}
  query-auth:
    extends: openai
    auth: {type: query, name: key}
chains:
  only-b: [{name: new, candidates: [{target: b}]}]
prompts:
  strict-json: "Answer with one JSON object and nothing else."
  terse: "Be terse."
scenes:
  cached:
    budget_ms: 3000
    context_cache: {targets: [gm, an], key: system_and_prefix, min_tokens: 20}
    chain:
      - {name: s1, pick: ordered, candidates: [{target: gm}, {target: an}]}
  shadowed:
    budget_ms: 3000
    shadow_generation: 2
    shadow:
      - {name: eval-c, target: c, percent: 100, exclude_if_primary: true}
      - {name: eval-b, target: b, percent: 100, delivery: durable}
    chain:
      - {name: s1, pick: ordered, candidates: [{target: a}, {target: c}]}
  shadow-concurrent:
    budget_ms: 3000
    contract: {json_output: true}
    shadow:
      - {name: conc, target: c, percent: 100, mode: concurrent}
    chain:
      - {name: s1, candidates: [{target: a}]}
  prompted:
    budget_ms: 3000
    prompt_variants:
      b:  {prompt: strict-json, mode: prepend_system}
      an: {prompt: terse}
    chain:
      - {name: s1, pick: ordered, candidates: [{target: a}, {target: b}, {target: an}]}
  basic:
    budget_ms: 3000
    chain:
      - {name: primary, pick: ordered, candidates: [{target: a}, {target: b}]}
      - {name: backup, candidates: [{target: c}], guarantee_ms: 500}
  domain:
    budget_ms: 3000
    chain:
      - {name: s1, pick: ordered, candidates: [{target: a}, {target: a2}, {target: c}]}
  video:
    budget_ms: 3000
    chain:
      - {name: s1, pick: ordered, candidates: [{target: a}, {target: v}]}
  breaker:
    budget_ms: 3000
    chain:
      - {name: s1, pick: ordered, candidates: [{target: d}, {target: c}]}
  quota:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: q}], attempt_timeout_ms: 300}
      - {name: s2, candidates: [{target: c}]}
  slow:
    budget_ms: 2000
    chain:
      - {name: s1, candidates: [{target: a}]}
      - {name: s2, candidates: [{target: c}], guarantee_ms: 800}
  static:
    budget_ms: 2000
    on_exhausted: {action: static, body: {decision: needs_human_review}}
    chain:
      - {name: s1, candidates: [{target: a}]}
  cf:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: a, fallback: {http_status: [429], on_timeout: false}}], attempt_timeout_ms: 300}
      - {name: s2, candidates: [{target: c}]}
  rules:
    budget_ms: 3000
    rules:
      - {name: new-models, match: {model: ["new-*"]}, chain_ref: only-b}
    chain:
      - {name: s1, candidates: [{target: a}]}
  lanes:
    budget_ms: 3000
    hash: {mode: compat, input: "{caller}:{scene}:{request_id}", modulus: 100}
    chain:
      - {name: lane, pick: lane, default: skip, candidates: [{target: a, weight: 30}, {target: b, weight: 30}]}
      - {name: ordinary, candidates: [{target: c}]}
  filter-next:
    budget_ms: 3000
    on_content_filter: next
    chain:
      - {name: s1, pick: ordered, candidates: [{target: a}, {target: b}]}
  shared-quota:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: qs}]}
      - {name: s2, candidates: [{target: c}]}
  shared-quota-2:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: qs}]}
  canary:
    budget_ms: 3000
    variants: [{name: to-b, percent: 100, chain_ref: only-b}]
    chain:
      - {name: s1, candidates: [{target: a}]}
  adaptive:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: d, adaptive: true, spillover: c}]}
      - {name: s2, candidates: [{target: b}]}
  dialects:
    budget_ms: 3000
    chain:
      - {name: s1, pick: ordered, candidates: [{target: rl}, {target: az}]}
      - {name: s2, candidates: [{target: c}]}
  strict:
    budget_ms: 3000
    chain:
      - {name: s1, pick: ordered, candidates: [{target: st}, {target: c}]}
  qauth:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: qa}]}
  xproto:
    budget_ms: 3000
    chain:
      - {name: s1, pick: ordered, candidates: [{target: an}, {target: gm}, {target: a}]}
  secrets:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: sec}]}
      - {name: s2, candidates: [{target: c}]}
  json:
    budget_ms: 3000
    contract: {json_output: true}
    chain:
      - {name: s1, pick: ordered, candidates: [{target: a}, {target: b}]}
`

type harness struct {
	t    *testing.T
	mock *mockupstream.Server
	ms   *httptest.Server
	url  string
	exec *executor.Executor
	ring *telemetry.Ring
	srv  *server.Server
	// shadowRing holds shadow call traces.
	shadowRing *telemetry.Ring
	spool      *spool.Spool
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWith(t, nil, nil, state.NewLocal())
}

// newHarnessWith builds a gateway; mock and dead are shared when given so
// several gateways can front the same upstreams.
func newHarnessWith(t *testing.T, mock *mockupstream.Server, ms *httptest.Server, st state.Store) *harness {
	t.Helper()
	return buildHarness(t, mock, ms, st, configTmpl)
}

// buildHarness builds a gateway from a configuration template; repl are
// extra placeholder/value pairs besides {{MOCK}} and {{DEAD}}.
func buildHarness(t *testing.T, mock *mockupstream.Server, ms *httptest.Server, st state.Store, tmpl string, repl ...string) *harness {
	t.Helper()
	t.Setenv("ZR_T_A1", "secret-key-one")
	t.Setenv("ZR_T_A2", "secret-key-two")
	t.Setenv("ZR_T_AN", "anthropic-key")
	t.Setenv("ZR_T_GM", "gemini-key")
	if mock == nil {
		mock = mockupstream.New()
		ms = httptest.NewServer(mock.Handler())
		t.Cleanup(ms.Close)
	}
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadURL := "http://" + dead.Addr().String()
	dead.Close()

	doc := strings.NewReplacer(append([]string{"{{MOCK}}", ms.URL, "{{DEAD}}", deadURL}, repl...)...).Replace(tmpl)
	snap, err := config.Load([]byte(doc), "r-test", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	keys := credential.NewPools()
	keys.SetRand(func(int) int { return 0 }) // always the first available key
	client := dialect.NewClient()
	sp, err := spool.New(t.TempDir(), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	client.Spool = sp
	if len(snap.Plugins) > 0 {
		// One host for all tests: compiling a module is the slow part.
		host := sharedPlugins
		if err := host.Prepare(t.Context(), snap); err != nil {
			t.Fatal(err)
		}
		client.Plugins = host
	}
	exec := &executor.Executor{
		Client: client, Breakers: breaker.NewRegistry(), Keys: keys,
		State: st, Metrics: telemetry.NewMetrics(), Now: time.Now,
	}
	exec.Cache = &ctxcache.Manager{KV: st.(state.KV), Client: exec.Client, Metrics: exec.Metrics}
	exec.Preprocess = &preprocess.Registry{Resolve: func(ref string) (string, error) { return keys.Resolve(ref, time.Now()) }, Metrics: exec.Metrics, Spool: sp}
	ring := telemetry.NewRing(100)
	shadowRing := telemetry.NewRing(100)
	runner := &shadow.Runner{Client: exec.Client, Keys: keys, State: st, Snapshot: func() *config.Snapshot { return snap },
		Metrics: exec.Metrics, Traces: shadowRing, Now: time.Now}
	srv := &server.Server{
		Shadow:    &shadow.Dispatcher{Runner: runner, Inline: shadow.StartInline(t.Context(), runner, 16, 2)},
		Callers:   []server.Caller{{Name: "svc-test", Token: token}},
		Snapshot:  func() *config.Snapshot { return snap },
		Admission: admission.New(64),
		Executor:  exec,
		Metrics:   exec.Metrics,
		Traces:    ring,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:       time.Now,
	}
	gw := httptest.NewServer(srv.Handler())
	t.Cleanup(gw.Close)
	return &harness{t: t, mock: mock, ms: ms, url: gw.URL, exec: exec, ring: ring, srv: srv, shadowRing: shadowRing, spool: sp}
}

type reply struct {
	status int
	header http.Header
	body   string
	trace  telemetry.Trace
}

func (h *harness) call(scene, body string, headers ...string) reply {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.url+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-ZR-Scene", scene)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	r := reply{status: resp.StatusCode, header: resp.Header, body: string(data)}
	id := resp.Header.Get("X-ZR-Request-Id")
	// The trace is recorded after the response is written; wait briefly.
	for i := 0; i < 100; i++ {
		if ts := h.ring.Query(telemetry.Filter{RequestID: id, Limit: 1}); len(ts) == 1 {
			r.trace = ts[0]
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	return r
}

const text = `{"messages":[{"role":"user","content":"hi"}]}`

func outcomes(t telemetry.Trace) string {
	var parts []string
	for _, a := range t.Attempts {
		s := a.Target + ":" + a.Outcome
		if a.Reason != "" && a.Outcome == "skipped" {
			s += "(" + a.Reason + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

func expect(t *testing.T, r reply, status int, target, layer string) {
	t.Helper()
	if r.status != status {
		t.Fatalf("status = %d, want %d; body=%s trace=%s", r.status, status, r.body, outcomes(r.trace))
	}
	if target != "" && r.header.Get("X-ZR-Target") != target {
		t.Fatalf("target = %q, want %q; trace=%s", r.header.Get("X-ZR-Target"), target, outcomes(r.trace))
	}
	if layer != "" && r.trace.FallbackLayer != layer {
		t.Fatalf("layer = %q, want %q; trace=%s", r.trace.FallbackLayer, layer, outcomes(r.trace))
	}
}

func TestHappyPath(t *testing.T) {
	h := newHarness(t)
	r := h.call("basic", text)
	expect(t, r, 200, "a", "none")
	if !strings.Contains(r.body, "ok from m-a") {
		t.Fatalf("body = %s", r.body)
	}
	if got := h.mock.Auths("m-a"); len(got) != 1 || got[0] != "secret-key-one" {
		t.Fatalf("auth = %v", got)
	}
}

func TestL4SameStageFailover(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Status: 500})
	r := h.call("basic", text)
	expect(t, r, 200, "b", "L4")
	if r.header.Get("X-ZR-Fallback") != "1" {
		t.Fatal("expected fallback header")
	}
}

func TestL5CrossStageDegrade(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Status: 500})
	h.mock.Set("m-b", mockupstream.Behavior{Status: 502})
	r := h.call("basic", text)
	expect(t, r, 200, "c", "L5")
	if r.header.Get("X-ZR-Stage") != "backup" {
		t.Fatalf("stage = %s", r.header.Get("X-ZR-Stage"))
	}
}

func TestL3KeyRotation(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{KeyStatus: map[string]int{"secret-key-one": 429}})
	r := h.call("basic", text)
	expect(t, r, 200, "a", "L3")
	if got := h.mock.Auths("m-a"); len(got) != 2 || got[1] != "secret-key-two" {
		t.Fatalf("auths = %v", got)
	}
	// key1 is now cooling down: the next request goes straight to key2.
	r = h.call("basic", text)
	expect(t, r, 200, "a", "none")
	if got := h.mock.Auths("m-a"); got[len(got)-1] != "secret-key-two" {
		t.Fatalf("auths = %v", got)
	}
}

func TestFaultDomainSkip(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Status: 429})
	r := h.call("domain", text)
	expect(t, r, 200, "c", "L4")
	if !strings.Contains(outcomes(r.trace), "a2:skipped(fault_domain_degraded)") {
		t.Fatalf("trace = %s", outcomes(r.trace))
	}
	if h.mock.Calls("m-a2") != 0 {
		t.Fatal("same fault domain must be skipped")
	}
}

func TestL2EligibilitySkip(t *testing.T) {
	h := newHarness(t)
	body := `{"messages":[{"role":"user","content":[{"type":"text","text":"x"},{"type":"video_url","video_url":{"url":"https://example.com/v.mp4"}}]}]}`
	r := h.call("video", body)
	expect(t, r, 200, "v", "L2")
	if !strings.Contains(outcomes(r.trace), "a:skipped(ineligible:video)") || h.mock.Calls("m-a") != 0 {
		t.Fatalf("trace = %s", outcomes(r.trace))
	}
}

func TestBreakerOpensAndSkips(t *testing.T) {
	h := newHarness(t)
	r := h.call("breaker", text)
	expect(t, r, 200, "c", "L4")
	if !strings.Contains(outcomes(r.trace), "d:connect_failed") {
		t.Fatalf("trace = %s", outcomes(r.trace))
	}
	r = h.call("breaker", text)
	expect(t, r, 200, "c", "L2")
	if !strings.Contains(outcomes(r.trace), "d:skipped(breaker_open)") {
		t.Fatalf("trace = %s", outcomes(r.trace))
	}
}

func TestReplayBlockedForBilledOnce(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-q", mockupstream.Behavior{DelayMS: 2000})
	r := h.call("quota", text)
	if r.status != 502 || !strings.Contains(r.body, "upstream_outcome_unknown") || !strings.Contains(r.body, `"retryable":false`) {
		t.Fatalf("status=%d body=%s", r.status, r.body)
	}
	if h.mock.Calls("m-c") != 0 {
		t.Fatal("ambiguous submission on a billed_once provider must not be replayed")
	}
	if len(r.trace.Attempts) != 1 || !r.trace.Attempts[0].AbandonedAfterSubmit {
		t.Fatalf("trace = %+v", r.trace.Attempts)
	}
}

func TestBudgetReserveForLaterStage(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{DelayMS: 5000})
	start := time.Now()
	r := h.call("slow", text)
	elapsed := time.Since(start)
	expect(t, r, 200, "c", "L5")
	if elapsed > 2000*time.Millisecond {
		t.Fatalf("exceeded budget: %s", elapsed)
	}
	first := r.trace.Attempts[0]
	// 2000ms budget, 800ms guarantee for s2 (under the 50% cap): s1 gets ~1200ms.
	if first.Outcome != "timeout" || first.MS < 1000 || first.MS > 1400 {
		t.Fatalf("first attempt = %+v", first)
	}
}

func TestL6StaticExhausted(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Status: 500})
	r := h.call("static", text)
	expect(t, r, 200, "", "L6")
	if r.header.Get("X-ZR-Fallback") != "exhausted-static" || !strings.Contains(r.body, "needs_human_review") {
		t.Fatalf("headers=%v body=%s", r.header, r.body)
	}
}

func TestCandidateFallbackHTTPStatusAllowlist(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Status: 500})
	r := h.call("cf", text)
	if r.status != 502 || h.mock.Calls("m-c") != 0 {
		t.Fatalf("500 is not in the allowlist: status=%d c calls=%d", r.status, h.mock.Calls("m-c"))
	}
	h.mock.Set("m-a", mockupstream.Behavior{Status: 429})
	r = h.call("cf", text)
	expect(t, r, 200, "c", "L5")
}

func TestCandidateFallbackOnTimeoutFalse(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{DelayMS: 1000})
	r := h.call("cf", text)
	if r.status != 504 || h.mock.Calls("m-c") != 0 {
		t.Fatalf("status=%d body=%s", r.status, r.body)
	}
}

func TestSceneRuleByModel(t *testing.T) {
	h := newHarness(t)
	r := h.call("rules", `{"model":"vendor/New-2","messages":[{"role":"user","content":"x"}]}`)
	expect(t, r, 200, "b", "none")
	if r.trace.Rule != "new-models" {
		t.Fatalf("rule = %q", r.trace.Rule)
	}
	r = h.call("rules", `{"model":"old-1","messages":[{"role":"user","content":"x"}]}`)
	expect(t, r, 200, "a", "none")
}

func compatBucket(input string) int {
	sum := sha256.Sum256([]byte(input))
	return int(binary.BigEndian.Uint32(sum[:4]) % 100)
}

func TestCompatLaneBucketing(t *testing.T) {
	h := newHarness(t)
	seen := map[string]bool{}
	for i := 0; i < 40; i++ {
		id := "req-" + string(rune('a'+i%26)) + strings.Repeat("x", i/26)
		bucket := compatBucket("svc-test:lanes:" + id)
		want := "c"
		switch {
		case bucket < 30:
			want = "a"
		case bucket < 60:
			want = "b"
		}
		r := h.call("lanes", text, "X-ZR-Request-Id", id)
		expect(t, r, 200, want, "")
		seen[want] = true
	}
	if len(seen) != 3 {
		t.Fatalf("expected all lanes exercised, got %v", seen)
	}
}

func TestContentFilterPolicy(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Status: 400, Body: `{"error":{"message":"blocked by safety policy"}}`})
	r := h.call("filter-next", text)
	expect(t, r, 200, "b", "L4")
	r = h.call("basic", text) // default on_content_filter: terminal
	if r.status != 422 || h.mock.Calls("m-b") != 1 {
		t.Fatalf("status=%d b calls=%d", r.status, h.mock.Calls("m-b"))
	}
}

func TestRequestInvalidIsTerminal(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Status: 400})
	r := h.call("basic", text)
	if r.status != 400 || h.mock.Calls("m-b") != 0 {
		t.Fatalf("status=%d b calls=%d", r.status, h.mock.Calls("m-b"))
	}
}

func TestInvalidOutputFallsThrough(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Content: "not json"})
	h.mock.Set("m-b", mockupstream.Behavior{Content: `{"ok":true}`})
	r := h.call("json", text)
	expect(t, r, 200, "b", "L4")
	h.mock.Set("m-a", mockupstream.Behavior{Status: 200, Body: `{"error":{"code":503,"message":"overloaded"}}`})
	r = h.call("json", text)
	expect(t, r, 200, "b", "L4")
}

func TestStreamFallbackBeforeFirstByte(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Status: 500})
	r := h.call("basic", `{"stream":true,"messages":[{"role":"user","content":"x"}]}`)
	expect(t, r, 200, "b", "L4")
	if !strings.Contains(r.body, "ok from m-b[2]") || !strings.Contains(r.body, "[DONE]") {
		t.Fatalf("body = %s", r.body)
	}
}

func TestStreamBrokenAfterCommitDoesNotSwitch(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{StreamChunks: 3, BreakAfterChunks: 1})
	req, _ := http.NewRequest(http.MethodPost, h.url+"/v1/chat/completions", strings.NewReader(`{"stream":true,"messages":[{"role":"user","content":"x"}]}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-ZR-Scene", "basic")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var lines []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if l := sc.Text(); l != "" {
			lines = append(lines, l)
		}
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "ok from m-a[0]") || !strings.Contains(joined, "stream_broken") {
		t.Fatalf("stream = %s", joined)
	}
	if h.mock.Calls("m-b") != 0 || h.mock.Calls("m-c") != 0 {
		t.Fatal("must not switch targets after the first byte")
	}
}

func TestRoutesExhaustedIsRetryable(t *testing.T) {
	h := newHarness(t)
	body := `{"messages":[{"role":"user","content":"x"}],"zr_native":{"media_resolution":"low"}}`
	r := h.call("basic", body)
	if r.status != 503 {
		t.Fatalf("status=%d body=%s", r.status, r.body)
	}
	var e struct {
		Error struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(r.body), &e)
	if e.Error.Code != "routes_exhausted" || !e.Error.Retryable {
		t.Fatalf("error = %+v", e.Error)
	}
}

func TestAuthAndUnknownScene(t *testing.T) {
	h := newHarness(t)
	req, _ := http.NewRequest(http.MethodPost, h.url+"/v1/chat/completions", strings.NewReader(text))
	req.Header.Set("X-ZR-Scene", "basic")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if r := h.call("nope", text); r.status != 400 {
		t.Fatalf("status = %d", r.status)
	}
}
