package preprocess

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

// ErrTooLarge means trimming cannot bring a request within its budget
// without dropping the messages it must keep.
var ErrTooLarge = errors.New("request exceeds the trim budget")

// ApplyText runs a text preprocessor (redaction, then trimming) and returns
// a copy of req; req itself is never modified. It needs no runtime state,
// so shadow calls apply it too.
func ApplyText(p *config.CPreprocessor, req *request.Request) (*request.Request, error) {
	raw, ok := req.Body["messages"]
	if !ok {
		return req, nil
	}
	var msgs []map[string]any
	if err := decodeNumbers(raw, &msgs); err != nil {
		return nil, fmt.Errorf("messages: %w", err)
	}
	if len(p.Redactors) > 0 {
		for _, m := range msgs {
			role, _ := m["role"].(string)
			if p.RedactRoles[role] {
				redactMessage(p, m)
			}
		}
	}
	if p.TrimMax > 0 {
		var err error
		if msgs, err = trim(msgs, p.TrimMax, p.TrimKeep); err != nil {
			return nil, err
		}
	}
	out, err := marshalRaw(msgs)
	if err != nil {
		return nil, err
	}
	body := make(map[string]json.RawMessage, len(req.Body))
	for k, v := range req.Body {
		body[k] = v
	}
	body["messages"] = out
	cp := *req
	cp.Body = body
	return &cp, nil
}

// ApplyTextSteps runs only the text steps of a target's preprocessing; the
// shadow path uses it so redaction holds for shadow calls as well.
func ApplyTextSteps(tp *config.CTargetPreprocess, req *request.Request) (*request.Request, error) {
	if tp == nil {
		return req, nil
	}
	var err error
	for _, st := range tp.Steps {
		if st.Spec.Kind != config.KindText {
			continue
		}
		if req, err = ApplyText(st, req); err != nil {
			return nil, err
		}
	}
	return req, nil
}

func decodeNumbers(raw []byte, v any) error {
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	return d.Decode(v)
}

// Redact masks s with p's rules.
func Redact(p *config.CPreprocessor, s string) string {
	for _, r := range p.Redactors {
		repl := strings.ReplaceAll(p.Replacement, "{name}", r.Name)
		s = r.Re.ReplaceAllStringFunc(s, func(m string) string {
			if r.Valid != nil && !r.Valid(m) {
				return m
			}
			return repl
		})
	}
	return s
}

func redactMessage(p *config.CPreprocessor, m map[string]any) {
	switch c := m["content"].(type) {
	case string:
		m["content"] = Redact(p, c)
	case []any:
		for _, part := range c {
			if pm, ok := part.(map[string]any); ok {
				if t, ok := pm["text"].(string); ok {
					pm["text"] = Redact(p, t)
				}
			}
		}
	}
	if calls, ok := m["tool_calls"].([]any); ok {
		for _, call := range calls {
			if cm, ok := call.(map[string]any); ok {
				if fn, ok := cm["function"].(map[string]any); ok {
					if args, ok := fn["arguments"].(string); ok {
						fn["arguments"] = Redact(p, args)
					}
				}
			}
		}
	}
}

// size is the text a message carries, in characters.
func size(m map[string]any) int {
	n := 0
	switch c := m["content"].(type) {
	case string:
		n += utf8.RuneCountInString(c)
	case []any:
		for _, part := range c {
			if pm, ok := part.(map[string]any); ok {
				if t, ok := pm["text"].(string); ok {
					n += utf8.RuneCountInString(t)
				}
			}
		}
	}
	if calls, ok := m["tool_calls"].([]any); ok {
		raw, _ := json.Marshal(calls)
		n += utf8.RuneCount(raw)
	}
	return n
}

// trim drops the oldest conversation messages until the text fits max.
// System messages and the last keep conversation messages stay; a dropped
// assistant turn takes its tool results with it, and the kept history
// starts at a user message.
func trim(msgs []map[string]any, max, keep int) ([]map[string]any, error) {
	total := 0
	for _, m := range msgs {
		total += size(m)
	}
	if total <= max {
		return msgs, nil
	}
	isSystem := func(m map[string]any) bool {
		r, _ := m["role"].(string)
		return r == "system" || r == "developer"
	}
	role := func(m map[string]any) string { r, _ := m["role"].(string); return r }
	var conv []int
	for i, m := range msgs {
		if !isSystem(m) {
			conv = append(conv, i)
		}
	}
	protected := map[int]bool{}
	for k := len(conv) - keep; k < len(conv); k++ {
		if k >= 0 {
			protected[conv[k]] = true
		}
	}
	dropped := map[int]bool{}
	drop := func(i int) {
		dropped[i] = true
		total -= size(msgs[i])
	}
	next := 0 // position in conv of the oldest message still kept
	for total > max {
		for next < len(conv) && dropped[conv[next]] {
			next++
		}
		if next >= len(conv) || protected[conv[next]] {
			return nil, ErrTooLarge
		}
		drop(conv[next])
		next++
		// Tool results belong to the turn just dropped, and the history
		// must not open with an assistant or tool message.
		for next < len(conv) && !protected[conv[next]] && role(msgs[conv[next]]) != "user" {
			drop(conv[next])
			next++
		}
	}
	out := make([]map[string]any, 0, len(msgs)-len(dropped))
	for i, m := range msgs {
		if !dropped[i] {
			out = append(out, m)
		}
	}
	return out, nil
}

// marshalRaw encodes v without HTML escaping, so redaction placeholders
// such as "<email>" reach the upstream as written.
func marshalRaw(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}
