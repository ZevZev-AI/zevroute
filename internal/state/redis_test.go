package state

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/ZevZev-AI/zevroute/internal/breaker"
	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

func newRedis(t *testing.T) (*miniredis.Miniredis, func() *Redis) {
	t.Helper()
	mr := miniredis.RunT(t)
	return mr, func() *Redis {
		c := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
		t.Cleanup(func() { c.Close() })
		return NewRedis(c, RedisOptions{})
	}
}

func TestRedisWindowQuotaSharedAcrossReplicas(t *testing.T) {
	_, open := newRedis(t)
	a, b := open(), open()
	now := time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC)
	win := time.Hour
	ra, ok, err := a.ReserveWindow("provider:p", 2, win, now)
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, ok, _ := b.ReserveWindow("provider:p", 2, win, now); !ok {
		t.Fatal("second reservation fits")
	}
	if _, ok, _ := a.ReserveWindow("provider:p", 2, win, now); ok {
		t.Fatal("third reservation must exceed the shared limit")
	}
	ra()
	ra() // idempotent
	if _, ok, _ := b.ReserveWindow("provider:p", 2, win, now); !ok {
		t.Fatal("released capacity is reusable on another replica")
	}
	if _, ok, _ := b.ReserveWindow("provider:p", 2, win, now.Add(time.Hour)); !ok {
		t.Fatal("next window starts empty")
	}
}

func TestRedisQuotaFailsClosed(t *testing.T) {
	mr, open := newRedis(t)
	s := open()
	mr.Close()
	_, ok, err := s.ReserveWindow("provider:p", 10, time.Hour, time.Now())
	if ok || err == nil {
		t.Fatalf("ok=%v err=%v: an unreachable store must refuse quota", ok, err)
	}
}

func sharedCfg() config.BreakerConfig {
	c := config.DefaultBreaker
	c.State = "shared"
	c.MinSamples, c.CooldownMS, c.MaxCooldownMS = 4, 1000, 4000
	c.FastTripCount = 0
	c.RampSteps, c.RampStepMS, c.RampMinSamples = []int{20, 100}, 1000, 2
	return c
}

func replica(t *testing.T, s *Redis) *breaker.Registry {
	r := breaker.NewRegistry()
	r.UseShared(s, breaker.SharedOptions{Refresh: time.Millisecond, Sync: true})
	return r
}

func record(t *testing.T, g *breaker.Guard, now time.Time, c outcome.Class) {
	t.Helper()
	p, ok := g.Acquire(now)
	if !ok {
		t.Fatal("denied")
	}
	p.Done(now, c)
}

// eventually polls until the cached shared state converges.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal(what)
}

func TestSharedBreakerAcrossReplicas(t *testing.T) {
	_, open := newRedis(t)
	store := open()
	ra, rb := replica(t, store), replica(t, store)
	cfg := sharedCfg()
	// Each replica alone sees too few samples to trip its local breaker,
	// but together they reach min_samples.
	now := time.Now()
	ga, gb := ra.Get("t", cfg), rb.Get("t", cfg)
	record(t, ga, now, outcome.Unavailable)
	record(t, ga, now, outcome.Unavailable)
	record(t, gb, now, outcome.Unavailable)
	record(t, gb, now, outcome.Unavailable)
	eventually(t, "replica a must see the shared open state", func() bool { return !ga.Allowed(now) })
	eventually(t, "replica b must see the shared open state", func() bool { return !gb.Allowed(now) })
	if st := ra.Snapshot(now)["t"]; st.Local != breaker.Closed || st.Shared != breaker.Open {
		t.Fatalf("status = %+v", st)
	}

	// After the cooldown exactly one replica gets the probe.
	later := now.Add(1100 * time.Millisecond)
	pa, okA := ga.Acquire(later)
	_, okB := gb.Acquire(later)
	if !okA || !pa.Probe() || okB {
		t.Fatalf("probe a=%v(%v) b=%v: want a single cluster-wide probe", okA, pa.Probe(), okB)
	}
	pa.Done(later, outcome.OK)
	eventually(t, "replica b must see the ramp", func() bool { return gb.State(later) == breaker.Ramping && gb.Factor(later) == 0.2 })

	// Ramp samples from both replicas advance the shared step.
	step := later.Add(1100 * time.Millisecond)
	record(t, ga, step, outcome.OK)
	record(t, gb, step, outcome.OK)
	eventually(t, "ramp must complete", func() bool { return ga.Factor(step) == 1 && gb.Factor(step) == 1 })
}

// A replica that saw no failure itself knows that overload opened the breaker.
func TestSharedBreakerTellsOverload(t *testing.T) {
	for _, c := range []outcome.Class{outcome.Overloaded, outcome.Unavailable} {
		_, open := newRedis(t)
		store := open()
		ga, gb := replica(t, store).Get("t", sharedCfg()), replica(t, store).Get("t", sharedCfg())
		now := time.Now()
		for range 4 {
			record(t, ga, now, c)
		}
		eventually(t, "replica b must see the shared open state", func() bool { return !gb.Allowed(now) })
		if wait, busy := gb.Busy(now); busy != (c == outcome.Overloaded) || busy && wait <= 0 {
			t.Errorf("%s: busy = %v, %s", c, busy, wait)
		}
	}
}

func TestSharedBreakerFailsOpen(t *testing.T) {
	mr, open := newRedis(t)
	store := open()
	var errs atomic.Int32
	store.OnError = func(string, error) { errs.Add(1) }
	r := breaker.NewRegistry()
	r.UseShared(store, breaker.SharedOptions{Refresh: time.Millisecond, Sync: true})
	g := r.Get("t", sharedCfg())
	mr.Close()
	now := time.Now()
	for i := 0; i < 3; i++ {
		record(t, g, now, outcome.OK)
	}
	if !g.Allowed(now) || g.Factor(now) != 1 {
		t.Fatal("an unreachable store must leave the breaker closed")
	}
	if errs.Load() == 0 {
		t.Fatal("store errors must be reported")
	}
}

func TestKVBothStores(t *testing.T) {
	mr := miniredis.RunT(t)
	r, err := OpenRedis("redis://"+mr.Addr(), RedisOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, kv := range map[string]KV{"local": NewLocal(), "redis": r} {
		if ok, _ := kv.SetValueNX(ctx, "k", []byte("lease"), time.Minute); !ok {
			t.Fatalf("%s: first NX failed", name)
		}
		if ok, _ := kv.SetValueNX(ctx, "k", []byte("other"), time.Minute); ok {
			t.Fatalf("%s: second NX succeeded", name)
		}
		if ok, _ := kv.DeleteValueIf(ctx, "k", []byte("other")); ok {
			t.Fatalf("%s: delete with wrong value succeeded", name)
		}
		_ = kv.SetValue(ctx, "k", []byte("ready"), time.Minute)
		if v, ok, _ := kv.GetValue(ctx, "k"); !ok || string(v) != "ready" {
			t.Fatalf("%s: get = %q %v", name, v, ok)
		}
		if ok, _ := kv.DeleteValueIf(ctx, "k", []byte("ready")); !ok {
			t.Fatalf("%s: delete failed", name)
		}
		if _, ok, _ := kv.GetValue(ctx, "k"); ok {
			t.Fatalf("%s: value survived delete", name)
		}
	}
	// Expiry.
	l := NewLocal()
	_ = l.SetValue(ctx, "e", []byte("x"), time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	if _, ok, _ := l.GetValue(ctx, "e"); ok {
		t.Fatal("local value did not expire")
	}
}
