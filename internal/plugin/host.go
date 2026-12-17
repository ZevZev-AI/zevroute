// Package plugin hosts sandboxed WebAssembly plugins for dialects (design
// §2.8): what declarative dialect fields cannot express — unusual request
// signing, response envelopes, error classification — runs as a module in
// wazero, with no network, no filesystem, a memory cap and a time limit.
//
// # ABI
//
// A plugin is a WebAssembly module (WASI preview 1 reactor or plain module)
// that exports:
//
//	memory
//	zr_alloc(size i32) i32            buffer for the host to write input into
//	zr_free(ptr i32, size i32)        optional; called for input and output
//	zr_<hook>(ptr i32, len i32) i64   any of the hooks below
//
// A hook reads a JSON document at (ptr, len) and returns (out_ptr << 32 |
// out_len) of its JSON answer, or 0 for "no change". An answer with a
// non-empty "error" field fails the hook. Hooks:
//
//	transform_request   {method,url,headers,body,model,stream} -> {url?,headers?,body?}
//	sign                {method,url,headers,body,credential,time} -> {url?,headers?}
//	transform_response  {status,headers,body,stream} -> {body?, drop?}
//	classify_error      {status,headers,body} -> {class?,detail?,retry_after_ms?}
//
// headers are objects of single string values; body is the raw body as a
// string. Instances are reused, so plugins must not keep per-request state.
package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// Hooks a plugin can export (without the zr_ prefix).
var Hooks = []string{"transform_request", "sign", "transform_response", "classify_error"}

// compiled caches machine code by module across hosts and runtimes.
var codeCache = wazero.NewCompilationCache()

// MaxOutput bounds a hook's answer.
const MaxOutput = 16 << 20

// Host loads plugins and runs their hooks.
type Host struct {
	// Get reads the release store (nil: only url plugins load).
	Get    Getter
	Prefix string
	// CacheDir keeps fetched modules by hash so a restart without etcd can
	// still load them ("" disables).
	CacheDir string
	// MaxInstances bounds live plugin instances across all plugins
	// (default 64); callers wait for one within their deadline.
	MaxInstances int
	Metrics      *telemetry.Metrics
	Log          *slog.Logger
	// HTTP fetches https:// plugins.
	HTTP *http.Client

	once     sync.Once
	slots    chan struct{}
	mu       sync.Mutex
	runtimes map[int]wazero.Runtime // by memory MiB
	modules  map[string]*module     // by sha:memory
}

type module struct {
	name     string
	compiled wazero.CompiledModule
	rt       wazero.Runtime
	hooks    map[string]bool
	free     bool
	pool     chan api.Module
}

func (h *Host) init() {
	h.once.Do(func() {
		n := h.MaxInstances
		if n <= 0 {
			n = 64
		}
		h.slots = make(chan struct{}, n)
		h.runtimes = map[int]wazero.Runtime{}
		h.modules = map[string]*module{}
		if h.HTTP == nil {
			h.HTTP = &http.Client{Timeout: time.Minute}
		}
		if h.Log == nil {
			h.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
		}
	})
}

func modKey(p *config.CPlugin) string { return fmt.Sprintf("%s:%d", p.SHA256, p.Memory) }

// Prepare loads every plugin snap references. A snapshot whose plugins
// cannot be loaded must not be activated.
func (h *Host) Prepare(ctx context.Context, snap *config.Snapshot) error {
	h.init()
	names := make([]string, 0, len(snap.Plugins))
	for n := range snap.Plugins {
		names = append(names, n)
	}
	sort.Strings(names)
	var errs []string
	for _, n := range names {
		if err := h.load(ctx, snap.Plugins[n]); err != nil {
			errs = append(errs, fmt.Sprintf("plugin %s: %v", n, err))
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// Load loads one plugin (Prepare loads all of a snapshot's).
func (h *Host) Load(ctx context.Context, p *config.CPlugin) error {
	h.init()
	return h.load(ctx, p)
}

// HookList returns the hooks a loaded plugin exports.
func (h *Host) HookList(p *config.CPlugin) []string {
	h.init()
	h.mu.Lock()
	defer h.mu.Unlock()
	if m := h.modules[modKey(p)]; m != nil {
		return m.hookList()
	}
	return nil
}

func (h *Host) load(ctx context.Context, p *config.CPlugin) error {
	h.mu.Lock()
	_, ok := h.modules[modKey(p)]
	h.mu.Unlock()
	if ok {
		return nil
	}
	data, err := h.bytes(ctx, p)
	if err != nil {
		return err
	}
	rt := h.runtime(ctx, p.Memory)
	compiled, err := rt.CompileModule(ctx, data)
	if err != nil {
		return fmt.Errorf("compile: %w", err)
	}
	exports := compiled.ExportedFunctions()
	m := &module{name: p.Name, compiled: compiled, rt: rt, hooks: map[string]bool{}, pool: make(chan api.Module, 8)}
	if _, ok := exports["zr_alloc"]; !ok {
		return errors.New("module does not export zr_alloc")
	}
	if _, ok := compiled.ExportedMemories()["memory"]; !ok {
		return errors.New("module does not export memory")
	}
	_, m.free = exports["zr_free"]
	for _, hook := range Hooks {
		if _, ok := exports["zr_"+hook]; ok {
			m.hooks[hook] = true
		}
	}
	if len(m.hooks) == 0 {
		return errors.New("module exports no zr_ hook")
	}
	// Instantiate once now: start functions run and memory limits are
	// checked before the release goes live.
	ictx, cancel := context.WithTimeout(ctx, 10*time.Second)
	inst, err := m.instantiate(ictx)
	cancel()
	if err != nil {
		return fmt.Errorf("instantiate: %w", err)
	}
	m.pool <- inst
	h.mu.Lock()
	h.modules[modKey(p)] = m
	h.mu.Unlock()
	h.Log.Info("plugin loaded", "plugin", p.Name, "sha256", p.SHA256[:12], "hooks", strings.Join(m.hookList(), ","))
	return nil
}

func (m *module) hookList() []string {
	var out []string
	for _, h := range Hooks {
		if m.hooks[h] {
			out = append(out, h)
		}
	}
	return out
}

func (h *Host) runtime(ctx context.Context, mib int) wazero.Runtime {
	h.mu.Lock()
	defer h.mu.Unlock()
	if rt, ok := h.runtimes[mib]; ok {
		return rt
	}
	cfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(uint32(mib) * 16). // 64 KiB pages
		WithCloseOnContextDone(true).
		WithCompilationCache(codeCache)
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)
	wasi_snapshot_preview1.MustInstantiate(ctx, rt)
	h.runtimes[mib] = rt
	return rt
}

// bytes returns the module, from the local cache, the url or the store.
func (h *Host) bytes(ctx context.Context, p *config.CPlugin) ([]byte, error) {
	cached := ""
	if h.CacheDir != "" {
		cached = filepath.Join(h.CacheDir, p.SHA256+".wasm")
		if data, err := os.ReadFile(cached); err == nil && Sum(data) == p.SHA256 {
			return data, nil
		}
	}
	var data []byte
	var err error
	switch u, _ := url.Parse(p.Spec.URL); {
	case p.Spec.URL == "":
		if h.Get == nil {
			return nil, errors.New("no release store to fetch from (set url, or run with --etcd)")
		}
		data, err = Fetch(ctx, h.Get, h.Prefix, p.SHA256)
	case u.Scheme == "file":
		data, err = os.ReadFile(u.Path)
	default:
		data, err = h.download(ctx, p.Spec.URL)
	}
	if err != nil {
		return nil, err
	}
	if Sum(data) != p.SHA256 {
		return nil, errors.New("module bytes do not match sha256")
	}
	if cached != "" {
		if err := os.MkdirAll(h.CacheDir, 0o700); err == nil {
			tmp := cached + ".tmp"
			if os.WriteFile(tmp, data, 0o600) == nil {
				_ = os.Rename(tmp, cached)
			}
		}
	}
	return data, nil
}

func (h *Host) download(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := h.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxSize+1))
	if err == nil && len(data) > MaxSize {
		err = errors.New("module too large")
	}
	return data, err
}

func (m *module) instantiate(ctx context.Context) (api.Module, error) {
	// No filesystem, no environment, no arguments; stdout and stderr are
	// discarded. WASI has no sockets to offer, so there is no network.
	cfg := wazero.NewModuleConfig().WithName("").WithStartFunctions("_initialize").
		WithStdout(io.Discard).WithStderr(io.Discard).WithSysWalltime().WithSysNanotime().WithRandSource(randSource{})
	return m.rt.InstantiateModule(ctx, m.compiled, cfg)
}

// Has reports whether p is loaded and exports hook.
func (h *Host) Has(p *config.CPlugin, hook string) bool {
	if h == nil || p == nil {
		return false
	}
	h.init()
	h.mu.Lock()
	m := h.modules[modKey(p)]
	h.mu.Unlock()
	return m != nil && m.hooks[hook]
}

// Call runs hook with in and decodes its answer into out. It returns false
// when the answer was "no change" (out untouched).
func (h *Host) Call(ctx context.Context, p *config.CPlugin, hook string, in, out any) (changed bool, err error) {
	h.init()
	start := time.Now()
	defer func() {
		if h.Metrics != nil {
			res := "ok"
			if err != nil {
				res = "error"
			}
			h.Metrics.PluginCalls.WithLabelValues(p.Name, hook, res).Inc()
			h.Metrics.PluginDur.WithLabelValues(p.Name, hook).Observe(time.Since(start).Seconds())
		}
	}()
	h.mu.Lock()
	m := h.modules[modKey(p)]
	h.mu.Unlock()
	if m == nil {
		return false, errors.New("plugin not loaded")
	}
	if !m.hooks[hook] {
		return false, nil
	}
	input, err := json.Marshal(in)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	select {
	case h.slots <- struct{}{}:
	case <-ctx.Done():
		return false, fmt.Errorf("waiting for a plugin instance: %w", ctx.Err())
	}
	defer func() { <-h.slots }()
	var inst api.Module
	select {
	case inst = <-m.pool:
	default:
		if inst, err = m.instantiate(ctx); err != nil {
			return false, fmt.Errorf("instantiate: %w", err)
		}
	}
	output, err := m.call(ctx, inst, hook, input)
	if err != nil || inst.IsClosed() {
		_ = inst.Close(context.Background())
	} else {
		select {
		case m.pool <- inst:
		default:
			_ = inst.Close(context.Background())
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, fmt.Errorf("%s timed out after %s", hook, p.Timeout)
		}
		return false, err
	}
	if output == nil {
		return false, nil
	}
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(output, &e) == nil && e.Error != "" {
		return false, fmt.Errorf("%s: %s", hook, e.Error)
	}
	if err := json.Unmarshal(output, out); err != nil {
		return false, fmt.Errorf("%s answer: %w", hook, err)
	}
	return true, nil
}

func (m *module) call(ctx context.Context, inst api.Module, hook string, input []byte) ([]byte, error) {
	mem := inst.Memory()
	alloc := inst.ExportedFunction("zr_alloc")
	fn := inst.ExportedFunction("zr_" + hook)
	if mem == nil || alloc == nil || fn == nil {
		return nil, errors.New("module exports changed")
	}
	r, err := alloc.Call(ctx, uint64(len(input)))
	if err != nil {
		return nil, fmt.Errorf("zr_alloc: %w", err)
	}
	ptr := uint32(r[0])
	if !mem.Write(ptr, input) {
		return nil, errors.New("zr_alloc returned an out-of-range buffer")
	}
	r, err = fn.Call(ctx, uint64(ptr), uint64(len(input)))
	if err != nil {
		return nil, err
	}
	m.release(ctx, inst, ptr, uint32(len(input)))
	if r[0] == 0 {
		return nil, nil
	}
	optr, olen := uint32(r[0]>>32), uint32(r[0])
	if olen > MaxOutput {
		return nil, errors.New("answer too large")
	}
	view, ok := mem.Read(optr, olen)
	if !ok {
		return nil, errors.New("answer out of range")
	}
	out := append([]byte(nil), view...)
	m.release(ctx, inst, optr, olen)
	return out, nil
}

func (m *module) release(ctx context.Context, inst api.Module, ptr, size uint32) {
	if m.free {
		_, _ = inst.ExportedFunction("zr_free").Call(ctx, uint64(ptr), uint64(size))
	}
}
