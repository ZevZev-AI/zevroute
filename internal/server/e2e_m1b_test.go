package server_test

import (
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/ZevZev-AI/zevroute/internal/state"
)

func TestWindowQuotaSharedAcrossInstances(t *testing.T) {
	mr := miniredis.RunT(t)
	open := func() state.Store {
		c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { c.Close() })
		return state.NewRedis(c, state.RedisOptions{})
	}
	h1 := newHarnessWith(t, nil, nil, open())
	h2 := newHarnessWith(t, h1.mock, h1.ms, open())

	// requests: 3 per window, shared by both instances.
	for i, h := range []*harness{h1, h2, h1} {
		if r := h.call("shared-quota", text); r.header.Get("X-ZR-Target") != "qs" {
			t.Fatalf("request %d: target %s, trace %s", i, r.header.Get("X-ZR-Target"), outcomes(r.trace))
		}
	}
	r := h2.call("shared-quota", text)
	expect(t, r, 200, "c", "L2")
	if got := outcomes(r.trace); got != "qs:skipped(quota_exhausted) c:ok" {
		t.Fatalf("trace = %s", got)
	}
	// scope provider_scene: another scene has its own counter.
	expect(t, h2.call("shared-quota-2", text), 200, "qs", "none")

	// An unreachable store fails closed: the quota target is skipped.
	mr.Close()
	r = h1.call("shared-quota", text)
	expect(t, r, 200, "c", "")
	if got := outcomes(r.trace); got != "qs:skipped(quota_unavailable) c:ok" {
		t.Fatalf("trace = %s", got)
	}
}

func TestVariantRoutesToItsChain(t *testing.T) {
	h := newHarness(t)
	r := h.call("canary", text)
	expect(t, r, 200, "b", "none")
	if r.header.Get("X-ZR-Variant") != "to-b" || r.trace.Variant != "to-b" {
		t.Fatalf("variant header=%q trace=%q", r.header.Get("X-ZR-Variant"), r.trace.Variant)
	}
}

func TestAdaptiveSpilloverWhenBreakerOpen(t *testing.T) {
	h := newHarness(t)
	// d is unreachable and fast-trips after one connect failure.
	r := h.call("adaptive", text)
	expect(t, r, 200, "b", "L5")
	if got := outcomes(r.trace); got != "d:connect_failed b:ok" {
		t.Fatalf("first trace = %s", got)
	}
	// Breaker open: d's share spills to c inside the same stage instead of
	// leaving the stage.
	r = h.call("adaptive", text)
	expect(t, r, 200, "c", "L2")
	if got := outcomes(r.trace); got != "d:skipped(breaker_open) c:ok" || r.header.Get("X-ZR-Stage") != "s1" {
		t.Fatalf("second trace = %s stage = %s", got, r.header.Get("X-ZR-Stage"))
	}
}
