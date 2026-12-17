package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
)

const doc = `
schema_version: 1
providers: {p: {dialect: openai, base_url: "https://up.example.com/v1"}}
targets: {t: {provider: p, model: m}}
scenes: {s: {budget_ms: 1000, chain: [{name: s1, candidates: [{target: t}]}]}}
`

type fakeKV struct {
	mu    sync.Mutex
	down  bool
	data  map[string][]byte
	rev   int64
	watch chan WatchEvent
}

func (f *fakeKV) Get(_ context.Context, key string) ([]byte, int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, 0, false, errors.New("etcd unavailable")
	}
	v, ok := f.data[key]
	return v, f.rev, ok, nil
}

func (f *fakeKV) Watch(ctx context.Context, _ string, _ int64) <-chan WatchEvent { return f.watch }

func (f *fakeKV) publish(id, body string) {
	f.mu.Lock()
	f.rev++
	f.data["/zr"+ReleasesPrefix+id] = []byte(body)
	a, _ := json.Marshal(Active{Release: id})
	f.data["/zr"+ActiveKey] = a
	rev := f.rev
	f.mu.Unlock()
	f.watch <- WatchEvent{Value: a, Revision: rev}
}

func newLoader(kv KV, lkg string) *Loader {
	return &Loader{KV: kv, Prefix: "/zr", LKGPath: lkg, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestEtcdThenLKGFallback(t *testing.T) {
	lkg := filepath.Join(t.TempDir(), "lkg.json")
	kv := &fakeKV{data: map[string][]byte{}, watch: make(chan WatchEvent)}
	a, _ := json.Marshal(Active{Release: "r1"})
	kv.data["/zr"+ActiveKey] = a
	kv.data["/zr"+ReleasesPrefix+"r1"] = []byte(doc)

	l := newLoader(kv, lkg)
	if err := l.Start(context.Background()); err != nil || l.Current().Release != "r1" || l.Current().Source != "etcd" {
		t.Fatalf("start: %v %+v", err, l.Current())
	}

	// Cold start while etcd is down: last-known-good keeps the instance serving.
	kv.mu.Lock()
	kv.down = true
	kv.mu.Unlock()
	l2 := newLoader(kv, lkg)
	if err := l2.Start(context.Background()); err != nil || l2.Current().Release != "r1" || l2.Current().Source != "lkg" {
		t.Fatalf("lkg start: %v %+v", err, l2.Current())
	}
}

func TestWatchAppliesAndRejects(t *testing.T) {
	kv := &fakeKV{data: map[string][]byte{}, watch: make(chan WatchEvent)}
	a, _ := json.Marshal(Active{Release: "r1"})
	kv.data["/zr"+ActiveKey] = a
	kv.data["/zr"+ReleasesPrefix+"r1"] = []byte(doc)
	l := newLoader(kv, "")
	var mu sync.Mutex
	var rejected []string
	l.OnReject = func(id string, _ error) { mu.Lock(); rejected = append(rejected, id); mu.Unlock() }
	if err := l.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)

	kv.publish("r2", doc)
	waitFor(t, func() bool { return l.Current().Release == "r2" })

	kv.publish("r3", doc+"\nsurprise: true\n")
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if l.Current().Release != "r2" || len(rejected) != 1 || rejected[0] != "r3" {
		t.Fatalf("invalid release must be rejected, current=%s rejected=%v", l.Current().Release, rejected)
	}
}

func TestNoConfigurationAnywhere(t *testing.T) {
	kv := &fakeKV{down: true, data: map[string][]byte{}}
	l := newLoader(kv, filepath.Join(t.TempDir(), "missing.json"))
	if err := l.Start(context.Background()); err == nil || l.Current() != nil {
		t.Fatal("must not become ready without configuration")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}

func TestPrepareFailureRejects(t *testing.T) {
	withPlugin := doc + "plugins: {x: {sha256: \"" + strings.Repeat("a", 64) + "\"}}\n"
	kv := &fakeKV{data: map[string][]byte{}, watch: make(chan WatchEvent)}
	a, _ := json.Marshal(Active{Release: "r1"})
	kv.data["/zr"+ActiveKey] = a
	kv.data["/zr"+ReleasesPrefix+"r1"] = []byte(doc)
	l := newLoader(kv, "")
	var prepared []string
	l.Prepare = func(_ context.Context, s *config.Snapshot) error {
		prepared = append(prepared, s.Release)
		return errors.New("plugin x: not found")
	}
	var rejected []string
	l.OnReject = func(id string, _ error) { rejected = append(rejected, id) }
	if err := l.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(prepared) != 0 {
		t.Fatal("prepare ran for a release without plugins")
	}
	kv.mu.Lock()
	kv.data["/zr"+ReleasesPrefix+"r2"] = []byte(withPlugin)
	a, _ = json.Marshal(Active{Release: "r2"})
	kv.data["/zr"+ActiveKey] = a
	kv.mu.Unlock()
	if err := l.loadFromKV(context.Background()); err == nil {
		t.Fatal("release with unloadable plugins activated")
	}
	if l.Current().Release != "r1" || len(rejected) != 1 || rejected[0] != "r2" || len(prepared) != 1 {
		t.Fatalf("current=%s rejected=%v prepared=%v", l.Current().Release, rejected, prepared)
	}
}
