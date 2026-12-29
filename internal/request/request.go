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
	// Op is the operation: "chat" (default when empty) or "embeddings".
	Op         string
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
	// PartMIME marks requests whose media parts carry mime_type, which the
	// gateway reads and removes before OpenAI-family upstreams.
	PartMIME bool
	// Media counts content parts by modality (image, audio, video, file)
	// and Messages the messages, for integrity rules.
	Media    map[string]int
	Messages int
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
	// Embed is set for embedding requests.
	Embed *Embed
}

// OutputSchema returns the JSON Schema of response_format json_schema, or
// nil when the request gives none.
func (r *Request) OutputSchema() json.RawMessage {
	raw, ok := r.Body["response_format"]
	if !ok {
		return nil
	}
	var rf struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if json.Unmarshal(raw, &rf) != nil || rf.Type != "json_schema" || rf.JSONSchema == nil {
		return nil
	}
	if s := rf.JSONSchema.Schema; len(s) > 0 && string(s) != "null" {
		return s
	}
	return nil
}

// OpEmbeddings marks an embedding request.
const OpEmbeddings = "embeddings"

// Embed is an embedding request's input.
type Embed struct {
	// Texts are the inputs when they are strings; nil for token arrays.
	Texts []string
	// Count is the number of inputs (embeddings the answer must hold).
	Count int
	// Dimensions is the requested output size (0: the model's).
	Dimensions int
	// Base64 asks for base64-encoded float32 vectors.
	Base64 bool
}

// MaxEmbedInputs bounds the inputs of one embedding request.
const MaxEmbedInputs = 2048

// ParseEmbeddings validates an OpenAI-compatible embeddings body.
func ParseEmbeddings(data []byte) (*Request, error) {
	var body map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil || body == nil {
		return nil, invalid("body must be a JSON object")
	}
	r := &Request{Body: body, Embed: &Embed{}, Features: Features{Op: OpEmbeddings, Modalities: map[string]bool{"text": true}, Native: map[string]string{}}}
	f := &r.Features
	if raw, ok := body["model"]; ok {
		if err := json.Unmarshal(raw, &f.Model); err != nil {
			return nil, invalid("model must be a string")
		}
		f.Model = NormalizeModel(f.Model)
	}
	if raw, ok := body["stream"]; ok && string(raw) != "null" && string(raw) != "false" {
		return nil, invalid("embeddings do not stream")
	}
	raw := body["input"]
	var one string
	var many []string
	var tokens []json.RawMessage
	switch {
	case len(raw) == 0:
		return nil, invalid("input is required")
	case json.Unmarshal(raw, &one) == nil:
		r.Embed.Texts, r.Embed.Count = []string{one}, 1
	case json.Unmarshal(raw, &many) == nil:
		r.Embed.Texts, r.Embed.Count = many, len(many)
	case json.Unmarshal(raw, &tokens) == nil && len(tokens) > 0:
		// One token array, or a list of them.
		var ints []int
		if json.Unmarshal(raw, &ints) == nil {
			r.Embed.Count = 1
		} else {
			var lists [][]int
			if json.Unmarshal(raw, &lists) != nil {
				return nil, invalid("input must be a string, a list of strings or token arrays")
			}
			r.Embed.Count = len(lists)
		}
	default:
		return nil, invalid("input must be a string, a list of strings or token arrays")
	}
	if r.Embed.Count == 0 || r.Embed.Count > MaxEmbedInputs {
		return nil, invalid("input must hold 1-%d items", MaxEmbedInputs)
	}
	for _, t := range r.Embed.Texts {
		if t == "" {
			return nil, invalid("input strings must be non-empty")
		}
	}
	if raw, ok := body["dimensions"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &r.Embed.Dimensions); err != nil || r.Embed.Dimensions <= 0 {
			return nil, invalid("dimensions must be a positive integer")
		}
	}
	if raw, ok := body["encoding_format"]; ok && string(raw) != "null" {
		var enc string
		if json.Unmarshal(raw, &enc) != nil || (enc != "float" && enc != "base64") {
			return nil, invalid("encoding_format must be float or base64")
		}
		r.Embed.Base64 = enc == "base64"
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

// validMIME accepts a bare type/subtype such as image/webp.
func validMIME(s string) bool {
	t, sub, ok := strings.Cut(s, "/")
	if !ok || t == "" || sub == "" || len(s) > 127 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/+.-_", c)) {
			return false
		}
	}
	return strings.Count(s, "/") == 1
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
	f.Messages = len(messages)
	for _, m := range messages {
		if len(m.Content) == 0 || m.Content[0] != '[' {
			continue
		}
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			return nil, invalid("message content parts are malformed")
		}
		for _, raw := range parts {
			var p struct{ Type string }
			_ = json.Unmarshal(raw["type"], &p.Type)
			switch p.Type {
			case "image_url", "video_url", "audio_url":
				var obj struct {
					MIME *string `json:"mime_type"`
				}
				if json.Unmarshal(raw[p.Type], &obj) == nil && obj.MIME != nil {
					if !validMIME(*obj.MIME) {
						return nil, invalid("%s.mime_type must be a type/subtype media type", p.Type)
					}
					f.PartMIME = true
				}
			}
			mod := ""
			switch p.Type {
			case "image_url", "image":
				mod = "image"
			case "input_audio", "audio", "audio_url":
				mod = "audio"
			case "video_url", "video":
				mod = "video"
			case "file":
				mod = "file"
			}
			if mod != "" {
				f.Modalities[mod] = true
				if f.Media == nil {
					f.Media = map[string]int{}
				}
				f.Media[mod]++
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
