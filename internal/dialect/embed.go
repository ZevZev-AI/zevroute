package dialect

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/request"
)

// embedder is implemented by families that serve embeddings. Callers speak
// OpenAI /v1/embeddings; the answer is always an OpenAI embedding list.
type embedder interface {
	// buildEmbed returns the URL path (appended to base_url) and body.
	buildEmbed(call Call) (path string, body []byte, err error)
	// normalizeEmbed converts a 2xx body into an OpenAI embedding list
	// holding want vectors.
	normalizeEmbed(data []byte, model string, in *request.Embed) ([]byte, Result)
}

func isEmbed(call Call) bool { return call.Req.Features.Op == request.OpEmbeddings }

// oaEmbedding is one vector of an OpenAI embedding list: floats, or a
// base64 string of little-endian float32 when encoding_format is base64.
type oaEmbedding struct {
	Object    string          `json:"object"`
	Index     int             `json:"index"`
	Embedding json.RawMessage `json:"embedding"`
}

type oaEmbedList struct {
	Object string        `json:"object"`
	Data   []oaEmbedding `json:"data"`
	Model  string        `json:"model"`
	Usage  *struct {
		Prompt int `json:"prompt_tokens"`
		Total  int `json:"total_tokens"`
	} `json:"usage,omitempty"`
}

// checkEmbeddings verifies the list holds one non-empty vector per input,
// each index once.
func checkEmbeddings(data []oaEmbedding, in *request.Embed) Result {
	if len(data) != in.Count {
		return Result{Class: outcome.InvalidOutput, Detail: fmt.Sprintf("embedding_count %d != %d", len(data), in.Count)}
	}
	seen := make([]bool, in.Count)
	for _, e := range data {
		if e.Index < 0 || e.Index >= in.Count || seen[e.Index] {
			return Result{Class: outcome.InvalidOutput, Detail: "embedding_index"}
		}
		seen[e.Index] = true
		if !nonEmptyVector(e.Embedding) {
			return Result{Class: outcome.InvalidOutput, Detail: "embedding_empty"}
		}
		if in.Dimensions > 0 {
			if n := vectorLen(e.Embedding); n >= 0 && n != in.Dimensions {
				return Result{Class: outcome.InvalidOutput, Detail: fmt.Sprintf("embedding_dimensions %d != %d", n, in.Dimensions)}
			}
		}
	}
	return Result{Class: outcome.OK}
}

func nonEmptyVector(raw json.RawMessage) bool {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s != ""
	}
	var f []float64
	return json.Unmarshal(raw, &f) == nil && len(f) > 0
}

// vectorLen is the number of components (-1 when unknown).
func vectorLen(raw json.RawMessage) int {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil || len(b)%4 != 0 {
			return -1
		}
		return len(b) / 4
	}
	var f []float64
	if json.Unmarshal(raw, &f) == nil {
		return len(f)
	}
	return -1
}

// encodeVector renders floats as the caller asked.
func encodeVector(v []float64, b64 bool) json.RawMessage {
	if !b64 {
		raw, _ := json.Marshal(v)
		return raw
	}
	buf := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(buf[4*i:], math.Float32bits(float32(x)))
	}
	raw, _ := json.Marshal(base64.StdEncoding.EncodeToString(buf))
	return raw
}

func embedList(model string, vectors [][]float64, in *request.Embed, tokens int) []byte {
	out := oaEmbedList{Object: "list", Model: model, Data: make([]oaEmbedding, len(vectors))}
	for i, v := range vectors {
		out.Data[i] = oaEmbedding{Object: "embedding", Index: i, Embedding: encodeVector(v, in.Base64)}
	}
	if tokens > 0 {
		out.Usage = &struct {
			Prompt int `json:"prompt_tokens"`
			Total  int `json:"total_tokens"`
		}{tokens, tokens}
	}
	data, _ := json.Marshal(out)
	return data
}

// OpenAI-compatible upstreams take the request as is.
func (openaiFamily) buildEmbed(call Call) (string, []byte, error) {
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
	return "/embeddings", body, err
}

func (openaiFamily) normalizeEmbed(data []byte, _ string, in *request.Embed) ([]byte, Result) {
	var l oaEmbedList
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, Result{Class: outcome.InvalidOutput, Detail: "malformed_json"}
	}
	if len(l.Data) == 0 {
		var e struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && len(e.Error) > 0 && string(e.Error) != "null" {
			return nil, Result{Class: outcome.Unavailable, Detail: "embedded_error"}
		}
	}
	r := checkEmbeddings(l.Data, in)
	if l.Usage != nil {
		r.Usage.Input = l.Usage.Prompt
	}
	return data, r
}

// Gemini serves embeddings through batchEmbedContents, text only; on the
// cloud platform (embeddings_format: predict) through :predict.
func (geminiFamily) buildEmbed(call Call) (string, []byte, error) {
	in := call.Req.Embed
	if in.Texts == nil {
		return "", nil, fmt.Errorf("gemini embeddings need text input, not token arrays")
	}
	native := func(set func(k string, v json.RawMessage)) {
		for _, k := range []string{"task_type", "title"} {
			if v, ok := call.Req.Native[k]; ok && call.Target.AllowsNative(k, call.Req.Features.Native[k]) {
				set(k, v)
			}
		}
	}
	if d := call.Target.Provider.Dialect; d != nil && d.EmbedFormat == config.EmbedPredict {
		instances := make([]map[string]any, len(in.Texts))
		for i, t := range in.Texts {
			inst := map[string]any{"content": t}
			native(func(k string, v json.RawMessage) { inst[k] = v })
			instances[i] = inst
		}
		body := map[string]any{"instances": instances}
		if in.Dimensions > 0 {
			body["parameters"] = map[string]any{"outputDimensionality": in.Dimensions}
		}
		data, err := json.Marshal(body)
		return "/models/" + escapeModel(call.Model) + ":predict", data, err
	}
	reqs := make([]map[string]any, len(in.Texts))
	for i, t := range in.Texts {
		r := map[string]any{
			"model":   "models/" + call.Model,
			"content": map[string]any{"parts": []gmPart{{"text": t}}},
		}
		if in.Dimensions > 0 {
			r["outputDimensionality"] = in.Dimensions
		}
		native(func(k string, v json.RawMessage) {
			r[map[string]string{"task_type": "taskType", "title": "title"}[k]] = v
		})
		reqs[i] = r
	}
	body, err := json.Marshal(map[string]any{"requests": reqs})
	return "/models/" + escapeModel(call.Model) + ":batchEmbedContents", body, err
}

func (geminiFamily) normalizeEmbed(data []byte, model string, in *request.Embed) ([]byte, Result) {
	var r struct {
		Embeddings []struct {
			Values []float64 `json:"values"`
		} `json:"embeddings"`
		// Predictions answer :predict.
		Predictions []struct {
			Embeddings struct {
				Values     []float64 `json:"values"`
				Statistics struct {
					TokenCount float64 `json:"token_count"`
				} `json:"statistics"`
			} `json:"embeddings"`
		} `json:"predictions"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, Result{Class: outcome.InvalidOutput, Detail: "malformed_json"}
	}
	if len(r.Embeddings) == 0 && len(r.Predictions) == 0 && len(r.Error) > 0 && string(r.Error) != "null" {
		return nil, Result{Class: outcome.Unavailable, Detail: "embedded_error"}
	}
	var vectors [][]float64
	tokens := 0
	for _, e := range r.Embeddings {
		vectors = append(vectors, e.Values)
	}
	for _, p := range r.Predictions {
		vectors = append(vectors, p.Embeddings.Values)
		tokens += int(p.Embeddings.Statistics.TokenCount)
	}
	out := embedList(model, vectors, in, tokens)
	var l oaEmbedList
	_ = json.Unmarshal(out, &l)
	res := checkEmbeddings(l.Data, in)
	res.Usage.Input = tokens
	return out, res
}
