// Package otel exports request traces as OpenTelemetry spans over OTLP/HTTP
// (design §11): one server span per request and one client span per attempt
// that reached the network; attempts skipped before sending become span
// events. Spans are built from the attempt trace after the request ends, so
// the request path carries no tracing work beyond W3C context extraction.
package otel

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// Options configure the exporter.
type Options struct {
	// Endpoint is the OTLP/HTTP collector URL, e.g. http://collector:4318
	// (the /v1/traces path is added when the URL has no path).
	Endpoint string
	// Headers are sent with every export (e.g. an API key).
	Headers map[string]string
	// SampleRatio samples root traces (0 < r <= 1); a sampled caller
	// context is always followed.
	SampleRatio float64
	Service     string
	Version     string
	Instance    string
}

// Exporter turns attempt traces into spans.
type Exporter struct {
	provider *sdktrace.TracerProvider
	tracer   trace.Tracer
	prop     propagation.TextMapPropagator
}

// New starts an exporter with a batching span processor.
func New(ctx context.Context, o Options) (*Exporter, error) {
	u, err := url.Parse(o.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("otel endpoint must be an http(s) URL, got %q", o.Endpoint)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/traces"
	}
	opts := []otlptracehttp.Option{otlptracehttp.WithEndpointURL(u.String())}
	if len(o.Headers) > 0 {
		opts = append(opts, otlptracehttp.WithHeaders(o.Headers))
	}
	exp, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return nil, err
	}
	ratio := o.SampleRatio
	if ratio <= 0 || ratio > 1 {
		ratio = 1
	}
	service := o.Service
	if service == "" {
		service = "zevroute"
	}
	res := resource.NewSchemaless(
		attribute.String("service.name", service),
		attribute.String("service.version", o.Version),
		attribute.String("service.instance.id", o.Instance),
	)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
	)
	return NewWithProvider(tp), nil
}

// NewWithProvider wraps an existing tracer provider (tests).
func NewWithProvider(tp *sdktrace.TracerProvider) *Exporter {
	return &Exporter{
		provider: tp,
		tracer:   tp.Tracer("github.com/ZevZev-AI/zevroute"),
		prop:     propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}),
	}
}

// Extract returns ctx carrying the caller's W3C trace context, if any.
func (e *Exporter) Extract(ctx context.Context, h http.Header) context.Context {
	return e.prop.Extract(ctx, propagation.HeaderCarrier(h))
}

// Export records t as spans under the caller's context in parent.
func (e *Exporter) Export(parent context.Context, t telemetry.Trace) {
	// The request context may already be cancelled; only its span context
	// matters here.
	parent = trace.ContextWithRemoteSpanContext(context.Background(), trace.SpanContextFromContext(parent))
	start := t.Time
	end := start.Add(time.Duration(t.TotalMS) * time.Millisecond)
	attrs := []attribute.KeyValue{
		attribute.String("zevroute.request_id", t.RequestID),
		attribute.String("zevroute.scene", t.Scene),
		attribute.String("zevroute.release", t.Release),
		attribute.String("zevroute.result", t.Result),
		attribute.String("zevroute.fallback_layer", t.FallbackLayer),
		attribute.Bool("zevroute.stream", t.Stream),
		attribute.Int64("zevroute.deadline_ms", t.DeadlineMS),
	}
	for k, v := range map[string]string{
		"zevroute.caller": t.Caller, "zevroute.rule": t.Rule, "zevroute.variant": t.Variant,
		"zevroute.model": t.Model, "zevroute.operation": t.Operation, "zevroute.mode": t.Mode,
		"zevroute.priority": t.Priority,
	} {
		if v != "" {
			attrs = append(attrs, attribute.String(k, v))
		}
	}
	if len(t.Switches) > 0 {
		attrs = append(attrs, attribute.StringSlice("zevroute.switches", t.Switches))
	}
	ctx, span := e.tracer.Start(parent, "zevroute "+t.Scene,
		trace.WithSpanKind(trace.SpanKindServer), trace.WithTimestamp(start), trace.WithAttributes(attrs...))
	if t.Result != "ok" && t.Result != "exhausted_static" {
		span.SetStatus(codes.Error, t.Result)
	}
	for _, a := range t.Attempts {
		at := start.Add(time.Duration(a.StartMS) * time.Millisecond)
		if a.Outcome == "skipped" {
			span.AddEvent("skipped", trace.WithTimestamp(at), trace.WithAttributes(
				attribute.String("zevroute.stage", a.Stage),
				attribute.String("zevroute.target", a.Target),
				attribute.String("zevroute.reason", a.Reason),
			))
			continue
		}
		aattrs := []attribute.KeyValue{
			attribute.String("zevroute.stage", a.Stage),
			attribute.String("zevroute.target", a.Target),
			attribute.String("zevroute.outcome", a.Outcome),
		}
		if a.Reason != "" {
			aattrs = append(aattrs, attribute.String("zevroute.reason", a.Reason))
		}
		if a.Key != "" {
			aattrs = append(aattrs, attribute.String("zevroute.key", a.Key))
		}
		if a.Status != 0 {
			aattrs = append(aattrs, attribute.Int("http.response.status_code", a.Status))
		}
		if a.TTFTMS > 0 {
			aattrs = append(aattrs, attribute.Int64("zevroute.ttft_ms", a.TTFTMS))
		}
		if a.UpstreamID != "" {
			aattrs = append(aattrs, attribute.String("zevroute.upstream_id", a.UpstreamID))
		}
		if tk := a.Tokens; tk != nil {
			aattrs = append(aattrs, attribute.Int("gen_ai.usage.input_tokens", tk.In), attribute.Int("gen_ai.usage.output_tokens", tk.Out))
			if tk.CachedIn > 0 {
				aattrs = append(aattrs, attribute.Int("zevroute.usage.cached_input_tokens", tk.CachedIn))
			}
			if tk.CacheWrite > 0 {
				aattrs = append(aattrs, attribute.Int("zevroute.usage.cache_write_tokens", tk.CacheWrite))
			}
		}
		if a.Integrity != "" {
			aattrs = append(aattrs, attribute.String("zevroute.integrity", a.Integrity))
		}
		if a.Tier != "" {
			aattrs = append(aattrs, attribute.String("zevroute.tier", a.Tier))
		}
		if a.TrafficType != "" {
			aattrs = append(aattrs, attribute.String("zevroute.traffic_type", a.TrafficType))
		}
		if er := a.Error; er != nil {
			for k, v := range map[string]string{"error.type": er.Type, "zevroute.error.code": er.Code, "zevroute.error.message": er.Message} {
				if v != "" {
					aattrs = append(aattrs, attribute.String(k, v))
				}
			}
		}
		for k, v := range map[string]bool{"zevroute.hedge": a.Hedge, "zevroute.probe": a.Probe, "zevroute.abandoned_after_submit": a.AbandonedAfterSubmit} {
			if v {
				aattrs = append(aattrs, attribute.Bool(k, true))
			}
		}
		_, as := e.tracer.Start(ctx, "attempt "+a.Target, trace.WithSpanKind(trace.SpanKindClient),
			trace.WithTimestamp(at), trace.WithAttributes(aattrs...))
		if a.Outcome != "ok" {
			as.SetStatus(codes.Error, strings.TrimSpace(a.Outcome+" "+a.Reason))
		}
		aend := at.Add(time.Duration(a.MS) * time.Millisecond)
		if aend.After(end) {
			// Offsets are whole milliseconds; keep children inside the parent.
			aend = end
		}
		as.End(trace.WithTimestamp(aend))
	}
	span.End(trace.WithTimestamp(end))
}

// Shutdown flushes pending spans.
func (e *Exporter) Shutdown(ctx context.Context) error { return e.provider.Shutdown(ctx) }
