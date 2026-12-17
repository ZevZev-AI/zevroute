package ops

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/kv"
)

func TestValidate(t *testing.T) {
	now := time.Now()
	long := now.Add(8 * 24 * time.Hour)
	cases := map[string]struct {
		s    Switch
		want string
	}{
		"no reason":         {Switch{ID: "a", Type: DisableTarget, Target: "t"}, "reason"},
		"bad id":            {Switch{ID: "A/B", Type: DisableTarget, Target: "t", Reason: "r"}, "invalid id"},
		"unknown type":      {Switch{ID: "a", Type: "nuke", Reason: "r"}, "unknown type"},
		"missing target":    {Switch{ID: "a", Type: DisableTarget, Reason: "r"}, "needs target"},
		"pause needs stage": {Switch{ID: "a", Type: PauseStage, Scene: "s", Reason: "r"}, "needs stage"},
		"force needs scene": {Switch{ID: "a", Type: ForceTarget, Target: "t", Reason: "r"}, "needs scene"},
		"scale zero":        {Switch{ID: "a", Type: ScaleWeight, Target: "t", Reason: "r"}, "factor"},
		"stray factor":      {Switch{ID: "a", Type: DisableTarget, Target: "t", Factor: 2, Reason: "r"}, "does not take factor"},
		"stray exclusive":   {Switch{ID: "a", Type: DisableTarget, Target: "t", Exclusive: true, Reason: "r"}, "does not take exclusive"},
		"bad glob":          {Switch{ID: "a", Type: DisableModel, Model: "[", Reason: "r"}, "glob"},
		"bad fail mode":     {Switch{ID: "a", Type: DisableTarget, Target: "t", FailMode: "maybe", Reason: "r"}, "fail_mode"},
		"ttl too long":      {Switch{ID: "a", Type: DisableTarget, Target: "t", Reason: "r", CreatedAt: now, ExpiresAt: &long}, "ttl"},
	}
	for name, c := range cases {
		err := c.s.Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	ok := Switch{ID: "sw-1", Type: ScaleWeight, Target: "t", Factor: 0.5, Reason: "recovering"}
	if err := ok.Validate(); err != nil || ok.Mode() != FailOpen {
		t.Fatalf("valid switch: %v mode=%s", err, ok.Mode())
	}
	if (&Switch{Type: PauseStage}).Mode() != FailClosed {
		t.Fatal("pause defaults to fail_closed")
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWatcherFollowsAndGoesStale(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const prefix = "/zr"
	mem := kv.NewMem()
	now := time.Now()
	var clock atomic.Int64
	clock.Store(now.UnixNano())
	w := &Watcher{Source: mem, Prefix: prefix, StaleAfter: time.Minute, ResyncEvery: 20 * time.Millisecond,
		Now: func() time.Time { return time.Unix(0, clock.Load()) }}
	exp := now.Add(time.Hour)
	force := Switch{ID: "f", Type: ForceTarget, Scene: "s", Target: "t", Reason: "r", CreatedAt: now, ExpiresAt: &exp}
	if err := Put(ctx, mem, prefix, force, now); err != nil {
		t.Fatal(err)
	}
	rev, err := w.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	go w.Run(ctx, rev)
	if tgt, _, _ := w.Current().Forced("s", now); tgt != "t" {
		t.Fatal("force not loaded")
	}
	dis := Switch{ID: "d", Type: DisableTarget, Target: "t", Reason: "r", CreatedAt: now}
	_ = Put(ctx, mem, prefix, dis, now)
	waitUntil(t, func() bool { n, _, _ := w.Status(); return n == 2 })

	// TTL expiry in the store removes the switch.
	mem.Expire(now.Add(2 * time.Hour))
	waitUntil(t, func() bool { n, _, _ := w.Status(); return n == 1 })

	// Store unreachable: after StaleAfter, fail_open switches stop applying
	// but fail_closed ones stay.
	_ = Put(ctx, mem, prefix, force, now) // back (no TTL check in Mem for this write)
	waitUntil(t, func() bool { n, _, _ := w.Status(); return n == 2 })
	mem.SetFail(errors.New("down"))
	clock.Add(int64(2 * time.Minute))
	waitUntil(t, func() bool { _, _, stale := w.Status(); return stale })
	v := w.Current()
	at := time.Unix(0, clock.Load())
	if tgt, _, _ := v.Forced("s", at); tgt != "" {
		t.Fatal("stale fail_open force still applies")
	}
	if v.Disabled("s", target("t", "p"), at) != "d" {
		t.Fatal("stale fail_closed disable must still apply")
	}
	// Recovery.
	mem.SetFail(nil)
	waitUntil(t, func() bool { _, _, stale := w.Status(); return !stale })
	if tgt, _, _ := w.Current().Forced("s", at); tgt != "t" {
		t.Fatal("force did not come back after recovery")
	}
}
