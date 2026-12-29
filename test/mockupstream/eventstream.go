package mockupstream

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"strings"
)

// EncodeEventMessage builds one AWS binary event-stream message with string
// headers.
func EncodeEventMessage(headers [][2]string, payload []byte) []byte {
	var hb []byte
	for _, h := range headers {
		hb = append(hb, byte(len(h[0])))
		hb = append(hb, h[0]...)
		hb = append(hb, 7)
		hb = binary.BigEndian.AppendUint16(hb, uint16(len(h[1])))
		hb = append(hb, h[1]...)
	}
	total := 12 + len(hb) + len(payload) + 4
	msg := binary.BigEndian.AppendUint32(nil, uint32(total))
	msg = binary.BigEndian.AppendUint32(msg, uint32(len(hb)))
	msg = binary.BigEndian.AppendUint32(msg, crc32.ChecksumIEEE(msg[:8]))
	msg = append(msg, hb...)
	msg = append(msg, payload...)
	return binary.BigEndian.AppendUint32(msg, crc32.ChecksumIEEE(msg))
}

// bedrock serves the model-invocation API for Anthropic models: SigV4
// required, anthropic_version in the body and the model in the path; the
// stream variant answers the binary event stream.
func (s *Server) bedrock(stream bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=") || r.Header.Get("X-Amz-Date") == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"message":"Missing Authentication Token"}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]json.RawMessage
		if json.Unmarshal(raw, &body) != nil || string(body["anthropic_version"]) != `"bedrock-2023-05-31"` || body["model"] != nil || body["stream"] != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"message":"ValidationException: malformed input request"}`)
			return
		}
		model := r.PathValue("model")
		body["model"], _ = json.Marshal(model)
		if stream {
			body["stream"] = json.RawMessage("true")
		}
		delete(body, "anthropic_version")
		out, _ := json.Marshal(body)
		r2 := r.Clone(r.Context())
		r2.Body = io.NopCloser(bytes.NewReader(out))
		r2.ContentLength = int64(len(out))
		r2.Header.Set("anthropic-version", "2023-06-01")
		r2.Header.Set("Authorization", "Bearer "+r.Header.Get("X-Amz-Date"))
		// serve records the rewritten request; keep what the client sent.
		defer func() {
			s.mu.Lock()
			s.bodies[model], s.headers[model] = raw, r.Header.Clone()
			s.mu.Unlock()
		}()
		if stream {
			ew := &eventStreamWriter{ResponseWriter: w}
			s.serve(ew, r2, anthropic, "")
			ew.flushEvents(true)
			return
		}
		s.serve(w, r2, anthropic, "")
	}
}

// eventStreamWriter re-frames an SSE response as AWS event-stream chunks.
type eventStreamWriter struct {
	http.ResponseWriter
	sse    bool
	buf    bytes.Buffer
	header bool
}

func (e *eventStreamWriter) WriteHeader(code int) {
	if code == http.StatusOK && strings.HasPrefix(e.Header().Get("Content-Type"), "text/event-stream") {
		e.sse = true
		e.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	}
	e.header = true
	e.ResponseWriter.WriteHeader(code)
}

func (e *eventStreamWriter) Write(p []byte) (int, error) {
	if !e.header {
		e.WriteHeader(http.StatusOK)
	}
	if !e.sse {
		return e.ResponseWriter.Write(p)
	}
	e.buf.Write(p)
	e.flushEvents(false)
	return len(p), nil
}

func (e *eventStreamWriter) Flush() {
	if f, ok := e.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (e *eventStreamWriter) flushEvents(final bool) {
	if !e.sse {
		return
	}
	for {
		b := e.buf.Bytes()
		i := bytes.Index(b, []byte("\n\n"))
		if i < 0 {
			if final && len(bytes.TrimSpace(b)) > 0 {
				i = len(b)
			} else {
				return
			}
		}
		ev := string(b[:i])
		e.buf.Next(min(i+2, len(b)))
		var data []string
		for _, line := range strings.Split(ev, "\n") {
			if d, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimSpace(d))
			}
		}
		if len(data) == 0 {
			continue
		}
		payload, _ := json.Marshal(map[string]string{"bytes": base64.StdEncoding.EncodeToString([]byte(strings.Join(data, "\n")))})
		e.ResponseWriter.Write(EncodeEventMessage([][2]string{{":event-type", "chunk"}, {":content-type", "application/json"}, {":message-type", "event"}}, payload))
		e.Flush()
	}
}
