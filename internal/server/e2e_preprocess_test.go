package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/state"
)

const preprocessTmpl = `
schema_version: 1
defaults: {min_start_ms: 50}
object_stores:
  media: {kind: s3, endpoint: "{{S3}}", region: us-east-1, bucket: zr-media, path_style: true,
          access_key: {ref: "env://ZR_T_S3A"}, secret_key: {ref: "env://ZR_T_S3S"}}
preprocessors:
  open:
    kind: media
    store: media
    limits: {allow_private: true, max_asset_bytes: 1MiB}
    backends: [{name: local}]
  guarded:
    kind: media
    backends: [{name: local}]
  burst:
    kind: media
    limits: {allow_private: true}
    backends:
      - {name: farm, kind: remote, url: "{{REMOTE}}", credential: {ref: "env://ZR_T_A1"}}
      - {name: local, weight: 0}
    overflow: [{from: farm, when: [http_429, unavailable], to: local}]
providers:
  pm: {dialect: openai, base_url: "{{MOCK}}/v1"}
  pd: {dialect: openai, base_url: "{{DEAD}}/v1"}
targets:
  inl:  {provider: pm, model: m-inl, capabilities: {modalities: [image]}, preprocess: {pipeline: open, output: inline_base64}}
  sig:  {provider: pm, model: m-sig, capabilities: {modalities: [image]}, preprocess: {pipeline: open, output: signed_https}}
  uri:  {provider: pm, model: m-uri, capabilities: {modalities: [image]}, preprocess: {pipeline: open, output: object_uri}}
  grd:  {provider: pm, model: m-grd, capabilities: {modalities: [image]}, preprocess: {pipeline: guarded, output: inline_base64}}
  orig: {provider: pm, model: m-orig, capabilities: {modalities: [image]}, preprocess: {pipeline: guarded, output: inline_base64, on_failure: original_refs}}
  raw:  {provider: pm, model: m-raw, capabilities: {modalities: [image]}}
  deadi: {provider: pd, model: m-dead, capabilities: {modalities: [image]}, preprocess: {pipeline: open, output: inline_base64}}
  rem:  {provider: pm, model: m-rem, capabilities: {modalities: [image]}, preprocess: {pipeline: burst, output: inline_base64}}
scenes:
  inline:    {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: inl}]}]}
  signed:    {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: sig}]}]}
  objuri:    {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: uri}]}]}
  guarded:   {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: grd}, {target: raw}]}]}
  original:  {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: orig}]}]}
  reuse:     {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: deadi}, {target: inl}]}]}
  remote:    {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: rem}]}]}
`

var pngBytes = []byte("\x89PNG\r\n\x1a\n-fake-image-bytes")

type mediaRig struct {
	h       *harness
	media   *httptest.Server
	hits    atomic.Int64
	mu      sync.Mutex
	objects map[string]string // key -> Authorization of the PUT
	remote  atomic.Int32      // HTTP status the remote backend answers
	remoteN atomic.Int64
}

func newMediaRig(t *testing.T) *mediaRig {
	t.Setenv("ZR_T_S3A", "AKIDEXAMPLE")
	t.Setenv("ZR_T_S3S", "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY")
	rig := &mediaRig{objects: map[string]string{}}
	rig.media = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.hits.Add(1)
		if r.URL.Path == "/big.png" {
			w.Header().Set("Content-Type", "image/png")
			w.Write(make([]byte, 2<<20))
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngBytes)
	}))
	t.Cleanup(rig.media.Close)
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		io.Copy(io.Discard, r.Body)
		rig.mu.Lock()
		rig.objects[r.URL.Path] = r.Header.Get("Authorization")
		rig.mu.Unlock()
	}))
	t.Cleanup(s3.Close)
	rig.remote.Store(200)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.remoteN.Add(1)
		if r.Header.Get("Authorization") != "Bearer secret-key-one" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if st := int(rig.remote.Load()); st != 200 {
			w.WriteHeader(st)
			return
		}
		var in struct {
			Output string `json:"output"`
			Assets []struct {
				URL string `json:"url"`
			} `json:"assets"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		out := map[string]any{}
		var assets []map[string]string
		for range in.Assets {
			assets = append(assets, map[string]string{"url": "data:image/png;base64,UkVNT1RF"})
		}
		out["assets"] = assets
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(remote.Close)
	rig.h = buildHarness(t, nil, nil, state.NewLocal(), preprocessTmpl, "{{S3}}", s3.URL, "{{REMOTE}}", remote.URL)
	return rig
}

func imageBody(url string) string {
	return `{"messages":[{"role":"user","content":[{"type":"text","text":"what is this"},` +
		`{"type":"image_url","image_url":{"url":"` + url + `","detail":"high"}}]}]}`
}

func sentURL(t *testing.T, body []byte) string {
	t.Helper()
	var req struct {
		Messages []struct {
			Content []struct {
				ImageURL struct {
					URL    string `json:"url"`
					Detail string `json:"detail"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("upstream body: %v: %s", err, body)
	}
	part := req.Messages[0].Content[1].ImageURL
	if part.Detail != "high" {
		t.Fatalf("detail lost: %s", body)
	}
	return part.URL
}

func TestPreprocessInline(t *testing.T) {
	rig := newMediaRig(t)
	r := rig.h.call("inline", imageBody(rig.media.URL+"/cat.png"))
	expect(t, r, 200, "inl", "none")
	if got := sentURL(t, rig.h.mock.LastBody("m-inl")); !strings.HasPrefix(got, "data:image/png;base64,iVBORw0KGgot") {
		t.Fatalf("upstream got %q", got)
	}
	// Too large for max_asset_bytes: the only target is skipped.
	r = rig.h.call("inline", imageBody(rig.media.URL+"/big.png"))
	if r.status == 200 || outcomes(r.trace) != "inl:skipped(preprocess_failed)" {
		t.Fatalf("status %d trace %s", r.status, outcomes(r.trace))
	}
}

func TestPreprocessBlocksPrivateAddresses(t *testing.T) {
	rig := newMediaRig(t)
	// The guarded pipeline does not allow private addresses: the media
	// server on 127.0.0.1 is refused and the next candidate gets the
	// caller's original reference.
	r := rig.h.call("guarded", imageBody(rig.media.URL+"/cat.png"))
	expect(t, r, 200, "raw", "L2")
	if got := outcomes(r.trace); got != "grd:skipped(preprocess_failed) raw:ok" {
		t.Fatalf("trace %s", got)
	}
	if rig.hits.Load() != 0 {
		t.Fatalf("private media server was contacted %d times", rig.hits.Load())
	}
	if rig.h.mock.Calls("m-grd") != 0 {
		t.Fatal("skipped target was called")
	}
	// on_failure: original_refs sends the reference unchanged.
	r = rig.h.call("original", imageBody(rig.media.URL+"/cat.png"))
	expect(t, r, 200, "orig", "none")
	if got := sentURL(t, rig.h.mock.LastBody("m-orig")); got != rig.media.URL+"/cat.png" {
		t.Fatalf("upstream got %q", got)
	}
}

func TestPreprocessObjectStore(t *testing.T) {
	rig := newMediaRig(t)
	r := rig.h.call("signed", imageBody(rig.media.URL+"/cat.png"))
	expect(t, r, 200, "sig", "none")
	got := sentURL(t, rig.h.mock.LastBody("m-sig"))
	if !strings.Contains(got, "/zr-media/media/") || !strings.Contains(got, "X-Amz-Signature=") || !strings.HasSuffix(got[:strings.Index(got, "?")], ".png") {
		t.Fatalf("signed url %q", got)
	}
	rig.mu.Lock()
	if len(rig.objects) != 1 {
		t.Fatalf("objects %v", rig.objects)
	}
	for _, auth := range rig.objects {
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/") {
			t.Fatalf("PUT authorization %q", auth)
		}
	}
	rig.mu.Unlock()

	r = rig.h.call("objuri", imageBody(rig.media.URL+"/cat.png"))
	expect(t, r, 200, "uri", "none")
	if got := sentURL(t, rig.h.mock.LastBody("m-uri")); !strings.HasPrefix(got, "s3://zr-media/media/") {
		t.Fatalf("object uri %q", got)
	}
	rig.mu.Lock()
	defer rig.mu.Unlock()
	if len(rig.objects) != 1 {
		t.Fatalf("content-addressed key should be reused: %v", rig.objects)
	}
}

func TestPreprocessReusedAcrossFallback(t *testing.T) {
	rig := newMediaRig(t)
	r := rig.h.call("reuse", imageBody(rig.media.URL+"/cat.png"))
	expect(t, r, 200, "inl", "L4")
	if n := rig.hits.Load(); n != 1 {
		t.Fatalf("media fetched %d times, want 1 (reused by pipeline and output)", n)
	}
}

func TestPreprocessRemoteOverflow(t *testing.T) {
	rig := newMediaRig(t)
	r := rig.h.call("remote", imageBody(rig.media.URL+"/cat.png"))
	expect(t, r, 200, "rem", "none")
	if got := sentURL(t, rig.h.mock.LastBody("m-rem")); got != "data:image/png;base64,UkVNT1RF" {
		t.Fatalf("remote result not used: %q", got)
	}
	if rig.hits.Load() != 0 {
		t.Fatal("the remote backend fetches, not the gateway")
	}
	// The farm is saturated: overflow to the local backend.
	rig.remote.Store(http.StatusTooManyRequests)
	r = rig.h.call("remote", imageBody(rig.media.URL+"/cat.png"))
	expect(t, r, 200, "rem", "none")
	if got := sentURL(t, rig.h.mock.LastBody("m-rem")); !strings.HasPrefix(got, "data:image/png;base64,iVBOR") {
		t.Fatalf("overflow result %q", got)
	}
	// A 400 is not an overflow condition: the target is skipped.
	rig.remote.Store(http.StatusBadRequest)
	r = rig.h.call("remote", imageBody(rig.media.URL+"/cat.png"))
	if r.status == 200 || outcomes(r.trace) != "rem:skipped(preprocess_failed)" {
		t.Fatalf("status %d trace %s", r.status, outcomes(r.trace))
	}
	if n := rig.remoteN.Load(); n != 3 {
		t.Fatalf("remote calls %d", n)
	}
}

func TestPreprocessTextOnlyUntouched(t *testing.T) {
	rig := newMediaRig(t)
	r := rig.h.call("guarded", text)
	expect(t, r, 200, "grd", "none")
}
