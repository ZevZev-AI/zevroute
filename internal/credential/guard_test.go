package credential

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

type fakeSwitches struct {
	mu   sync.Mutex
	off  map[string]string // provider|key -> reason
	fail error
}

func (f *fakeSwitches) disable(_ context.Context, p, k, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.off[p+"|"+k] = reason
	return nil
}

func (f *fakeSwitches) switched(p, k string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.off[p+"|"+k]
	return ok
}

func guardProvider(keys ...string) *config.CProvider {
	p := &config.CProvider{Name: "p", KeyAutoDisable: config.CKeyAutoDisable{Failures: 3, Window: 10 * time.Minute}}
	for _, k := range keys {
		p.Spec.Credentials = append(p.Spec.Credentials, config.CredentialRef{Ref: "env://X", Alias: k})
	}
	return p
}

func TestGuardDisablesAfterConsecutiveFailures(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	sw := &fakeSwitches{off: map[string]string{}}
	var disabled, spared []string
	g := &Guard{Disable: sw.disable, Switched: sw.switched, Now: func() time.Time { return now },
		OnDisable: func(p, k string) { disabled = append(disabled, k) },
		OnSpared:  func(p, k string) { spared = append(spared, k) }}
	p := guardProvider("a", "b")
	fail := func(k string, cool time.Duration) {
		g.Observe(p, k, outcome.UpstreamAuth, cool)
		g.Wait()
	}

	// A success in between restarts the count; other outcomes do not count.
	fail("a", time.Minute)
	fail("a", time.Minute)
	g.Observe(p, "a", outcome.OK, 0)
	fail("a", time.Minute)
	g.Observe(p, "a", outcome.Overloaded, 5*time.Second)
	g.Observe(p, "a", outcome.Timeout, 0)
	fail("a", time.Minute)
	if len(disabled) != 0 {
		t.Fatalf("disabled early: %v", disabled)
	}
	// A quiet gap longer than cooldown + window restarts it too.
	now = now.Add(time.Minute + 10*time.Minute + time.Second)
	fail("a", time.Hour)
	fail("a", time.Hour)
	// Long cooldowns stretch the window: the next failure an hour later counts.
	now = now.Add(time.Hour + 5*time.Minute)
	fail("a", time.Hour)
	if len(disabled) != 1 || disabled[0] != "a" || !g.Disabled("p", "a") || sw.off["p|a"] == "" {
		t.Fatalf("disabled = %v, switches = %v", disabled, sw.off)
	}

	// The last usable key is never disabled.
	for i := 0; i < 3; i++ {
		fail("b", time.Minute)
	}
	if len(disabled) != 1 || len(spared) != 1 || g.Disabled("p", "b") {
		t.Fatalf("last key: disabled = %v, spared = %v", disabled, spared)
	}

	// Off, or a key-less provider, never counts.
	off := guardProvider("x", "y")
	off.KeyAutoDisable.Off = true
	for i := 0; i < 5; i++ {
		g.Observe(off, "x", outcome.UpstreamAuth, 0)
		g.Observe(p, "", outcome.UpstreamAuth, 0)
	}
	g.Wait()
	if len(disabled) != 1 {
		t.Fatalf("off: disabled = %v", disabled)
	}
}

func TestGuardPendingAndWriteFailure(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	sw := &fakeSwitches{off: map[string]string{}, fail: errors.New("store down")}
	g := &Guard{Disable: sw.disable, Switched: sw.switched, Now: func() time.Time { return now }}
	p := guardProvider("a", "b", "c")
	for i := 0; i < 3; i++ {
		g.Observe(p, "a", outcome.UpstreamAuth, 0)
	}
	g.Wait()
	// The write failed: the key is usable again and the count restarts.
	if g.Disabled("p", "a") {
		t.Fatal("a disabled although the switch was not stored")
	}

	// While a write is in flight the key is already out of the pool.
	sw.fail = nil
	block := make(chan struct{})
	g.Disable = func(ctx context.Context, pr, k, reason string) error { <-block; return sw.disable(ctx, pr, k, reason) }
	for i := 0; i < 3; i++ {
		g.Observe(p, "a", outcome.UpstreamAuth, 0)
	}
	pools := NewPools()
	pools.Disabled = g.Disabled
	t.Setenv("X", "v")
	for i := 0; i < 20; i++ {
		if k, err := pools.Pick(p, nil, now); err != nil || k.Alias == "a" {
			t.Fatalf("picked %q %v while a is being disabled", k.Alias, err)
		}
	}
	close(block)
	g.Wait()
	// Once the watcher would have the switch, the pending entry may lapse.
	now = now.Add(2 * pendingFor)
	if !g.Disabled("p", "a") {
		t.Fatal("switch not honoured")
	}
	// With a and b out, c is the last key and is spared.
	sw.off["p|b"] = "manual"
	for i := 0; i < 3; i++ {
		g.Observe(p, "c", outcome.UpstreamAuth, 0)
	}
	g.Wait()
	if g.Disabled("p", "c") {
		t.Fatal("last key disabled")
	}
	if _, err := pools.Pick(p, nil, now); err != nil {
		t.Fatalf("pick: %v", err)
	}
}
