package server_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/pkg/ingress"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

// textCodec is a stand-in for a private format: {"task","input","trace"} in,
// {"ok","text","channel"} or {"ok":false,"errorType","msg"} out.
type textCodec struct{}

func (textCodec) Name() string { return "text-task" }

func (textCodec) Decode(_ *http.Request, body []byte) (ingress.Request, error) {
	var in struct {
		Task  string `json:"task"`
		Input string `json:"input"`
		Trace string `json:"trace"`
	}
	if err := json.Unmarshal(body, &in); err != nil || in.Task == "" {
		return ingress.Request{}, errors.New("task and input are required")
	}
	chat, _ := json.Marshal(map[string]any{"stream": true, "messages": []map[string]string{{"role": "user", "content": in.Input}}})
	return ingress.Request{Body: chat, Scene: in.Task, RequestID: in.Trace}, nil
}

func (textCodec) Encode(w http.ResponseWriter, res ingress.Result) {
	w.Header().Set("Content-Type", "application/json")
	if res.Error != nil {
		kind := "FATAL"
		if res.Error.Retryable {
			kind = "RETRYABLE"
		}
		w.WriteHeader(res.Status)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "errorType": kind, "code": res.Error.Code, "msg": res.Error.Message})
		return
	}
	var c struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	_ = json.Unmarshal(res.Body, &c)
	text := ""
	if len(c.Choices) > 0 {
		text = c.Choices[0].Message.Content
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "text": text, "channel": res.Target, "fallback": res.Fallback, "id": res.RequestID})
}

func init() { ingress.Register(textCodec{}) }

func (h *harness) ingress(codec, body string) (int, map[string]any) {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.url+"/v1/ingress/"+codec, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		h.t.Fatalf("%d %s", resp.StatusCode, data)
	}
	return resp.StatusCode, out
}

func TestIngressCodecRoundTrip(t *testing.T) {
	h := newHarness(t)
	h.mock.Set("m-a", mockupstream.Behavior{Status: 503})
	h.mock.Set("m-b", mockupstream.Behavior{Content: "fine"})
	// The codec asked for stream: true; ingress is always buffered.
	code, out := h.ingress("text-task", `{"task":"basic","input":"hi","trace":"tr-1"}`)
	if code != 200 || out["ok"] != true || out["text"] != "fine" || out["channel"] != "b" || out["fallback"] != true || out["id"] != "tr-1" {
		t.Fatalf("%d %v", code, out)
	}
	if ts := h.ring.Query(telemetryFilter("tr-1")); len(ts) != 1 || ts[0].Stream {
		t.Fatalf("trace = %+v", ts)
	}

	// Gateway errors arrive in the codec's own error shape.
	code, out = h.ingress("text-task", `{"task":"nope","input":"hi"}`)
	if code != 400 || out["errorType"] != "FATAL" || out["code"] != "unknown_scene" {
		t.Fatalf("%d %v", code, out)
	}
	code, out = h.ingress("text-task", `{"input":"hi"}`)
	if code != 400 || out["code"] != "invalid_request" || !strings.Contains(out["msg"].(string), "task and input") {
		t.Fatalf("%d %v", code, out)
	}
	h.mock.Set("m-b", mockupstream.Behavior{Status: 503})
	h.mock.Set("m-c", mockupstream.Behavior{Status: 503})
	code, out = h.ingress("text-task", `{"task":"basic","input":"hi"}`)
	if code != 502 || out["errorType"] != "FATAL" || out["code"] != "upstream_unavailable" {
		t.Fatalf("%d %v", code, out)
	}

	// Unknown codecs and unauthenticated callers are rejected.
	req, _ := http.NewRequest(http.MethodPost, h.url+"/v1/ingress/text-task", strings.NewReader(`{}`))
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Fatalf("no auth: %d", resp.StatusCode)
	}
	if code, _ := h.ingress("nope", `{}`); code != 404 {
		t.Fatalf("unknown codec: %d", code)
	}
}
