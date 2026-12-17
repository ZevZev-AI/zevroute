package plugin

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/test/pluginbuild"
)

func example(t *testing.T) ([]byte, string) {
	path := pluginbuild.Envelope(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data, path
}

func TestStoreRoundTrip(t *testing.T) {
	data, _ := example(t)
	if len(data) <= ChunkSize {
		t.Fatalf("example module (%d bytes) should span several chunks", len(data))
	}
	ctx := context.Background()
	m := kv.NewMem()
	sha, err := Push(ctx, m.Get, m.Put, "/zr", data)
	if err != nil || sha != Sum(data) {
		t.Fatalf("push: %s %v", sha, err)
	}
	got, err := Fetch(ctx, m.Get, "/zr", sha)
	if err != nil || string(got) != string(data) {
		t.Fatalf("fetch: %v", err)
	}
	if missing, _ := Missing(ctx, m.Get, "/zr", []string{sha, strings.Repeat("0", 64)}); len(missing) != 1 || missing[0] != strings.Repeat("0", 64) {
		t.Fatalf("missing %v", missing)
	}
	// A corrupted chunk is detected.
	_ = m.Put(ctx, Key("/zr", sha)+"/1", []byte("garbage"))
	if _, err := Fetch(ctx, m.Get, "/zr", sha); err == nil {
		t.Fatal("corrupted plugin accepted")
	}
	if _, err := Push(ctx, m.Get, m.Put, "/zr", []byte("not wasm at all")); err == nil {
		t.Fatal("non-module accepted")
	}
}

func TestLoadChecks(t *testing.T) {
	data, path := example(t)
	ctx := context.Background()
	h := &Host{}
	good := &config.CPlugin{Name: "ok", SHA256: Sum(data), Spec: config.Plugin{URL: "file://" + path}, Memory: 32, Timeout: time.Second}

	bad := *good
	bad.SHA256 = strings.Repeat("a", 64)
	if err := h.Load(ctx, &bad); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("hash mismatch: %v", err)
	}
	small := *good
	small.Memory = 1
	if err := h.Load(ctx, &small); err == nil {
		t.Fatal("module larger than its memory limit loaded")
	}
	if err := h.Load(ctx, good); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(h.HookList(good), ","); got != "sign,transform_response,classify_error" {
		t.Fatalf("hooks %s", got)
	}
	// Not exported: no call, no change.
	var out json.RawMessage
	if changed, err := h.Call(ctx, good, "transform_request", map[string]string{}, &out); changed || err != nil {
		t.Fatalf("missing hook: %v %v", changed, err)
	}
	// The plugin's own errors surface.
	if _, err := h.Call(ctx, good, "sign", "not an object", &out); err == nil {
		t.Fatal("plugin error swallowed")
	}
}

func TestCacheDirServesWithoutSource(t *testing.T) {
	data, path := example(t)
	ctx := context.Background()
	dir := t.TempDir()
	p := &config.CPlugin{Name: "c", SHA256: Sum(data), Spec: config.Plugin{URL: "file://" + path}, Memory: 32, Timeout: time.Second}
	if err := (&Host{CacheDir: dir}).Load(ctx, p); err != nil {
		t.Fatal(err)
	}
	// The source is gone (etcd down, file removed): the cache still serves.
	p2 := *p
	p2.Spec.URL = ""
	if err := (&Host{CacheDir: dir}).Load(ctx, &p2); err != nil {
		t.Fatalf("cache: %v", err)
	}
	if err := (&Host{}).Load(ctx, &p2); err == nil {
		t.Fatal("loaded without any source")
	}
}
