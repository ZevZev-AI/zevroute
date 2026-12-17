package server_test

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

const embedTmpl = `
schema_version: 1
providers:
  pa: {dialect: openai, base_url: "{{MOCK}}/v1"}
  pg: {dialect: gemini, base_url: "{{MOCK}}/v1beta", credentials: [{ref: "env://ZR_T_GM"}]}
  pan: {dialect: anthropic, base_url: "{{MOCK}}/v1", credentials: [{ref: "env://ZR_T_AN"}]}
  prl: {dialect: relay-embed, base_url: "{{MOCK}}"}
targets:
  e-a: {provider: pa, model: emb-a, capabilities: {embedding: true}, native: {task_type: []}}
  e-g: {provider: pg, model: emb-g, capabilities: {embedding: true}, native: {task_type: []}}
  e-an: {provider: pan, model: emb-x, capabilities: {embedding: true}}
  e-rl: {provider: prl, model: emb-rl, capabilities: {embedding: true}}
  c: {provider: pa, model: m-c}
dialects:
  relay-embed:
    extends: openai
    endpoint: {path: "/relay/chat", embeddings_path: "/v1/embeddings"}
    request:
      - {op: set, path: "$.labels.scene", value: "x"}
scenes:
  embed:
    budget_ms: 3000
    contract: {operation: embeddings}
    chain:
      - {name: s1, pick: ordered, candidates: [{target: e-a}, {target: e-g}]}
  embed-xfam:
    budget_ms: 3000
    contract: {operation: embeddings}
    chain:
      - {name: s1, pick: ordered, candidates: [{target: e-an}, {target: e-g}, {target: e-a}]}
  embed-relay:
    budget_ms: 3000
    contract: {operation: embeddings}
    chain:
      - {name: s1, candidates: [{target: e-rl}]}
  chat:
    budget_ms: 3000
    chain:
      - {name: s1, candidates: [{target: c}]}
`

func (h *harness) embed(scene, body string) reply {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.url+"/v1/embeddings", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-ZR-Scene", scene)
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

type embedList struct {
	Object string `json:"object"`
	Model  string `json:"model"`
	Data   []struct {
		Object    string          `json:"object"`
		Index     int             `json:"index"`
		Embedding json.RawMessage `json:"embedding"`
	} `json:"data"`
}

func parseEmbed(t *testing.T, body string) embedList {
	t.Helper()
	var l embedList
	if err := json.Unmarshal([]byte(body), &l); err != nil || l.Object != "list" {
		t.Fatalf("not an embedding list: %s", body)
	}
	return l
}

func floats(t *testing.T, raw json.RawMessage) []float64 {
	t.Helper()
	var f []float64
	if json.Unmarshal(raw, &f) == nil {
		return f
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("vector %s", raw)
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+4 <= len(b); i += 4 {
		f = append(f, float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i:]))))
	}
	return f
}

func embedHarness(t *testing.T) *harness {
	return buildHarness(t, nil, nil, state.NewLocal(), embedTmpl)
}

func TestEmbeddingsOpenAI(t *testing.T) {
	h := embedHarness(t)
	r := h.embed("embed", `{"model":"text-embed","input":["hello","world!"]}`)
	expect(t, r, 200, "e-a", "none")
	l := parseEmbed(t, r.body)
	if len(l.Data) != 2 || floats(t, l.Data[1].Embedding)[1] != 6 {
		t.Fatalf("body = %s", r.body)
	}
	if r.trace.Operation != "embeddings" {
		t.Fatalf("trace operation = %q", r.trace.Operation)
	}
	if got := testutil.ToFloat64(h.exec.Metrics.Tokens.WithLabelValues("embed", "e-a", "input")); got != 6 {
		t.Fatalf("input tokens = %v", got)
	}
	if !strings.Contains(h.mock.LastURL("emb-a"), "/v1/embeddings") {
		t.Fatalf("url = %s", h.mock.LastURL("emb-a"))
	}
}

// An OpenAI-compatible failure falls back to Gemini; the answer keeps the
// OpenAI shape and the caller's encoding.
func TestEmbeddingsFallBackAcrossFamilies(t *testing.T) {
	h := embedHarness(t)
	h.mock.Set("emb-a", mockupstream.Behavior{Status: 503})
	r := h.embed("embed", `{"input":["a","bcd"],"dimensions":6,"encoding_format":"base64","zr_native":{"task_type":"RETRIEVAL_DOCUMENT"}}`)
	expect(t, r, 200, "e-g", "L4")
	l := parseEmbed(t, r.body)
	if len(l.Data) != 2 || l.Model != "emb-g" {
		t.Fatalf("body = %s", r.body)
	}
	v := floats(t, l.Data[1].Embedding)
	if len(v) != 6 || v[0] != 2 || v[1] != 3 || v[2] != 0.5 {
		t.Fatalf("vector = %v", v)
	}
	sent := decode(t, h.mock.LastBody("emb-g"))
	if get(t, sent, "requests", 1, "content", "parts", 0, "text") != "bcd" ||
		get(t, sent, "requests", 0, "outputDimensionality") != float64(6) ||
		get(t, sent, "requests", 0, "taskType") != "RETRIEVAL_DOCUMENT" {
		t.Fatalf("gemini body = %s", h.mock.LastBody("emb-g"))
	}
}

// A vector count that does not match the inputs is invalid output.
func TestEmbeddingsCountMismatchFallsBack(t *testing.T) {
	h := embedHarness(t)
	h.mock.Set("emb-a", mockupstream.Behavior{Body: `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[1]}]}`})
	r := h.embed("embed", `{"input":["a","b"]}`)
	expect(t, r, 200, "e-g", "L4")
	if a := r.trace.Attempts[0]; a.Outcome != "invalid_output" || !strings.HasPrefix(a.Reason, "embedding_count") {
		t.Fatalf("attempt = %+v", a)
	}
}

// Families without embeddings are skipped; token arrays only go where they
// can be sent as is.
func TestEmbeddingsUnsupportedFamilyAndTokens(t *testing.T) {
	h := embedHarness(t)
	r := h.embed("embed-xfam", `{"input":"x"}`)
	expect(t, r, 200, "e-g", "")
	if a := r.trace.Attempts[0]; a.Target != "e-an" || a.Outcome != "skipped" || !strings.Contains(a.Reason, "no embeddings") {
		t.Fatalf("attempts = %s", outcomes(r.trace))
	}
	r = h.embed("embed-xfam", `{"input":[[1,2,3],[4]]}`)
	expect(t, r, 200, "e-a", "")
	if len(parseEmbed(t, r.body).Data) != 2 {
		t.Fatalf("body = %s", r.body)
	}
}

// A dialect's embeddings_path is used and its chat-shaped request
// operations are not applied.
func TestEmbeddingsDialectPath(t *testing.T) {
	h := embedHarness(t)
	r := h.embed("embed-relay", `{"input":"x"}`)
	expect(t, r, 200, "e-rl", "none")
	if strings.Contains(string(h.mock.LastBody("emb-rl")), "labels") {
		t.Fatalf("chat ops applied: %s", h.mock.LastBody("emb-rl"))
	}
}

func TestEmbeddingsOperationMismatch(t *testing.T) {
	h := embedHarness(t)
	if r := h.call("embed", text); r.status != 400 || !strings.Contains(r.body, "operation_mismatch") {
		t.Fatalf("chat on embed scene: %d %s", r.status, r.body)
	}
	if r := h.embed("chat", `{"input":"x"}`); r.status != 400 || !strings.Contains(r.body, "operation_mismatch") {
		t.Fatalf("embeddings on chat scene: %d %s", r.status, r.body)
	}
	for _, body := range []string{`{}`, `{"input":[]}`, `{"input":""}`, `{"input":"x","stream":true}`, `{"input":"x","encoding_format":"hex"}`} {
		if r := h.embed("embed", body); r.status != 400 {
			t.Fatalf("%s: %d %s", body, r.status, r.body)
		}
	}
}

func TestEmbeddingsValidation(t *testing.T) {
	base := `
schema_version: 1
providers:
  pa: {dialect: openai, base_url: "http://x/v1"}
targets:
  e: {provider: pa, model: emb, capabilities: {embedding: true}}
  c: {provider: pa, model: chat}
scenes:
  s:
    budget_ms: 3000
`
	for _, c := range []struct{ name, scene, want string }{
		{"chat target in embed scene", `
    contract: {operation: embeddings}
    chain: [{name: s1, candidates: [{target: c}]}]`, "not an embedding model"},
		{"embed target in chat scene", `
    chain: [{name: s1, candidates: [{target: e}]}]`, "is an embedding model"},
		{"chat-only features", `
    contract: {operation: embeddings, json_output: true}
    chain: [{name: s1, candidates: [{target: e}]}]`, "do not apply to embeddings"},
		{"unknown operation", `
    contract: {operation: images}
    chain: [{name: s1, candidates: [{target: c}]}]`, "chat or embeddings"},
	} {
		_, err := config.Load([]byte(base+c.scene), "r", 1, "test")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}
