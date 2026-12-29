package dialect

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/test/mockupstream"
)

func reader(msgs ...[]byte) *awsEventReader {
	return &awsEventReader{r: bufio.NewReader(bytes.NewReader(bytes.Join(msgs, nil)))}
}

func TestAWSEventReader(t *testing.T) {
	ev := func(kind string, payload string) []byte {
		return mockupstream.EncodeEventMessage([][2]string{{":message-type", "event"}, {":event-type", kind}}, []byte(payload))
	}
	exc := mockupstream.EncodeEventMessage([][2]string{{":message-type", "exception"}, {":exception-type", "throttlingException"}}, []byte(`{"message":"slow down"}`))
	r := reader(
		ev("chunk", `{"bytes":"eyJ0eXBlIjoibWVzc2FnZV9zdGFydCJ9"}`), // {"type":"message_start"}
		ev("chunk", `{"type":"ping"}`),
		exc,
	)
	got, err := r.next()
	if err != nil || string(got.data) != `{"type":"message_start"}` || got.name != "chunk" {
		t.Fatalf("chunk = %q %v", got.data, err)
	}
	if got, err = r.next(); err != nil || string(got.data) != `{"type":"ping"}` {
		t.Fatalf("plain payload = %q %v", got.data, err)
	}
	got, err = r.next()
	if err != nil {
		t.Fatal(err)
	}
	// The exception becomes an Anthropic error event the family classifies.
	_, res, _ := (&anthropicStream{tools: map[int]int{}}).event(got)
	if res == nil || res.Class != outcome.Overloaded {
		t.Fatalf("exception -> %s -> %+v", got.data, res)
	}
	var e map[string]any
	_ = json.Unmarshal(got.data, &e)
	if !strings.Contains(e["error"].(map[string]any)["message"].(string), "slow down") {
		t.Fatalf("error event %s", got.data)
	}
	if _, err := r.next(); err != io.EOF {
		t.Fatalf("end = %v", err)
	}

	good := ev("chunk", `{"type":"ping"}`)
	corrupt := append([]byte(nil), good...)
	corrupt[len(corrupt)-6] ^= 1
	if _, err := reader(corrupt).next(); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("corrupt message: %v", err)
	}
	if _, err := reader(good[:len(good)-3]).next(); err == nil || err == io.EOF {
		t.Fatalf("truncated message: %v", err)
	}
}

func TestAWSKeyForms(t *testing.T) {
	for in, want := range map[string]string{
		"AK:SK":     "AK|SK|",
		"AK:SK:T:x": "AK|SK|T:x",
		`{"access_key_id":"AK","secret_access_key":"SK","session_token":"T"}`: "AK|SK|T",
	} {
		ak, sk, tok, err := awsKey(in)
		if err != nil || ak+"|"+sk+"|"+tok != want {
			t.Errorf("%s -> %s|%s|%s %v", in, ak, sk, tok, err)
		}
	}
	for _, bad := range []string{"plain-api-key", ":SK", `{"access_key_id":"AK"}`} {
		if _, _, _, err := awsKey(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}
