package dialect

import (
	"bytes"
	"encoding/json"
	"regexp"

	"github.com/ZevZev-AI/zevroute/internal/mapping"
)

// withModel sets the top-level model of a JSON object body; anything else
// is returned unchanged.
func withModel(body []byte, model string) []byte {
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil || obj == nil {
		return body
	}
	if _, ok := obj["model"]; !ok {
		return body
	}
	obj["model"], _ = json.Marshal(model)
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// modelStream rewrites the model of each chunk a translator emits.
type modelStream struct {
	translator
	model string
}

func (m *modelStream) event(ev sseEvent) ([][]byte, *Result, bool) {
	frames, fail, done := m.translator.event(ev)
	return m.rewrite(frames), fail, done
}

func (m *modelStream) finish() ([][]byte, bool) {
	frames, ok := m.translator.finish()
	return m.rewrite(frames), ok
}

// usage keeps the wrapped translator's own counts visible.
func (m *modelStream) usage() Usage {
	if ur, ok := m.translator.(usageReporter); ok {
		return ur.usage()
	}
	return Usage{}
}

var dataPrefix = []byte("data: ")

func (m *modelStream) rewrite(frames [][]byte) [][]byte {
	for i, f := range frames {
		payload, ok := bytes.CutPrefix(f, dataPrefix)
		if !ok {
			continue
		}
		payload = bytes.TrimRight(payload, "\n")
		if len(payload) == 0 || payload[0] != '{' {
			continue
		}
		if out := withModel(payload, m.model); !bytes.Equal(out, payload) {
			frames[i] = append(append(append([]byte(nil), dataPrefix...), out...), '\n', '\n')
		}
	}
	return frames
}

var trafficValue = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/ -]{0,63}$`)

// safeTraffic keeps an upstream traffic type that is a short token.
func safeTraffic(v string) string {
	if trafficValue.MatchString(v) {
		return v
	}
	return ""
}

// trafficAt reads the traffic type at p in an upstream body.
func trafficAt(data []byte, p mapping.Path) string {
	if len(p) > 0 && p[len(p)-1].Key != "" && !bytes.Contains(data, []byte(`"`+p[len(p)-1].Key+`"`)) {
		return "" // cheap check before decoding the whole body
	}
	obj, err := mapping.DecodeObject(data)
	if err != nil {
		return ""
	}
	v, ok := p.Get(obj)
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return safeTraffic(s)
}
