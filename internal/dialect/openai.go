package dialect

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

// openaiFamily speaks OpenAI Chat Completions natively: the request passes
// through with the target model and allowed native parameters merged in, and
// the stream is relayed event by event.
type openaiFamily struct{}

func (openaiFamily) build(call Call, stream bool) (string, []byte, http.Header, error) {
	out := make(map[string]json.RawMessage, len(call.Req.Body)+len(call.Req.Native))
	for k, v := range call.Req.Body {
		out[k] = v
	}
	model, _ := json.Marshal(call.Model)
	out["model"] = model
	for k, v := range call.Req.Native {
		if call.Target.AllowsNative(k, call.Req.Features.Native[k]) {
			out[k] = v
		}
	}
	body, err := json.Marshal(out)
	return "/chat/completions", body, http.Header{}, err
}

func (openaiFamily) auth() config.DialectAuth { return config.DialectAuth{Type: "bearer"} }

func (openaiFamily) classify(status int, h http.Header, body []byte) Result {
	return classifyStatus(status, h, string(body))
}

func (openaiFamily) normalize(data []byte, _ string) ([]byte, Result) {
	return data, Result{Class: outcome.OK}
}

func (openaiFamily) newStream(string) translator { return &openaiStream{} }

type openaiStream struct {
	begun bool
}

func (s *openaiStream) event(ev sseEvent) ([][]byte, *Result, bool) {
	payload := bytes.TrimSpace(ev.data)
	if bytes.Equal(payload, []byte("[DONE]")) {
		return [][]byte{doneFrame}, nil, true
	}
	f := append(append([]byte("data: "), payload...), '\n', '\n')
	if s.begun {
		// After commit the stream is relayed verbatim, errors included.
		return [][]byte{f}, nil, false
	}
	var probe struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(payload, &probe) == nil && len(probe.Error) > 0 && string(probe.Error) != "null" {
		r := Result{Class: outcome.Unavailable, Detail: "stream_error_event"}
		if hasAny(string(probe.Error), contentFilterHints) {
			r.Class = outcome.ContentFiltered
		}
		return nil, &r, false
	}
	s.begun = true
	return [][]byte{f}, nil, false
}

// OpenAI-compatible upstreams differ on whether [DONE] is sent; EOF is a
// valid end once the stream has begun.
func (s *openaiStream) finish() ([][]byte, bool) { return nil, true }
func (s *openaiStream) started() bool            { return s.begun }
func (s *openaiStream) filtered() bool           { return false }
