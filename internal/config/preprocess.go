package config

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"
)

// CPreprocessor is a compiled preprocessor.
type CPreprocessor struct {
	Name  string
	Spec  Preprocessor
	Store *CObjectStore
	// Fingerprint changes whenever the spec (or its store) changes, so
	// runtime state such as concurrency slots is rebuilt only then.
	Fingerprint string
	SignedTTL   time.Duration
	MaxAsset    int64
	MaxBatch    int64
	// Weights are the backends' weights, defaults applied.
	Weights []int
	// Local is true when some backend runs in process (and so needs the
	// store for signed_https and object_uri output).
	Local bool
}

// CObjectStore is a compiled object store.
type CObjectStore struct {
	Name     string
	Spec     ObjectStore
	Endpoint *url.URL
}

// CTargetPreprocess is a target's compiled preprocessing step.
type CTargetPreprocess struct {
	Pipeline  *CPreprocessor
	Output    string
	Timeout   time.Duration
	OnFailure string
}

// Overflow conditions.
var overflowConditions = map[string]bool{"admission_full": true, "http_429": true, "unavailable": true}

func compileObjectStores(e *errs, doc *Document) map[string]*CObjectStore {
	out := map[string]*CObjectStore{}
	for name, os := range doc.ObjectStores {
		w := "object_store " + name
		if !namePattern.MatchString(name) {
			e.add("%s: invalid name", w)
		}
		if os.Kind != "s3" {
			e.add("%s: kind must be s3", w)
		}
		u, err := url.Parse(os.Endpoint)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") {
			e.add("%s: endpoint must be an http(s) URL without path or credentials", w)
		}
		if os.Bucket == "" || strings.ContainsAny(os.Bucket, "/ ") {
			e.add("%s: bucket is required", w)
		}
		for what, ref := range map[string]CredentialRef{"access_key": os.AccessKey, "secret_key": os.SecretKey} {
			if !validCredentialRef(ref.Ref) {
				e.add("%s: %s must be env://, file:// or secret://<id>", w, what)
			}
		}
		out[name] = &CObjectStore{Name: name, Spec: os, Endpoint: u}
	}
	return out
}

func compilePreprocessors(e *errs, doc *Document, stores map[string]*CObjectStore) map[string]*CPreprocessor {
	out := map[string]*CPreprocessor{}
	for name, p := range doc.Preprocessors {
		w := "preprocessor " + name
		if !namePattern.MatchString(name) {
			e.add("%s: invalid name", w)
		}
		if p.Kind != "media" {
			e.add("%s: kind must be media", w)
		}
		cp := &CPreprocessor{Name: name, Spec: p, SignedTTL: ms(p.SignedTTLMS), MaxAsset: int64(p.Limits.MaxAssetBytes), MaxBatch: int64(p.Limits.MaxBatchBytes)}
		if cp.SignedTTL == 0 {
			cp.SignedTTL = time.Hour
		} else if cp.SignedTTL < time.Minute || cp.SignedTTL > 7*24*time.Hour {
			e.add("%s: signed_ttl_ms must be within [60000, 604800000]", w)
		}
		if cp.MaxAsset == 0 {
			cp.MaxAsset = 50 << 20
		}
		if cp.MaxBatch == 0 {
			cp.MaxBatch = 200 << 20
		}
		if cp.MaxAsset < 0 || cp.MaxBatch < cp.MaxAsset {
			e.add("%s: limits need max_batch_bytes >= max_asset_bytes > 0", w)
		}
		for _, h := range p.Limits.AllowedHosts {
			if _, err := path.Match(h, ""); err != nil || h == "" {
				e.add("%s: invalid allowed host %q", w, h)
			}
		}
		if p.Store != "" {
			if cp.Store = stores[p.Store]; cp.Store == nil {
				e.add("%s: unknown store %q", w, p.Store)
			}
		}
		if len(p.Backends) == 0 {
			e.add("%s: needs at least one backend", w)
		}
		backends := map[string]PreBackend{}
		total := 0
		for i, b := range p.Backends {
			bw := fmt.Sprintf("%s backends[%d]", w, i)
			if !namePattern.MatchString(b.Name) || backends[b.Name].Name != "" {
				e.add("%s: name must be unique and valid", bw)
			}
			backends[b.Name] = b
			weight := 1
			if b.Weight != nil {
				weight = *b.Weight
			}
			if weight < 0 || b.MaxConcurrency < 0 {
				e.add("%s: weight and max_concurrency must be >= 0", bw)
			}
			cp.Weights = append(cp.Weights, weight)
			total += weight
			switch b.Kind {
			case "", "local":
				cp.Local = true
				if b.URL != "" || b.Credential != nil {
					e.add("%s: url and credential apply to remote backends", bw)
				}
			case "remote":
				u, err := url.Parse(b.URL)
				if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
					e.add("%s: remote backends need an http(s) url", bw)
				}
				if b.Credential != nil && !validCredentialRef(b.Credential.Ref) {
					e.add("%s: credential must be env://, file:// or secret://<id>", bw)
				}
			default:
				e.add("%s: kind must be local or remote", bw)
			}
		}
		if total == 0 && len(p.Backends) > 0 {
			e.add("%s: backend weights must not all be zero", w)
		}
		for i, o := range p.Overflow {
			ow := fmt.Sprintf("%s overflow[%d]", w, i)
			from, okf := backends[o.From]
			_, okt := backends[o.To]
			if !okf || !okt || o.From == o.To {
				e.add("%s: from and to must be two different backends", ow)
			}
			for _, c := range o.When {
				if !overflowConditions[c] {
					e.add("%s: when must be admission_full, http_429 or unavailable", ow)
				}
				if okf && c == "admission_full" && from.Kind == "remote" {
					e.add("%s: admission_full applies to local backends", ow)
				}
				if okf && c != "admission_full" && from.Kind != "remote" {
					e.add("%s: %s applies to remote backends", ow, c)
				}
			}
		}
		raw, _ := json.Marshal(struct {
			P Preprocessor
			S *ObjectStore
		}{p, func() *ObjectStore {
			if cp.Store != nil {
				return &cp.Store.Spec
			}
			return nil
		}()})
		cp.Fingerprint = fmt.Sprintf("%x", sha256.Sum256(raw))
		out[name] = cp
	}
	return out
}

func compileTargetPreprocess(e *errs, where string, tp *TargetPreprocess, pipes map[string]*CPreprocessor) *CTargetPreprocess {
	if tp == nil {
		return nil
	}
	out := &CTargetPreprocess{Pipeline: pipes[tp.Pipeline], Output: tp.Output, Timeout: ms(tp.TimeoutMS), OnFailure: tp.OnFailure}
	if out.Pipeline == nil {
		e.add("%s: preprocess: unknown pipeline %q", where, tp.Pipeline)
		return nil
	}
	switch tp.Output {
	case OutputInline:
	case OutputSigned, OutputObjectURI:
		if out.Pipeline.Local && out.Pipeline.Store == nil {
			e.add("%s: preprocess output %s needs a store for the pipeline's local backends", where, tp.Output)
		}
	default:
		e.add("%s: preprocess output must be inline_base64, signed_https or object_uri", where)
	}
	if out.OnFailure == "" {
		out.OnFailure = OnFailureSkip
	}
	if out.OnFailure != OnFailureSkip && out.OnFailure != OnFailureOriginal {
		e.add("%s: preprocess on_failure must be skip_target or original_refs", where)
	}
	if tp.TimeoutMS == 0 {
		out.Timeout = 10 * time.Second
	} else if tp.TimeoutMS < 100 || tp.TimeoutMS > 600000 {
		e.add("%s: preprocess timeout_ms must be within [100, 600000]", where)
	}
	return out
}
