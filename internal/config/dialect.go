package config

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/catalog"
	"github.com/ZevZev-AI/zevroute/internal/mapping"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/schema"
)

// Families are the protocol families implemented in code.
var Families = map[string]string{
	"openai": "openai", "openai_chat": "openai",
	"anthropic": "anthropic", "anthropic_messages": "anthropic",
	"gemini": "gemini", "gemini_generate": "gemini",
	"generic_json": "generic_json",
}

// FamilyGenericJSON builds requests and reads responses only through the
// dialect's mapping.
const FamilyGenericJSON = "generic_json"

// CDialect is a resolved, compiled dialect (extends chain flattened).
type CDialect struct {
	Name        string
	Description string
	Family      string
	Builtin     bool
	Path        string // "" = family default
	StreamPath  string
	EmbedPath   string
	// EmbedFormat, CachePath and CacheModel are the gemini family's
	// embedding body format and explicit cache endpoint.
	EmbedFormat string
	CachePath   string
	CacheModel  string
	Auth        *DialectAuth // nil = family default
	Headers     map[string]string
	Vars        map[string]string
	ModelMap    map[string]string
	ModelTmpl   string
	Ops         mapping.Ops
	UsageIn     mapping.Path
	// RespText, RespFinish and FinishMap read generic_json responses.
	RespText   mapping.Path
	RespFinish mapping.Path
	FinishMap  map[string]string
	UsageOut   mapping.Path
	// UsageCached locates prompt tokens served from the upstream's cache
	// (a part of the input count).
	UsageCached mapping.Path
	RequestID   string
	Errors      []CErrorRule
	Integrity   []CIntegrity
	Models      *ModelsEndpoint
	ModelsList  mapping.Path
	Plugin      *CPlugin
	// StreamFormat is sse, ndjson or aws_eventstream.
	StreamFormat string
	// StreamText, StreamFinish, StreamUsageIn, StreamUsageOut and StreamDone
	// read generic_json stream events; StreamText != nil means it streams.
	StreamText        mapping.Path
	StreamFinish      mapping.Path
	StreamUsageIn     mapping.Path
	StreamUsageOut    mapping.Path
	StreamUsageCached mapping.Path
	StreamDone        *mapping.Condition
	// SchemaField is where the gemini family puts the response schema
	// (responseJsonSchema or responseSchema) and Lowering what it does to
	// it first (nil: sent as given).
	SchemaField string
	Lowering    *schema.Lowering
	// Priority is how the priority level reaches the upstream and how its
	// traffic type comes back (nil: neither).
	Priority *CPriority
}

// CPriority is a compiled dialect priority block.
type CPriority struct {
	Header        string
	Field         mapping.Path
	Values        map[string]string
	TrafficHeader string
	TrafficField  mapping.Path
}

// Sends reports whether a tier value has somewhere to go.
func (p *CPriority) Sends() bool { return p != nil && (p.Header != "" || p.Field != nil) }

// Streams reports whether the dialect can carry streamed requests.
func (d *CDialect) Streams() bool {
	return d == nil || d.Family != FamilyGenericJSON || d.StreamText != nil
}

// CErrorRule is a compiled dialect error rule.
type CErrorRule struct {
	When             *mapping.Condition
	Class            outcome.Class
	Detail           string
	RetryAfterHeader string
	KeyCooldown      time.Duration
	On2xx            bool
}

// CIntegrity is a compiled integrity rule.
type CIntegrity struct {
	Name   string
	When   *mapping.Condition
	Class  outcome.Class
	Detail string
}

var integrityName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

var integrityOutcomes = map[outcome.Class]bool{outcome.InvalidOutput: true, outcome.Unavailable: true, outcome.ContentFiltered: true}

// compileIntegrity compiles integrity rules; names are unique per list.
func compileIntegrity(e *errs, where string, rules []IntegrityRule) []CIntegrity {
	var out []CIntegrity
	seen := map[string]bool{}
	for i, r := range rules {
		rw := fmt.Sprintf("%s integrity[%d]", where, i)
		if !integrityName.MatchString(r.Name) {
			e.add("%s: name %q must be lower-case letters, digits or '_' (at most 64)", rw, r.Name)
		} else if seen[r.Name] {
			e.add("%s: duplicate name %q", rw, r.Name)
		}
		seen[r.Name] = true
		cond, err := mapping.CompileIntegrity(r.When)
		if err != nil {
			e.add("%s: %v", rw, err)
		}
		c := outcome.InvalidOutput
		if r.Outcome != "" {
			c = outcome.Class(r.Outcome)
		}
		if !integrityOutcomes[c] {
			e.add("%s: outcome must be invalid_output, unavailable or content_filtered", rw)
		}
		detail := r.Detail
		if detail == "" {
			detail = r.Name
		}
		out = append(out, CIntegrity{Name: r.Name, When: cond, Class: c, Detail: detail})
	}
	return out
}

// builtinDialects decodes the embedded catalog once.
var builtinDialects = func() map[string]Dialect {
	out := map[string]Dialect{}
	for name, data := range catalog.Dialects() {
		var d Dialect
		if err := decodeStrict(data, &d); err != nil {
			panic(fmt.Sprintf("catalog dialect %s: %v", name, err))
		}
		out[name] = d
	}
	return out
}()

// BuiltinDialects returns the names and descriptions of built-in dialects.
func BuiltinDialects() map[string]string {
	out := map[string]string{}
	for n, d := range builtinDialects {
		out[n] = d.Description
	}
	return out
}

var authTypes = map[string]bool{"bearer": true, "header": true, "query": true, "basic": true, "none": true,
	AuthServiceAccount: true, AuthClientCredentials: true, AuthSigV4: true}

// dialectResolver flattens extends chains across release and built-in
// dialects, compiling each once.
type dialectResolver struct {
	e        *errs
	release  map[string]Dialect
	compiled map[string]*CDialect
	visiting map[string]bool
	plugins  map[string]*CPlugin
}

func (r *dialectResolver) spec(name string) (Dialect, bool, bool) {
	return r.lookup(name, false)
}

// lookup finds a dialect; builtinOnly ignores release dialects (used for
// the parents of built-ins, so release overrides never leak into them).
func (r *dialectResolver) lookup(name string, builtinOnly bool) (Dialect, bool, bool) {
	if !builtinOnly {
		if d, ok := r.release[name]; ok {
			return d, false, true
		}
	}
	d, ok := builtinDialects[name]
	return d, true, ok
}

// flatten returns the merged spec of name: parent first, child overriding.
func (r *dialectResolver) flatten(name string, depth int, builtinOnly bool) (Dialect, bool, error) {
	d, builtin, ok := r.lookup(name, builtinOnly)
	if !ok {
		return Dialect{}, false, fmt.Errorf("unknown dialect %q", name)
	}
	if d.Extends == "" {
		return d, builtin, nil
	}
	key := fmt.Sprintf("%s/%v", name, builtin)
	if depth > 8 || r.visiting[key] {
		return Dialect{}, false, fmt.Errorf("dialect %q: extends cycle", name)
	}
	r.visiting[key] = true
	defer delete(r.visiting, key)
	// Parents of built-ins are built-ins; a release dialect extending its
	// own name extends the built-in of that name.
	parentBuiltinOnly := builtin || d.Extends == name
	parent, _, err := r.flatten(d.Extends, depth+1, parentBuiltinOnly)
	if err != nil {
		return Dialect{}, false, err
	}
	return mergeDialect(parent, d), builtin, nil
}

func mergeDialect(p, c Dialect) Dialect {
	out := p
	out.Extends = ""
	if c.Description != "" {
		out.Description = c.Description
	}
	if c.Family != "" {
		out.Family = c.Family
	}
	if c.Endpoint != nil {
		e := DialectEndpoint{}
		if p.Endpoint != nil {
			e = *p.Endpoint
		}
		if c.Endpoint.Path != "" {
			e.Path = c.Endpoint.Path
		}
		if c.Endpoint.StreamPath != "" {
			e.StreamPath = c.Endpoint.StreamPath
		}
		if c.Endpoint.EmbeddingsPath != "" {
			e.EmbeddingsPath = c.Endpoint.EmbeddingsPath
		}
		if c.Endpoint.EmbeddingsFormat != "" {
			e.EmbeddingsFormat = c.Endpoint.EmbeddingsFormat
		}
		if c.Endpoint.CachePath != "" {
			e.CachePath = c.Endpoint.CachePath
		}
		if c.Endpoint.CacheModel != "" {
			e.CacheModel = c.Endpoint.CacheModel
		}
		out.Endpoint = &e
	}
	if c.Auth != nil {
		out.Auth = c.Auth
	}
	out.Headers = mergeMap(p.Headers, c.Headers)
	out.Vars = mergeMap(p.Vars, c.Vars)
	if c.Model != nil {
		out.Model = c.Model
	}
	// Parent operations run first; child error rules are checked first.
	out.Request = append(append([]mapping.OpSpec(nil), p.Request...), c.Request...)
	out.Errors = append(append([]DialectErrorRule(nil), c.Errors...), p.Errors...)
	out.Integrity = append(append([]IntegrityRule(nil), c.Integrity...), p.Integrity...)
	if c.Response != nil {
		out.Response = c.Response
	}
	if c.ModelsEndpoint != nil {
		out.ModelsEndpoint = c.ModelsEndpoint
	}
	if c.Plugin != "" {
		out.Plugin = c.Plugin
	}
	if c.Stream != nil {
		out.Stream = c.Stream
	}
	if c.SchemaLowering != nil {
		out.SchemaLowering = c.SchemaLowering
	}
	if c.Priority != nil {
		out.Priority = c.Priority
	}
	return out
}

func mergeMap(a, b map[string]string) map[string]string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

// get compiles (once) and returns the dialect, recording errors.
func (r *dialectResolver) get(name string) *CDialect {
	if d, ok := r.compiled[name]; ok {
		return d
	}
	where := "dialect " + name
	spec, builtin, err := r.flatten(name, 0, false)
	if err != nil {
		r.e.add("%v", err)
		r.compiled[name] = nil
		return nil
	}
	d := compileDialect(r.e, where, name, spec)
	if d != nil {
		d.Builtin = builtin
		if spec.Plugin != "" {
			if d.Plugin = r.plugins[spec.Plugin]; d.Plugin == nil {
				r.e.add("%s: unknown plugin %q", where, spec.Plugin)
			}
		}
	}
	r.compiled[name] = d
	return d
}

func compileDialect(e *errs, where, name string, s Dialect) *CDialect {
	n := len(e.list)
	d := &CDialect{Name: name, Description: s.Description, Headers: s.Headers, Vars: s.Vars}
	fam, ok := Families[s.Family]
	if !ok {
		e.add("%s: family must be one of openai, anthropic, gemini, generic_json (got %q)", where, s.Family)
	}
	d.Family = fam
	if sl := s.SchemaLowering; sl != nil {
		if fam != "openai" && fam != "gemini" {
			e.add("%s: schema_lowering is for the openai and gemini families", where)
		}
		switch sl.Field {
		case "", "responseJsonSchema", "responseSchema":
			if sl.Field != "" && fam != "gemini" {
				e.add("%s: schema_lowering.field is for the gemini family", where)
			}
			d.SchemaField = sl.Field
		default:
			e.add("%s: schema_lowering.field must be responseJsonSchema or responseSchema", where)
		}
		l, err := schema.NewLowering(sl.Ops, sl.DropKeywords)
		if err != nil {
			e.add("%s: schema_lowering: %v", where, err)
		} else if !l.Empty() {
			d.Lowering = l
		}
	}
	if s.Endpoint != nil {
		d.Path, d.StreamPath, d.EmbedPath = s.Endpoint.Path, s.Endpoint.StreamPath, s.Endpoint.EmbeddingsPath
		d.EmbedFormat, d.CachePath, d.CacheModel = s.Endpoint.EmbeddingsFormat, s.Endpoint.CachePath, s.Endpoint.CacheModel
		for _, p := range []string{d.Path, d.StreamPath, d.EmbedPath, d.CachePath} {
			if p != "" && !strings.HasPrefix(p, "/") {
				e.add("%s: endpoint paths must start with /", where)
			}
		}
		if (d.EmbedFormat != "" || d.CachePath != "" || d.CacheModel != "") && fam != "gemini" {
			e.add("%s: embeddings_format, cache_path and cache_model are for the gemini family", where)
		}
		if d.EmbedFormat != "" && d.EmbedFormat != EmbedBatch && d.EmbedFormat != EmbedPredict {
			e.add("%s: embeddings_format must be batch_embed or predict", where)
		}
	}
	if s.Auth != nil {
		a := *s.Auth
		if !authTypes[a.Type] {
			e.add("%s: auth type must be bearer, header, query, basic, none, service_account, client_credentials or sigv4", where)
		}
		if (a.Type == "header" || a.Type == "query") && a.Name == "" {
			e.add("%s: auth %s needs a name", where, a.Type)
		}
		switch {
		case a.Exchanges():
			if a.Type == AuthClientCredentials && a.TokenURL == "" {
				e.add("%s: auth client_credentials needs token_url", where)
			}
			if a.Type == AuthServiceAccount && a.Scope == "" && a.Audience == "" {
				e.add("%s: auth service_account needs a scope or an audience", where)
			}
			if a.TokenURL != "" && !strings.HasPrefix(a.TokenURL, "https://") && !strings.HasPrefix(a.TokenURL, "http://") {
				e.add("%s: auth token_url must be an http(s) URL", where)
			}
			if a.ClientAuth != "" && (a.Type != AuthClientCredentials || (a.ClientAuth != "body" && a.ClientAuth != "basic")) {
				e.add("%s: auth client_auth is body or basic, for client_credentials", where)
			}
		case a.TokenURL != "" || a.Scope != "" || a.Audience != "" || a.ClientAuth != "":
			e.add("%s: token_url, scope, audience and client_auth are for service_account and client_credentials", where)
		}
		if a.Type == AuthSigV4 {
			if a.Service == "" || a.Region == "" {
				e.add("%s: auth sigv4 needs service and region", where)
			}
			if a.Name != "" || a.Prefix != "" {
				e.add("%s: auth sigv4 writes the Authorization header itself (no name or prefix)", where)
			}
		} else if a.Service != "" || a.Region != "" {
			e.add("%s: service and region are for auth sigv4", where)
		}
		d.Auth = &a
	}
	for h := range s.Headers {
		if isSensitiveHeader(h) {
			e.add("%s: header %q must come from credentials (use auth)", where, h)
		}
		if http.CanonicalHeaderKey(h) == "" {
			e.add("%s: bad header %q", where, h)
		}
	}
	if s.Model != nil {
		d.ModelMap, d.ModelTmpl = s.Model.Map, s.Model.Template
	}
	d.StreamFormat = StreamSSE
	if s.Stream != nil && s.Stream.Format != "" {
		switch s.Stream.Format {
		case StreamSSE, StreamNDJSON, StreamAWSEventStream:
			d.StreamFormat = s.Stream.Format
		default:
			e.add("%s: stream format must be sse, ndjson or aws_eventstream", where)
		}
	}
	var err error
	if st := s.Stream; st != nil && (st.Text != "" || st.FinishReason != "" || st.Usage != nil || st.DoneWhen != "") {
		if fam != FamilyGenericJSON {
			e.add("%s: stream text, finish_reason, usage and done_when are for the generic_json family", where)
		} else if st.Text == "" {
			e.add("%s: a streaming generic_json dialect needs stream.text", where)
		}
		if st.Text != "" {
			if d.StreamText, err = mapping.ParsePath(st.Text, true); err != nil {
				e.add("%s: stream.text: %v", where, err)
			}
		}
		if st.FinishReason != "" {
			if d.StreamFinish, err = mapping.ParsePath(st.FinishReason, false); err != nil {
				e.add("%s: stream.finish_reason: %v", where, err)
			}
		}
		if u := st.Usage; u != nil {
			if u.Input != "" {
				if d.StreamUsageIn, err = mapping.ParsePath(u.Input, false); err != nil {
					e.add("%s: stream.usage.input: %v", where, err)
				}
			}
			if u.Output != "" {
				if d.StreamUsageOut, err = mapping.ParsePath(u.Output, false); err != nil {
					e.add("%s: stream.usage.output: %v", where, err)
				}
			}
			if u.CachedInput != "" {
				if d.StreamUsageCached, err = mapping.ParsePath(u.CachedInput, false); err != nil {
					e.add("%s: stream.usage.cached_input: %v", where, err)
				}
			}
		}
		if st.DoneWhen != "" {
			if d.StreamDone, err = mapping.CompileEvent(st.DoneWhen); err != nil {
				e.add("%s: stream.done_when: %v", where, err)
			}
		}
	}
	ops, err := mapping.CompileOps(s.Request)
	if err != nil {
		e.add("%s: %v", where, err)
	}
	d.Ops = ops
	if ops.ReadsInput() && fam != FamilyGenericJSON {
		e.add("%s: $.%s is only available to the generic_json family", where, mapping.InputPrefix)
	}
	if fam == FamilyGenericJSON {
		if d.Path == "" {
			e.add("%s: generic_json needs endpoint.path", where)
		}
		if s.Response == nil || s.Response.Text == "" {
			e.add("%s: generic_json needs response.text", where)
		}
		if d.StreamPath != "" && (s.Stream == nil || s.Stream.Text == "") {
			e.add("%s: generic_json streams only with stream.text; remove endpoint.stream_path", where)
		}
	}
	if pr := s.Priority; pr != nil {
		d.Priority = compilePriority(e, where+": priority", pr)
	}
	if r := s.Response; r != nil {
		d.RequestID = r.RequestIDHeader
		if r.Text != "" {
			if d.RespText, err = mapping.ParsePath(r.Text, true); err != nil {
				e.add("%s: response.text: %v", where, err)
			}
		}
		if r.FinishReason != "" {
			if d.RespFinish, err = mapping.ParsePath(r.FinishReason, false); err != nil {
				e.add("%s: response.finish_reason: %v", where, err)
			}
		}
		d.FinishMap = r.FinishMap
		if u := r.Usage; u != nil {
			if u.Input != "" {
				if d.UsageIn, err = mapping.ParsePath(u.Input, false); err != nil {
					e.add("%s: usage.input: %v", where, err)
				}
			}
			if u.Output != "" {
				if d.UsageOut, err = mapping.ParsePath(u.Output, false); err != nil {
					e.add("%s: usage.output: %v", where, err)
				}
			}
			if u.CachedInput != "" {
				if d.UsageCached, err = mapping.ParsePath(u.CachedInput, false); err != nil {
					e.add("%s: usage.cached_input: %v", where, err)
				}
			}
		}
	}
	for i, rule := range s.Errors {
		rw := fmt.Sprintf("%s errors[%d]", where, i)
		cond, err := mapping.CompileResponse(rule.When)
		if err != nil {
			e.add("%s: %v", rw, err)
		}
		c := outcome.Class(rule.Outcome)
		if !outcome.Known(c) || c == outcome.OK || c == outcome.Skipped || c == outcome.Cancelled || c == outcome.StreamBroken {
			e.add("%s: outcome %q cannot come from an error rule", rw, rule.Outcome)
		}
		if rule.KeyCooldownMS < 0 || rule.KeyCooldownMS > 7*24*3600*1000 {
			e.add("%s: key_cooldown_ms out of range", rw)
		}
		d.Errors = append(d.Errors, CErrorRule{When: cond, Class: c, Detail: rule.Detail, RetryAfterHeader: rule.RetryAfterHeader,
			KeyCooldown: ms(rule.KeyCooldownMS), On2xx: rule.On2xx})
	}
	d.Integrity = compileIntegrity(e, where, s.Integrity)
	if m := s.ModelsEndpoint; m != nil && !m.Disabled {
		d.Models = m
		if !strings.HasPrefix(m.Path, "/") {
			e.add("%s: models_endpoint.path must start with /", where)
		}
		if d.ModelsList, err = mapping.ParsePath(m.List, true); err != nil {
			e.add("%s: models_endpoint.list: %v", where, err)
		}
	}
	if len(e.list) > n {
		return nil
	}
	return d
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// checkDialectVars verifies every template variable a provider will render
// is defined.
func checkDialectVars(e *errs, where string, d *CDialect, vars map[string]string) {
	known := map[string]bool{"model": true}
	for k := range vars {
		known[k] = true
	}
	var missing []string
	for _, t := range []string{d.Path, d.StreamPath, d.EmbedPath, d.CachePath, d.CacheModel, d.ModelTmpl} {
		for _, v := range mapping.TemplateVars(t) {
			if !known[v] {
				missing = append(missing, v)
			}
		}
	}
	auth := []string{}
	if d.Auth != nil {
		auth = append(auth, d.Auth.TokenURL, d.Auth.Audience, d.Auth.Service, d.Auth.Region)
	}
	for _, h := range append(auth, mapValues(d.Headers)...) {
		for _, v := range mapping.TemplateVars(h) {
			if !known[v] || v == "model" {
				missing = append(missing, v)
			}
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		e.add("%s: dialect %s uses undefined variables %v (set them in dialect vars or provider dialect_vars)", where, d.Name, missing)
	}
}

var headerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)

func compilePriority(e *errs, where string, p *DialectPriority) *CPriority {
	c := &CPriority{Header: p.Header, TrafficHeader: p.TrafficHeader}
	for _, h := range []string{p.Header, p.TrafficHeader} {
		if h != "" && (!headerName.MatchString(h) || isSensitiveHeader(h)) {
			e.add("%s: %q is not a usable header name", where, h)
		}
	}
	var err error
	if p.Field != "" {
		if c.Field, err = mapping.ParsePath(p.Field, false); err != nil || len(c.Field) == 0 {
			e.add("%s: field: %v", where, err)
		}
	}
	if p.Header != "" && p.Field != "" {
		e.add("%s: set header or field, not both", where)
	}
	if p.TrafficField != "" {
		if c.TrafficField, err = mapping.ParsePath(p.TrafficField, false); err != nil {
			e.add("%s: traffic_field: %v", where, err)
		}
	}
	c.Values = checkPriorityValues(e, where+" values", p.Values)
	if len(c.Values) > 0 && !c.Sends() {
		e.add("%s: values need header or field", where)
	}
	return c
}

var tierValue = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,63}$`)

// checkPriorityValues validates a level -> tier map.
func checkPriorityValues(e *errs, where string, m map[string]string) map[string]string {
	for k, v := range m {
		if !validPriority(k) {
			e.add("%s: unknown priority level %q (critical, standard or batch)", where, k)
		}
		if !tierValue.MatchString(v) {
			e.add("%s: value %q for %s must be letters, digits or _.:/- (at most 64)", where, v, k)
		}
	}
	return m
}
