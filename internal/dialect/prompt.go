package dialect

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

// withPrompt returns req with the scene's prompt variant applied to its
// messages. req itself is never modified: it is shared by every attempt, and
// a fallback to another target must see the caller's original prompt.
func withPrompt(req *request.Request, p *config.CPrompt) (*request.Request, error) {
	if p == nil {
		return req, nil
	}
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(req.Body["messages"], &msgs); err != nil {
		return nil, errors.New("prompt variant: messages are malformed")
	}
	var system []string
	rest := make([]map[string]json.RawMessage, 0, len(msgs))
	for _, m := range msgs {
		var role string
		_ = json.Unmarshal(m["role"], &role)
		if role != "system" && role != "developer" {
			rest = append(rest, m)
			continue
		}
		text, ok := plainText(m["content"])
		if !ok {
			return nil, errors.New("prompt variant: system message content must be text")
		}
		system = append(system, text)
	}
	var parts []string
	switch p.Mode {
	case config.PromptPrependSystem:
		parts = append([]string{p.Text}, system...)
	case config.PromptAppendSystem:
		parts = append(system, p.Text)
	default: // replace_system
		parts = []string{p.Text}
	}
	content, _ := json.Marshal(strings.Join(parts, "\n\n"))
	role, _ := json.Marshal("system")
	out := append([]map[string]json.RawMessage{{"role": role, "content": content}}, rest...)
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	body := make(map[string]json.RawMessage, len(req.Body))
	for k, v := range req.Body {
		body[k] = v
	}
	body["messages"] = raw
	cp := *req
	cp.Body = body
	return &cp, nil
}

// plainText reads a message content that is a string or a list of text parts.
func plainText(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return "", false
	}
	var b strings.Builder
	for i, p := range parts {
		if p.Type != "text" {
			return "", false
		}
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(p.Text)
	}
	return b.String(), true
}
