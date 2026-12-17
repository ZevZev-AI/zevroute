// Package request parses an OpenAI-compatible chat request and extracts the
// features used for scene rules and target eligibility.
package request

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// NativeField carries provider-native parameters. It is removed from the body
// and forwarded only to targets that declare support for each parameter.
const NativeField = "zr_native"

// CachePrefixField tells the context cache how many leading non-system
// messages are static (scene context_cache key system_and_prefix). It is
// removed from the body.
const CachePrefixField = "zr_cache_prefix"

// Features are extracted once per request.
type Features struct {
	Model      string
	Caller     string
	Scene      string
	RequestID  string
	RouteKey   string
	Modalities map[string]bool
	Stream     bool
	JSON       bool
	Tools      bool
	Native     map[string]string
	// CachePrefix is the request's zr_cache_prefix.
	CachePrefix int
}

// ModalityList returns modalities sorted, for traces.
func (f Features) ModalityList() []string {
	out := make([]string, 0, len(f.Modalities))
	for m := range f.Modalities {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// Request is the parsed body plus features.
type Request struct {
	Body     map[string]json.RawMessage
	Native   map[string]json.RawMessage
	Features Features
}

// ErrInvalid marks a caller error.
var ErrInvalid = errors.New("invalid request")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Parse validates the body and extracts features.
func Parse(data []byte) (*Request, error) {
	var body map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil || body == nil {
		return nil, invalid("body must be a JSON object")
	}
	r := &Request{Body: body, Features: Features{Modalities: map[string]bool{"text": true}, Native: map[string]string{}}}
	f := &r.Features

	if raw, ok := body["model"]; ok {
		if err := json.Unmarshal(raw, &f.Model); err != nil {
			return nil, invalid("model must be a string")
		}
		f.Model = NormalizeModel(f.Model)
	}
	if raw, ok := body["stream"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &f.Stream); err != nil {
			return nil, invalid("stream must be a boolean")
		}
	}
	var messages []struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(body["messages"], &messages); err != nil || len(messages) == 0 {
		return nil, invalid("messages must be a non-empty array")
	}
	for _, m := range messages {
		if len(m.Content) == 0 || m.Content[0] != '[' {
			continue
		}
		var parts []struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			return nil, invalid("message content parts are malformed")
		}
		for _, p := range parts {
			switch p.Type {
			case "image_url", "image":
				f.Modalities["image"] = true
			case "input_audio", "audio", "audio_url":
				f.Modalities["audio"] = true
			case "video_url", "video":
				f.Modalities["video"] = true
			case "file":
				f.Modalities["file"] = true
			}
		}
	}
	if raw, ok := body["response_format"]; ok {
		var rf struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &rf) == nil && (rf.Type == "json_object" || rf.Type == "json_schema") {
			f.JSON = true
		}
	}
	if raw, ok := body["tools"]; ok {
		var tools []json.RawMessage
		if json.Unmarshal(raw, &tools) == nil && len(tools) > 0 {
			f.Tools = true
		}
	}
	if raw, ok := body[CachePrefixField]; ok {
		delete(body, CachePrefixField)
		if err := json.Unmarshal(raw, &f.CachePrefix); err != nil || f.CachePrefix < 0 {
			return nil, invalid("%s must be a non-negative integer", CachePrefixField)
		}
	}
	if raw, ok := body[NativeField]; ok {
		delete(body, NativeField)
		if err := json.Unmarshal(raw, &r.Native); err != nil {
			return nil, invalid("%s must be an object", NativeField)
		}
		for k, v := range r.Native {
			f.Native[k] = scalar(v)
		}
	}
	return r, nil
}

// NormalizeModel lower-cases and strips common namespace prefixes.
func NormalizeModel(m string) string {
	m = strings.ToLower(strings.TrimSpace(m))
	if i := strings.LastIndex(m, "models/"); i >= 0 {
		m = m[i+len("models/"):]
	}
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	return m
}

func scalar(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return strconv.FormatBool(b)
	}
	return string(raw)
}
