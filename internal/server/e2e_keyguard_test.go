package server_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/ops"
	"github.com/ZevZev-AI/zevroute/internal/release"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const keyGuardTmpl = `
schema_version: 1
providers:
  pk:
    dialect: openai
    base_url: "{{MOCK}}/v1"
    credentials: [{ref: "env://ZR_T_A1", alias: k1}, {ref: "env://ZR_T_A2", alias: k2}]
    key_auto_disable: {failures: 2}
targets:
  kt: {provider: pk, model: m-key}
scenes:
  keys:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: kt}]}
`

func TestKeyAutoDisable(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), keyGuardTmpl)
	mem, _, w := withSwitches(t, h)
	mgr := &release.Manager{Store: mem, Prefix: "/zevroute/v1"}
	g := &credential.Guard{
		Switched: func(p, k string) bool { return w.Current().KeyDisabled(p, k, time.Now()) != "" },
		Disable: func(ctx context.Context, p, k, reason string) error {
			return mgr.SetSwitch(ctx, ops.Switch{ID: ops.KeySwitchID(p, k), Type: ops.DisableKey, Provider: p, Key: k,
				Reason: reason, By: "zevroute/test", CreatedAt: time.Now().UTC()}, true)
		},
	}
	h.exec.KeyGuard, h.exec.Keys.Disabled = g, g.Disabled
	h.mock.Set("m-key", mockupstream.Behavior{KeyStatus: map[string]int{"secret-key-one": 401}})

	// k1 is rejected and cools; k2 serves. Two such failures disable k1.
	for i := 0; i < 2; i++ {
		r := h.call("keys", text)
		expect(t, r, 200, "kt", "L3")
		if a := r.trace.Attempts[0]; a.Key != "k1" || a.Outcome != "upstream_auth" {
			t.Fatalf("attempt %d = %+v", i, a)
		}
		// Let the cooldown lapse so the next request tries k1 again.
		h.exec.Keys.Cool(h.srv.Snapshot().Providers["pk"], "k1", time.Nanosecond, time.Now())
		time.Sleep(time.Millisecond)
	}
	g.Wait()
	id := ops.KeySwitchID("pk", "k1")
	waitFor(t, func() bool { return w.Current().KeyDisabled("pk", "k1", time.Now()) == id })
	s, ok, err := ops.Get(context.Background(), mem, "/zevroute/v1", id)
	if err != nil || !ok || s.ExpiresAt != nil || s.By != "zevroute/test" || !strings.Contains(s.Reason, "2 consecutive upstream_auth") {
		t.Fatalf("switch = %+v %v %v", s, ok, err)
	}
	if recs, _ := mgr.Audit(context.Background(), 1); len(recs) != 1 || recs[0].Action != "switch.set" || recs[0].Switch.Key != "k1" {
		t.Fatalf("audit = %+v", recs)
	}

	// k1 is out of the pool: requests go straight to k2.
	before := len(h.mock.Auths("m-key"))
	r := h.call("keys", text)
	expect(t, r, 200, "kt", "none")
	if got := h.mock.Auths("m-key")[before:]; len(got) != 1 || got[0] != "secret-key-two" {
		t.Fatalf("auths after disable = %v", got)
	}

	// k2 failing too is the last usable key: it cools but stays enabled.
	h.mock.Set("m-key", mockupstream.Behavior{Status: 401})
	for i := 0; i < 3; i++ {
		h.call("keys", text)
		h.exec.Keys.Cool(h.srv.Snapshot().Providers["pk"], "k2", time.Nanosecond, time.Now())
		time.Sleep(time.Millisecond)
	}
	g.Wait()
	if g.Disabled("pk", "k2") {
		t.Fatal("the last usable key was disabled")
	}

	// Deleting the switch restores k1.
	if err := mgr.DeleteSwitch(context.Background(), id, "ops", "rotated"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !g.Disabled("pk", "k1") })
	h.mock.Set("m-key", mockupstream.Behavior{})
	before = len(h.mock.Auths("m-key"))
	r = h.call("keys", text)
	expect(t, r, 200, "kt", "none")
	if got := h.mock.Auths("m-key")[before:]; len(got) != 1 || got[0] != "secret-key-one" {
		t.Fatalf("auths after restore = %v", got)
	}
}
