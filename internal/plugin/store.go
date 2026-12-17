package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// Plugin bytes live in the release store, content-addressed:
//
//	<prefix>/config/plugins/<sha256>        manifest {"size":n,"chunks":k}
//	<prefix>/config/plugins/<sha256>/<i>    chunk i (at most ChunkSize bytes)
//
// Chunks are written first and the manifest last, each in its own request,
// so modules larger than one etcd request fit and a reader never sees a
// manifest without its chunks.
const (
	PluginsPrefix = "/config/plugins/"
	ChunkSize     = 1 << 20
	// MaxSize bounds a plugin module.
	MaxSize = 64 << 20
)

type manifest struct {
	Size   int `json:"size"`
	Chunks int `json:"chunks"`
}

// Getter reads one key.
type Getter func(ctx context.Context, key string) ([]byte, bool, error)

// Putter writes one key.
type Putter func(ctx context.Context, key string, value []byte) error

// Key is the manifest key of a plugin.
func Key(prefix, sha string) string { return prefix + PluginsPrefix + sha }

// Sum returns the hex SHA-256 of data.
func Sum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

// Push stores data and returns its SHA-256. Pushing the same bytes again is
// a no-op.
func Push(ctx context.Context, get Getter, put Putter, prefix string, data []byte) (string, error) {
	if len(data) == 0 || len(data) > MaxSize {
		return "", fmt.Errorf("plugin must be 1 byte to %d MiB", MaxSize>>20)
	}
	if err := validModule(data); err != nil {
		return "", err
	}
	sha := Sum(data)
	if _, ok, err := get(ctx, Key(prefix, sha)); err != nil || ok {
		return sha, err
	}
	n := 0
	for off := 0; off < len(data); off += ChunkSize {
		end := min(off+ChunkSize, len(data))
		if err := put(ctx, Key(prefix, sha)+"/"+strconv.Itoa(n), data[off:end]); err != nil {
			return "", err
		}
		n++
	}
	m, _ := json.Marshal(manifest{Size: len(data), Chunks: n})
	return sha, put(ctx, Key(prefix, sha), m)
}

// ErrNotFound is returned for a plugin the store does not hold.
var ErrNotFound = errors.New("plugin not found in the release store")

// Fetch reads a plugin and checks its hash.
func Fetch(ctx context.Context, get Getter, prefix, sha string) ([]byte, error) {
	raw, ok, err := get(ctx, Key(prefix, sha))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotFound
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil || m.Size <= 0 || m.Size > MaxSize || m.Chunks <= 0 {
		return nil, errors.New("plugin manifest is malformed")
	}
	data := make([]byte, 0, m.Size)
	for i := 0; i < m.Chunks; i++ {
		chunk, ok, err := get(ctx, Key(prefix, sha)+"/"+strconv.Itoa(i))
		if err != nil {
			return nil, err
		}
		if !ok || len(data)+len(chunk) > m.Size {
			return nil, fmt.Errorf("plugin chunk %d missing or oversized", i)
		}
		data = append(data, chunk...)
	}
	if Sum(data) != sha {
		return nil, errors.New("plugin bytes do not match their sha256")
	}
	return data, nil
}

// Missing returns the hashes the store does not hold.
func Missing(ctx context.Context, get Getter, prefix string, shas []string) ([]string, error) {
	var out []string
	for _, sha := range shas {
		_, ok, err := get(ctx, Key(prefix, sha))
		if err != nil {
			return nil, err
		}
		if !ok {
			out = append(out, sha)
		}
	}
	return out, nil
}

func validModule(data []byte) error {
	if len(data) < 8 || string(data[:4]) != "\x00asm" {
		return errors.New("not a WebAssembly module")
	}
	return nil
}
