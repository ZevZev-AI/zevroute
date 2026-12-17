// Package kv is the control-plane storage abstraction shared by the secret
// store, ops switches, releases, audit and instance registration. Etcd is the
// production implementation; Mem backs tests.
package kv

import (
	"context"
	"time"
)

// Event is one observed change under a watched prefix. A broken watch yields
// one event with Err set before the channel closes.
type Event struct {
	Key      string
	Value    []byte
	Deleted  bool
	Revision int64
	Err      error
}

// Source is the data plane's read-only view.
type Source interface {
	// ListPrefix returns every key under prefix and the revision it was read at.
	ListPrefix(ctx context.Context, prefix string) (map[string][]byte, int64, error)
	// WatchPrefix streams changes after afterRevision until ctx ends.
	WatchPrefix(ctx context.Context, prefix string, afterRevision int64) <-chan Event
}

// Entry is a key with its revisions.
type Entry struct {
	Key       string
	Value     []byte
	CreateRev int64
	ModRev    int64
}

// Cond guards a transaction: the key's ModRev must equal ModRev (0 means the
// key must not exist).
type Cond struct {
	Key    string
	ModRev int64
}

// Op is one write in a transaction.
type Op struct {
	Key    string
	Value  []byte
	Delete bool
}

// Store is the control plane's read-write view (zrctl, Console, instance
// registration).
type Store interface {
	Source
	Get(ctx context.Context, key string) ([]byte, bool, error)
	GetEntry(ctx context.Context, key string) (Entry, bool, error)
	List(ctx context.Context, prefix string) (map[string][]byte, error)
	Entries(ctx context.Context, prefix string) ([]Entry, error)
	Put(ctx context.Context, key string, value []byte) error
	// PutTTL writes a key that disappears after ttl unless rewritten.
	PutTTL(ctx context.Context, key string, value []byte, ttl time.Duration) error
	PutIfAbsent(ctx context.Context, key string, value []byte) (bool, error)
	Delete(ctx context.Context, key string) (bool, error)
	// Txn applies ops atomically when every cond holds.
	Txn(ctx context.Context, conds []Cond, ops []Op) (bool, error)
}
