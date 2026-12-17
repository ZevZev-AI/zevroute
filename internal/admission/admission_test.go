package admission

import "testing"

func TestPriorityShedAndDrain(t *testing.T) {
	c := New(10)
	var rel []func()
	for i := 0; i < 8; i++ {
		r, reason := c.Acquire("s", 0, "critical")
		if reason != "" {
			t.Fatal(reason)
		}
		rel = append(rel, r)
	}
	if _, reason := c.Acquire("s", 0, "batch"); reason != "shed_batch" {
		t.Fatalf("reason = %q", reason)
	}
	if r, reason := c.Acquire("s", 0, "standard"); reason != "" {
		t.Fatal(reason)
	} else {
		rel = append(rel, r)
	}
	if r, reason := c.Acquire("other", 0, "standard"); reason != "" {
		t.Fatal(reason)
	} else {
		r() // 10 in flight would hit the instance limit below
	}
	if _, reason := c.Acquire("s", 9, "critical"); reason != "scene_full" {
		t.Fatalf("reason = %q", reason)
	}
	for _, r := range rel {
		r()
		r() // idempotent
	}
	if c.Inflight() != 0 {
		t.Fatalf("inflight = %d", c.Inflight())
	}
	c.Drain()
	if _, reason := c.Acquire("s", 0, "critical"); reason != "draining" {
		t.Fatal("draining must reject")
	}
}
