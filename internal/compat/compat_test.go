package compat

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDecodeMessagesExtras(t *testing.T) {
	out, err := DecodeMessages([]byte(`{"model":"m","max_tokens":10,
		"thinking":{"type":"enabled","budget_tokens":2048},"zr_native":{"media_resolution":"low"},
		"tool_choice":{"type":"tool","name":"f"},
		"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBER"}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var b map[string]any
	_ = json.Unmarshal(out, &b)
	native := b["zr_native"].(map[string]any)
	part := b["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if native["thinking_budget"] != 2048.0 || native["media_resolution"] != "low" ||
		part["file"].(map[string]any)["file_data"] != "data:application/pdf;base64,JVBER" ||
		b["tool_choice"].(map[string]any)["function"].(map[string]any)["name"] != "f" {
		t.Fatalf("decoded = %s", out)
	}
	for _, bad := range []string{
		`{"messages":[{"role":"system","content":"x"}]}`,
		`{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"file","file_id":"f"}}]}]}`,
		`{"messages":[{"role":"user","content":5}]}`,
	} {
		if _, err := DecodeMessages([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestMessagesStreamToolCalls(t *testing.T) {
	rec := httptest.NewRecorder()
	w := NewWriter(rec, Messages, "rid", "m")
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, f := range []string{
		`{"model":"up","choices":[{"delta":{"content":"let me check"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"f","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":4,"completion_tokens":9}}`,
	} {
		// Frames may arrive split across writes.
		half := len(f) / 2
		_, _ = w.Write([]byte("data: " + f[:half]))
		_, _ = w.Write([]byte(f[half:] + "\n\n"))
	}
	w.Close() // no [DONE]: the finish reason ends the message
	var names []string
	var args strings.Builder
	var stop, toolName string
	for _, block := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n") {
		lines := strings.SplitN(block, "\n", 2)
		name := strings.TrimPrefix(lines[0], "event: ")
		names = append(names, name)
		var d struct {
			ContentBlock struct{ Type, Name string } `json:"content_block"`
			Delta        struct {
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage struct {
				Output int `json:"output_tokens"`
			} `json:"usage"`
		}
		_ = json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "data: ")), &d)
		args.WriteString(d.Delta.PartialJSON)
		if d.ContentBlock.Type == "tool_use" {
			toolName = d.ContentBlock.Name
		}
		if name == "message_delta" {
			stop = d.Delta.StopReason
			if d.Usage.Output != 9 {
				t.Errorf("output tokens = %d", d.Usage.Output)
			}
		}
	}
	want := "message_start content_block_start content_block_delta content_block_stop content_block_start content_block_delta content_block_delta content_block_stop message_delta message_stop"
	if strings.Join(names, " ") != want || args.String() != `{"q":1}` || stop != "tool_use" || toolName != "f" {
		t.Fatalf("events = %v args = %q stop = %q\n%s", names, args.String(), stop, rec.Body.String())
	}
}

func TestResponsesStreamToolCalls(t *testing.T) {
	rec := httptest.NewRecorder()
	w := NewWriter(rec, Responses, "rid", "m")
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, f := range []string{
		`{"choices":[{"delta":{"content":"checking"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"f","arguments":"{\"a\""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":":1}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"g","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	} {
		_, _ = w.Write([]byte("data: " + f + "\n\n"))
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	w.Close()
	var names []string
	var final map[string]any
	for _, block := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n") {
		lines := strings.SplitN(block, "\n", 2)
		names = append(names, strings.TrimPrefix(lines[0], "event: "))
		_ = json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "data: ")), &final)
	}
	want := "response.created response.in_progress " +
		"response.output_item.added response.content_part.added response.output_text.delta response.output_text.done response.content_part.done response.output_item.done " +
		"response.output_item.added response.function_call_arguments.delta response.function_call_arguments.delta response.function_call_arguments.done response.output_item.done " +
		"response.output_item.added response.function_call_arguments.delta response.function_call_arguments.done response.output_item.done " +
		"response.completed"
	if strings.Join(names, " ") != want {
		t.Fatalf("events = %v", names)
	}
	out := final["response"].(map[string]any)["output"].([]any)
	if len(out) != 3 || out[1].(map[string]any)["arguments"] != `{"a":1}` || out[2].(map[string]any)["call_id"] != "c2" {
		t.Fatalf("final output = %v", out)
	}
}
