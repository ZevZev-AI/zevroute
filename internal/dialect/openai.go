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
	if call.Req.Features.PartMIME {
		// mime_type is a gateway extension the upstream does not know.
		msgs, err := stripPartMIME(out["messages"])
		if err != nil {
			return "", nil, nil, err
		}
		out["messages"] = msgs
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

// stripPartMIME removes mime_type from media content parts.
func stripPartMIME(raw json.RawMessage) (json.RawMessage, error) {
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return nil, err
	}
	for _, m := range msgs {
		c := m["content"]
		if len(c) == 0 || c[0] != '[' {
			continue
		}
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(c, &parts); err != nil {
			return nil, err
		}
		for _, p := range parts {
			var typ string
			_ = json.Unmarshal(p["type"], &typ)
			var obj map[string]json.RawMessage
			if (typ == "image_url" || typ == "video_url" || typ == "audio_url") && json.Unmarshal(p[typ], &obj) == nil {
				if _, ok := obj["mime_type"]; ok {
					delete(obj, "mime_type")
					p[typ], _ = json.Marshal(obj)
				}
			}
		}
		m["content"], _ = json.Marshal(parts)
	}
	return json.Marshal(msgs)
}
