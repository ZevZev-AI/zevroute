// Package spool keeps large preprocessed media on disk instead of in
// memory (design §8.3, streaming upload). A spooled blob stands in the
// request as a fixed-size marker in base64 alphabet, so it passes through
// request translation and dialect mapping as an ordinary base64 string;
// Expand turns the final upstream body into a reader that streams each
// blob's base64 encoding in place of its marker.
package spool

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// markerPrefix starts every marker; markers are markerPrefix, 32 hex
// digits and a final "Z": 40 characters of base64 alphabet, a multiple of
// four so the marker itself is valid base64.
const (
	markerPrefix = "ZRSPOOL"
	markerLen    = len(markerPrefix) + 32 + 1
	filePrefix   = "zrspool-"
)

// ErrFull is returned when spooling would exceed the spool's byte budget.
var ErrFull = errors.New("media spool is full")

// ErrTooLarge is returned when a blob exceeds the per-blob limit.
var ErrTooLarge = errors.New("asset exceeds max_asset_bytes")

// Blob is media held on disk.
type Blob struct {
	id     string
	path   string
	Size   int64
	MIME   string
	SHA256 string // hex
	// Head is the first bytes of the content (for type sniffing).
	Head []byte
}

// Marker is the placeholder that stands for the blob's base64 encoding.
func (b *Blob) Marker() string { return markerPrefix + b.id + "Z" }

// DataURL is a data URL whose payload is the blob's marker.
func (b *Blob) DataURL() string { return "data:" + b.MIME + ";base64," + b.Marker() }

// Open reads the blob's bytes.
func (b *Blob) Open() (*os.File, error) { return os.Open(b.path) }

// EncodedLen is the length of the blob's base64 encoding.
func (b *Blob) EncodedLen() int64 { return int64(base64.StdEncoding.EncodedLen(int(b.Size))) }

// Spool is a directory of blobs with a total byte budget.
type Spool struct {
	dir string
	max int64

	mu    sync.Mutex
	used  int64
	blobs map[string]*Blob
}

// New opens a spool in dir (created if missing) holding at most max bytes.
// Files a previous process left behind are removed.
func New(dir string, max int64) (*Spool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	probe, err := os.CreateTemp(dir, filePrefix+"probe-")
	if err != nil {
		return nil, fmt.Errorf("media spool %s is not writable: %w", dir, err)
	}
	probe.Close()
	os.Remove(probe.Name())
	stale, _ := filepath.Glob(filepath.Join(dir, filePrefix+"*"))
	for _, f := range stale {
		os.Remove(f)
	}
	return &Spool{dir: dir, max: max, blobs: map[string]*Blob{}}, nil
}

// Used reports the bytes currently spooled.
func (s *Spool) Used() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// reserve claims n more bytes of the budget.
func (s *Spool) reserve(n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used+n > s.max {
		return false
	}
	s.used += n
	return true
}

func (s *Spool) unreserve(n int64) {
	s.mu.Lock()
	s.used -= n
	s.mu.Unlock()
}

const headLen = 512

// Create writes r to a new blob, reading at most max bytes (ErrTooLarge
// past that). mime is the content type; when empty the caller sniffs Head
// and sets MIME before use.
func (s *Spool) Create(r io.Reader, max int64, mime string) (*Blob, error) {
	var idb [16]byte
	_, _ = rand.Read(idb[:])
	b := &Blob{id: hex.EncodeToString(idb[:]), MIME: mime}
	f, err := os.CreateTemp(s.dir, filePrefix)
	if err != nil {
		return nil, err
	}
	b.path = f.Name()
	fail := func(err error) (*Blob, error) {
		f.Close()
		os.Remove(b.path)
		s.unreserve(b.Size)
		return nil, err
	}
	h := sha256.New()
	buf := make([]byte, 64<<10)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if b.Size+int64(n) > max {
				return fail(ErrTooLarge)
			}
			if !s.reserve(int64(n)) {
				return fail(ErrFull)
			}
			if len(b.Head) < headLen {
				b.Head = append(b.Head, buf[:min(n, headLen-len(b.Head))]...)
			}
			h.Write(buf[:n])
			if _, err := f.Write(buf[:n]); err != nil {
				b.Size += int64(n)
				return fail(err)
			}
			b.Size += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fail(rerr)
		}
	}
	if err := f.Close(); err != nil {
		return fail(err)
	}
	b.SHA256 = hex.EncodeToString(h.Sum(nil))
	s.mu.Lock()
	s.blobs[b.id] = b
	s.mu.Unlock()
	return b, nil
}

// Release removes a blob. Readers that already opened it finish normally.
func (s *Spool) Release(b *Blob) {
	s.mu.Lock()
	_, ok := s.blobs[b.id]
	delete(s.blobs, b.id)
	if ok {
		s.used -= b.Size
	}
	s.mu.Unlock()
	if ok {
		os.Remove(b.path)
	}
}

func (s *Spool) lookup(id string) *Blob {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blobs[id]
}

// Has reports whether body holds any blob marker.
func Has(body []byte) bool { return bytes.Contains(body, []byte(markerPrefix)) }

// HasString is Has for strings.
func HasString(s string) bool { return strings.Contains(s, markerPrefix) }

type segment struct {
	lit  []byte
	blob *Blob
}

// split cuts body at the markers of known blobs. Unknown markers stay
// literal (an upstream then sees an odd base64 string, never a file).
func (s *Spool) split(body []byte) ([]segment, int64, error) {
	var segs []segment
	var length int64
	rest := body
	for {
		i := bytes.Index(rest, []byte(markerPrefix))
		if i < 0 || len(rest)-i < markerLen {
			break
		}
		m := rest[i : i+markerLen]
		id := string(m[len(markerPrefix) : len(markerPrefix)+32])
		b := s.lookup(id)
		if b == nil || m[markerLen-1] != 'Z' {
			segs = append(segs, segment{lit: rest[:i+len(markerPrefix)]})
			length += int64(i + len(markerPrefix))
			rest = rest[i+len(markerPrefix):]
			continue
		}
		if i > 0 {
			segs = append(segs, segment{lit: rest[:i]})
			length += int64(i)
		}
		segs = append(segs, segment{blob: b})
		length += b.EncodedLen()
		rest = rest[i+markerLen:]
	}
	if len(rest) > 0 {
		segs = append(segs, segment{lit: rest})
		length += int64(len(rest))
	}
	return segs, length, nil
}

// Expand returns a reader of body with every known marker replaced by its
// blob's base64 encoding, and the total length. The reader opens blob files
// as it reaches them; Close releases any open file.
func (s *Spool) Expand(body []byte) (*Body, int64, error) {
	if s == nil || !Has(body) {
		return &Body{segs: []segment{{lit: body}}}, int64(len(body)), nil
	}
	segs, n, err := s.split(body)
	if err != nil {
		return nil, 0, err
	}
	return &Body{segs: segs}, n, nil
}

// Materialize returns body with markers expanded in memory (for plugin
// hooks that must see the whole body).
func (s *Spool) Materialize(body []byte) ([]byte, error) {
	r, n, err := s.Expand(body)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	out := make([]byte, 0, n)
	buf := bytes.NewBuffer(out)
	if _, err := io.Copy(buf, r); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Body streams an expanded request body.
type Body struct {
	segs []segment
	cur  int
	lit  []byte
	f    *os.File
	enc  []byte // encoded bytes not yet returned
	raw  []byte
	// Read counts bytes returned so far.
	ReadBytes int64
}

// chunk is a multiple of 3, so each chunk encodes without padding until
// the last.
const chunk = 48 << 10

func (b *Body) Read(p []byte) (int, error) {
	for {
		if len(b.enc) > 0 {
			n := copy(p, b.enc)
			b.enc = b.enc[n:]
			b.ReadBytes += int64(n)
			return n, nil
		}
		if len(b.lit) > 0 {
			n := copy(p, b.lit)
			b.lit = b.lit[n:]
			b.ReadBytes += int64(n)
			return n, nil
		}
		if b.f != nil {
			if b.raw == nil {
				b.raw = make([]byte, chunk)
			}
			n, err := io.ReadFull(b.f, b.raw)
			if n > 0 {
				out := make([]byte, base64.StdEncoding.EncodedLen(n))
				base64.StdEncoding.Encode(out, b.raw[:n])
				b.enc = out
			}
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				b.f.Close()
				b.f = nil
			} else if err != nil {
				return 0, fmt.Errorf("media spool: %w", err)
			}
			continue
		}
		if b.cur >= len(b.segs) {
			return 0, io.EOF
		}
		seg := b.segs[b.cur]
		b.cur++
		if seg.blob == nil {
			b.lit = seg.lit
			continue
		}
		f, err := seg.blob.Open()
		if err != nil {
			return 0, fmt.Errorf("media spool: %w", err)
		}
		b.f = f
	}
}

// Close releases an open blob file.
func (b *Body) Close() error {
	if b.f != nil {
		b.f.Close()
		b.f = nil
	}
	return nil
}
