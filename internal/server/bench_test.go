package server_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/state"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

// The gateway benchmarks send real HTTP requests through the full server
// (auth, planning, admission, dialect rendering, executor, trace) to an
// in-process mock upstream, so they measure what the gateway adds on top of
// the loopback round trips. See docs/benchmark.md.

func benchGateway(b *testing.B, scene, body string, setup func(*harness)) {
	h := buildHarness(b, nil, nil, state.NewLocal(), configTmpl)
	if setup != nil {
		setup(h)
	}
	benchPost(b, h.url+"/v1/chat/completions", body, "Authorization", "Bearer "+token, "X-ZR-Scene", scene)
}

// benchPost sends body to url from parallel goroutines and expects 200.
func benchPost(b *testing.B, url, body string, headers ...string) {
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256}}
	b.Cleanup(client.CloseIdleConnections)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
			for i := 0; i+1 < len(headers); i += 2 {
				req.Header.Set(headers[i], headers[i+1])
			}
			resp, err := client.Do(req)
			if err != nil {
				b.Error(err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				b.Errorf("status %d", resp.StatusCode)
				return
			}
		}
	})
}

func BenchmarkGatewayChat(b *testing.B) {
	benchGateway(b, "basic", text, nil)
}

func BenchmarkGatewayChatStream(b *testing.B) {
	benchGateway(b, "basic", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
}

// The first target always returns 500: the first requests fail over to the
// next target (L4), then its breaker opens and the planner skips it, which is
// the steady state while an upstream is down.
func BenchmarkGatewayChatTargetDown(b *testing.B) {
	benchGateway(b, "basic", text, func(h *harness) {
		h.mock.Set("m-a", mockupstream.Behavior{Status: 500})
	})
}

// BenchmarkUpstreamDirect calls the mock upstream without the gateway: the
// floor to subtract from the gateway benchmarks.
func BenchmarkUpstreamDirect(b *testing.B) {
	h := buildHarness(b, nil, nil, state.NewLocal(), configTmpl)
	benchPost(b, h.ms.URL+"/v1/chat/completions", `{"model":"m-a","messages":[{"role":"user","content":"hi"}]}`, "Authorization", "Bearer secret-key-one")
}
