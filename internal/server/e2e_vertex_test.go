package server_test

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestVertexEmbeddings(t *testing.T) {
	h, _ := tokenHarness(t)
	r := h.embed("sa-embed", `{"input":["hello there","world"],"dimensions":3,"zr_native":{"task_type":"RETRIEVAL_QUERY"}}`)
	expect(t, r, 200, "ve", "none")
	if got := h.mock.LastURL("emb-v"); got != "/v1/projects/proj-1/locations/asia-1/publishers/google/models/emb-v:predict" {
		t.Fatalf("url = %s", got)
	}
	var up struct {
		Instances  []map[string]any `json:"instances"`
		Parameters map[string]any   `json:"parameters"`
	}
	if err := json.Unmarshal(h.mock.LastBody("emb-v"), &up); err != nil || len(up.Instances) != 2 ||
		up.Instances[0]["content"] != "hello there" || up.Instances[0]["task_type"] != "RETRIEVAL_QUERY" || up.Parameters["outputDimensionality"] != 3.0 {
		t.Fatalf("upstream body = %s", h.mock.LastBody("emb-v"))
	}
	if got := h.mock.Auths("emb-v"); len(got) != 1 || got[0] != "sa-tok-1" {
		t.Fatalf("auth = %v", got)
	}
	l := parseEmbed(t, r.body)
	if len(l.Data) != 2 || l.Data[1].Index != 1 {
		t.Fatalf("list = %s", r.body)
	}
	if v := floats(t, l.Data[0].Embedding); len(v) != 3 || v[0] != 1 || v[1] != float64(len("hello there")) {
		t.Fatalf("vector = %v", v)
	}
	// Token counts come from the predictions' statistics (2 + 1 words).
	if !strings.Contains(r.body, `"prompt_tokens":3`) {
		t.Fatalf("usage = %s", r.body)
	}
}

func TestVertexExplicitContextCache(t *testing.T) {
	h, _ := tokenHarness(t)
	body := cachedBody(longSystem, "DOCUMENT: the contract text", "Is clause 4 fair?")
	expect(t, h.call("sa-cached", body), 200, "vc", "none")
	waitFor(t, func() bool { return cacheCount(h, "vc", "created") == 1 })
	var name string
	var created struct {
		Model string `json:"model"`
	}
	for n, raw := range h.mock.Caches() {
		name = n
		_ = json.Unmarshal(raw, &created)
	}
	if name != "projects/proj-1/locations/asia-1/cachedContents/c1" || created.Model != "projects/proj-1/locations/asia-1/publishers/google/models/gem-vc" {
		t.Fatalf("cache %s = %+v", name, created)
	}
	expect(t, h.call("sa-cached", cachedBody(longSystem, "DOCUMENT: the contract text", "And clause 7?")), 200, "vc", "none")
	var b map[string]any
	_ = json.Unmarshal(h.mock.LastBody("gem-vc"), &b)
	if b["cachedContent"] != name || strings.Contains(mustJSON(b["contents"]), "DOCUMENT") {
		t.Fatalf("second request = %v", b)
	}
	if got := h.mock.LastURL("gem-vc"); !strings.HasPrefix(got, "/v1/projects/proj-1/locations/asia-1/publishers/google/models/gem-vc:generateContent") {
		t.Fatalf("url = %s", got)
	}
}
