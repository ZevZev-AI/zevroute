package usage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

type memSink struct {
	mu      sync.Mutex
	got     []Event
	batches int
	fail    bool
	block   chan struct{}
}

func (s *memSink) Name() string { return "mem" }

func (s *memSink) Send(ctx context.Context, b []Event) error {
	if s.block != nil {
		<-s.block
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, b...)
	s.batches++
	if s.fail {
		return errors.New("down")
	}
	return nil
}

func TestDispatcherBatchesAndFlushes(t *testing.T) {
	m := telemetry.NewMetrics()
	sink := &memSink{}
	d := New(Options{Batch: 2, Flush: 10 * time.Millisecond, Metrics: m}, sink)
	for i := 0; i < 5; i++ {
		d.Emit(Event{Target: "t"})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	d.Close(ctx)
	if len(sink.got) != 5 || sink.batches < 3 {
		t.Fatalf("got %d events in %d batches", len(sink.got), sink.batches)
	}
	if v := testutil.ToFloat64(m.UsageEvents.WithLabelValues("mem", "ok")); v != 5 {
		t.Fatalf("ok metric %v", v)
	}
	d.Emit(Event{}) // after Close: dropped, no panic
}

func TestDispatcherDropsWhenFull(t *testing.T) {
	m := telemetry.NewMetrics()
	sink := &memSink{block: make(chan struct{})}
	d := New(Options{Queue: 2, Batch: 1, Metrics: m}, sink)
	for i := 0; i < 10; i++ {
		d.Emit(Event{}) // never blocks
	}
	close(sink.block)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	d.Close(ctx)
	if v := testutil.ToFloat64(m.UsageEvents.WithLabelValues("mem", "dropped")); v < 7 {
		t.Fatalf("dropped %v", v)
	}
}

func TestWebhookSink(t *testing.T) {
	var got struct {
		Events []Event `json:"events"`
	}
	var auth string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	s := WebhookSink{URL: srv.URL, Headers: map[string]string{"Authorization": "Bearer t"}}
	ev := Event{RequestID: "r1", Target: "a", UpstreamID: "up-1", Tokens: telemetry.Tokens{In: 3, CachedIn: 1}}
	if err := s.Send(context.Background(), []Event{ev}); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer t" || len(got.Events) != 1 || got.Events[0].UpstreamID != "up-1" || got.Events[0].Tokens.CachedIn != 1 {
		t.Fatalf("webhook got %+v (auth %q)", got, auth)
	}
	status = http.StatusBadGateway
	if err := s.Send(context.Background(), []Event{ev}); err == nil {
		t.Fatal("5xx accepted")
	}
}
