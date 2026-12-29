package server_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/state"
)

const precheckTmpl = `
schema_version: 1
defaults: {min_start_ms: 50}
object_stores:
  pub: {kind: s3, endpoint: "{{S3}}", region: us-east-1, bucket: zr-media, path_style: true, prefix: m/,
        public_base_url: "https://cdn.example.com/media/",
        access_key: {ref: "env://ZR_T_S3A"}, secret_key: {ref: "env://ZR_T_S3S"}}
preprocessors:
  probed:
    kind: media
    store: pub
    limits: {allow_private: true, max_asset_bytes: 1MiB, probe_size: range, max_timeout_ms: {inline_base64: 300}}
    backends: [{name: local}]
  listed:
    kind: media
    limits: {allow_private: true, rehost_hosts: [127.0.0.1]}
    backends: [{name: local}]
  strict:
    kind: media
    limits: {allow_private: true, rehost_hosts: [media.example.com], on_unlisted: reject}
    backends: [{name: local}]
  guarded:
    kind: media
    backends: [{name: local}]
providers:
  pm: {dialect: openai, base_url: "{{MOCK}}/v1"}
targets:
  prb: {provider: pm, model: m-prb, capabilities: {modalities: [image]}, preprocess: {pipeline: probed, output: inline_base64, timeout_ms: 5000}}
  pub: {provider: pm, model: m-pub, capabilities: {modalities: [image]}, preprocess: {pipeline: probed, output: public_https}}
  lst: {provider: pm, model: m-lst, capabilities: {modalities: [image]}, preprocess: {pipeline: listed, output: inline_base64}}
  str: {provider: pm, model: m-str, capabilities: {modalities: [image]}, preprocess: {pipeline: strict, output: inline_base64}}
  ogr: {provider: pm, model: m-ogr, capabilities: {modalities: [image]},
        preprocess: {pipeline: guarded, output: inline_base64, on_failure: original_refs, original_refs_hosts: [cdn.example.com]}}
  raw: {provider: pm, model: m-raw, capabilities: {modalities: [image]}}
scenes:
  probe:   {budget_ms: 5000, chain: [{name: s1, pick: ordered, candidates: [{target: prb}, {target: raw}]}]}
  public:  {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: pub}]}]}
  listed:  {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: lst}]}]}
  strict:  {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: str}, {target: raw}]}]}
  origref: {budget_ms: 3000, chain: [{name: s1, pick: ordered, candidates: [{target: ogr}, {target: raw}]}]}
`

type precheckRig struct {
	h     *harness
	media *httptest.Server
	mu    sync.Mutex
	full  map[string]int // path -> GETs without a Range header
	puts  []string       // object store PUT paths
}

func newPrecheckRig(t *testing.T) *precheckRig {
	t.Setenv("ZR_T_S3A", "AKIDEXAMPLE")
	t.Setenv("ZR_T_S3S", "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY")
	rig := &precheckRig{full: map[string]int{}}
	huge := make([]byte, 2<<20)
	rig.media = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			rig.mu.Lock()
			rig.full[r.URL.Path]++
			rig.mu.Unlock()
		}
		w.Header().Set("Content-Type", "image/png")
		switch r.URL.Path {
		case "/cat.png": // Range-capable: 206 on the probe
			http.ServeContent(w, r, "cat.png", time.Time{}, bytes.NewReader(pngBytes))
		case "/huge.png":
			http.ServeContent(w, r, "huge.png", time.Time{}, bytes.NewReader(huge))
		case "/unsat.png": // answers every range with 416 and the full length
			if r.Header.Get("Range") != "" {
				w.Header().Set("Content-Range", "bytes */3000000")
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Write(huge)
		case "/stream.png", "/stream-big.png": // no length, ranges ignored
			body := pngBytes
			if r.URL.Path == "/stream-big.png" {
				body = huge
			}
			for i := 0; i < len(body); i += 64 << 10 {
				w.Write(body[i:min(i+64<<10, len(body))])
				w.(http.Flusher).Flush()
			}
		case "/slow.png":
			select {
			case <-time.After(time.Second):
			case <-r.Context().Done():
			}
			w.Write(pngBytes)
		default:
			w.Write(pngBytes)
		}
	}))
	t.Cleanup(rig.media.Close)
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		rig.mu.Lock()
		rig.puts = append(rig.puts, r.URL.Path)
		rig.mu.Unlock()
	}))
	t.Cleanup(s3.Close)
	rig.h = buildHarness(t, nil, nil, state.NewLocal(), precheckTmpl, "{{S3}}", s3.URL)
	return rig
}

func (rig *precheckRig) fullGETs(path string) int {
	rig.mu.Lock()
	defer rig.mu.Unlock()
	return rig.full[path]
}

func TestMediaPrecheckTooLarge(t *testing.T) {
	rig := newPrecheckRig(t)
	for _, path := range []string{"/huge.png", "/unsat.png", "/stream-big.png"} {
		r := rig.h.call("probe", imageBody(rig.media.URL+path))
		if r.status != http.StatusRequestEntityTooLarge || !strings.Contains(r.body, "media_too_large") {
			t.Fatalf("%s: status %d body %s", path, r.status, r.body)
		}
		// Terminal: the next candidate is not tried with the same media.
		if got := outcomes(r.trace); got != "prb:skipped(media_too_large)" {
			t.Fatalf("%s: trace %s", path, got)
		}
	}
	if rig.h.mock.Calls("m-prb") != 0 || rig.h.mock.Calls("m-raw") != 0 {
		t.Fatal("upstream called for media over the limits")
	}
	// Sizes the probe could tell were never downloaded.
	if n := rig.fullGETs("/huge.png") + rig.fullGETs("/unsat.png"); n != 0 {
		t.Fatalf("%d full downloads of media the probe sized", n)
	}
	// Unknown size: downloaded, and only then found too large.
	if rig.fullGETs("/stream-big.png") != 1 {
		t.Fatalf("stream-big downloads %d, want 1", rig.fullGETs("/stream-big.png"))
	}
}

func TestMediaPrecheckWithinLimits(t *testing.T) {
	rig := newPrecheckRig(t)
	for _, path := range []string{"/cat.png", "/stream.png"} {
		r := rig.h.call("probe", imageBody(rig.media.URL+path))
		expect(t, r, 200, "prb", "none")
		if got := sentURL(t, rig.h.mock.LastBody("m-prb")); !strings.HasPrefix(got, "data:image/png;base64,") {
			t.Fatalf("%s: upstream got %q", path, got)
		}
	}
	// max_timeout_ms caps the target's 5s timeout_ms at 300ms: a slow
	// source fails the target and the next candidate gets the original.
	start := time.Now()
	r := rig.h.call("probe", imageBody(rig.media.URL+"/slow.png"))
	expect(t, r, 200, "raw", "L2")
	if got := outcomes(r.trace); got != "prb:skipped(preprocess_failed) raw:ok" {
		t.Fatalf("trace %s", got)
	}
	if d := time.Since(start); d > 900*time.Millisecond {
		t.Fatalf("slow media took %v: max_timeout_ms not applied", d)
	}
}

func TestMediaPublicHTTPS(t *testing.T) {
	rig := newPrecheckRig(t)
	r := rig.h.call("public", imageBody(rig.media.URL+"/cat.png"))
	expect(t, r, 200, "pub", "none")
	got := sentURL(t, rig.h.mock.LastBody("m-pub"))
	rig.mu.Lock()
	puts := append([]string(nil), rig.puts...)
	rig.mu.Unlock()
	if len(puts) != 1 || !strings.HasPrefix(puts[0], "/zr-media/m/") {
		t.Fatalf("object store PUTs %v", puts)
	}
	want := "https://cdn.example.com/media/" + strings.TrimPrefix(puts[0], "/zr-media/")
	if got != want || strings.Contains(got, "X-Amz-") {
		t.Fatalf("public url %q, want %q", got, want)
	}
}

func TestMediaRehostHosts(t *testing.T) {
	rig := newPrecheckRig(t)
	listed := rig.media.URL + "/cat.png"
	unlisted := strings.Replace(listed, "127.0.0.1", "localhost", 1)
	r := rig.h.call("listed", imageBody(listed))
	expect(t, r, 200, "lst", "none")
	if got := sentURL(t, rig.h.mock.LastBody("m-lst")); !strings.HasPrefix(got, "data:image/png;base64,") {
		t.Fatalf("listed host not rehosted: %q", got)
	}
	before := rig.fullGETs("/cat.png")
	r = rig.h.call("listed", imageBody(unlisted))
	expect(t, r, 200, "lst", "none")
	if got := sentURL(t, rig.h.mock.LastBody("m-lst")); got != unlisted {
		t.Fatalf("unlisted host rewritten: %q", got)
	}
	if rig.fullGETs("/cat.png") != before {
		t.Fatal("unlisted host was fetched")
	}
	// on_unlisted: reject fails the target; the next candidate is tried.
	r = rig.h.call("strict", imageBody(unlisted))
	expect(t, r, 200, "raw", "L2")
	if got := outcomes(r.trace); got != "str:skipped(preprocess_failed) raw:ok" {
		t.Fatalf("trace %s", got)
	}
}

func TestMediaOriginalRefsHosts(t *testing.T) {
	rig := newPrecheckRig(t)
	// The guarded pipeline refuses the private media server, and the
	// reference is not https on an original_refs_hosts host: it is not
	// sent as given either.
	r := rig.h.call("origref", imageBody(rig.media.URL+"/cat.png"))
	expect(t, r, 200, "raw", "L2")
	if got := outcomes(r.trace); got != "ogr:skipped(original_refs_refused) raw:ok" {
		t.Fatalf("trace %s", got)
	}
	if rig.h.mock.Calls("m-ogr") != 0 {
		t.Fatal("refused target was called")
	}
}

func mimeBody(url, mime string) string {
	return `{"messages":[{"role":"user","content":[{"type":"text","text":"what is this"},` +
		`{"type":"image_url","image_url":{"url":"` + url + `","detail":"high","mime_type":"` + mime + `"}}]}]}`
}

func TestMediaExplicitMIME(t *testing.T) {
	rig := newPrecheckRig(t)
	// cat.png is served as image/png; the caller's mime_type wins.
	r := rig.h.call("listed", mimeBody(rig.media.URL+"/cat.png", "image/webp"))
	expect(t, r, 200, "lst", "none")
	body := rig.h.mock.LastBody("m-lst")
	if got := sentURL(t, body); !strings.HasPrefix(got, "data:image/webp;base64,") {
		t.Fatalf("upstream got %q", got)
	}
	// OpenAI-family upstreams do not know mime_type: it is removed.
	if strings.Contains(string(body), "mime_type") {
		t.Fatalf("mime_type sent upstream: %s", body)
	}
	for _, bad := range []string{"image", "image/png; charset=x", "a/b/c", ""} {
		r = rig.h.call("listed", mimeBody(rig.media.URL+"/cat.png", bad))
		if r.status != http.StatusBadRequest {
			t.Fatalf("mime_type %q: status %d", bad, r.status)
		}
	}
}
