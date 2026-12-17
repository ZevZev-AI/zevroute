package telemetry

import (
	"testing"
	"time"
)

func TestRingFilters(t *testing.T) {
	r := NewRing(10)
	now := time.Now()
	add := func(id, result, layer string) {
		now = now.Add(time.Millisecond)
		r.Add(Trace{RequestID: id, Time: now, Scene: "s", Result: result, FallbackLayer: layer})
	}
	add("clean", "ok", "none")
	add("fell-back", "ok", "L5")
	add("failed", "overloaded", "L6")
	add("failed-direct", "unavailable", "none")
	ids := func(f Filter) []string {
		var out []string
		for _, t := range r.Query(f) {
			out = append(out, t.RequestID)
		}
		return out
	}
	for name, c := range map[string]struct {
		f    Filter
		want []string
	}{
		"all":      {Filter{}, []string{"failed-direct", "failed", "fell-back", "clean"}},
		"failed":   {Filter{OnlyFailed: true}, []string{"failed-direct", "failed"}},
		"fallback": {Filter{OnlyFallback: true}, []string{"failed", "fell-back"}},
		"degraded": {Filter{OnlyDegraded: true}, []string{"failed-direct", "failed", "fell-back"}},
	} {
		got := ids(c.f)
		if len(got) != len(c.want) {
			t.Fatalf("%s: got %v, want %v", name, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%s: got %v, want %v", name, got, c.want)
			}
		}
	}
}
