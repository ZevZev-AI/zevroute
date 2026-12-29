package server_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/state"
)

const spoolTmpl = `
schema_version: 1
object_stores:
  media: {kind: s3, endpoint: "{{S3}}", region: us-east-1, bucket: zr-media, path_style: true,
          access_key: {ref: "env://ZR_T_S3A"}, secret_key: {ref: "env://ZR_T_S3S"}}
preprocessors:
  big:
    kind: media
    store: media
    limits: {allow_private: true, max_asset_bytes: 8MiB, stream_over_bytes: 64KiB}
    backends: [{name: local}]
providers:
  pm: {dialect: openai, base_url: "{{MOCK}}/v1"}
  pg: {dialect: gemini, base_url: "{{MOCK}}/v1beta", credentials: [{ref: "env://ZR_T_GM"}]}
  pcut: {dialect: openai, base_url: "{{CUT}}/v1"}
targets:
  oa:  {provider: pm, model: m-big, capabilities: {modalities: [image]}, preprocess: {pipeline: big, output: inline_base64}}
  gm:  {provider: pg, model: g-big, capabilities: {modalities: [image]}, preprocess: {pipeline: big, output: inline_base64}}
  st:  {provider: pm, model: m-st, capabilities: {modalities: [image]}, preprocess: {pipeline: big, output: signed_https}}
  cut: {provider: pcut, model: m-cut, capabilities: {modalities: [image]}, preprocess: {pipeline: big, output: inline_base64}}
scenes:
  oa:  {budget_ms: 5000, chain: [{name: s1, candidates: [{target: oa}]}]}
  gm:  {budget_ms: 5000, chain: [{name: s1, candidates: [{target: gm}]}]}
  st:  {budget_ms: 5000, chain: [{name: s1, candidates: [{target: st}]}]}
  cut: {budget_ms: 5000, chain: [{name: s1, candidates: [{target: cut}]}]}
`

type spoolRig struct {
	h    *harness
	data []byte
	url  string
	mu   sync.Mutex
	put  []byte
	sum  string
}

// cutServer reads the request head and part of the body, then drops the
// connection: an upload cut off midway.
func cutServer(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				if _, err := http.ReadRequest(br); err != nil {
					return
				}
				io.CopyN(io.Discard, br, 256<<10)
			}()
		}
	}()
	return "http://" + ln.Addr().String()
}

func newSpoolRig(t *testing.T) *spoolRig {
	t.Setenv("ZR_T_S3A", "AKIDEXAMPLE")
	t.Setenv("ZR_T_S3S", "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY")
	rig := &spoolRig{data: make([]byte, 3<<20+7)}
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range rig.data {
		rig.data[i] = byte(rng.Uint32())
	}
	copy(rig.data, "\x89PNG\r\n\x1a\n")
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// No Content-Type: the type is sniffed from the spooled head.
		w.Write(rig.data)
	}))
	t.Cleanup(media.Close)
	rig.url = media.URL + "/huge"
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rig.mu.Lock()
		rig.put, rig.sum = body, r.Header.Get("X-Amz-Content-Sha256")
		rig.mu.Unlock()
	}))
	t.Cleanup(s3.Close)
	rig.h = buildHarness(t, nil, nil, state.NewLocal(), spoolTmpl, "{{S3}}", s3.URL, "{{CUT}}", cutServer(t))
	return rig
}

func (rig *spoolRig) checkReleased(t *testing.T) {
	t.Helper()
	if n := rig.h.spool.Used(); n != 0 {
		t.Fatalf("spool still holds %d bytes after the request", n)
	}
}

func TestSpooledMediaStreamsInline(t *testing.T) {
	rig := newSpoolRig(t)
	want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(rig.data)

	r := rig.h.call("oa", imageBody(rig.url))
	expect(t, r, 200, "oa", "none")
	if got := sentURL(t, rig.h.mock.LastBody("m-big")); got != want {
		t.Fatalf("openai upstream got %d chars, want %d (equal prefix %v)", len(got), len(want), strings.HasPrefix(got, want[:64]))
	}
	rig.checkReleased(t)

	// Gemini carries the payload without the data: prefix.
	r = rig.h.call("gm", imageBody(rig.url))
	expect(t, r, 200, "gm", "none")
	b := decode(t, rig.h.mock.LastBody("g-big"))
	part := get(t, b, "contents", 0, "parts", 1, "inlineData").(map[string]any)
	if part["mimeType"] != "image/png" || part["data"] != strings.TrimPrefix(want, "data:image/png;base64,") {
		t.Fatalf("gemini inlineData mime %v, %d chars", part["mimeType"], len(part["data"].(string)))
	}
	rig.checkReleased(t)
}

func TestSpooledMediaStreamsToObjectStore(t *testing.T) {
	rig := newSpoolRig(t)
	r := rig.h.call("st", imageBody(rig.url))
	expect(t, r, 200, "st", "none")
	sum := sha256.Sum256(rig.data)
	rig.mu.Lock()
	defer rig.mu.Unlock()
	if string(rig.put) != string(rig.data) || rig.sum != hex.EncodeToString(sum[:]) {
		t.Fatalf("object store got %d bytes, sha %s", len(rig.put), rig.sum)
	}
	if got := sentURL(t, rig.h.mock.LastBody("m-st")); !strings.Contains(got, "/media/"+hex.EncodeToString(sum[:20])+".png?") {
		t.Fatalf("signed url %q", got)
	}
	rig.checkReleased(t)
}

func TestSpooledUploadCutOffIsBroken(t *testing.T) {
	rig := newSpoolRig(t)
	r := rig.h.call("cut", imageBody(rig.url))
	if r.status == 200 || len(r.trace.Attempts) == 0 || r.trace.Attempts[0].Outcome != "broken" {
		t.Fatalf("status %d trace %s", r.status, outcomes(r.trace))
	}
	rig.checkReleased(t)
}
