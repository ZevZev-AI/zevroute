//go:build wasip1

// Command envelope is an example ZevRoute dialect plugin, written in Go:
//
//	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o envelope.wasm ./examples/plugins/envelope
//
// It serves an imaginary upstream that
//   - wants each request signed: X-Timestamp and
//     X-Signature = hex(HMAC-SHA256(credential, timestamp + "\n" + body));
//   - wraps every answer, buffered or streamed, in {"code": 0, "data": ...};
//   - reports errors with HTTP 200 and a non-zero code (42901 = busy).
//
// Any language that compiles to WebAssembly works; see package
// internal/plugin for the ABI. Go modules are large (about 2 MB) and start
// slower than TinyGo or Rust ones, which suit hot paths better.
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unsafe"
)

func main() {}

// Buffers handed to the host stay referenced until zr_free.
var buffers = map[uint32][]byte{}

func keep(b []byte) uint32 {
	if len(b) == 0 {
		b = make([]byte, 1)
	}
	p := uint32(uintptr(unsafe.Pointer(unsafe.SliceData(b))))
	buffers[p] = b
	return p
}

//go:wasmexport zr_alloc
func zrAlloc(size uint32) uint32 { return keep(make([]byte, size)) }

//go:wasmexport zr_free
func zrFree(ptr, _ uint32) { delete(buffers, ptr) }

func input(ptr, size uint32) []byte { return buffers[ptr][:size] }

func answer(v any) uint64 {
	out, _ := json.Marshal(v)
	return uint64(keep(out))<<32 | uint64(len(out))
}

type request struct {
	URL        string            `json:"url"`
	Headers    map[string]string `json:"headers"`
	Body       string            `json:"body"`
	Credential string            `json:"credential"`
	Time       string            `json:"time"`
}

//go:wasmexport zr_sign
func sign(ptr, size uint32) uint64 {
	var in request
	if err := json.Unmarshal(input(ptr, size), &in); err != nil {
		return answer(map[string]string{"error": err.Error()})
	}
	if strings.Contains(in.Body, "spin-forever") { // lets tests check the time limit
		for {
		}
	}
	t, _ := time.Parse(time.RFC3339, in.Time)
	ts := strconv.FormatInt(t.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(in.Credential))
	mac.Write([]byte(ts + "\n" + in.Body))
	in.Headers["X-Timestamp"] = ts
	in.Headers["X-Signature"] = hex.EncodeToString(mac.Sum(nil))
	return answer(map[string]any{"headers": in.Headers})
}

type envelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

type response struct {
	Status int    `json:"status"`
	Body   string `json:"body"`
	Stream bool   `json:"stream"`
	OK     bool   `json:"ok"`
}

//go:wasmexport zr_transform_response
func transformResponse(ptr, size uint32) uint64 {
	var in response
	_ = json.Unmarshal(input(ptr, size), &in)
	if in.Stream && strings.TrimSpace(in.Body) == "[DONE]" {
		return 0
	}
	var e envelope
	if err := json.Unmarshal([]byte(in.Body), &e); err != nil || e.Code != 0 || len(e.Data) == 0 {
		return 0 // not an envelope (or an error, left for classify_error)
	}
	return answer(map[string]string{"body": string(e.Data)})
}

//go:wasmexport zr_classify_error
func classifyError(ptr, size uint32) uint64 {
	var in response
	_ = json.Unmarshal(input(ptr, size), &in)
	var e envelope
	if json.Unmarshal([]byte(in.Body), &e) != nil || e.Code == 0 {
		return 0
	}
	switch {
	case e.Code == 42901:
		return answer(map[string]any{"class": "overloaded", "detail": "busy", "retry_after_ms": 1000})
	case e.Code >= 40100 && e.Code < 40400:
		return answer(map[string]any{"class": "upstream_auth", "detail": e.Msg})
	}
	return answer(map[string]any{"class": "unavailable", "detail": "code_" + strconv.Itoa(e.Code)})
}
