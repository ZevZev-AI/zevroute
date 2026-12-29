package server_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const tokenTmpl = `
schema_version: 1
dialects:
  entra:
    extends: openai
    auth: {type: client_credentials, token_url: "{{TOKEN}}/{tenant}/token", scope: "api://llm/.default", client_auth: basic}
providers:
  pv: {dialect: vertex-gemini, base_url: "{{MOCK}}", dialect_vars: {project: proj-1, location: asia-1}, credentials: [{ref: "env://ZR_T_SA", alias: sa}]}
  pc: {dialect: entra, base_url: "{{MOCK}}/v1", dialect_vars: {tenant: t-9}, credentials: [{ref: "env://ZR_T_CC_BAD", alias: bad}, {ref: "env://ZR_T_CC", alias: good}]}
  pd: {dialect: entra, base_url: "{{MOCK}}/v1", dialect_vars: {tenant: down}, credentials: [{ref: "env://ZR_T_CC", alias: good}]}
targets:
  v: {provider: pv, model: gem-v}
  ve: {provider: pv, model: emb-v, capabilities: {embedding: true}, native: {task_type: []}}
  vc: {provider: pv, model: gem-vc}
  c: {provider: pc, model: m-cc}
  d: {provider: pd, model: m-cd}
scenes:
  sa:
    budget_ms: 3000
    chain: [{name: s1, candidates: [{target: v}]}]
  sa-embed:
    budget_ms: 3000
    contract: {operation: embeddings}
    chain: [{name: s1, candidates: [{target: ve}]}]
  sa-cached:
    budget_ms: 3000
    context_cache: {targets: [vc], key: system_and_prefix, min_tokens: 20}
    chain: [{name: s1, candidates: [{target: vc}]}]
  cc:
    budget_ms: 3000
    chain: [{name: s1, candidates: [{target: c}]}]
  down:
    budget_ms: 3000
    chain: [{name: s1, candidates: [{target: d}]}, {name: s2, candidates: [{target: c}]}]
`

// tokenServer is an OAuth token endpoint: /sa takes RS256 JWT bearer
// assertions signed by pub; /{tenant}/token takes client credentials.
type tokenServer struct {
	pub *rsa.PublicKey
	mu  sync.Mutex
	n   map[string]int
}

func (ts *tokenServer) count(k string) int { ts.mu.Lock(); defer ts.mu.Unlock(); return ts.n[k] }

func (ts *tokenServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	fail := func(status int, code string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":%q,"error_description":"echo %s"}`, code, r.Form.Encode())
	}
	ts.mu.Lock()
	ts.n[r.URL.Path]++
	n := ts.n[r.URL.Path]
	ts.mu.Unlock()
	switch r.URL.Path {
	case "/sa":
		if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
			fail(400, "unsupported_grant_type")
			return
		}
		parts := strings.Split(r.Form.Get("assertion"), ".")
		if len(parts) != 3 {
			fail(400, "invalid_grant")
			return
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if rsa.VerifyPKCS1v15(ts.pub, crypto.SHA256, sum[:], sig) != nil {
			fail(400, "invalid_grant")
			return
		}
		var hdr, claims map[string]any
		h, _ := base64.RawURLEncoding.DecodeString(parts[0])
		c, _ := base64.RawURLEncoding.DecodeString(parts[1])
		_ = json.Unmarshal(h, &hdr)
		_ = json.Unmarshal(c, &claims)
		if hdr["kid"] != "kid-1" || claims["iss"] != "svc@proj-1.example" || claims["scope"] != "https://www.googleapis.com/auth/cloud-platform" ||
			!strings.HasSuffix(claims["aud"].(string), "/sa") {
			fail(400, "invalid_grant")
			return
		}
		fmt.Fprintf(w, `{"access_token":"sa-tok-%d","expires_in":3600,"token_type":"Bearer"}`, n)
	case "/t-9/token", "/down/token":
		if r.URL.Path == "/down/token" {
			w.WriteHeader(503)
			return
		}
		id, secret, ok := r.BasicAuth()
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
		if !ok || r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("scope") != "api://llm/.default" || r.Form.Has("client_secret") {
			fail(400, "invalid_request")
			return
		}
		if id != "app-1" || secret != "s3cret:+/" {
			fail(401, "invalid_client")
			return
		}
		fmt.Fprintf(w, `{"access_token":"cc-tok-%d","expires_in":"3599"}`, n)
	default:
		http.NotFound(w, r)
	}
}

func tokenHarness(t *testing.T) (*harness, *tokenServer) {
	t.Helper()
	pk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(pk)
	ts := &tokenServer{pub: &pk.PublicKey, n: map[string]int{}}
	tsrv := httptest.NewServer(ts)
	t.Cleanup(tsrv.Close)
	key, _ := json.Marshal(map[string]string{
		"type": "service_account", "client_email": "svc@proj-1.example", "private_key_id": "kid-1",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":   tsrv.URL + "/sa",
	})
	t.Setenv("ZR_T_SA", string(key))
	// URL-encoded per RFC 6749 §2.3.1 when sent with basic auth.
	t.Setenv("ZR_T_CC", `{"client_id":"app-1","client_secret":"s3cret:+/"}`)
	t.Setenv("ZR_T_CC_BAD", "app-1:wrong-secret")
	return buildHarness(t, nil, nil, state.NewLocal(), tokenTmpl, "{{TOKEN}}", tsrv.URL), ts
}

func TestServiceAccountAuth(t *testing.T) {
	h, ts := tokenHarness(t)
	for range 3 {
		r := h.call("sa", text)
		expect(t, r, 200, "v", "none")
	}
	if got := h.mock.LastURL("gem-v"); got != "/v1/projects/proj-1/locations/asia-1/publishers/google/models/gem-v:generateContent" {
		t.Fatalf("url = %s", got)
	}
	// One exchange serves every request until the token nears expiry.
	if got := h.mock.Auths("gem-v"); len(got) != 3 || got[0] != "sa-tok-1" || got[2] != "sa-tok-1" {
		t.Fatalf("upstream tokens = %v", got)
	}
	if n := ts.count("/sa"); n != 1 {
		t.Fatalf("token exchanges = %d", n)
	}
	hdr := h.mock.LastHeader("gem-v")
	if hdr.Get("x-goog-api-key") != "" || strings.Contains(fmt.Sprint(hdr), "PRIVATE KEY") {
		t.Fatalf("headers leak the key file: %v", hdr)
	}

	// Streams take the same token.
	r := h.call("sa", `{"messages":[{"role":"user","content":"x"}],"stream":true}`)
	expect(t, r, 200, "v", "none")
	if got := h.mock.LastURL("gem-v"); !strings.HasSuffix(got, ":streamGenerateContent?alt=sse") {
		t.Fatalf("stream url = %s", got)
	}
}

func TestClientCredentialsAuth(t *testing.T) {
	h, ts := tokenHarness(t)
	// The first key's secret is wrong: upstream_auth, switch keys (L3).
	r := h.call("cc", text)
	expect(t, r, 200, "c", "L3")
	if got := outcomes(r.trace); got != "c:upstream_auth c:ok" {
		t.Fatalf("trace = %s", got)
	}
	a := r.trace.Attempts[0]
	if a.Key != "bad" || !strings.Contains(a.Reason, "invalid_client") || strings.Contains(a.Reason, "wrong-secret") || strings.Contains(a.Reason, "echo") {
		t.Fatalf("first attempt = %+v", a)
	}
	if got := h.mock.Auths("m-cc"); len(got) != 1 || got[0] != "cc-tok-2" {
		t.Fatalf("upstream tokens = %v", got)
	}
	// The bad key is cooling and the good key's token is cached.
	r = h.call("cc", text)
	expect(t, r, 200, "c", "none")
	if n := ts.count("/t-9/token"); n != 2 {
		t.Fatalf("token exchanges = %d", n)
	}
	if got := h.mock.Auths("m-cc"); got[len(got)-1] != "cc-tok-2" {
		t.Fatalf("upstream tokens = %v", got)
	}
}

func TestTokenEndpointDownFallsBack(t *testing.T) {
	h, _ := tokenHarness(t)
	h.mock.Set("m-cd", mockupstream.Behavior{})
	r := h.call("down", text)
	expect(t, r, 200, "c", "")
	if got := outcomes(r.trace); !strings.HasPrefix(got, "d:connect_failed") || !strings.HasSuffix(got, "c:ok") {
		t.Fatalf("trace = %s", got)
	}
	if n := len(h.mock.Auths("m-cd")); n != 0 {
		t.Fatalf("upstream called %d times without a token", n)
	}
}
