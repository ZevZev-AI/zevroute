// Package server exposes the data-plane HTTP API, health probes and the
// admin endpoints (metrics, traces, state).
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/ZevZev-AI/zevroute/internal/admission"
	"github.com/ZevZev-AI/zevroute/internal/budget"
	"github.com/ZevZev-AI/zevroute/internal/compat"
	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/dialect"
	"github.com/ZevZev-AI/zevroute/internal/executor"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/probe"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/internal/shadow"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// MaxBodyBytes bounds request bodies.
const MaxBodyBytes = 16 << 20

// Caller is an authenticated client.
type Caller struct {
	Name  string
	Token string
}

// Server wires the data plane together.
type Server struct {
	Callers   []Caller
	Snapshot  func() *config.Snapshot
	Admission *admission.Controller
	Executor  *executor.Executor
	Metrics   *telemetry.Metrics
	Traces    *telemetry.Ring
	Log       *slog.Logger
	Now       func() time.Time
	// Mode is normal (default), plan-only or mirror (design §16.3).
	Mode Mode
	// Shadow dispatches shadow traffic; nil disables it.
	Shadow *shadow.Dispatcher
	// Tracing exports request traces (OpenTelemetry); nil disables it.
	Tracing TraceExporter
}

// TraceExporter sends finished request traces to a tracing backend.
type TraceExporter interface {
	// Extract returns ctx carrying the caller's trace context from h.
	Extract(ctx context.Context, h http.Header) context.Context
	// Export records t under the trace context in ctx.
	Export(ctx context.Context, t telemetry.Trace)
}

// requestContext is r's context with the caller's trace context, if any.
func (s *Server) requestContext(r *http.Request) context.Context {
	if s.Tracing == nil {
		return r.Context()
	}
	return s.Tracing.Extract(r.Context(), r.Header)
}

// Mode selects how much of a request the gateway performs.
type Mode string

const (
	// ModeNormal routes and serves requests.
	ModeNormal Mode = ""
	// ModePlanOnly computes and records the routing plan without calling
	// any upstream (zero cost); the response is the plan.
	ModePlanOnly Mode = "plan-only"
	// ModeMirror calls upstreams for real but returns only the outcome,
	// for comparing against a gateway that mirrors its traffic here.
	ModeMirror Mode = "mirror"
)

// ParseMode validates a --mode flag.
func ParseMode(v string) (Mode, error) {
	switch Mode(v) {
	case ModeNormal, "normal":
		return ModeNormal, nil
	case ModePlanOnly, ModeMirror:
		return Mode(v), nil
	}
	return "", fmt.Errorf("mode must be normal, plan-only or mirror")
}

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:@/-]{1,128}$`)

// Handler is the public API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.chat)
	mux.HandleFunc("POST /v1/embeddings", s.embeddings)
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) { s.serveSurface(w, r, compat.Messages) })
	mux.HandleFunc("POST /v1/responses", func(w http.ResponseWriter, r *http.Request) { s.serveSurface(w, r, compat.Responses) })
	mux.HandleFunc("POST /v1/ingress/{codec}", s.ingress)
	mux.HandleFunc("GET /health/live", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /health/ready", s.ready)
	return mux
}

// AdminHandler serves metrics, traces and state; bind it to a private address.
func (s *Server) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.Metrics.Registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /admin/traces", s.traces)
	mux.HandleFunc("GET /admin/state", s.state)
	mux.HandleFunc("POST /admin/probe", s.probe)
	mux.HandleFunc("POST /admin/models", s.models)
	mux.HandleFunc("GET /health/ready", s.ready)
	return mux
}

// probeRequest asks the instance to probe targets of the active snapshot.
// The probe runs here because only gateways can open managed secrets.
type probeRequest struct {
	Provider string   `json:"provider"`
	Targets  []string `json:"targets,omitempty"` // default: all of the provider's
	Items    string   `json:"items,omitempty"`   // comma-separated; default set
	Samples  int      `json:"samples,omitempty"`
}

func (s *Server) probe(w http.ResponseWriter, r *http.Request) {
	var in probeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	snap := s.Snapshot()
	if snap == nil {
		http.Error(w, "no configuration loaded", http.StatusServiceUnavailable)
		return
	}
	items, err := probe.ParseItems(in.Items)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if snap.Providers[in.Provider] == nil {
		http.Error(w, fmt.Sprintf("provider %q is not in release %s", in.Provider, snap.Release), http.StatusNotFound)
		return
	}
	var targets []*config.CTarget
	if len(in.Targets) == 0 {
		for _, t := range snap.Targets {
			if t.Provider.Name == in.Provider {
				targets = append(targets, t)
			}
		}
		sort.Slice(targets, func(i, j int) bool { return targets[i].Name < targets[j].Name })
	}
	for _, name := range in.Targets {
		t := snap.Targets[name]
		if t == nil || t.Provider.Name != in.Provider {
			http.Error(w, fmt.Sprintf("target %q is not a target of %s", name, in.Provider), http.StatusNotFound)
			return
		}
		targets = append(targets, t)
	}
	samples := in.Samples
	if samples <= 0 || samples > 20 {
		samples = 3
	}
	p := &probe.Prober{Client: s.Executor.Client, Keys: s.Executor.Keys, Samples: samples}
	reports := make([]probe.Report, 0, len(targets))
	for _, t := range targets {
		reports = append(reports, p.Run(r.Context(), t, items, snap.Release))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reports)
}

// models lists the upstream models of a provider of the active snapshot
// through its dialect's models_endpoint. Like the probe it runs here
// because only gateways can open managed secrets.
func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider string `json:"provider"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	snap := s.Snapshot()
	if snap == nil {
		http.Error(w, "no configuration loaded", http.StatusServiceUnavailable)
		return
	}
	prov := snap.Providers[in.Provider]
	if prov == nil {
		http.Error(w, fmt.Sprintf("provider %q is not in release %s", in.Provider, snap.Release), http.StatusNotFound)
		return
	}
	key, err := s.Executor.Keys.Pick(prov, nil, s.Now())
	if err != nil {
		http.Error(w, "no usable credential: "+err.Error(), http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	ids, err := s.Executor.Client.ListModels(ctx, prov, key)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, dialect.ErrNoModelsEndpoint) {
			status = http.StatusUnprocessableEntity
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"provider": in.Provider, "release": snap.Release, "models": ids})
}

func (s *Server) ready(w http.ResponseWriter, _ *http.Request) {
	if s.Snapshot() == nil || s.Admission.Draining() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) authenticate(r *http.Request) (string, bool) {
	var got []byte
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		got = []byte(strings.TrimPrefix(h, "Bearer "))
	} else if k := r.Header.Get("X-Api-Key"); k != "" {
		// Anthropic SDKs send the key this way.
		got = []byte(k)
	} else {
		return "", false
	}
	name, ok := "", false
	for _, c := range s.Callers {
		if subtle.ConstantTimeCompare(got, []byte(c.Token)) == 1 {
			name, ok = c.Name, true
		}
	}
	return name, ok
}

type apiError struct {
	Code      string              `json:"code"`
	Message   string              `json:"message"`
	Retryable bool                `json:"retryable"`
	RequestID string              `json:"request_id,omitempty"`
	Attempts  []telemetry.Attempt `json:"attempts,omitempty"`
	// RetryAfter is sent as a header with a retryable 429 (at least 1 s).
	RetryAfter time.Duration `json:"-"`
}

func writeError(w http.ResponseWriter, status int, e apiError) {
	if e.Message == "" {
		e.Message = strings.ReplaceAll(e.Code, "_", " ")
	}
	w.Header().Set("Content-Type", "application/json")
	if e.Retryable && status == http.StatusTooManyRequests {
		secs := int64((e.RetryAfter + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.FormatInt(max(secs, 1), 10))
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]apiError{"error": e})
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) { s.serveOpenAI(w, r, config.OpChat) }

func (s *Server) embeddings(w http.ResponseWriter, r *http.Request) {
	s.serveOpenAI(w, r, config.OpEmbeddings)
}

// serveOpenAI handles the OpenAI-compatible endpoints.
func (s *Server) serveOpenAI(w http.ResponseWriter, r *http.Request, op string) {
	start := s.Now()
	reqID := r.Header.Get("X-ZR-Request-Id")
	if !requestIDPattern.MatchString(reqID) {
		reqID = rand.Text()
	}
	w.Header().Set("X-ZR-Request-Id", reqID)
	caller, ok := s.authenticate(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, apiError{Code: "unauthorized", RequestID: reqID})
		return
	}
	data, code := readBody(w, r)
	if code != 0 {
		writeError(w, code, apiError{Code: bodyErrorCode(code), RequestID: reqID})
		return
	}
	in := chatInput{start: start, caller: caller, scene: r.Header.Get("X-ZR-Scene"), reqID: reqID, deadline: callerDeadline(r, start), data: data, op: op,
		priority: r.Header.Get("X-ZR-Priority")}
	if rk := r.Header.Get("X-ZR-Route-Key"); requestIDPattern.MatchString(rk) {
		in.routeKey = rk
	}
	s.handleChat(s.requestContext(r), w, in)
}

// serveSurface handles an endpoint that speaks another public API shape:
// the body is translated to chat completions on the way in and the answer
// back on the way out.
func (s *Server) serveSurface(w http.ResponseWriter, r *http.Request, sf *compat.Surface) {
	start := s.Now()
	reqID := r.Header.Get("X-ZR-Request-Id")
	if !requestIDPattern.MatchString(reqID) {
		reqID = rand.Text()
	}
	w.Header().Set("X-ZR-Request-Id", reqID)
	fail := func(status int, code, msg string) {
		compat.WriteError(w, sf, status, compat.GatewayError{Code: code, Message: msg, RequestID: reqID})
	}
	caller, ok := s.authenticate(r)
	if !ok {
		fail(http.StatusUnauthorized, "unauthorized", "")
		return
	}
	data, code := readBody(w, r)
	if code != 0 {
		fail(code, bodyErrorCode(code), "")
		return
	}
	body, err := sf.Decode(data)
	if err != nil {
		fail(http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	var m struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &m)
	in := chatInput{start: start, caller: caller, scene: r.Header.Get("X-ZR-Scene"), reqID: reqID, deadline: callerDeadline(r, start), data: body, op: config.OpChat,
		priority: r.Header.Get("X-ZR-Priority")}
	if rk := r.Header.Get("X-ZR-Route-Key"); requestIDPattern.MatchString(rk) {
		in.routeKey = rk
	}
	cw := compat.NewWriter(w, sf, reqID, m.Model)
	s.handleChat(s.requestContext(r), cw, in)
	cw.Close()
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, int) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, http.StatusRequestEntityTooLarge
		}
		return nil, http.StatusBadRequest
	}
	return data, 0
}

func bodyErrorCode(status int) string {
	if status == http.StatusRequestEntityTooLarge {
		return "request_too_large"
	}
	return "invalid_request"
}

// chatInput is an authenticated request with its body read.
type chatInput struct {
	start    time.Time
	caller   string
	scene    string
	reqID    string
	routeKey string
	deadline time.Time
	data     []byte
	// buffered forces a non-streaming response (ingress codecs).
	buffered bool
	// op is chat ("" too) or embeddings.
	op string
	// priority is the caller's X-ZR-Priority ("" none).
	priority string
}

// handleChat routes and executes one request and writes the response.
func (s *Server) handleChat(parent context.Context, w http.ResponseWriter, in chatInput) {
	start, reqID := in.start, in.reqID
	fail := func(status int, code string, retryable bool) {
		writeError(w, status, apiError{Code: code, Retryable: retryable, RequestID: reqID})
	}
	snap := s.Snapshot()
	if snap == nil {
		fail(http.StatusServiceUnavailable, "configuration_unavailable", true)
		return
	}
	sceneName := in.scene
	scene := snap.Scenes[sceneName]
	if scene == nil {
		fail(http.StatusBadRequest, "unknown_scene", false)
		return
	}
	if len(scene.Callers) > 0 && !scene.Callers[in.caller] {
		fail(http.StatusForbidden, "scene_forbidden", false)
		return
	}
	op := in.op
	if op == "" {
		op = config.OpChat
	}
	if in.priority != "" && config.PriorityRank(in.priority) == 0 {
		writeError(w, http.StatusBadRequest, apiError{Code: "invalid_request", Message: "X-ZR-Priority must be critical, standard or batch", RequestID: reqID})
		return
	}
	if op != scene.Operation {
		writeError(w, http.StatusBadRequest, apiError{Code: "operation_mismatch", Message: "scene " + sceneName + " serves " + scene.Operation, RequestID: reqID})
		return
	}
	var req *request.Request
	var err error
	if op == config.OpEmbeddings {
		req, err = request.ParseEmbeddings(in.data)
	} else {
		req, err = request.Parse(in.data)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, apiError{Code: "invalid_request", Message: err.Error(), RequestID: reqID})
		return
	}
	f := &req.Features
	if in.buffered && f.Stream {
		f.Stream = false
		req.Body["stream"] = json.RawMessage("false")
	}
	f.Caller, f.Scene, f.RequestID, f.RouteKey = in.caller, sceneName, reqID, in.routeKey
	if len(scene.Modalities) > 0 {
		for m := range f.Modalities {
			if !scene.Modalities[m] {
				writeError(w, http.StatusBadRequest, apiError{Code: "contract_violation", Message: "modality " + m + " not allowed in scene", RequestID: reqID})
				return
			}
		}
	}

	penv := planner.Env{Health: executor.HealthView{Breakers: s.Executor.Breakers}, Targets: snap.Targets}
	if s.Executor.Switches != nil {
		penv.Switches = s.Executor.Switches()
	}
	plan := planner.BuildEnv(scene, *f, penv, start)
	if in.priority != "" {
		plan.Priority = effectivePriority(in.priority, plan.Priority, scene.MaxPriority)
	}
	if s.Mode == ModePlanOnly {
		s.planOnly(w, snap, plan, *f, start)
		return
	}
	release, reason := s.Admission.Acquire(sceneName, scene.Spec.MaxConcurrency, plan.Priority)
	if reason != "" {
		s.Metrics.Admission.WithLabelValues(sceneName, reason).Inc()
		fail(http.StatusTooManyRequests, "admission_rejected", true)
		return
	}
	defer release()
	s.Metrics.Inflight.WithLabelValues(sceneName).Inc()
	defer s.Metrics.Inflight.WithLabelValues(sceneName).Dec()

	b := budget.New(start, plan.Budget, in.deadline, 300*time.Millisecond, snap.Defaults.MaxReserveRatio)
	ctx, cancel := context.WithDeadline(parent, b.Deadline)
	defer cancel()

	out := w
	var pending *shadow.Pending
	if s.Shadow != nil && s.Mode == ModeNormal && len(scene.Shadow) > 0 {
		if rules := shadow.Sample(scene, *f); len(rules) > 0 {
			pending, out = s.Shadow.Start(ctx, scene, rules, *f, in.data, b.Deadline, w)
		}
	}
	var sink *discardWriter
	if s.Mode == ModeMirror {
		// Mirror: call upstreams for real, but the caller (the old gateway
		// mirroring its traffic) only gets the outcome, never the content.
		sink = &discardWriter{h: http.Header{}}
		out = sink
	}
	res := s.Executor.Execute(ctx, executor.Input{Plan: plan, Req: req, Snapshot: snap, Budget: b}, out)
	result := "ok"
	switch {
	case res.Committed && res.Class == outcome.OK:
	case res.Committed:
		result = string(res.Class)
	case res.Static != nil:
		result = "exhausted_static"
		if sink == nil {
			status := res.Static.Status
			if status == 0 {
				status = http.StatusOK
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-ZR-Fallback", "exhausted-static")
			w.Header().Set("X-ZR-Release", snap.Release)
			w.WriteHeader(status)
			_, _ = w.Write(res.Static.Body)
		}
	default:
		result = res.Code
		if res.Class != outcome.Cancelled && sink == nil {
			writeError(w, res.Status, apiError{Code: res.Code, Retryable: res.Retryable, RequestID: reqID, Attempts: res.Attempts, RetryAfter: res.RetryAfter})
		}
	}

	end := s.Now()
	if pending != nil {
		p := telemetry.ShadowSummary{OK: res.Committed && res.Class == outcome.OK, Class: result, MS: end.Sub(start).Milliseconds()}
		if n := len(res.Attempts); n > 0 {
			p.Target = res.Attempts[n-1].Target
			p.Status = res.Attempts[n-1].Status
		}
		pending.Finish(ctx, p)
	}
	layer := executor.LayerName(res.Layer)
	trace := telemetry.Trace{
		RequestID: reqID, Time: start, Scene: sceneName, Rule: plan.Rule, Variant: plan.Variant, Schedules: plan.Schedules, Switches: plan.Switches, Caller: in.caller, Release: snap.Release,
		Model: f.Model, Modalities: f.ModalityList(), Stream: f.Stream, Mode: string(s.Mode), Operation: f.Op, Priority: plan.Priority,
		DeadlineMS: b.Deadline.Sub(start).Milliseconds(), Result: result, FallbackLayer: layer,
		TotalMS: end.Sub(start).Milliseconds(), Attempts: res.Attempts,
	}
	s.Traces.Add(trace)
	if s.Tracing != nil {
		s.Tracing.Export(parent, trace)
	}
	s.Metrics.Requests.WithLabelValues(sceneName, plan.Variant, result, layer).Inc()
	s.Metrics.RequestDur.WithLabelValues(sceneName, result).Observe(end.Sub(start).Seconds())
	s.Log.Info("request", "trace", trace)
	if sink != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(mirrorResult{RequestID: reqID, Result: result, FallbackLayer: layer, Target: sink.h.Get("X-ZR-Target"), TotalMS: trace.TotalMS, Attempts: res.Attempts})
	}
}

// effectivePriority is the level a caller asked for, capped at the higher
// of the plan's own priority and the scene's max_priority: lowering is
// always allowed.
func effectivePriority(asked, plan, max string) string {
	ceiling := plan
	if config.PriorityRank(max) > config.PriorityRank(ceiling) {
		ceiling = max
	}
	if config.PriorityRank(asked) > config.PriorityRank(ceiling) {
		return ceiling
	}
	return asked
}

func callerDeadline(r *http.Request, now time.Time) time.Time {
	if v := r.Header.Get("X-ZR-Deadline"); v != "" {
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return t
		}
	}
	if v := r.Header.Get("X-ZR-Timeout-Ms"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return now.Add(time.Duration(n) * time.Millisecond)
		}
	}
	return time.Time{}
}

func (s *Server) traces(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	ring := s.Traces
	if q.Get("shadow") == "1" {
		if s.Shadow == nil || s.Shadow.Runner.Traces == nil {
			ring = telemetry.NewRing(0)
		} else {
			ring = s.Shadow.Runner.Traces
		}
	}
	out := ring.Query(telemetry.Filter{
		RequestID: q.Get("request_id"), Scene: q.Get("scene"), Result: q.Get("result"),
		OnlyFallback: q.Get("fallback") == "1", OnlyFailed: q.Get("failed") == "1",
		OnlyDegraded: q.Get("degraded") == "1", Limit: limit,
	})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"traces": out})
}

func (s *Server) state(w http.ResponseWriter, _ *http.Request) {
	snap := s.Snapshot()
	body := map[string]any{
		"draining": s.Admission.Draining(),
		"inflight": s.Admission.Inflight(),
		"breakers": s.Executor.Breakers.Snapshot(s.Now()),
		"keys":     s.Executor.Keys.Cooldowns(s.Now()),
	}
	if snap != nil {
		body["release"] = snap.Release
		body["source"] = snap.Source
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}
