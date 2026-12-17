package server_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/server"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

func telemetryFilter(id string) telemetry.Filter { return telemetry.Filter{RequestID: id, Limit: 1} }

func TestPlanOnlyModeCallsNoUpstream(t *testing.T) {
	h := newHarness(t)
	h.srv.Mode = server.ModePlanOnly
	r := h.call("basic", text, "X-ZR-Request-Id", "plan-1")
	if r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	var out struct {
		RequestID string `json:"request_id"`
		First     string `json:"first"`
		Stages    []struct {
			Name  string   `json:"name"`
			Order []string `json:"order"`
		} `json:"stages"`
	}
	if err := json.Unmarshal([]byte(r.body), &out); err != nil {
		t.Fatal(err)
	}
	if out.RequestID != "plan-1" || out.First != "a" || len(out.Stages) != 2 || out.Stages[1].Order[0] != "c" {
		t.Fatalf("plan = %s", r.body)
	}
	for _, m := range []string{"m-a", "m-b", "m-c"} {
		if n := h.mock.Calls(m); n != 0 {
			t.Fatalf("%s called %d times in plan-only mode", m, n)
		}
	}
	if r.trace.Mode != "plan-only" || r.trace.Result != "planned" || r.trace.Attempts[0].Target != "a" {
		t.Fatalf("trace = %+v", r.trace)
	}
}

func TestMirrorModeReturnsOnlyTheOutcome(t *testing.T) {
	h := newHarness(t)
	h.srv.Mode = server.ModeMirror
	h.mock.Set("m-a", mockupstream.Behavior{Status: 503})
	h.mock.Set("m-b", mockupstream.Behavior{Content: "secret answer"})
	r := h.call("basic", text)
	var out struct {
		Result   string `json:"result"`
		Target   string `json:"target"`
		Layer    string `json:"fallback_layer"`
		Attempts []any  `json:"attempts"`
	}
	if err := json.Unmarshal([]byte(r.body), &out); err != nil {
		t.Fatalf("%v: %s", err, r.body)
	}
	if r.status != 200 || out.Result != "ok" || out.Target != "b" || out.Layer != "L4" || len(out.Attempts) != 2 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if h.mock.Calls("m-b") != 1 || r.trace.Mode != "mirror" {
		t.Fatalf("calls=%d trace=%+v", h.mock.Calls("m-b"), r.trace)
	}
	if strings.Contains(r.body, "secret answer") {
		t.Fatalf("mirror leaked content: %s", r.body)
	}
}
