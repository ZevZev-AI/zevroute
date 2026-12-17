package server_test

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

func TestReleaseDialectShapesTheRequest(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("relay-gem-flash", mockupstream.Behavior{
		Headers: map[string]string{"X-Relay-Request-Id": "up-123"},
		Body:    `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usage":{"in":11,"out":22}}`,
	})
	r := h.call("dialects", `{"messages":[{"role":"user","content":"x"}],"temperature":0.3,"zr_native":{"media_resolution":"medium"}}`)
	expect(t, r, 200, "rl", "")

	// model map (flash -> gem-flash) then template (relay-{model}).
	model := "relay-gem-flash"
	if got := h.mock.LastURL(model); got != "/v1beta/models/relay-gem-flash:generateContent" {
		t.Fatalf("url = %s", got)
	}
	hdr := h.mock.LastHeader(model)
	if hdr.Get("X-Relay-Key") != "rk secret-key-one" || hdr.Get("x-goog-api-key") != "" {
		t.Fatalf("auth headers = %v", hdr)
	}
	if hdr.Get("X-Client") != "zevroute" || hdr.Get("X-Region") != "tokyo" {
		t.Fatalf("static headers = %v", hdr)
	}
	b := decode(t, h.mock.LastBody(model))
	if get(t, b, "generationConfig", "mediaResolution") != "MEDIA_RESOLUTION_MEDIUM" ||
		get(t, b, "generationConfig", "maxOutputTokens") != 8192.0 ||
		get(t, b, "generationConfig", "temperature") != 0.3 ||
		get(t, b, "labels", "scene") != "dialects" {
		t.Fatalf("body = %s", h.mock.LastBody(model))
	}
	in := testutil.ToFloat64(h.exec.Metrics.Tokens.WithLabelValues("dialects", "rl", "input"))
	out := testutil.ToFloat64(h.exec.Metrics.Tokens.WithLabelValues("dialects", "rl", "output"))
	if in != 11 || out != 22 {
		t.Fatalf("usage from dialect paths = %v/%v", in, out)
	}
	if a := r.trace.Attempts[len(r.trace.Attempts)-1]; a.UpstreamID != "up-123" {
		t.Fatalf("upstream id = %q", a.UpstreamID)
	}
}

func TestDialectErrorRuleCoolsKey(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("relay-gem-flash", mockupstream.Behavior{
		KeyStatus: map[string]int{"rk secret-key-one": 400},
		ErrorBody: `{"error":{"message":"quota_spent for this key"}}`,
		Headers:   map[string]string{"x-relay-retry": "30"},
	})
	// Without the rule a 400 is request_invalid and terminal; the dialect
	// turns it into a key-level overload: switch keys (L3) and cool key one.
	r := h.call("dialects", text)
	expect(t, r, 200, "rl", "L3")
	if got := outcomes(r.trace); got != "rl:overloaded rl:ok" {
		t.Fatalf("trace = %s", got)
	}
	if a := r.trace.Attempts[0]; a.Reason != "relay_quota" || a.Key != "rk1" {
		t.Fatalf("first attempt = %+v", a)
	}
	// key one is cooling for 10 minutes: the next request starts on key two.
	r = h.call("dialects", text)
	expect(t, r, 200, "rl", "none")
	if hdr := h.mock.LastHeader("relay-gem-flash"); hdr.Get("X-Relay-Key") != "rk secret-key-two" {
		t.Fatalf("second request used %q", hdr.Get("X-Relay-Key"))
	}
}

func TestAzureOpenAIBuiltinDialect(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("relay-gem-flash", mockupstream.Behavior{Status: 503})
	r := h.call("dialects", text)
	expect(t, r, 200, "az", "L4")
	if got := h.mock.LastURL("gpt-deploy"); got != "/openai/deployments/gpt-deploy/chat/completions?api-version=2025-01-01" {
		t.Fatalf("url = %s", got)
	}
	hdr := h.mock.LastHeader("gpt-deploy")
	if hdr.Get("api-key") != "anthropic-key" || hdr.Get("Authorization") != "" {
		t.Fatalf("headers = %v", hdr)
	}
	if strings.Contains(string(h.mock.LastBody("gpt-deploy")), `"model"`) {
		t.Fatalf("azure body must not carry model: %s", h.mock.LastBody("gpt-deploy"))
	}
}

func TestStrictDialectCatchesWrapped5xx(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-st", mockupstream.Behavior{Body: `{"error":{"code":"503","message":"upstream overloaded"}}`})
	r := h.call("strict", text)
	expect(t, r, 200, "c", "L4")
	if got := outcomes(r.trace); got != "st:unavailable c:ok" {
		t.Fatalf("trace = %s", got)
	}
	// A normal answer that merely mentions a code passes.
	h.mock.Set("m-st", mockupstream.Behavior{Content: `the "code": 503 means unavailable`})
	expect(t, h.call("strict", text), 200, "st", "none")
	// Rules without on_2xx never look at successful bodies.
	h.mock.Set("m-st", mockupstream.Behavior{Content: `an insufficient_quota error means the key ran out`})
	expect(t, h.call("strict", text), 200, "st", "none")
	// ... but they do classify error responses.
	h.mock.Set("m-st", mockupstream.Behavior{Status: 402, ErrorBody: `{"error":{"code":"insufficient_quota"}}`})
	r = h.call("strict", text)
	expect(t, r, 200, "c", "L4")
	if a := r.trace.Attempts[0]; a.Outcome != "upstream_auth" || a.Reason != "key_exhausted" {
		t.Fatalf("attempt = %+v", a)
	}
}

func TestQueryAuth(t *testing.T) {
	h := newHarness(t)
	expect(t, h.call("qauth", text), 200, "qa", "none")
	if got := h.mock.LastURL("m-qa"); got != "/v1/chat/completions?key=gemini-key" {
		t.Fatalf("url = %s", got)
	}
	if h.mock.LastHeader("m-qa").Get("Authorization") != "" {
		t.Fatal("query auth must not send a bearer header")
	}
}
