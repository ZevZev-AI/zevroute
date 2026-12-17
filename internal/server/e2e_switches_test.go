package server_test

import (
	"context"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/internal/ops"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

func withSwitches(t *testing.T, h *harness) (*kv.Mem, func(ops.Switch), *ops.Watcher) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	const prefix = "/zevroute/v1"
	mem := kv.NewMem()
	w := &ops.Watcher{Source: mem, Prefix: prefix}
	rev, err := w.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	go w.Run(ctx, rev)
	h.exec.Switches = func() planner.Switches { return w.Current() }
	set := func(s ops.Switch) {
		t.Helper()
		n, _, _ := w.Status()
		now := time.Now()
		s.Reason, s.CreatedAt = "test", now
		exp := now.Add(time.Hour)
		s.ExpiresAt = &exp
		if err := ops.Put(ctx, mem, prefix, s, now); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { m, _, _ := w.Status(); return m == n+1 })
	}
	return mem, set, w
}

func TestSwitchesSteerTraffic(t *testing.T) {
	h := newHarness(t)
	_, set, _ := withSwitches(t, h)

	// basic: primary [a, b] ordered, backup [c].
	set(ops.Switch{ID: "off-a", Type: ops.DisableTarget, Target: "a"})
	r := h.call("basic", text)
	expect(t, r, 200, "b", "L2")
	if len(r.trace.Switches) != 1 || r.trace.Switches[0] != "off-a" {
		t.Fatalf("trace switches = %v", r.trace.Switches)
	}

	set(ops.Switch{ID: "pause-primary", Type: ops.PauseStage, Scene: "basic", Stage: "primary"})
	r = h.call("basic", text)
	expect(t, r, 200, "c", "")

	// force_target beats pause and the chain; scoped to its scene.
	set(ops.Switch{ID: "force-b", Type: ops.ForceTarget, Scene: "basic", Target: "b", Exclusive: true})
	r = h.call("basic", text)
	expect(t, r, 200, "b", "")
	r = h.call("domain", text) // s1: a (disabled), a2, c
	expect(t, r, 200, "a2", "L2")
}

func TestSwitchCheckedAgainBeforeSending(t *testing.T) {
	h := newHarness(t)
	_, set, _ := withSwitches(t, h)
	// a fails slowly; while it is in flight an operator disables b. The plan
	// still lists b, but the request must not be sent there.
	h.mock.Set("m-a", mockupstream.Behavior{Status: 500, DelayMS: 300})
	done := make(chan reply, 1)
	go func() { done <- h.call("basic", text) }()
	time.Sleep(100 * time.Millisecond)
	set(ops.Switch{ID: "off-b", Type: ops.DisableTarget, Target: "b"})
	r := <-done
	expect(t, r, 200, "c", "L5")
	if h.mock.Calls("m-b") != 0 {
		t.Fatal("b was called after being disabled")
	}
	if got := outcomes(r.trace); got != "a:unavailable b:skipped(switch_disabled) c:ok" {
		t.Fatalf("trace = %s", got)
	}
}
