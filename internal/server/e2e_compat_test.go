package server_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

// post sends a request to path with the Anthropic-style key header.
func (h *harness) post(path, scene, body string, headers ...string) reply {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.url+path, strings.NewReader(body))
	req.Header.Set("X-Api-Key", token)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	if scene != "" {
		req.Header.Set("X-ZR-Scene", scene)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	r := reply{status: resp.StatusCode, header: resp.Header, body: string(data)}
	id := resp.Header.Get("X-ZR-Request-Id")
	for i := 0; i < 100; i++ {
		if ts := h.ring.Query(telemetry.Filter{RequestID: id, Limit: 1}); len(ts) == 1 {
			r.trace = ts[0]
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	return r
}

// sseEvents splits an SSE body into (event name, data) pairs.
func sseEvents(t *testing.T, body string) [][2]string {
	t.Helper()
	var out [][2]string
	for _, block := range strings.Split(strings.TrimSpace(body), "\n\n") {
		var name, data string
		for _, line := range strings.Split(block, "\n") {
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				name = v
			}
			if v, ok := strings.CutPrefix(line, "data: "); ok {
				data = v
			}
		}
		out = append(out, [2]string{name, data})
	}
	return out
}

func TestMessagesSurfaceAcrossProtocols(t *testing.T) {
	h := newHarness(t)
	body := `{"model":"claude-any","max_tokens":256,"system":[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral"}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"hello"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}],
		"stop_sequences":["END"],"temperature":0.2,"metadata":{"user_id":"u-1"}}`
	r := h.post("/v1/messages", "xproto", body)
	expect(t, r, 200, "an", "")
	resp := decode(t, []byte(r.body))
	if resp["type"] != "message" || resp["role"] != "assistant" || get(t, resp, "content", 0, "type") != "text" ||
		get(t, resp, "content", 0, "text") != "ok from claude-x" || resp["stop_reason"] != "end_turn" ||
		get(t, resp, "usage", "input_tokens") != 10.0 || get(t, resp, "usage", "output_tokens") != 5.0 ||
		!strings.HasPrefix(resp["id"].(string), "msg_") {
		t.Fatalf("response = %s", r.body)
	}
	// The Anthropic upstream gets the request back in its own shape.
	up := decode(t, h.mock.LastBody("claude-x"))
	if get(t, up, "system") != "be brief" || get(t, up, "messages", 0, "content", 1, "source", "media_type") != "image/png" ||
		get(t, up, "stop_sequences", 0) != "END" || get(t, up, "max_tokens") != 256.0 {
		t.Fatalf("upstream body = %s", h.mock.LastBody("claude-x"))
	}

	// Fallback to an OpenAI upstream is invisible to the caller.
	h.mock.Set("claude-x", mockupstream.Behavior{Status: 529})
	h.mock.Set("gem-x", mockupstream.Behavior{Status: 503})
	r = h.post("/v1/messages", "xproto", `{"model":"x","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`)
	expect(t, r, 200, "a", "L4")
	if resp := decode(t, []byte(r.body)); get(t, resp, "content", 0, "text") != "ok from m-a" || resp["type"] != "message" {
		t.Fatalf("fallback response = %s", r.body)
	}
}

const compatTmpl = `
schema_version: 1
providers:
  pm: {dialect: openai, base_url: "{{MOCK}}/v1"}
targets:
  tl: {provider: pm, model: m-tl, capabilities: {tools: true}}
scenes:
  tools:
    budget_ms: 3000
    chain: [{name: s1, candidates: [{target: tl}]}]
`

func TestMessagesToolRoundTrip(t *testing.T) {
	h := buildHarness(t, nil, nil, state.NewLocal(), compatTmpl)
	body := `{"model":"x","max_tokens":64,
		"tools":[{"name":"lookup","description":"find","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}],
		"tool_choice":{"type":"any","disable_parallel_tool_use":true},
		"messages":[
			{"role":"user","content":"find dogs"},
			{"role":"assistant","content":[{"type":"thinking","thinking":"...","signature":"s"},{"type":"text","text":"looking"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"dog"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"3 dogs"}]},{"type":"text","text":"and cats?"}]}]}`
	r := h.post("/v1/messages", "tools", body)
	expect(t, r, 200, "tl", "none")
	up := decode(t, h.mock.LastBody("m-tl"))
	if get(t, up, "messages", 1, "content") != "looking" ||
		get(t, up, "messages", 1, "tool_calls", 0, "function", "arguments") != `{"q":"dog"}` ||
		get(t, up, "messages", 2, "role") != "tool" || get(t, up, "messages", 2, "tool_call_id") != "toolu_1" ||
		get(t, up, "messages", 2, "content") != "3 dogs" ||
		get(t, up, "messages", 3, "content") != "and cats?" ||
		get(t, up, "tool_choice") != "required" || get(t, up, "parallel_tool_calls") != false ||
		get(t, up, "tools", 0, "function", "parameters", "type") != "object" {
		t.Fatalf("upstream body = %s", h.mock.LastBody("m-tl"))
	}
	resp := decode(t, []byte(r.body))
	if get(t, resp, "content", 0, "type") != "tool_use" || get(t, resp, "content", 0, "name") != "lookup" ||
		get(t, resp, "content", 0, "id") != "call_1" || resp["stop_reason"] != "tool_use" {
		t.Fatalf("response = %s", r.body)
	}
}

func TestMessagesStream(t *testing.T) {
	h := newHarness(t)
	r := h.post("/v1/messages", "basic", `{"model":"x","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	expect(t, r, 200, "a", "none")
	if ct := r.header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type = %q", ct)
	}
	evs := sseEvents(t, r.body)
	var names []string
	var text strings.Builder
	for _, ev := range evs {
		names = append(names, ev[0])
		if ev[0] == "content_block_delta" {
			text.WriteString(get(t, decode(t, []byte(ev[1])), "delta", "text").(string))
		}
	}
	want := "message_start content_block_start content_block_delta content_block_delta content_block_delta content_block_stop message_delta message_stop"
	if strings.Join(names, " ") != want || text.String() != "ok from m-a[0]ok from m-a[1]ok from m-a[2]" {
		t.Fatalf("events = %v text = %q", names, text.String())
	}
	if d := decode(t, []byte(evs[len(evs)-2][1])); get(t, d, "delta", "stop_reason") != "end_turn" {
		t.Fatalf("message_delta = %s", evs[len(evs)-2][1])
	}

	// An Anthropic upstream streams through the same translation both ways.
	r = h.post("/v1/messages", "xproto", `{"model":"x","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	expect(t, r, 200, "an", "none")
	evs = sseEvents(t, r.body)
	if evs[0][0] != "message_start" || evs[len(evs)-1][0] != "message_stop" ||
		get(t, decode(t, []byte(evs[len(evs)-2][1])), "usage", "output_tokens") != 5.0 {
		t.Fatalf("events = %v", evs)
	}
}

func TestMessagesStreamBrokenEndsWithError(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{StreamChunks: 3, BreakAfterChunks: 1})
	r := h.post("/v1/messages", "basic", `{"model":"x","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	evs := sseEvents(t, r.body)
	last := evs[len(evs)-1]
	if r.status != 200 || last[0] != "error" || get(t, decode(t, []byte(last[1])), "error", "code") != "stream_broken" {
		t.Fatalf("status = %d events = %v", r.status, evs)
	}
}

func TestMessagesErrors(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct {
		scene, body, key string
		status           int
		typ, code        string
	}{
		{"nope", `{"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, token, 400, "invalid_request_error", "unknown_scene"},
		{"basic", `{"max_tokens":1,"messages":[]}`, token, 400, "invalid_request_error", "invalid_request"},
		{"basic", `{"max_tokens":1,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`, token, 400, "invalid_request_error", "invalid_request"},
		{"basic", `{"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, "wrong", 401, "authentication_error", "unauthorized"},
	} {
		req, _ := http.NewRequest(http.MethodPost, h.url+"/v1/messages", strings.NewReader(c.body))
		req.Header.Set("X-Api-Key", c.key)
		req.Header.Set("X-ZR-Scene", c.scene)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		b := decode(t, data)
		if resp.StatusCode != c.status || b["type"] != "error" || get(t, b, "error", "type") != c.typ || get(t, b, "error", "code") != c.code || b["request_id"] == "" {
			t.Errorf("%s: status = %d body = %s", c.code, resp.StatusCode, data)
		}
	}

	// Routes exhausted after routing: the gateway's error, in Messages shape.
	h.mock.Set("m-a", mockupstream.Behavior{Status: 503})
	h.mock.Set("m-b", mockupstream.Behavior{Status: 503})
	h.mock.Set("m-c", mockupstream.Behavior{Status: 503})
	r := h.post("/v1/messages", "basic", `{"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)
	b := decode(t, []byte(r.body))
	if r.status < 500 || b["type"] != "error" || get(t, b, "error", "type") != "api_error" || get(t, b, "error", "code") != "upstream_unavailable" {
		t.Fatalf("status = %d body = %s", r.status, r.body)
	}
}
