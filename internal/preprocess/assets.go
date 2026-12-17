package preprocess

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/ZevZev-AI/zevroute/internal/request"
)

// mediaParts are the OpenAI content part types whose object carries a url.
var mediaParts = map[string]bool{"image_url": true, "video_url": true, "audio_url": true}

type asset struct {
	msg, part int
	typ       string
	url       string
}

func isData(u string) bool { return strings.HasPrefix(u, "data:") }

func findAssets(req *request.Request) ([]asset, error) {
	var msgs []struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(req.Body["messages"], &msgs); err != nil {
		return nil, errors.New("messages are malformed")
	}
	var out []asset
	for i, m := range msgs {
		if len(m.Content) == 0 || m.Content[0] != '[' {
			continue
		}
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			return nil, errors.New("message content parts are malformed")
		}
		for j, p := range parts {
			var typ string
			_ = json.Unmarshal(p["type"], &typ)
			if !mediaParts[typ] {
				continue
			}
			var obj struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(p[typ], &obj) == nil && obj.URL != "" {
				out = append(out, asset{msg: i, part: j, typ: typ, url: obj.URL})
			}
		}
	}
	return out, nil
}

// rewrite returns a copy of req whose media urls are replaced; other fields
// of each part (e.g. detail) are kept.
func rewrite(req *request.Request, assets []asset, urls []string) (*request.Request, error) {
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(req.Body["messages"], &msgs); err != nil {
		return nil, err
	}
	partsOf := map[int][]map[string]json.RawMessage{}
	for k, a := range assets {
		parts, ok := partsOf[a.msg]
		if !ok {
			if err := json.Unmarshal(msgs[a.msg]["content"], &parts); err != nil {
				return nil, err
			}
			partsOf[a.msg] = parts
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(parts[a.part][a.typ], &obj); err != nil {
			return nil, err
		}
		obj["url"], _ = json.Marshal(urls[k])
		parts[a.part][a.typ], _ = json.Marshal(obj)
	}
	for i, parts := range partsOf {
		msgs[i]["content"], _ = json.Marshal(parts)
	}
	raw, err := json.Marshal(msgs)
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
