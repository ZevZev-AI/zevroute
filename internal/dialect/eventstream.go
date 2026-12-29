package dialect

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
)

// eventReader yields stream events; sseReader, ndjsonReader and
// awsEventReader all are.
type eventReader interface {
	next() (sseEvent, error)
}

// ndjsonMedia are the content types accepted for ndjson streams.
var ndjsonMedia = map[string]bool{
	"application/x-ndjson": true, "application/ndjson": true, "application/jsonl": true,
	"application/x-jsonlines": true, "application/json": true, "text/plain": true,
}

// maxNDJSONLine bounds one ndjson event.
const maxNDJSONLine = 16 << 20

// ndjsonReader reads newline-delimited JSON: each non-blank line is one
// event (a family event, or a generic_json stream event).
type ndjsonReader struct{ r *bufio.Reader }

func (n *ndjsonReader) next() (sseEvent, error) {
	var line []byte
	for {
		chunk, err := n.r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxNDJSONLine {
			return sseEvent{}, fmt.Errorf("ndjson: line over %d bytes", maxNDJSONLine)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if t := bytes.TrimSpace(line); len(t) > 0 {
			if err != nil && err != io.EOF {
				return sseEvent{}, err
			}
			// A final line without a newline still counts.
			return sseEvent{data: t}, nil
		}
		if err != nil {
			return sseEvent{}, err
		}
		line = line[:0]
	}
}

// maxEventStreamMessage bounds one binary event-stream message.
const maxEventStreamMessage = 16 << 20

// awsEventReader reads the binary AWS event stream
// (application/vnd.amazon.eventstream): length-prefixed messages with
// typed headers and CRC32 checksums. Each event's payload is a family
// event as JSON, either directly or base64 in a "bytes" field (as model
// invocation streams send it). Exceptions become family-shaped error
// events, so the family translator classifies them.
type awsEventReader struct{ r *bufio.Reader }

func (a *awsEventReader) next() (sseEvent, error) {
	for {
		msg, headers, err := a.message()
		if err != nil {
			return sseEvent{}, err
		}
		switch headers[":message-type"] {
		case "event":
			data := msg
			var wrapped struct {
				Bytes string `json:"bytes"`
			}
			if json.Unmarshal(msg, &wrapped) == nil && wrapped.Bytes != "" {
				if data, err = base64.StdEncoding.DecodeString(wrapped.Bytes); err != nil {
					return sseEvent{}, fmt.Errorf("event stream: bad chunk bytes: %w", err)
				}
			}
			if len(data) == 0 {
				continue
			}
			return sseEvent{name: headers[":event-type"], data: data}, nil
		case "exception", "error":
			kind := headers[":exception-type"]
			if kind == "" {
				kind = headers[":error-code"]
			}
			var body struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(msg, &body)
			if body.Message == "" {
				body.Message = headers[":error-message"]
			}
			typ := "api_error"
			lk := strings.ToLower(kind)
			if strings.Contains(lk, "throttl") || strings.Contains(lk, "serviceunavailable") || strings.Contains(lk, "toomanyrequests") {
				typ = "overloaded_error"
			}
			ev, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": kind + ": " + body.Message}})
			return sseEvent{name: "error", data: ev}, nil
		}
	}
}

// message reads one message and returns its payload and string headers.
func (a *awsEventReader) message() ([]byte, map[string]string, error) {
	var prelude [12]byte
	if _, err := io.ReadFull(a.r, prelude[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, nil, fmt.Errorf("event stream: truncated prelude")
		}
		return nil, nil, err // io.EOF between messages ends the stream
	}
	total := binary.BigEndian.Uint32(prelude[0:4])
	hlen := binary.BigEndian.Uint32(prelude[4:8])
	if crc32.ChecksumIEEE(prelude[:8]) != binary.BigEndian.Uint32(prelude[8:12]) {
		return nil, nil, errors.New("event stream: prelude checksum mismatch")
	}
	if total < 16 || total > maxEventStreamMessage || hlen > total-16 {
		return nil, nil, fmt.Errorf("event stream: bad message length %d", total)
	}
	rest := make([]byte, total-12)
	if _, err := io.ReadFull(a.r, rest); err != nil {
		return nil, nil, fmt.Errorf("event stream: truncated message: %w", err)
	}
	crc := crc32.NewIEEE()
	crc.Write(prelude[:])
	crc.Write(rest[:len(rest)-4])
	if crc.Sum32() != binary.BigEndian.Uint32(rest[len(rest)-4:]) {
		return nil, nil, errors.New("event stream: message checksum mismatch")
	}
	headers, err := eventHeaders(rest[:hlen])
	if err != nil {
		return nil, nil, err
	}
	return rest[hlen : len(rest)-4], headers, nil
}

// eventHeaders decodes the header block, keeping string values.
func eventHeaders(b []byte) (map[string]string, error) {
	out := map[string]string{}
	bad := errors.New("event stream: malformed headers")
	for len(b) > 0 {
		n := int(b[0])
		if len(b) < 1+n+1 {
			return nil, bad
		}
		name := string(b[1 : 1+n])
		typ := b[1+n]
		b = b[2+n:]
		var size int
		switch typ {
		case 0, 1: // bool true / false
			size = 0
		case 2:
			size = 1
		case 3:
			size = 2
		case 4:
			size = 4
		case 5, 8: // int64, timestamp
			size = 8
		case 9: // uuid
			size = 16
		case 6, 7: // bytes, string
			if len(b) < 2 {
				return nil, bad
			}
			size = int(binary.BigEndian.Uint16(b[:2]))
			b = b[2:]
		default:
			return nil, bad
		}
		if len(b) < size {
			return nil, bad
		}
		if typ == 7 {
			out[name] = string(b[:size])
		}
		b = b[size:]
	}
	return out, nil
}
