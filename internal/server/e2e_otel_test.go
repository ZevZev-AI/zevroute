package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	zotel "github.com/ZevZev-AI/zevroute/internal/otel"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

func attr(kv []attribute.KeyValue, key string) attribute.Value {
	for _, a := range kv {
		if string(a.Key) == key {
			return a.Value
		}
	}
	return attribute.Value{}
}

// One server span per request under the caller's trace, one client span
// per attempt that was sent, skips as events.
func TestOTelSpans(t *testing.T) {
	h := newHarness(t)
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	h.srv.Tracing = zotel.NewWithProvider(tp)

	h.mock.Set("m-a", mockupstream.Behavior{Status: 500})
	h.mock.Set("m-b", mockupstream.Behavior{Status: 502})
	const parent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	r := h.call("basic", text, "traceparent", parent)
	expect(t, r, 200, "c", "L5")

	spans := rec.Ended()
	if len(spans) != 4 {
		t.Fatalf("spans = %d", len(spans))
	}
	var root sdktrace.ReadOnlySpan
	var attempts []sdktrace.ReadOnlySpan
	for _, s := range spans {
		if s.SpanKind() == trace.SpanKindServer {
			root = s
		} else {
			attempts = append(attempts, s)
		}
	}
	if root == nil || root.Name() != "zevroute basic" || root.SpanContext().TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" ||
		root.Parent().SpanID().String() != "00f067aa0ba902b7" {
		t.Fatalf("root span %+v", root)
	}
	if attr(root.Attributes(), "zevroute.fallback_layer").AsString() != "L5" || attr(root.Attributes(), "zevroute.request_id").AsString() == "" {
		t.Fatalf("root attributes %v", root.Attributes())
	}
	if root.Status().Code == codes.Error {
		t.Fatal("a served request is not an error")
	}
	for _, a := range attempts {
		if a.Parent().SpanID() != root.SpanContext().SpanID() || a.SpanKind() != trace.SpanKindClient {
			t.Fatalf("attempt %s is not a child of the request", a.Name())
		}
	}
	if attempts[0].Name() != "attempt a" || attempts[0].Status().Code != codes.Error ||
		attr(attempts[0].Attributes(), "http.response.status_code").AsInt64() != 500 {
		t.Fatalf("first attempt %s %v %v", attempts[0].Name(), attempts[0].Status(), attempts[0].Attributes())
	}
	if attempts[0].StartTime().After(attempts[2].StartTime()) || attempts[2].EndTime().After(root.EndTime()) {
		t.Fatal("attempt times are off")
	}

	// A skipped candidate is an event on the request span.
	rec2 := tracetest.NewSpanRecorder()
	h.srv.Tracing = zotel.NewWithProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec2)))
	r = h.call("video", `{"messages":[{"role":"user","content":[{"type":"video_url","video_url":{"url":"https://x/v.mp4"}}]}]}`)
	expect(t, r, 200, "v", "")
	for _, s := range rec2.Ended() {
		if s.SpanKind() == trace.SpanKindServer {
			ev := s.Events()
			if len(ev) != 1 || ev[0].Name != "skipped" || attr(ev[0].Attributes, "zevroute.target").AsString() != "a" {
				t.Fatalf("events = %+v", ev)
			}
			return
		}
	}
	t.Fatal("no request span")
}

// The exporter speaks OTLP/HTTP to the collector.
func TestOTelExportsOverHTTP(t *testing.T) {
	var got atomic.Int64
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/traces" && r.Header.Get("X-Api-Key") == "k1" {
			got.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()
	exp, err := zotel.New(context.Background(), zotel.Options{Endpoint: collector.URL, Headers: map[string]string{"X-Api-Key": "k1"}})
	if err != nil {
		t.Fatal(err)
	}
	exp.Export(context.Background(), telemetry.Trace{RequestID: "r1", Scene: "s", Result: "ok", Attempts: []telemetry.Attempt{{Stage: "s1", Target: "a", Outcome: "ok", MS: 5}}})
	if err := exp.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got.Load() == 0 {
		t.Fatal("collector received nothing")
	}
	if _, err := zotel.New(context.Background(), zotel.Options{Endpoint: "collector:4318"}); err == nil {
		t.Fatal("an endpoint without scheme must be rejected")
	}
}
