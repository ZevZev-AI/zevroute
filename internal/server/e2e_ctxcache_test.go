package server_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

// longSystem is comfortably above the scene's min_tokens (20 ≈ 80 chars).
var longSystem = strings.Repeat("You are a careful reviewer of long documents. ", 4)

func cachedBody(system, doc, question string) string {
	b, _ := json.Marshal(map[string]any{
		"zr_cache_prefix": 1,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": doc},
			{"role": "user", "content": question},
		},
	})
	return string(b)
}

func cacheCount(h *harness, target, result string) float64 {
	return testutil.ToFloat64(h.exec.Metrics.ContextCache.WithLabelValues(target, result))
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func geminiRequest(t *testing.T, h *harness) map[string]any {
	t.Helper()
	var b map[string]any
	if err := json.Unmarshal(h.mock.LastBody("gem-x"), &b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestGeminiExplicitContextCache(t *testing.T) {
	h := newHarness(t)
	body := cachedBody(longSystem, "DOCUMENT: the contract text", "Is clause 4 fair?")

	// First request: nothing cached yet. It goes out in full while one
	// cache is created in the background.
	expect(t, h.call("cached", body), 200, "gm", "none")
	if b := geminiRequest(t, h); b["cachedContent"] != nil || b["systemInstruction"] == nil {
		t.Fatalf("first request should be full: %v", b)
	}
	waitFor(t, func() bool { return cacheCount(h, "gm", "created") == 1 })
	caches := h.mock.Caches()
	var created struct {
		Model    string           `json:"model"`
		TTL      string           `json:"ttl"`
		Contents []map[string]any `json:"contents"`
		System   map[string]any   `json:"systemInstruction"`
	}
	for _, raw := range caches {
		_ = json.Unmarshal(raw, &created)
	}
	if len(caches) != 1 || created.Model != "models/gem-x" || created.TTL != "3600s" || created.System == nil || len(created.Contents) != 1 ||
		!strings.Contains(mustJSON(created.Contents), "DOCUMENT") || strings.Contains(mustJSON(created.Contents), "clause 4") {
		t.Fatalf("cache = %+v", created)
	}

	// Second request with the same static part: uses the cache and sends
	// only the question.
	expect(t, h.call("cached", cachedBody(longSystem, "DOCUMENT: the contract text", "And clause 7?")), 200, "gm", "none")
	b := geminiRequest(t, h)
	if b["cachedContent"] != "cachedContents/c1" || b["systemInstruction"] != nil || strings.Contains(mustJSON(b["contents"]), "DOCUMENT") ||
		!strings.Contains(mustJSON(b["contents"]), "clause 7") {
		t.Fatalf("second request = %v", b)
	}
	if cacheCount(h, "gm", "hit") != 1 {
		t.Fatal("hit not counted")
	}

	// The upstream forgot the cache: the request is resent once to the same
	// target with the full prompt and still succeeds; it is not a fallback.
	h.mock.DropCaches()
	r := h.call("cached", body)
	expect(t, r, 200, "gm", "none")
	if got := outcomes(r.trace); got != "gm:request_invalid gm:ok" || r.trace.Attempts[0].Reason != "context_cache_miss" {
		t.Fatalf("trace = %s", got)
	}
	if r.header.Get("X-ZR-Fallback") != "0" || geminiRequest(t, h)["cachedContent"] != nil {
		t.Fatalf("resend: fallback=%s body=%v", r.header.Get("X-ZR-Fallback"), geminiRequest(t, h))
	}
	if cacheCount(h, "gm", "invalidated") != 1 {
		t.Fatal("stale entry not invalidated")
	}
	// The next request starts over: a new cache gets created.
	expect(t, h.call("cached", body), 200, "gm", "none")
	waitFor(t, func() bool { return cacheCount(h, "gm", "created") == 2 })
}

func TestContextCacheCreationFailureIsRemembered(t *testing.T) {
	h := newHarness(t)
	h.mock.FailCacheCreation(true)
	body := cachedBody(longSystem, "DOCUMENT: other text", "Summarise.")
	expect(t, h.call("cached", body), 200, "gm", "none")
	waitFor(t, func() bool { return cacheCount(h, "gm", "create_failed") == 1 })
	h.mock.FailCacheCreation(false)
	for i := 0; i < 3; i++ {
		expect(t, h.call("cached", body), 200, "gm", "none")
	}
	if cacheCount(h, "gm", "negative") != 3 || len(h.mock.Caches()) != 0 {
		t.Fatalf("negative=%v caches=%d", cacheCount(h, "gm", "negative"), len(h.mock.Caches()))
	}
}

func TestContextCacheSkipsShortPrompts(t *testing.T) {
	h := newHarness(t)
	expect(t, h.call("cached", cachedBody("Be brief.", "x", "y")), 200, "gm", "none")
	time.Sleep(20 * time.Millisecond)
	if cacheCount(h, "gm", "too_small") != 1 || len(h.mock.Caches()) != 0 {
		t.Fatal("short prompt was cached")
	}
}

func TestAnthropicCacheMarkers(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("gem-x", mockupstream.Behavior{Status: 503})
	expect(t, h.call("cached", cachedBody(longSystem, "DOCUMENT: text", "Question?")), 200, "an", "L4")
	var b struct {
		System   []map[string]any `json:"system"`
		Messages []struct {
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(h.mock.LastBody("claude-x"), &b); err != nil {
		t.Fatal(err)
	}
	// The two user messages merge into one Anthropic message; the marker
	// sits on the document block, not on the question.
	if len(b.System) != 1 || b.System[0]["cache_control"] == nil || len(b.Messages) != 1 || len(b.Messages[0].Content) != 2 ||
		b.Messages[0].Content[0]["cache_control"] == nil || b.Messages[0].Content[1]["cache_control"] != nil {
		t.Fatalf("body = %s", h.mock.LastBody("claude-x"))
	}
	if cacheCount(h, "an", "marker") != 1 {
		t.Fatal("marker not counted")
	}
}
