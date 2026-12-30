package dialect

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/mapping"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/request"
	"github.com/ZevZev-AI/zevroute/internal/schema"
)

// Rendered is the exact upstream request an attempt would send.
type Rendered struct {
	URL    string
	Header http.Header
	Body   []byte
	Family string
	Model  string
	// Tier is the priority tier value sent ("" none).
	Tier string

	fam     family
	dialect *config.CDialect
	// token is an OAuth exchange the client completes before sending; the
	// header it fills is absent from Header until then.
	token *tokenRequest
}

// TokenAuth names the authentication the client completes when it sends
// (service_account, client_credentials or sigv4), or "" when Header is
// complete.
func (r Rendered) TokenAuth() string {
	if r.token == nil {
		return ""
	}
	return r.token.auth.Type
}

func familyFor(name string) family {
	switch name {
	case "anthropic":
		return anthropicFamily{}
	case "gemini":
		return geminiFamily{}
	default:
		return openaiFamily{}
	}
}

// upstreamModel applies the dialect's model map and template.
func upstreamModel(d *config.CDialect, model string, vars map[string]string) (string, error) {
	if d == nil {
		return model, nil
	}
	if m, ok := d.ModelMap[model]; ok {
		model = m
	}
	if d.ModelTmpl == "" {
		return model, nil
	}
	return mapping.Template(d.ModelTmpl, withVar(vars, "model", model))
}

func withVar(vars map[string]string, k, v string) map[string]string {
	out := make(map[string]string, len(vars)+1)
	for a, b := range vars {
		out[a] = b
	}
	out[k] = v
	return out
}

// escapeModel escapes a model name for a URL path, keeping "/" so names
// like "publishers/google/models/x" stay hierarchical.
func escapeModel(m string) string {
	return strings.ReplaceAll(url.PathEscape(m), "%2F", "/")
}

// allowedNative returns the native parameters the target accepts.
func allowedNative(call Call) (map[string]json.RawMessage, map[string]string) {
	raw := map[string]json.RawMessage{}
	flat := map[string]string{}
	for k, v := range call.Req.Native {
		if call.Target.AllowsNative(k, call.Req.Features.Native[k]) {
			raw[k] = v
			flat[k] = call.Req.Features.Native[k]
		}
	}
	return raw, flat
}

// Render builds the upstream request for call without sending it. It is
// what Do sends and what `zrctl dialect render` shows.
func Render(call Call) (Rendered, error) {
	prov := call.Target.Provider
	d := prov.Dialect
	famName := "openai"
	if d != nil {
		famName = d.Family
	}
	fam := familyFor(famName)
	if famName == config.FamilyGenericJSON {
		fam = genericFamily{d: d}
	}
	vars := prov.Vars
	model, err := upstreamModel(d, call.Target.Model, vars)
	if err != nil {
		return Rendered{}, err
	}
	call.Model = model
	embed := isEmbed(call)
	if call.Req, err = withPrompt(call.Req, call.Prompt); err != nil {
		return Rendered{}, err
	}
	stream := call.Req.Features.Stream && !embed
	if d != nil && d.Lowering != nil && !embed {
		if call.Req, err = lowerSchema(call.Req, d.Lowering); err != nil {
			return Rendered{}, fmt.Errorf("dialect %s: schema_lowering: %w", d.Name, err)
		}
	}
	var path string
	var body []byte
	var fh http.Header
	if embed {
		em, ok := fam.(embedder)
		if !ok {
			return Rendered{}, fmt.Errorf("the %s family has no embeddings", famName)
		}
		path, body, err = em.buildEmbed(call)
	} else {
		path, body, fh, err = fam.build(call, stream)
	}
	if err != nil {
		return Rendered{}, err
	}
	// Request mapping operations describe chat bodies; embeddings keep the
	// family's shape.
	mapIn := func() mapping.Input {
		raw, flat := allowedNative(call)
		f := call.Req.Features
		return mapping.Input{Native: raw, Vars: mapping.RequestVars{
			Model: model, LogicalModel: f.Model, Scene: f.Scene, Caller: f.Caller, Stream: stream, Native: flat, Vars: vars,
		}}
	}
	if famName == config.FamilyGenericJSON {
		if body, err = applyGeneric(call, d, mapIn()); err != nil {
			return Rendered{}, err
		}
	} else if d != nil && len(d.Ops) > 0 && !embed {
		obj, err := mapping.DecodeObject(body)
		if err != nil {
			return Rendered{}, err
		}
		if err := d.Ops.Apply(obj, mapIn()); err != nil {
			return Rendered{}, fmt.Errorf("dialect %s: %w", d.Name, err)
		}
		if body, err = json.Marshal(obj); err != nil {
			return Rendered{}, err
		}
	}
	tier := ""
	if d != nil && d.Priority.Sends() && call.Priority != "" {
		tier = call.Target.TierValue(call.Priority)
	}
	if tier != "" && d.Priority.Field != nil && !embed {
		obj, err := mapping.DecodeObject(body)
		if err != nil {
			return Rendered{}, err
		}
		if err := d.Priority.Field.Set(obj, tier); err != nil {
			return Rendered{}, fmt.Errorf("dialect %s: priority.field: %w", d.Name, err)
		}
		if body, err = json.Marshal(obj); err != nil {
			return Rendered{}, err
		}
	}
	if famName == "gemini" && !embed {
		if body, err = dropEmptyGeminiParts(body); err != nil {
			return Rendered{}, err
		}
	}
	if d != nil {
		tmpl := d.Path
		if stream && d.StreamPath != "" {
			tmpl = d.StreamPath
		}
		if embed {
			tmpl = d.EmbedPath
		}
		if tmpl != "" {
			if path, err = mapping.Template(tmpl, withVar(vars, "model", escapeModel(model))); err != nil {
				return Rendered{}, err
			}
		}
	}
	u := baseURL(call) + path

	h, u, tok, err := authorize(fam, d, prov, call.Key.Value, u, fh)
	if err != nil {
		return Rendered{}, err
	}
	// Dialect and provider headers may override these defaults.
	if h.Get("Content-Type") == "" {
		h.Set("Content-Type", "application/json")
	}
	if stream && h.Get("Accept") == "" {
		switch {
		case d != nil && d.StreamFormat == config.StreamAWSEventStream:
			h.Set("Accept", "application/vnd.amazon.eventstream")
		case d != nil && d.StreamFormat == config.StreamNDJSON:
			h.Set("Accept", "application/x-ndjson")
		default:
			h.Set("Accept", "text/event-stream")
		}
	}
	for k, v := range call.Target.Spec.Headers {
		h.Set(k, v)
	}
	if tier != "" && d.Priority.Header != "" {
		h.Set(d.Priority.Header, tier)
	}
	for k, vs := range call.Headers {
		h[k] = vs
	}
	return Rendered{URL: u, Header: h, Body: body, Family: famName, Model: model, Tier: tier, fam: fam, dialect: d, token: tok}, nil
}

// baseURL is where call goes: the key's own address when it carries one,
// else the provider's base_url.
func baseURL(call Call) string {
	if call.Key.BaseURL != "" {
		return strings.TrimRight(call.Key.BaseURL, "/")
	}
	return strings.TrimRight(call.Target.Provider.Spec.BaseURL, "/")
}

// authorize builds the upstream headers for u: family headers fh, the
// dialect's authentication with key, dialect headers and provider headers.
// It returns u with any query authentication added, and the token exchange
// still to complete for service_account and client_credentials.
func authorize(fam family, d *config.CDialect, prov *config.CProvider, key, u string, fh http.Header) (http.Header, string, *tokenRequest, error) {
	h := http.Header{}
	for k, vs := range fh {
		h[k] = vs
	}
	auth := fam.auth()
	if d != nil && d.Auth != nil {
		auth = *d.Auth
	}
	switch auth.Type {
	case "bearer":
		h.Set("Authorization", "Bearer "+key)
	case "header":
		h.Set(auth.Name, auth.Prefix+key)
	case "basic":
		h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(key)))
	case "query":
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u += sep + url.QueryEscape(auth.Name) + "=" + url.QueryEscape(auth.Prefix+key)
	}
	var tok *tokenRequest
	if auth.Exchanges() || auth.Type == config.AuthSigV4 {
		var err error
		if tok, err = newTokenRequest(auth, prov.Vars, key); err != nil {
			return nil, "", nil, err
		}
	}
	if d != nil {
		for k, v := range d.Headers {
			val, err := mapping.Template(v, prov.Vars)
			if err != nil {
				return nil, "", nil, err
			}
			h.Set(k, val)
		}
	}
	for k, v := range prov.Spec.Headers {
		h.Set(k, v)
	}
	return h, u, tok, nil
}

// maxRuleBody bounds the body text error rules see.
const maxRuleBody = 64 << 10

// applyRules evaluates the dialect's error rules; ok reports a match.
// success selects rules marked on_2xx for 2xx bodies.
func applyRules(d *config.CDialect, status int, h http.Header, body []byte, stream, success bool) (Result, bool) {
	if d == nil || len(d.Errors) == 0 {
		return Result{}, false
	}
	if len(body) > maxRuleBody {
		body = body[:maxRuleBody]
	}
	vars := mappingResponse(status, h, body, stream)
	for _, rule := range d.Errors {
		if success && !rule.On2xx {
			continue
		}
		match, err := rule.When.EvalResponse(vars)
		if err != nil || !match {
			continue
		}
		r := Result{Class: rule.Class, Status: status, Detail: rule.Detail, KeyCooldown: rule.KeyCooldown}
		if r.Detail == "" {
			r.Detail = "dialect_rule"
		}
		if rule.RetryAfterHeader != "" {
			r.RetryAfter = parseRetryAfter(h.Get(rule.RetryAfterHeader))
		} else if r.Class == outcome.Overloaded {
			r.RetryAfter = parseRetryAfter(h.Get("Retry-After"))
		}
		return r, true
	}
	return Result{}, false
}

func mappingResponse(status int, h http.Header, body []byte, stream bool) mapping.ResponseVars {
	return mapping.ResponseVars{Status: status, Body: string(body), Header: mapping.LowerHeader(h), Stream: stream}
}

func usageFrom(d *config.CDialect, data []byte, cur Usage) Usage {
	obj, err := mapping.DecodeObject(data)
	if err != nil {
		return cur
	}
	return usageAt(obj, d.UsageIn, d.UsageOut, d.UsageCached, cur)
}

// usageAt reads token counts at in and out (either may be nil) from a
// document decoded with json.Number.
func usageAt(obj any, in, out, cached mapping.Path, cur Usage) Usage {
	num := func(p mapping.Path) (int, bool) {
		if p == nil {
			return 0, false
		}
		v, ok := p.Get(obj)
		if !ok {
			return 0, false
		}
		switch x := v.(type) {
		case json.Number:
			n, err := strconv.Atoi(x.String())
			return n, err == nil
		case string:
			n, err := strconv.Atoi(x)
			return n, err == nil
		}
		return 0, false
	}
	if n, ok := num(in); ok {
		cur.Input = n
	}
	if n, ok := num(out); ok {
		cur.Output = n
	}
	if n, ok := num(cached); ok {
		cur.CachedInput = n
	}
	return cur
}

// lowerSchema returns req with its response schema lowered; req itself is
// not modified (the original schema still checks the output).
func lowerSchema(req *request.Request, l *schema.Lowering) (*request.Request, error) {
	raw := req.OutputSchema()
	if raw == nil {
		return req, nil
	}
	lowered, err := l.Lower(raw)
	if err != nil {
		return nil, err
	}
	var rf map[string]json.RawMessage
	var js map[string]json.RawMessage
	if err := json.Unmarshal(req.Body["response_format"], &rf); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(rf["json_schema"], &js); err != nil {
		return nil, err
	}
	js["schema"] = lowered
	if rf["json_schema"], err = json.Marshal(js); err != nil {
		return nil, err
	}
	out := *req
	out.Body = make(map[string]json.RawMessage, len(req.Body))
	for k, v := range req.Body {
		out.Body[k] = v
	}
	if out.Body["response_format"], err = json.Marshal(rf); err != nil {
		return nil, err
	}
	return &out, nil
}
