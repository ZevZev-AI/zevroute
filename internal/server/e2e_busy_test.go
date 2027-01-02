package server_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const busyTmpl = `
schema_version: 1
defaults: {min_start_ms: 50}
providers:
  one:  {dialect: openai, base_url: "{{MOCK}}/v1", fault_domain: d1}
  two:  {dialect: openai, base_url: "{{MOCK}}/v1", fault_domain: d2}
  keys: {dialect: openai, base_url: "{{MOCK}}/v1", fault_domain: d3, credentials: [{ref: "env://ZR_T_A1", alias: k1}, {ref: "env://ZR_T_A2", alias: k2}], breaker: {disabled: true}}
  slot: {dialect: openai, base_url: "{{MOCK}}/v1", limits: {max_concurrency: 1}}
  trip: {dialect: openai, base_url: "{{MOCK}}/v1", breaker: {min_samples: 2, cooldown_ms: 20000}}
targets:
  a: {provider: one, model: m-a}
  b: {provider: two, model: m-b}
  k: {provider: keys, model: m-k}
  s: {provider: slot, model: m-s}
  t: {provider: trip, model: m-t}
scenes:
  single: {budget_ms: 3000, chain: [{name: s1, candidates: [{target: a}]}]}
  pair:   {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: a}, {target: b}]}]}
  keyed:  {budget_ms: 3000, chain: [{name: s1, candidates: [{target: k}]}]}
  slots:  {budget_ms: 3000, chain: [{name: s1, candidates: [{target: s}]}]}
  trips:  {budget_ms: 3000, chain: [{name: s1, candidates: [{target: t}]}]}
  static:
    budget_ms: 3000
    on_exhausted: {action: static, body: {decision: later}}
    chain: [{name: s1, candidates: [{target: a}]}]
`

// wantBusy checks a 429 that may be sent again after min to max seconds.
func wantBusy(t *testing.T, r reply, code string, min, max int) {
	t.Helper()
	after, _ := strconv.Atoi(r.header.Get("Retry-After"))
	gotCode, retryable := gatewayError(t, r)
	if r.status != http.StatusTooManyRequests || gotCode != code || !retryable || after < min || after > max {
		t.Fatalf("status %d %s retryable=%v Retry-After %d, want 429 %s and %d to %d s", r.status, gotCode, retryable, after, code, min, max)
	}
}

func wantNotBusy(t *testing.T, r reply, status int, retryable bool) {
	t.Helper()
	if code, got := gatewayError(t, r); r.status != status || got != retryable || r.header.Get("Retry-After") != "" {
		t.Fatalf("status %d %s retryable=%v Retry-After %q, want %d, %v and none", r.status, code, got, r.header.Get("Retry-After"), status, retryable)
	}
}

func gatewayError(t *testing.T, r reply) (string, bool) {
	t.Helper()
	var e struct {
		Error struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(r.body), &e); err != nil {
		t.Fatalf("%d %s", r.status, r.body)
	}
	return e.Error.Code, e.Error.Retryable
}

func TestOverloadedUpstreamIsRetryableLater(t *testing.T) {
	limited := mockupstream.Behavior{Status: 429, RetryAfter: "7"}
	t.Run("every target", func(t *testing.T) {
		h := buildHarness(t, nil, nil, state.NewLocal(), busyTmpl)
		h.mock.Set("m-a", limited)
		wantBusy(t, h.call("single", text), "upstream_overloaded", 7, 7)
		h.mock.Set("m-b", mockupstream.Behavior{Status: 429, RetryAfter: "3"})
		wantBusy(t, h.call("pair", text), "upstream_overloaded", 3, 3) // the first to be back
	})
	t.Run("no time given", func(t *testing.T) {
		h := buildHarness(t, nil, nil, state.NewLocal(), busyTmpl)
		h.mock.Set("m-a", mockupstream.Behavior{Status: 429})
		wantBusy(t, h.call("single", text), "upstream_overloaded", 5, 5)
	})
	t.Run("keys cool down", func(t *testing.T) {
		h := buildHarness(t, nil, nil, state.NewLocal(), busyTmpl)
		h.mock.Set("m-k", limited)
		wantBusy(t, h.call("keyed", text), "upstream_overloaded", 7, 7)
		calls := h.mock.Calls("m-k")
		wantBusy(t, h.call("keyed", text), "routes_exhausted", 5, 7)
		if h.mock.Calls("m-k") != calls {
			t.Fatal("sent while every key cools down")
		}
	})
	t.Run("breaker opened by it", func(t *testing.T) {
		h := buildHarness(t, nil, nil, state.NewLocal(), busyTmpl)
		h.mock.Set("m-t", limited)
		for range 2 {
			wantBusy(t, h.call("trips", text), "upstream_overloaded", 7, 7)
		}
		r := h.call("trips", text)
		if got := outcomes(r.trace); got != "t:skipped(breaker_open)" {
			t.Fatalf("attempts = %s", got)
		}
		wantBusy(t, r, "routes_exhausted", 18, 20)
	})
	t.Run("provider slots taken", func(t *testing.T) {
		h := buildHarness(t, nil, nil, state.NewLocal(), busyTmpl)
		h.mock.Set("m-s", mockupstream.Behavior{DelayMS: 800})
		first := make(chan int)
		go func() { first <- h.call("slots", text).status }()
		waitFor(t, func() bool { return h.mock.Calls("m-s") == 1 })
		wantBusy(t, h.call("slots", text), "routes_exhausted", 1, 1)
		if got := <-first; got != 200 {
			t.Fatalf("first = %d", got)
		}
	})
	t.Run("other protocols", func(t *testing.T) {
		h := buildHarness(t, nil, nil, state.NewLocal(), busyTmpl)
		h.mock.Set("m-a", limited)
		for path, body := range map[string]string{
			"/v1/messages":  `{"model":"x","max_tokens":9,"messages":[{"role":"user","content":"x"}]}`,
			"/v1/responses": `{"model":"x","input":"x"}`,
		} {
			req, _ := http.NewRequest(http.MethodPost, h.url+path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-ZR-Scene", "single")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "7" {
				t.Errorf("%s: %d, Retry-After %q", path, resp.StatusCode, resp.Header.Get("Retry-After"))
			}
		}
	})
}

// Where an upstream may have worked on the request, or waiting does not help,
// the answer is what it was.
func TestOtherFailuresAreNotBusy(t *testing.T) {
	limited := mockupstream.Behavior{Status: 429, RetryAfter: "7"}
	t.Run("another target failed", func(t *testing.T) {
		for _, first := range []bool{true, false} {
			h := buildHarness(t, nil, nil, state.NewLocal(), busyTmpl)
			x, y, want := "m-a", "m-b", 502
			if first {
				x, y, want = y, x, 503
			}
			h.mock.Set(x, limited)
			h.mock.Set(y, mockupstream.Behavior{Status: 500})
			wantNotBusy(t, h.call("pair", text), want, false)
		}
	})
	t.Run("breaker opened by failures", func(t *testing.T) {
		h := buildHarness(t, nil, nil, state.NewLocal(), busyTmpl)
		h.mock.Set("m-t", mockupstream.Behavior{Status: 500})
		for range 2 {
			h.call("trips", text)
		}
		wantNotBusy(t, h.call("trips", text), 503, true)
	})
	t.Run("keys rejected", func(t *testing.T) {
		h := buildHarness(t, nil, nil, state.NewLocal(), busyTmpl)
		h.mock.Set("m-k", mockupstream.Behavior{Status: 401})
		wantNotBusy(t, h.call("keyed", text), 502, false)
		wantNotBusy(t, h.call("keyed", text), 503, true)
	})
	t.Run("static answer", func(t *testing.T) {
		h := buildHarness(t, nil, nil, state.NewLocal(), busyTmpl)
		h.mock.Set("m-a", limited)
		if r := h.call("static", text); r.status != 200 || !strings.Contains(r.body, "later") {
			t.Fatalf("%d %s", r.status, r.body)
		}
	})
}

// A breaker forgets the overload once something else keeps it open.
func TestBreakerBusy(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), busyTmpl)
	snap := h.srv.Snapshot()
	g := h.exec.Breakers.Get("x", snap.Targets["t"].Provider.Breaker)
	now := time.Now()
	for _, c := range []outcome.Class{outcome.Overloaded, outcome.Overloaded} {
		p, _ := g.Acquire(now)
		p.Done(now, c)
	}
	if wait, ok := g.Busy(now); !ok || wait < 19*time.Second || wait > 20*time.Second {
		t.Fatalf("busy = %s %v", wait, ok)
	}
	now = now.Add(21 * time.Second)
	p, ok := g.Acquire(now)
	if !ok || !p.Probe() {
		t.Fatal("no probe")
	}
	if wait, ok := g.Busy(now); !ok || wait != 0 {
		t.Fatalf("while the probe is out: %s %v", wait, ok)
	}
	p.Done(now, outcome.Unavailable)
	if _, ok := g.Busy(now); ok {
		t.Fatal("busy after the probe failed otherwise")
	}
}
