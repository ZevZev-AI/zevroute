package server_test

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/internal/breaker"
	"github.com/ZevZev-AI/zevroute/internal/shadow"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

func (h *harness) shadowTrace(reqID, rule string) telemetry.Trace {
	h.t.Helper()
	for i := 0; i < 200; i++ {
		for _, tr := range h.shadowRing.Query(telemetry.Filter{RequestID: reqID, Limit: 10}) {
			if tr.Shadow != nil && tr.Shadow.Rule == rule {
				return tr
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("no shadow trace for %s/%s", reqID, rule)
	return telemetry.Trace{}
}

func shadowCount(h *harness, scene, rule, target, result string) float64 {
	return testutil.ToFloat64(h.exec.Metrics.ShadowJobs.WithLabelValues(scene, rule, target, result))
}

func TestInlineShadowComparesWithoutTouchingTheCaller(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Content: "primary answer"})
	h.mock.Set("m-c", mockupstream.Behavior{Content: "shadow answer, longer", StreamChunks: 3})
	r := h.call("shadowed", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`, "X-ZR-Request-Id", "sh-1")
	if r.status != 200 || r.header.Get("X-ZR-Target") != "a" {
		t.Fatalf("%d %v", r.status, r.header)
	}
	tr := h.shadowTrace("sh-1", "eval-c")
	sh := tr.Shadow
	if tr.Mode != "shadow" || sh.Result.Class != "ok" || sh.Agreement != "both_ok" || sh.Generation != 2 || sh.ID != shadow.ID(2, "eval-c", "sh-1") {
		t.Fatalf("shadow = %+v", sh)
	}
	// The primary was streamed (the mock sends "primary answer[i]" three
	// times); its text was reassembled from the SSE frames for the comparison.
	if sh.Primary == nil || sh.Primary.Target != "a" || sh.Primary.OutputChars != 3*len("primary answer[0]") || sh.Result.OutputChars != len("shadow answer, longer") {
		t.Fatalf("summaries = %+v / %+v", sh.Primary, sh.Result)
	}
	if got := h.mock.LastHeader("m-c").Get("X-ZR-Shadow-Id"); got != sh.ID {
		t.Fatalf("shadow id header = %q", got)
	}
	// Single buffered attempt; shadow traffic stays out of request metrics.
	if h.mock.Calls("m-c") != 1 || testutil.ToFloat64(h.exec.Metrics.Attempts.WithLabelValues("shadowed", "s1", "c", "ok")) != 0 {
		t.Fatal("shadow call counted as a primary attempt")
	}
	if testutil.ToFloat64(h.exec.Metrics.ShadowAgreement.WithLabelValues("shadowed", "eval-c", "c", "both_ok")) != 1 {
		t.Fatal("agreement not counted")
	}
	// The durable rule has no sink here.
	if shadowCount(h, "shadowed", "eval-b", "b", "enqueue_failed") != 1 {
		t.Fatal("durable rule without sink not counted")
	}
}

func TestShadowFailureNeverReachesTheCaller(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-c", mockupstream.Behavior{Status: 500})
	r := h.call("shadowed", text, "X-ZR-Request-Id", "sh-2")
	expect(t, r, 200, "a", "none")
	if sh := h.shadowTrace("sh-2", "eval-c").Shadow; sh.Agreement != "primary_only" || sh.Result.OK {
		t.Fatalf("shadow = %+v", sh)
	}
	// Shadow failures must not open the target's breaker for real traffic:
	// 25 failures would (min_samples 20, open_ratio 0.5) if they counted.
	for i := 0; i < 25; i++ {
		id := "sh-2-" + string(rune('a'+i))
		expect(t, h.call("shadowed", text, "X-ZR-Request-Id", id), 200, "a", "none")
		h.shadowTrace(id, "eval-c")
	}
	if st := h.exec.Breakers.Snapshot(time.Now())["c"]; st.State != breaker.Closed {
		t.Fatalf("breaker of c = %+v after shadow failures", st)
	}
}

func TestShadowExcludedWhenPrimaryIsTheShadowTarget(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Status: 503})
	r := h.call("shadowed", text, "X-ZR-Request-Id", "sh-3")
	expect(t, r, 200, "c", "L4")
	deadline := time.Now().Add(time.Second)
	for shadowCount(h, "shadowed", "eval-c", "c", "excluded") != 1 {
		if time.Now().After(deadline) {
			t.Fatal("exclude_if_primary not applied")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if h.mock.Calls("m-c") != 1 {
		t.Fatalf("c called %d times", h.mock.Calls("m-c"))
	}
}

func TestConcurrentShadowStartsWithThePrimary(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Content: `{"x":1}`, DelayMS: 300})
	h.mock.Set("m-c", mockupstream.Behavior{Content: `not json`})
	start := time.Now()
	r := h.call("shadow-concurrent", text, "X-ZR-Request-Id", "sh-4")
	expect(t, r, 200, "a", "none")
	tr := h.shadowTrace("sh-4", "conc")
	// The shadow call began while the primary was still running.
	if !tr.Time.Before(start.Add(200 * time.Millisecond)) {
		t.Fatalf("shadow started %v after the request", tr.Time.Sub(start))
	}
	// The scene's JSON contract applies to the shadow call too: c's prose
	// answer is invalid_output, so only the primary succeeded.
	sh := tr.Shadow
	if sh.Agreement != "primary_only" || sh.Result.Class != "invalid_output" || sh.Primary == nil || sh.Primary.JSONValid == nil || !*sh.Primary.JSONValid {
		t.Fatalf("shadow = %+v primary=%+v", sh, sh.Primary)
	}
	if testutil.ToFloat64(h.exec.Metrics.ShadowJSON.WithLabelValues("shadow-concurrent", "conc", "c", "primary", "true")) != 1 {
		t.Fatal("primary JSON validity not counted")
	}
}

func TestDurableShadowThroughRedisStream(t *testing.T) {
	h := newHarness(t)
	mr := miniredis.RunT(t)
	sink, err := shadow.OpenRedisStream("redis://"+mr.Addr(), "zr:shadow")
	if err != nil {
		t.Fatal(err)
	}
	h.srv.Shadow.Sink = sink
	h.mock.Set("m-b", mockupstream.Behavior{Content: "from b"})
	r := h.call("shadowed", text, "X-ZR-Request-Id", "sh-5")
	expect(t, r, 200, "a", "none")
	deadline := time.Now().Add(2 * time.Second)
	for shadowCount(h, "shadowed", "eval-b", "b", "enqueued") != 1 {
		if time.Now().After(deadline) {
			t.Fatal("not enqueued")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if h.mock.Calls("m-b") != 0 {
		t.Fatal("durable job ran in the gateway")
	}
	// A worker (here: the same runner) consumes and runs the job.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = sink.Consume(ctx, "workers", "w1", 2, func(ctx context.Context, job shadow.Job) { h.srv.Shadow.Runner.Run(ctx, job) })
		close(done)
	}()
	tr := h.shadowTrace("sh-5", "eval-b")
	cancel()
	<-done
	if sh := tr.Shadow; sh.Delivery != "durable" || sh.Agreement != "both_ok" || sh.Primary == nil || sh.Primary.Target != "a" {
		t.Fatalf("shadow = %+v", sh)
	}
	if p := mr.Exists("zr:shadow"); !p {
		t.Fatal("stream missing")
	}
}
