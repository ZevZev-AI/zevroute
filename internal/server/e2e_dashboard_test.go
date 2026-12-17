package server_test

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

// The stage funnel counts, per stage a request entered, how it left.
func TestStageFunnelMetric(t *testing.T) {
	h := newHarness(t)
	stage := func(scene, st, res string) float64 {
		return testutil.ToFloat64(h.exec.Metrics.Stages.WithLabelValues(scene, st, res))
	}
	// Served by the first stage.
	expect(t, h.call("slow", text), 200, "a", "none")
	// The first stage fails: moved on, served by the second.
	h.mock.Set("m-a", mockupstream.Behavior{Status: 503})
	r := h.call("slow", text)
	expect(t, r, 200, "c", "L5")
	// Both fail: ended in the second stage.
	h.mock.Set("m-c", mockupstream.Behavior{Status: 503})
	h.call("slow", text)
	// A static answer after every stage failed still ended there.
	h.call("static", text)

	for _, c := range []struct {
		scene, stage, result string
		want                 float64
	}{
		{"slow", "s1", "served", 1}, {"slow", "s1", "next", 2}, {"slow", "s1", "ended", 0},
		{"slow", "s2", "served", 1}, {"slow", "s2", "ended", 1},
		{"static", "s1", "ended", 1}, {"static", "s1", "served", 0},
	} {
		if got := stage(c.scene, c.stage, c.result); got != c.want {
			t.Errorf("%s/%s %s = %v, want %v", c.scene, c.stage, c.result, got, c.want)
		}
	}
	// Attempt offsets: the second stage's attempt starts after the first.
	at := r.trace.Attempts
	if len(at) != 2 || at[0].StartMS > at[1].StartMS {
		t.Fatalf("attempt offsets %+v", at)
	}
}
