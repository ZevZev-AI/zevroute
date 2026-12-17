package server_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/plugin"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/pluginbuild"
)

const pluginTmpl = `
schema_version: 1
defaults: {min_start_ms: 50}
plugins:
  envelope: {sha256: "{{SHA}}", url: "file://{{WASM}}", timeout_ms: 300}
dialects:
  enveloped:
    extends: openai
    auth: {type: none}
    plugin: envelope
providers:
  pe: {dialect: enveloped, base_url: "{{ENV}}/v1", credentials: [{ref: "env://ZR_T_A1"}]}
  pu: {dialect: openai, base_url: "{{ENV}}/v1", credentials: [{ref: "env://ZR_T_A1"}]}
  pb: {dialect: openai, base_url: "{{MOCK}}/v1"}
targets:
  env:      {provider: pe, model: m-env}
  unsigned: {provider: pu, model: m-env}
  b:        {provider: pb, model: m-b}
scenes:
  plug:     {budget_ms: 5000, chain: [{name: s1, pick: ordered, candidates: [{target: env}, {target: b}]}]}
  unsigned: {budget_ms: 5000, chain: [{name: s1, pick: ordered, candidates: [{target: unsigned}]}]}
`

// envelopeUpstream checks the plugin's signature and wraps its answers.
func envelopeUpstream(t *testing.T, calls *atomic.Int64) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, []byte("secret-key-one"))
		mac.Write([]byte(r.Header.Get("X-Timestamp") + "\n" + string(body)))
		if r.Header.Get("X-Signature") != hex.EncodeToString(mac.Sum(nil)) {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"code":40101,"msg":"bad signature"}`)
			return
		}
		switch {
		case strings.Contains(string(body), "busy"):
			fmt.Fprint(w, `{"code":42901,"msg":"busy"}`)
		case strings.Contains(string(body), `"stream":true`):
			w.Header().Set("Content-Type", "text/event-stream")
			for _, part := range []string{"Hel", "lo"} {
				fmt.Fprintf(w, "data: {\"code\":0,\"data\":{\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m-env\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}}\n\n", part)
			}
			fmt.Fprint(w, "data: {\"code\":0,\"data\":{\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m-env\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}}\n\ndata: [DONE]\n\n")
		default:
			fmt.Fprint(w, `{"code":0,"data":{"id":"c1","object":"chat.completion","model":"m-env","choices":[{"index":0,"message":{"role":"assistant","content":"signed hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func pluginHarness(t *testing.T) (*harness, *atomic.Int64) {
	wasm := pluginbuild.Envelope(t)
	data, err := os.ReadFile(wasm)
	if err != nil {
		t.Fatal(err)
	}
	calls := &atomic.Int64{}
	up := envelopeUpstream(t, calls)
	h := buildHarness(t, nil, nil, state.NewLocal(), pluginTmpl, "{{SHA}}", plugin.Sum(data), "{{WASM}}", wasm, "{{ENV}}", up.URL)
	return h, calls
}

func TestPluginSignsAndUnwraps(t *testing.T) {
	h, calls := pluginHarness(t)
	r := h.call("plug", text)
	expect(t, r, 200, "env", "none")
	if !strings.Contains(r.body, `"content":"signed hello"`) || strings.Contains(r.body, `"code"`) {
		t.Fatalf("envelope not unwrapped: %s", r.body)
	}
	// The same upstream without the plugin rejects the request.
	r = h.call("unsigned", text)
	if r.status == 200 || !strings.Contains(outcomes(r.trace), "unsigned:upstream_auth") {
		t.Fatalf("unsigned: %d %s", r.status, outcomes(r.trace))
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls %d", calls.Load())
	}
}

func TestPluginStream(t *testing.T) {
	h, _ := pluginHarness(t)
	r := h.call("plug", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	expect(t, r, 200, "env", "none")
	if got := streamContent(t, r.body); got != "Hello" {
		t.Fatalf("stream text %q; body=%s", got, r.body)
	}
}

func TestPluginClassifiesWrappedErrors(t *testing.T) {
	h, _ := pluginHarness(t)
	r := h.call("plug", `{"messages":[{"role":"user","content":"are you busy"}]}`)
	expect(t, r, 200, "b", "L4")
	if got := outcomes(r.trace); got != "env:overloaded b:ok" {
		t.Fatalf("trace %s", got)
	}
}

func TestPluginTimeLimit(t *testing.T) {
	h, calls := pluginHarness(t)
	r := h.call("plug", `{"messages":[{"role":"user","content":"spin-forever"}]}`)
	expect(t, r, 200, "b", "L4")
	if got := outcomes(r.trace); !strings.HasPrefix(got, "env:skipped") || calls.Load() != 0 {
		t.Fatalf("trace %s, upstream calls %d", got, calls.Load())
	}
	// The host recovers: the next request signs normally.
	r = h.call("plug", text)
	expect(t, r, 200, "env", "none")
}
