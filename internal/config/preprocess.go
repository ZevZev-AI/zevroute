package config

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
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
	StreamOver  int64
	// Weights are the backends' weights, defaults applied.
	Weights []int
	// Probe is limits.probe_size: range; Rehost (nil: every host) holds
	// limits.rehost_hosts, lower-cased, and RejectUnlisted on_unlisted.
	Probe          bool
	Rehost         map[string]bool
	RejectUnlisted bool
	// Local is true when some backend runs in process (and so needs the
	// store for signed_https and object_uri output).
	Local bool
	// Text preprocessors: redaction rules in order, the roles they apply
	// to, and the trim budget (TrimMax 0: no trimming).
	Redactors   []Redactor
	Replacement string
	RedactRoles map[string]bool
	TrimMax     int
	TrimKeep    int
}

// Redactor masks one kind of sensitive text.
type Redactor struct {
	Name string
	Re   *regexp.Regexp
	// Valid, when set, confirms a match (e.g. a card number's checksum).
	Valid func(string) bool
}

// Kinds of preprocessors.
const (
	KindMedia = "media"
	KindText  = "text"
)

// builtinRedactors are applied in this order; earlier, more specific
// patterns win (an 18-digit ID or a +-prefixed phone number is not taken
// for a card number).
var builtinRedactors = []Redactor{
	{Name: "secret_key", Re: regexp.MustCompile(`\b(?:sk|pk|rk)-[A-Za-z0-9_-]{16,}|\bAKIA[0-9A-Z]{16}\b|\bgh[pousr]_[A-Za-z0-9]{36,}`)},
	{Name: "email", Re: regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`)},
	{Name: "cn_id", Re: regexp.MustCompile(`\b\d{17}[\dXx]\b`)},
	{Name: "phone", Re: regexp.MustCompile(`(?:\+86[- ]?)?\b1[3-9]\d{9}\b|\+[1-9]\d{7,14}\b`)},
	{Name: "card", Re: regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`), Valid: luhn},
	{Name: "ipv4", Re: regexp.MustCompile(`\b(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b`)},
}

// BuiltinRedactors lists the built-in redaction names in order.
func BuiltinRedactors() []string {
	out := make([]string, len(builtinRedactors))
	for i, r := range builtinRedactors {
		out[i] = r.Name
	}
	return out
}

// luhn checks a card number's checksum, ignoring spaces and dashes.
func luhn(s string) bool {
	sum, n := 0, 0
	for i := len(s) - 1; i >= 0; i-- {
		c := s[i]
		if c == ' ' || c == '-' {
			continue
		}
		d := int(c - '0')
		if n%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		n++
	}
	return n >= 13 && sum%10 == 0
}

var textRoles = map[string]bool{"system": true, "developer": true, "user": true, "assistant": true, "tool": true}

func compileText(e *errs, w string, p Preprocessor, cp *CPreprocessor) {
	l := p.Limits
	if len(p.Backends) > 0 || len(p.Overflow) > 0 || p.Store != "" || p.SignedTTLMS != 0 || l.MaxAssetBytes != 0 || l.MaxBatchBytes != 0 || l.StreamOverBytes != 0 || len(l.AllowedHosts) > 0 || l.AllowPrivate ||
		l.ProbeSize != "" || len(l.RehostHosts) > 0 || l.OnUnlisted != "" || len(l.MaxTimeoutMS) > 0 {
		e.add("%s: backends, overflow, store, signed_ttl_ms and limits only apply to media preprocessors", w)
	}
	if p.Redact == nil && p.Trim == nil {
		e.add("%s: a text preprocessor needs redact or trim", w)
	}
	if r := p.Redact; r != nil {
		want := map[string]bool{}
		for _, b := range r.Builtins {
			want[b] = true
		}
		for _, b := range builtinRedactors {
			if want[b.Name] {
				cp.Redactors = append(cp.Redactors, b)
				delete(want, b.Name)
			}
		}
		for b := range want {
			e.add("%s: unknown redact builtin %q (%s)", w, b, strings.Join(BuiltinRedactors(), ", "))
		}
		for i, pat := range r.Patterns {
			if !namePattern.MatchString(pat.Name) {
				e.add("%s: redact patterns[%d]: invalid name", w, i)
			}
			re, err := regexp.Compile(pat.Regex)
			if err != nil || pat.Regex == "" {
				e.add("%s: redact patterns[%d]: bad regex: %v", w, i, err)
				continue
			}
			if re.MatchString("") {
				e.add("%s: redact patterns[%d]: regex matches the empty string", w, i)
			}
			cp.Redactors = append(cp.Redactors, Redactor{Name: pat.Name, Re: re})
		}
		if len(cp.Redactors) == 0 {
			e.add("%s: redact needs builtins or patterns", w)
		}
		cp.Replacement = r.Replacement
		if cp.Replacement == "" {
			cp.Replacement = "[{name}]"
		}
		cp.RedactRoles = map[string]bool{}
		roles := r.Roles
		if len(roles) == 0 {
			roles = []string{"system", "developer", "user", "assistant", "tool"}
		}
		for _, role := range roles {
			if !textRoles[role] {
				e.add("%s: unknown redact role %q", w, role)
			}
			cp.RedactRoles[role] = true
		}
	}
	if t := p.Trim; t != nil {
		cp.TrimMax, cp.TrimKeep = t.MaxChars, t.KeepLast
		if cp.TrimKeep == 0 {
			cp.TrimKeep = 1
		}
		if t.MaxChars < 100 || t.KeepLast < 0 {
			e.add("%s: trim needs max_chars >= 100 and keep_last >= 0", w)
		}
	}
}

// CObjectStore is a compiled object store.
type CObjectStore struct {
	Name     string
	Spec     ObjectStore
	Endpoint *url.URL
}

// CTargetPreprocess is a target's compiled preprocessing.
type CTargetPreprocess struct {
	// Steps run in order; Pipeline is the media step among them (nil when
	// there is none).
	Steps     []*CPreprocessor
	Pipeline  *CPreprocessor
	Output    string
	Timeout   time.Duration
	OnFailure string
	// OriginalHosts (nil: any) limits the original_refs fallback to https
	// references on these exact hosts, lower-cased.
	OriginalHosts map[string]bool
}

// exactHosts validates a list of exact host names and returns it as a set.
func exactHosts(e *errs, where, field string, hosts []string) map[string]bool {
	if len(hosts) == 0 {
		return nil
	}
	out := map[string]bool{}
	for _, h := range hosts {
		lh := strings.ToLower(strings.TrimSpace(h))
		if lh == "" || strings.ContainsAny(lh, "*?[]/: ") {
			e.add("%s: %s needs exact host names (got %q)", where, field, h)
			continue
		}
		out[lh] = true
	}
	return out
}

var mediaOutputs = map[string]bool{OutputInline: true, OutputSigned: true, OutputObjectURI: true, OutputPublic: true}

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
		if os.PublicBaseURL != "" {
			pu, err := url.Parse(os.PublicBaseURL)
			if err != nil || pu.Scheme != "https" || pu.Host == "" || pu.User != nil || pu.RawQuery != "" || pu.Fragment != "" {
				e.add("%s: public_base_url must be an https URL without credentials, query or fragment", w)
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
		cp := &CPreprocessor{Name: name, Spec: p, SignedTTL: ms(p.SignedTTLMS), MaxAsset: int64(p.Limits.MaxAssetBytes), MaxBatch: int64(p.Limits.MaxBatchBytes), StreamOver: int64(p.Limits.StreamOverBytes)}
		switch p.Kind {
		case KindMedia:
			if p.Redact != nil || p.Trim != nil {
				e.add("%s: redact and trim belong to text preprocessors", w)
			}
		case KindText:
			compileText(e, w, p, cp)
			raw, _ := json.Marshal(p)
			cp.Fingerprint = fmt.Sprintf("%x", sha256.Sum256(raw))
			out[name] = cp
			continue
		default:
			e.add("%s: kind must be media or text", w)
		}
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
		if cp.StreamOver == 0 {
			cp.StreamOver = 1 << 20
		}
		if cp.MaxAsset < 0 || cp.MaxBatch < cp.MaxAsset {
			e.add("%s: limits need max_batch_bytes >= max_asset_bytes > 0", w)
		}
		for _, h := range p.Limits.AllowedHosts {
			if _, err := path.Match(h, ""); err != nil || h == "" {
				e.add("%s: invalid allowed host %q", w, h)
			}
		}
		switch p.Limits.ProbeSize {
		case "":
		case "range":
			cp.Probe = true
		default:
			e.add("%s: limits.probe_size must be range", w)
		}
		cp.Rehost = exactHosts(e, w, "limits.rehost_hosts", p.Limits.RehostHosts)
		switch p.Limits.OnUnlisted {
		case "", "original":
		case "reject":
			cp.RejectUnlisted = true
		default:
			e.add("%s: limits.on_unlisted must be original or reject", w)
		}
		if p.Limits.OnUnlisted != "" && len(p.Limits.RehostHosts) == 0 {
			e.add("%s: limits.on_unlisted needs rehost_hosts", w)
		}
		for out, v := range p.Limits.MaxTimeoutMS {
			if !mediaOutputs[out] {
				e.add("%s: limits.max_timeout_ms: unknown output %q", w, out)
			}
			if v < 100 || v > 600000 {
				e.add("%s: limits.max_timeout_ms must be within [100, 600000]", w)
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
	out := &CTargetPreprocess{Output: tp.Output, Timeout: ms(tp.TimeoutMS), OnFailure: tp.OnFailure}
	names := tp.Pipelines
	if tp.Pipeline != "" {
		if len(names) > 0 {
			e.add("%s: preprocess: pipeline and pipelines are exclusive", where)
		}
		names = []string{tp.Pipeline}
	}
	if len(names) == 0 {
		e.add("%s: preprocess needs a pipeline", where)
		return nil
	}
	seen := map[string]bool{}
	for _, n := range names {
		p := pipes[n]
		if p == nil {
			e.add("%s: preprocess: unknown pipeline %q", where, n)
			return nil
		}
		if seen[n] {
			e.add("%s: preprocess: pipeline %q repeated", where, n)
		}
		seen[n] = true
		out.Steps = append(out.Steps, p)
		if p.Spec.Kind == KindMedia {
			if out.Pipeline != nil {
				e.add("%s: preprocess: at most one media pipeline", where)
			}
			out.Pipeline = p
		}
	}
	switch {
	case out.Pipeline == nil:
		if tp.Output != "" {
			e.add("%s: preprocess output only applies to media pipelines", where)
		}
	case tp.Output == OutputInline:
	case tp.Output == OutputSigned || tp.Output == OutputObjectURI || tp.Output == OutputPublic:
		if out.Pipeline.Local && out.Pipeline.Store == nil {
			e.add("%s: preprocess output %s needs a store for the pipeline's local backends", where, tp.Output)
		}
		if tp.Output == OutputPublic && out.Pipeline.Local && out.Pipeline.Store != nil && out.Pipeline.Store.Spec.PublicBaseURL == "" {
			e.add("%s: preprocess output public_https needs public_base_url on store %s", where, out.Pipeline.Store.Name)
		}
	default:
		e.add("%s: preprocess output must be inline_base64, signed_https, object_uri or public_https", where)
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
	if out.Pipeline != nil {
		if c, ok := out.Pipeline.Spec.Limits.MaxTimeoutMS[tp.Output]; ok && ms(c) < out.Timeout {
			out.Timeout = ms(c)
		}
	}
	out.OriginalHosts = exactHosts(e, where, "preprocess original_refs_hosts", tp.OriginalRefsHosts)
	if out.OriginalHosts != nil && out.OnFailure != OnFailureOriginal {
		e.add("%s: preprocess original_refs_hosts needs on_failure: original_refs", where)
	}
	return out
}
