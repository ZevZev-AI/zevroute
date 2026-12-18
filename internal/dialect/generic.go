package dialect

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/mapping"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
)

// genericFamily speaks any "JSON in, JSON out" HTTP API (design §2.8): the
// upstream body starts empty and the dialect's request operations build it
// from the neutral request view ($.zr_input); the answer is read through
// the dialect's response paths. It does not stream and has no embeddings.
type genericFamily struct{ d *config.CDialect }

// inputView is the neutral request generic_json dialects copy from.
func inputView(call Call) (map[string]any, error) {
	req, err := decodeRequest(call.Req)
	if err != nil {
		return nil, err
	}
	var system []string
	var transcript []string
	prompt := ""
	for _, m := range req.Messages {
		t := text(m.Content)
		switch m.Role {
		case "system", "developer":
			system = append(system, t)
			continue
		case "user":
			prompt = t
		}
		transcript = append(transcript, m.Role+": "+t)
	}
	view := map[string]any{
		"model":  call.Model,
		"system": strings.Join(system, "\n\n"),
		"prompt": prompt,
		"text":   strings.Join(transcript, "\n"),
		"json":   false,
	}
	if raw, ok := call.Req.Body["messages"]; ok {
		var msgs any
		if err := json.Unmarshal(raw, &msgs); err == nil {
			view["messages"] = msgs
		}
	}
	if n, ok := req.maxTokens(); ok {
		view["max_tokens"] = n
	}
	if req.Temperature != nil {
		view["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		view["top_p"] = *req.TopP
	}
	if stops := req.stops(); len(stops) > 0 {
		view["stop"] = stops
	}
	if ok, _ := req.wantsJSON(); ok {
		view["json"] = true
	}
	if len(req.Tools) > 0 {
		return nil, fmt.Errorf("generic_json does not carry tools")
	}
	// A round trip gives the view the shapes mapping paths expect.
	data, _ := json.Marshal(view)
	var out map[string]any
	d := json.NewDecoder(strings.NewReader(string(data)))
	d.UseNumber()
	if err := d.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func (genericFamily) build(_ Call, stream bool) (string, []byte, http.Header, error) {
	if stream {
		return "", nil, nil, fmt.Errorf("generic_json does not stream")
	}
	return "", []byte("{}"), http.Header{}, nil
}

func (genericFamily) auth() config.DialectAuth { return config.DialectAuth{Type: "bearer"} }

func (genericFamily) classify(status int, h http.Header, body []byte) Result {
	return classifyStatus(status, h, string(body))
}

func (g genericFamily) normalize(data []byte, model string) ([]byte, Result) {
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, Result{Class: outcome.InvalidOutput, Detail: "malformed_json"}
	}
	if g.d == nil || g.d.RespText == nil {
		return nil, Result{Class: outcome.InvalidOutput, Detail: "no_text_path"}
	}
	vals := g.d.RespText.All(doc)
	var parts []string
	for _, v := range vals {
		s, ok := v.(string)
		if !ok {
			return nil, Result{Class: outcome.InvalidOutput, Detail: "text_not_string"}
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		var e struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && len(e.Error) > 0 && string(e.Error) != "null" {
			if hasAny(string(e.Error), contentFilterHints) {
				return nil, Result{Class: outcome.ContentFiltered, Detail: "embedded_error"}
			}
			return nil, Result{Class: outcome.Unavailable, Detail: "embedded_error"}
		}
		return nil, Result{Class: outcome.InvalidOutput, Detail: "no_text"}
	}
	finish := "stop"
	if g.d.RespFinish != nil {
		if v, ok := g.d.RespFinish.Get(doc); ok {
			if k, ok := scalarString(v); ok && k != "" {
				finish = k
				if m, ok := g.d.FinishMap[k]; ok {
					finish = m
				}
			}
		}
	}
	u := usageFrom(g.d, data, Usage{})
	return completionJSON("", model, strings.Join(parts, ""), nil, finish, u.Input, u.Output), Result{Class: outcome.OK}
}

func scalarString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case float64, json.Number, bool:
		return fmt.Sprint(x), true
	}
	return "", false
}

func (genericFamily) newStream(string) translator { return nil }

// applyGeneric runs the dialect operations on an empty body with the
// neutral view as $.zr_input.
func applyGeneric(call Call, d *config.CDialect, in mapping.Input) ([]byte, error) {
	view, err := inputView(call)
	if err != nil {
		return nil, err
	}
	in.Request = view
	body := map[string]any{}
	if err := d.Ops.Apply(body, in); err != nil {
		return nil, fmt.Errorf("dialect %s: %w", d.Name, err)
	}
	return json.Marshal(body)
}
