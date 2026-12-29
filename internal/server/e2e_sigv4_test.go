package server_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/sigv4"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const sigv4Tmpl = `
schema_version: 1
preprocessors:
  big:
    kind: media
    limits: {allow_private: true, stream_over_bytes: 64KiB}
    backends: [{name: local}]
providers:
  br: {dialect: bedrock-anthropic, base_url: "{{MOCK}}", dialect_vars: {region: us-west-2}, credentials: [{ref: "env://ZR_T_AWS", alias: aws}]}
  bad: {dialect: bedrock-anthropic, base_url: "{{MOCK}}", credentials: [{ref: "env://ZR_T_A1", alias: notaws}]}
targets:
  b:   {provider: br, model: "anthropic.claude-x-v1:0", capabilities: {modalities: [image]}}
  bi:  {provider: br, model: "anthropic.claude-img-v1:0", capabilities: {modalities: [image]}, preprocess: {pipeline: big, output: inline_base64}}
  bad: {provider: bad, model: "anthropic.claude-bad-v1:0"}
scenes:
  b:   {budget_ms: 3000, chain: [{name: s1, candidates: [{target: b}]}]}
  bi:  {budget_ms: 5000, chain: [{name: s1, candidates: [{target: bi}]}]}
  bad: {budget_ms: 3000, chain: [{name: s1, candidates: [{target: bad}]}, {name: s2, candidates: [{target: b}]}]}
`

// checkSignature re-signs what the mock received and compares: the body
// hash, path encoding, scope and session token must all match.
func checkSignature(t *testing.T, h *harness, model string) {
	t.Helper()
	hdr := h.mock.LastHeader(model)
	at, err := time.Parse("20060102T150405Z", hdr.Get("X-Amz-Date"))
	if err != nil {
		t.Fatalf("x-amz-date %q", hdr.Get("X-Amz-Date"))
	}
	base, _ := url.Parse(h.ms.URL)
	u, _ := url.Parse(base.Scheme + "://" + base.Host + h.mock.LastURL(model))
	req := &http.Request{Method: http.MethodPost, URL: u, Header: http.Header{}}
	req.Header.Set("Content-Type", hdr.Get("Content-Type"))
	sum := sha256Hex(h.mock.LastBody(model))
	sigv4.Signer{AccessKey: "AKIDTEST", SecretKey: "secret/test+key", SessionToken: "sess-token", Region: "us-west-2", Service: "bedrock"}.Sign(req, sum, at)
	if got, want := hdr.Get("Authorization"), req.Header.Get("Authorization"); got != want {
		t.Fatalf("signature mismatch\ngot  %s\nwant %s", got, want)
	}
	if !strings.Contains(hdr.Get("Authorization"), "Credential=AKIDTEST/"+at.Format("20060102")+"/us-west-2/bedrock/aws4_request") || hdr.Get("X-Amz-Security-Token") != "sess-token" {
		t.Fatalf("headers %v", hdr)
	}
}

func sigv4Harness(t *testing.T) *harness {
	t.Setenv("ZR_T_AWS", "AKIDTEST:secret/test+key:sess-token")
	return buildHarness(t, nil, nil, state.NewLocal(), sigv4Tmpl)
}

func TestSigV4Bedrock(t *testing.T) {
	h := sigv4Harness(t)
	model := "anthropic.claude-x-v1:0"
	h.mock.Set(model, mockupstream.Behavior{Content: "hello from bedrock", StreamChunks: 4})
	r := h.call("b", text)
	expect(t, r, 200, "b", "none")
	if got := h.mock.LastURL(model); got != "/model/anthropic.claude-x-v1%3A0/invoke" {
		t.Fatalf("url = %s", got)
	}
	if !strings.Contains(r.body, "hello from bedrock") {
		t.Fatalf("body = %s", r.body)
	}
	checkSignature(t, h, model)

	// The stream arrives as the binary event stream and leaves as SSE.
	r = h.call("b", `{"messages":[{"role":"user","content":"x"}],"stream":true}`)
	expect(t, r, 200, "b", "none")
	if got := h.mock.LastURL(model); got != "/model/anthropic.claude-x-v1%3A0/invoke-with-response-stream" {
		t.Fatalf("stream url = %s", got)
	}
	if h.mock.LastHeader(model).Get("Accept") != "application/vnd.amazon.eventstream" {
		t.Fatalf("accept = %q", h.mock.LastHeader(model).Get("Accept"))
	}
	var text strings.Builder
	for _, line := range strings.Split(r.body, "\n") {
		if d, ok := strings.CutPrefix(line, "data: "); ok && d != "[DONE]" {
			if c, ok := get(t, decode(t, []byte(d)), "choices", 0, "delta").(map[string]any)["content"].(string); ok {
				text.WriteString(c)
			}
		}
	}
	if text.String() != "hello from bedrock[0]hello from bedrock[1]hello from bedrock[2]hello from bedrock[3]" || !strings.HasSuffix(strings.TrimSpace(r.body), "data: [DONE]") {
		t.Fatalf("stream text %q body %s", text.String(), r.body)
	}
	checkSignature(t, h, model)
}

func TestSigV4BadCredentialFallsBack(t *testing.T) {
	h := sigv4Harness(t)
	// "secret-key-one" is no access key pair: upstream_auth, nothing sent.
	r := h.call("bad", text)
	expect(t, r, 200, "b", "")
	if got := outcomes(r.trace); got != "bad:upstream_auth b:ok" {
		t.Fatalf("trace = %s", got)
	}
	if h.mock.Calls("anthropic.claude-bad-v1:0") != 0 {
		t.Fatal("unsigned request reached the upstream")
	}
}

func TestSigV4SignsSpooledBody(t *testing.T) {
	h := sigv4Harness(t)
	img := bytes.Repeat([]byte("\x89PNG\r\n\x1a\nbedrock-image"), 20000)
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(img)
	}))
	defer media.Close()
	r := h.call("bi", imageBody(media.URL+"/x.png"))
	expect(t, r, 200, "bi", "none")
	model := "anthropic.claude-img-v1:0"
	b := decode(t, h.mock.LastBody(model))
	if get(t, b, "messages", 0, "content", 1, "source", "data") != base64.StdEncoding.EncodeToString(img) {
		t.Fatal("image not delivered intact")
	}
	// The hash covers the streamed media, not the marker.
	checkSignature(t, h, model)
	if h.spool.Used() != 0 {
		t.Fatal("spool not released")
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
