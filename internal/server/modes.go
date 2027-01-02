package server

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
	"github.com/ZevZev-AI/zevroute/pkg/ingress"
)

// planOnly answers with the routing plan and records it; nothing is sent
// upstream.
func (s *Server) planOnly(w http.ResponseWriter, snap *config.Snapshot, plan *planner.Plan, f request.Features, start time.Time) {
	sum := plan.Summary()
	trace := telemetry.Trace{
		RequestID: f.RequestID, Time: start, Scene: f.Scene, Rule: plan.Rule, Variant: plan.Variant, Schedules: plan.Schedules, Switches: plan.Switches,
		Caller: f.Caller, Release: snap.Release, Model: f.Model, Modalities: f.ModalityList(), Stream: f.Stream, Mode: string(ModePlanOnly),
		Priority: plan.Priority, Result: "planned", FallbackLayer: "none", TotalMS: s.Now().Sub(start).Milliseconds(),
	}
	if sum.First != "" {
		trace.Attempts = []telemetry.Attempt{{Stage: firstStage(sum), Target: sum.First, Outcome: "planned"}}
	}
	s.Traces.Add(trace)
	s.Metrics.Requests.WithLabelValues(f.Scene, plan.Variant, "planned", "none").Inc()
	s.Log.Info("request", "trace", trace)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-ZR-Release", snap.Release)
	_ = json.NewEncoder(w).Encode(struct {
		RequestID string `json:"request_id"`
		Release   string `json:"release"`
		planner.Summary
	}{f.RequestID, snap.Release, sum})
}

func firstStage(s planner.Summary) string {
	for _, st := range s.Stages {
		if len(st.Order) > 0 {
			return st.Name
		}
	}
	return ""
}

// mirrorResult is the response body in mirror mode.
type mirrorResult struct {
	RequestID     string              `json:"request_id"`
	Result        string              `json:"result"`
	FallbackLayer string              `json:"fallback_layer"`
	Target        string              `json:"target,omitempty"`
	TotalMS       int64               `json:"total_ms"`
	Attempts      []telemetry.Attempt `json:"attempts"`
}

// discardWriter swallows a response but keeps its headers.
type discardWriter struct {
	h      http.Header
	status int
}

func (d *discardWriter) Header() http.Header         { return d.h }
func (d *discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d *discardWriter) WriteHeader(code int)        { d.status = code }
func (d *discardWriter) Flush()                      {}

// captureWriter buffers a response for an ingress codec.
type captureWriter struct {
	h      http.Header
	status int
	buf    bytes.Buffer
}

func (c *captureWriter) Header() http.Header { return c.h }
func (c *captureWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.buf.Write(b)
}
func (c *captureWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}
func (c *captureWriter) Flush() {}

// ingress serves a registered IngressCodec: decode the private format, run
// the request like /v1/chat/completions (always buffered), encode the result.
func (s *Server) ingress(w http.ResponseWriter, r *http.Request) {
	codec, ok := ingress.Lookup(r.PathValue("codec"))
	if !ok {
		writeError(w, http.StatusNotFound, apiError{Code: "unknown_codec"})
		return
	}
	start := s.Now()
	encodeErr := func(status int, id, code, msg string) {
		codec.Encode(w, ingress.Result{Status: status, RequestID: id, Error: &ingress.Error{Code: code, Message: msg}})
	}
	caller, ok := s.authenticate(r)
	if !ok {
		encodeErr(http.StatusUnauthorized, "", "unauthorized", "unauthorized")
		return
	}
	data, code := readBody(w, r)
	if code != 0 {
		encodeErr(code, "", bodyErrorCode(code), "request body unreadable or too large")
		return
	}
	dec, err := codec.Decode(r, data)
	if err != nil {
		encodeErr(http.StatusBadRequest, "", "invalid_request", err.Error())
		return
	}
	reqID := dec.RequestID
	if !requestIDPattern.MatchString(reqID) {
		reqID = rand.Text()
	}
	in := chatInput{start: start, caller: caller, scene: dec.Scene, reqID: reqID, deadline: dec.Deadline, data: dec.Body, buffered: true}
	if requestIDPattern.MatchString(dec.RouteKey) {
		in.routeKey = dec.RouteKey
	}
	cw := &captureWriter{h: http.Header{}}
	s.handleChat(s.requestContext(r), cw, in)
	if r.Context().Err() != nil && cw.status == 0 {
		return // caller went away
	}
	res := ingress.Result{Status: cw.status, RequestID: reqID, Target: cw.h.Get("X-ZR-Target"), Fallback: cw.h.Get("X-ZR-Fallback") != "" && cw.h.Get("X-ZR-Fallback") != "0"}
	if res.Status == 0 {
		res.Status = http.StatusBadGateway
	}
	w.Header().Set("X-ZR-Request-Id", reqID)
	if after := cw.h.Get("Retry-After"); after != "" {
		w.Header().Set("Retry-After", after)
	}
	if res.Status >= 200 && res.Status < 300 {
		res.Body = cw.buf.Bytes()
	} else {
		var e struct {
			Error apiError `json:"error"`
		}
		if json.Unmarshal(cw.buf.Bytes(), &e) == nil && e.Error.Code != "" {
			res.Error = &ingress.Error{Code: e.Error.Code, Message: e.Error.Message, Retryable: e.Error.Retryable}
		} else {
			res.Error = &ingress.Error{Code: "upstream_error", Message: http.StatusText(res.Status)}
		}
	}
	codec.Encode(w, res)
}
