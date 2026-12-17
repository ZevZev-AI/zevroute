package dialect

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

// Plugin hook documents (see package plugin for the ABI).
type (
	pluginRequest struct {
		Method     string            `json:"method"`
		URL        string            `json:"url"`
		Headers    map[string]string `json:"headers"`
		Body       string            `json:"body"`
		Model      string            `json:"model,omitempty"`
		Stream     bool              `json:"stream,omitempty"`
		Credential string            `json:"credential,omitempty"`
		Time       string            `json:"time,omitempty"`
	}
	pluginRequestOut struct {
		URL     *string           `json:"url"`
		Headers map[string]string `json:"headers"`
		Body    *string           `json:"body"`
	}
	pluginResponse struct {
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
		Stream  bool              `json:"stream,omitempty"`
		Event   string            `json:"event,omitempty"`
		// OK is set when classify_error sees a 2xx response (to recognise
		// errors wrapped in a success status).
		OK bool `json:"ok,omitempty"`
	}
	pluginResponseOut struct {
		Body *string `json:"body"`
		Drop bool    `json:"drop"`
	}
	pluginClassOut struct {
		Class        string `json:"class"`
		Detail       string `json:"detail"`
		RetryAfterMS int64  `json:"retry_after_ms"`
	}
)

// PluginHost runs dialect plugins (implemented by package plugin).
type PluginHost interface {
	Has(p *config.CPlugin, hook string) bool
	Call(ctx context.Context, p *config.CPlugin, hook string, in, out any) (bool, error)
}

func flat(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out
}

func unflat(m map[string]string) http.Header {
	h := make(http.Header, len(m))
	for k, v := range m {
		h.Set(k, v)
	}
	return h
}

func (c *Client) plugin(d *config.CDialect, hook string) *config.CPlugin {
	if c.Plugins == nil || d == nil || d.Plugin == nil || !c.Plugins.Has(d.Plugin, hook) {
		return nil
	}
	return d.Plugin
}

// pluginRequestHooks runs transform_request then sign on the rendered
// request. Errors mean nothing was sent.
func (c *Client) pluginRequestHooks(ctx context.Context, rd *Rendered, call Call, stream bool) error {
	apply := func(out pluginRequestOut) error {
		if out.URL != nil {
			u, err := url.Parse(*out.URL)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				return errBadPluginURL
			}
			rd.URL = *out.URL
		}
		if out.Headers != nil {
			rd.Header = unflat(out.Headers)
		}
		if out.Body != nil {
			rd.Body = []byte(*out.Body)
		}
		return nil
	}
	if p := c.plugin(rd.dialect, "transform_request"); p != nil {
		var out pluginRequestOut
		in := pluginRequest{Method: http.MethodPost, URL: rd.URL, Headers: flat(rd.Header), Body: string(rd.Body), Model: rd.Model, Stream: stream}
		if changed, err := c.Plugins.Call(ctx, p, "transform_request", in, &out); err != nil {
			return err
		} else if changed {
			if err := apply(out); err != nil {
				return err
			}
		}
	}
	if p := c.plugin(rd.dialect, "sign"); p != nil {
		var out pluginRequestOut
		in := pluginRequest{Method: http.MethodPost, URL: rd.URL, Headers: flat(rd.Header), Body: string(rd.Body), Model: rd.Model,
			Stream: stream, Credential: call.Key.Value, Time: time.Now().UTC().Format(time.RFC3339)}
		if changed, err := c.Plugins.Call(ctx, p, "sign", in, &out); err != nil {
			return err
		} else if changed {
			out.Body = nil // signing does not change the body
			if err := apply(out); err != nil {
				return err
			}
		}
	}
	return nil
}

type pluginError string

func (e pluginError) Error() string { return string(e) }

const errBadPluginURL = pluginError("plugin returned an invalid url")

// pluginClassify asks classify_error about a response. ok is false when
// the plugin has no opinion (or failed; the usual rules then apply).
func (c *Client) pluginClassify(ctx context.Context, d *config.CDialect, status int, h http.Header, body []byte) (Result, bool) {
	p := c.plugin(d, "classify_error")
	if p == nil {
		return Result{}, false
	}
	var out pluginClassOut
	in := pluginResponse{Status: status, Headers: flat(h), Body: string(body), OK: status >= 200 && status <= 299}
	changed, err := c.Plugins.Call(ctx, p, "classify_error", in, &out)
	if err != nil || !changed || out.Class == "" {
		return Result{}, false
	}
	cl := outcome.Class(out.Class)
	if !outcome.Known(cl) || cl == outcome.Skipped || cl == outcome.Cancelled || cl == outcome.StreamBroken {
		return Result{}, false
	}
	if cl == outcome.OK {
		return Result{}, false
	}
	detail := out.Detail
	if detail == "" {
		detail = "plugin"
	}
	return Result{Class: cl, Status: status, Detail: detail, RetryAfter: time.Duration(out.RetryAfterMS) * time.Millisecond}, true
}

// pluginTransform runs transform_response on a buffered body.
func (c *Client) pluginTransform(ctx context.Context, d *config.CDialect, status int, h http.Header, body []byte) ([]byte, error) {
	p := c.plugin(d, "transform_response")
	if p == nil {
		return body, nil
	}
	var out pluginResponseOut
	changed, err := c.Plugins.Call(ctx, p, "transform_response", pluginResponse{Status: status, Headers: flat(h), Body: string(body)}, &out)
	if err != nil || !changed || out.Body == nil {
		return body, err
	}
	return []byte(*out.Body), nil
}

// pluginStream runs transform_response on each upstream event.
type pluginStream struct {
	translator
	c       *Client
	ctx     context.Context
	p       *config.CPlugin
	headers map[string]string
}

func (s *pluginStream) event(ev sseEvent) ([][]byte, *Result, bool) {
	var out pluginResponseOut
	in := pluginResponse{Status: http.StatusOK, Headers: s.headers, Body: string(ev.data), Stream: true, Event: ev.name}
	changed, err := s.c.Plugins.Call(s.ctx, s.p, "transform_response", in, &out)
	if err != nil {
		return nil, &Result{Class: outcome.InvalidOutput, Detail: "plugin: " + err.Error()}, false
	}
	if changed {
		if out.Drop {
			return nil, nil, false
		}
		if out.Body != nil {
			ev.data = []byte(*out.Body)
		}
	}
	return s.translator.event(ev)
}
