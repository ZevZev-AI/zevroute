// Package preprocess runs request preprocessors before an attempt is sent
// (design §8.3). The built-in media preprocessor downloads, re-hosts, signs
// or inlines the media a request references, on a local or a remote backend.
//
// Preprocessing happens before anything is submitted upstream: a failure
// skips the target (preprocess_failed), or sends the original references
// when the target says on_failure: original_refs. Results are reused within
// one request by (pipeline, output), so a fallback to another target with
// the same output does not fetch the media again.
package preprocess

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/objectstore"
	"github.com/ZevZev-AI/zevroute/internal/planner"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/internal/spool"
	"github.com/ZevZev-AI/zevroute/internal/telemetry"
)

// Resolver resolves credential references (env://, file://, secret://).
type Resolver func(ref string) (string, error)

// Registry keeps pipeline runtimes (concurrency slots, clients) across
// releases; a pipeline is rebuilt only when its spec changes.
type Registry struct {
	Resolve Resolver
	Metrics *telemetry.Metrics
	// NewStore builds object stores (tests replace it).
	NewStore func(*config.CObjectStore, objectstore.Resolver) objectstore.Store
	// Spool holds downloaded media past a pipeline's stream_over_bytes on
	// disk, streamed into upstream bodies by the dialect client (nil: all
	// media is held in memory).
	Spool *spool.Spool

	mu    sync.Mutex
	pipes map[string]*pipeline
}

type pipeline struct {
	spec     *config.CPreprocessor
	backends []*backend
	byName   map[string]*backend
	store    objectstore.Store
	fetch    *fetcher
	resolver Resolver
	spool    *spool.Spool
}

type backend struct {
	spec  config.PreBackend
	slots chan struct{} // nil: unlimited
	http  *http.Client
}

func (r *Registry) pipeline(p *config.CPreprocessor) *pipeline {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pipes == nil {
		r.pipes = map[string]*pipeline{}
	}
	key := p.Name + "@" + p.Fingerprint
	if pl, ok := r.pipes[key]; ok {
		return pl
	}
	pl := &pipeline{spec: p, byName: map[string]*backend{}, fetch: newFetcher(p.Spec.Limits.AllowedHosts, p.Spec.Limits.AllowPrivate), resolver: r.Resolve, spool: r.Spool}
	for _, b := range p.Spec.Backends {
		be := &backend{spec: b, http: &http.Client{Timeout: 5 * time.Minute}}
		if b.MaxConcurrency > 0 {
			be.slots = make(chan struct{}, b.MaxConcurrency)
		}
		pl.backends = append(pl.backends, be)
		pl.byName[b.Name] = be
	}
	if p.Store != nil {
		newStore := r.NewStore
		if newStore == nil {
			newStore = func(c *config.CObjectStore, res objectstore.Resolver) objectstore.Store {
				return objectstore.NewS3(c, res)
			}
		}
		pl.store = newStore(p.Store, objectstore.Resolver(r.Resolve))
	}
	// Drop runtimes of older versions of this pipeline.
	for k, old := range r.pipes {
		if old.spec.Name == p.Name {
			delete(r.pipes, k)
		}
	}
	r.pipes[key] = pl
	return pl
}

// Cache holds one request's results by (pipeline, output), and the media
// spooled for them; Close releases that media once the request is done.
type Cache struct {
	mu    sync.Mutex
	m     map[string]result
	blobs []*spool.Blob
	spool *spool.Spool
}

func (c *Cache) keep(sp *spool.Spool, b *spool.Blob) {
	c.mu.Lock()
	c.spool = sp
	c.blobs = append(c.blobs, b)
	c.mu.Unlock()
}

// Close releases the request's spooled media. A nil cache is fine.
func (c *Cache) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	blobs, sp := c.blobs, c.spool
	c.blobs = nil
	c.mu.Unlock()
	for _, b := range blobs {
		sp.Release(b)
	}
}

type result struct {
	req *request.Request
	err error
}

// Run prepares req for target t by running its steps in order. Results are
// cached per request by (steps, output), so a fallback to a target with the
// same preprocessing reuses them.
func (r *Registry) Run(ctx context.Context, t *config.CTarget, req *request.Request, cache *Cache) (*request.Request, error) {
	tp := t.Preprocess
	names := make([]string, len(tp.Steps))
	for i, st := range tp.Steps {
		names[i] = st.Name
	}
	key := strings.Join(names, ">") + "|" + tp.Output
	if cache.m == nil {
		cache.m = map[string]result{}
	}
	if res, ok := cache.m[key]; ok {
		return res.req, res.err
	}
	cur := req
	var err error
	for _, st := range tp.Steps {
		if st.Spec.Kind == config.KindText {
			start := time.Now()
			cur, err = ApplyText(st, cur)
			r.observe(st.Name, "local", err, start)
		} else {
			cur, err = r.media(ctx, tp, cur, cache)
		}
		if err != nil {
			cur = nil
			break
		}
	}
	cache.m[key] = result{cur, err}
	return cur, err
}

// media runs the target's media pipeline. It returns req itself when the
// request references no media.
func (r *Registry) media(ctx context.Context, tp *config.CTargetPreprocess, req *request.Request, cache *Cache) (*request.Request, error) {
	assets, err := findAssets(req)
	if err != nil || len(assets) == 0 {
		return req, err
	}
	pl := r.pipeline(tp.Pipeline)
	start := time.Now()
	if pl.spec.Probe {
		if err := pl.checkSizes(ctx, assets); err != nil {
			r.observe(tp.Pipeline.Name, "probe", err, start)
			return nil, err
		}
	}
	// rehost_hosts: unlisted http(s) assets are sent as given (or refused).
	todo := assets
	if pl.spec.Rehost != nil {
		todo = nil
		for _, a := range assets {
			if h, _ := hostOf(a.url); isData(a.url) || pl.spec.Rehost[h] {
				todo = append(todo, a)
			} else if pl.spec.RejectUnlisted {
				err := fmt.Errorf("media host %s is not in rehost_hosts", h)
				r.observe(tp.Pipeline.Name, "rehost", err, start)
				return nil, err
			}
		}
		if len(todo) == 0 {
			return req, nil
		}
	}
	be := pl.pick(req.Features)
	keep := func(b *spool.Blob) { cache.keep(pl.spool, b) }
	urls, used, err := pl.runOn(ctx, be, todo, tp.Output, true, keep)
	r.observe(tp.Pipeline.Name, used, err, start)
	if err != nil {
		if pl.spec.Probe && errors.Is(err, errTooLarge) {
			// Checked up front: over the limits while downloading too.
			return nil, fmt.Errorf("%w: %v", ErrMediaTooLarge, err)
		}
		return nil, err
	}
	return rewrite(req, todo, urls)
}

// checkSizes probes every asset's size before anything is downloaded or
// sent; assets of unknown size go ahead.
func (pl *pipeline) checkSizes(ctx context.Context, assets []asset) error {
	sizes := make([]int64, len(assets))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, a := range assets {
		if isData(a.url) {
			sizes[i] = dataSize(a.url)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if n, ok := pl.fetch.probe(ctx, a.url); ok {
				sizes[i] = n
			}
		}()
	}
	wg.Wait()
	var total int64
	for i, n := range sizes {
		if n > pl.spec.MaxAsset {
			return fmt.Errorf("%w: asset %d is %d bytes (max_asset_bytes %d)", ErrMediaTooLarge, i, n, pl.spec.MaxAsset)
		}
		total += n
	}
	if total > pl.spec.MaxBatch {
		return fmt.Errorf("%w: %d bytes in all (max_batch_bytes %d)", ErrMediaTooLarge, total, pl.spec.MaxBatch)
	}
	return nil
}

func (r *Registry) observe(pipe, be string, err error, start time.Time) {
	if r.Metrics == nil {
		return
	}
	res := "ok"
	if err != nil {
		res = "failed"
		var ov *overflowErr
		if errors.As(err, &ov) {
			res = ov.cond
		}
	}
	r.Metrics.Preprocess.WithLabelValues(pipe, be, res).Inc()
	r.Metrics.PreprocessDur.WithLabelValues(pipe, be).Observe(time.Since(start).Seconds())
}

// pick chooses a backend by weight, stably per request.
func (pl *pipeline) pick(f request.Features) *backend {
	total := 0
	for _, w := range pl.spec.Weights {
		total += w
	}
	n := planner.Bucket(config.Hash{Mode: "zr_v1"}, "", "preprocess:"+pl.spec.Name, f, f.RequestID, total)
	for i, b := range pl.backends {
		if n < pl.spec.Weights[i] {
			return b
		}
		n -= pl.spec.Weights[i]
	}
	return pl.backends[0]
}

// overflowErr is a backend refusing work for a reason overflow rules name.
type overflowErr struct {
	cond string
	err  error
}

func (e *overflowErr) Error() string { return e.cond + ": " + e.err.Error() }
func (e *overflowErr) Unwrap() error { return e.err }

// runOn runs on be and, once, on the overflow target when be refuses.
func (pl *pipeline) runOn(ctx context.Context, be *backend, assets []asset, output string, mayOverflow bool, keep func(*spool.Blob)) ([]string, string, error) {
	urls, err := pl.runBackend(ctx, be, assets, output, mayOverflow, keep)
	var ov *overflowErr
	if err != nil && mayOverflow && errors.As(err, &ov) {
		for _, o := range pl.spec.Spec.Overflow {
			if o.From != be.spec.Name {
				continue
			}
			for _, c := range o.When {
				if c == ov.cond {
					return pl.runOn(ctx, pl.byName[o.To], assets, output, false, keep)
				}
			}
		}
	}
	return urls, be.spec.Name, err
}

func (pl *pipeline) runBackend(ctx context.Context, be *backend, assets []asset, output string, mayOverflow bool, keep func(*spool.Blob)) ([]string, error) {
	if be.slots != nil {
		select {
		case be.slots <- struct{}{}:
		default:
			if mayOverflow && pl.overflows(be.spec.Name, "admission_full") {
				return nil, &overflowErr{"admission_full", errors.New("backend at max_concurrency")}
			}
			// Wait for a slot, bounded by the attempt's deadline.
			select {
			case be.slots <- struct{}{}:
			case <-ctx.Done():
				return nil, fmt.Errorf("waiting for a %s slot: %w", be.spec.Name, ctx.Err())
			}
		}
		defer func() { <-be.slots }()
	}
	if be.spec.Kind == "remote" {
		return pl.remote(ctx, be, assets, output)
	}
	return pl.local(ctx, assets, output, keep)
}

func (pl *pipeline) overflows(from, cond string) bool {
	for _, o := range pl.spec.Spec.Overflow {
		if o.From == from {
			for _, c := range o.When {
				if c == cond {
					return true
				}
			}
		}
	}
	return false
}

// local prepares every asset in process, a few at a time. Downloads past
// stream_over_bytes go to the spool (when there is one) and never sit in
// memory whole: inline output becomes a spool marker the dialect client
// streams, store output streams from the file.
func (pl *pipeline) local(ctx context.Context, assets []asset, output string, keep func(*spool.Blob)) ([]string, error) {
	urls := make([]string, len(assets))
	errs := make([]error, len(assets))
	sizes := make([]int64, len(assets))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, a := range assets {
		if output == config.OutputInline && isData(a.url) {
			urls[i] = a.url // already inline
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			urls[i], sizes[i], errs[i] = pl.prepare(ctx, a, output, keep)
		}()
	}
	wg.Wait()
	var total int64
	for i := range assets {
		if errs[i] != nil {
			return nil, errs[i]
		}
		total += sizes[i]
	}
	if total > pl.spec.MaxBatch {
		return nil, fmt.Errorf("%w: batch of %d bytes", errTooLarge, total)
	}
	return urls, nil
}

// prepare loads one asset and publishes it in output form.
func (pl *pipeline) prepare(ctx context.Context, a asset, output string, keep func(*spool.Blob)) (string, int64, error) {
	ref := a.url
	// An explicit mime_type wins over the declared or sniffed type.
	typeOf := func(detected string) string {
		if a.mime != "" {
			return a.mime
		}
		return detected
	}
	if pl.spool == nil || isData(ref) {
		data, mt, err := pl.fetch.load(ctx, ref, pl.spec.MaxAsset)
		if err != nil {
			return "", 0, err
		}
		u, err := pl.publish(ctx, data, typeOf(mt), output)
		return u, int64(len(data)), err
	}
	body, ctype, err := pl.fetch.open(ctx, ref, pl.spec.MaxAsset)
	if err != nil {
		return "", 0, err
	}
	defer body.Close()
	threshold := min(pl.spec.StreamOver, pl.spec.MaxAsset)
	head, err := io.ReadAll(io.LimitReader(body, threshold+1))
	if err != nil {
		return "", 0, fmt.Errorf("fetch %s: %w", redacted(ref), err)
	}
	if int64(len(head)) <= threshold {
		// Small enough to keep in memory.
		u, err := pl.publish(ctx, head, typeOf(sniffMIME(ctype, head)), output)
		return u, int64(len(head)), err
	}
	b, err := pl.spool.Create(io.MultiReader(bytes.NewReader(head), body), pl.spec.MaxAsset, "")
	switch {
	case errors.Is(err, spool.ErrTooLarge):
		return "", 0, errTooLarge
	case err != nil:
		return "", 0, fmt.Errorf("fetch %s: %w", redacted(ref), err)
	}
	keep(b)
	b.MIME = typeOf(sniffMIME(ctype, b.Head))
	if output == config.OutputInline {
		return b.DataURL(), b.Size, nil
	}
	f, err := b.Open()
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	u, err := pl.storeMedia(ctx, f, b.Size, b.SHA256, b.MIME, output)
	return u, b.Size, err
}

func (pl *pipeline) publish(ctx context.Context, data []byte, mt, output string) (string, error) {
	if output == config.OutputInline {
		return "data:" + mt + ";base64," + base64.StdEncoding.EncodeToString(data), nil
	}
	sum := sha256.Sum256(data)
	return pl.storeMedia(ctx, bytes.NewReader(data), int64(len(data)), hex.EncodeToString(sum[:]), mt, output)
}

// store_ puts content-addressed media in the object store: the same media
// is stored once.
func (pl *pipeline) storeMedia(ctx context.Context, body io.Reader, size int64, sum, mt, output string) (string, error) {
	ext := ""
	if exts, _ := mime.ExtensionsByType(mt); len(exts) > 0 {
		ext = exts[0]
	}
	key := "media/" + sum[:40] + ext
	if err := pl.store.Put(ctx, key, mt, body, size, sum); err != nil {
		return "", err
	}
	switch output {
	case config.OutputObjectURI:
		return pl.store.URI(key), nil
	case config.OutputPublic:
		return publicURL(pl.spec.Store.Spec, key), nil
	}
	return pl.store.SignedURL(key, pl.spec.SignedTTL)
}

// remoteRequest is the remote backend protocol (POST to the backend url).
type remoteRequest struct {
	Output   string        `json:"output"`
	TTLMS    int64         `json:"ttl_ms"`
	MaxBytes int64         `json:"max_asset_bytes"`
	Assets   []remoteAsset `json:"assets"`
}

type remoteAsset struct {
	URL  string `json:"url"`
	MIME string `json:"mime_type,omitempty"`
}

func (pl *pipeline) remote(ctx context.Context, be *backend, assets []asset, output string) ([]string, error) {
	in := remoteRequest{Output: output, TTLMS: pl.spec.SignedTTL.Milliseconds(), MaxBytes: pl.spec.MaxAsset}
	for _, a := range assets {
		in.Assets = append(in.Assets, remoteAsset{URL: a.url, MIME: a.mime})
	}
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, be.spec.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if be.spec.Credential != nil {
		tok, err := pl.resolve(be.spec.Credential.Ref)
		if err != nil {
			return nil, fmt.Errorf("remote backend %s credential: %w", be.spec.Name, err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := be.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, &overflowErr{"unavailable", err}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, &overflowErr{"http_429", fmt.Errorf("remote backend %s: HTTP 429", be.spec.Name)}
	case resp.StatusCode >= 500:
		return nil, &overflowErr{"unavailable", fmt.Errorf("remote backend %s: HTTP %d", be.spec.Name, resp.StatusCode)}
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("remote backend %s: HTTP %d: %.200s", be.spec.Name, resp.StatusCode, raw)
	}
	var out struct {
		Assets []remoteAsset `json:"assets"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Assets) != len(assets) {
		return nil, fmt.Errorf("remote backend %s: malformed response", be.spec.Name)
	}
	urls := make([]string, len(assets))
	for i, a := range out.Assets {
		if a.URL == "" {
			return nil, fmt.Errorf("remote backend %s: asset %d has no url", be.spec.Name, i)
		}
		urls[i] = a.URL
	}
	return urls, nil
}

// resolve is set from the registry when the pipeline is built.
func (pl *pipeline) resolve(ref string) (string, error) {
	if pl.resolver == nil {
		return "", errors.New("no credential resolver")
	}
	return pl.resolver(ref)
}

// publicURL is the unsigned address of key behind the store's
// public_base_url: the object's full key (prefix included, as the store
// writes it) under that base.
func publicURL(os config.ObjectStore, key string) string {
	return strings.TrimRight(os.PublicBaseURL, "/") + "/" + strings.TrimPrefix(os.Prefix+key, "/")
}
