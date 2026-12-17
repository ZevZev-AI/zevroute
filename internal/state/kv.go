package state

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// KV is a small value store with expiry, used for registries such as the
// context cache (design §8.2). Both Store implementations provide it.
type KV interface {
	GetValue(ctx context.Context, key string) ([]byte, bool, error)
	SetValue(ctx context.Context, key string, val []byte, ttl time.Duration) error
	// SetValueNX stores val only when key is absent (a lease).
	SetValueNX(ctx context.Context, key string, val []byte, ttl time.Duration) (bool, error)
	// DeleteValueIf deletes key only while it still holds expect.
	DeleteValueIf(ctx context.Context, key string, expect []byte) (bool, error)
}

type kvEntry struct {
	val     []byte
	expires time.Time
}

type localKV struct {
	mu  sync.Mutex
	m   map[string]kvEntry
	now func() time.Time
}

func (l *localKV) get(key string) ([]byte, bool) {
	e, ok := l.m[key]
	if !ok || (!e.expires.IsZero() && !l.now().Before(e.expires)) {
		delete(l.m, key)
		return nil, false
	}
	return e.val, true
}

func (l *localKV) set(key string, val []byte, ttl time.Duration) {
	e := kvEntry{val: append([]byte(nil), val...)}
	if ttl > 0 {
		e.expires = l.now().Add(ttl)
	}
	l.m[key] = e
}

func (l *Local) kv() *localKV {
	l.kvOnce.Do(func() { l.kvs = &localKV{m: map[string]kvEntry{}, now: time.Now} })
	return l.kvs
}

// GetValue implements KV.
func (l *Local) GetValue(_ context.Context, key string) ([]byte, bool, error) {
	k := l.kv()
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.get(key)
	return v, ok, nil
}

// SetValue implements KV.
func (l *Local) SetValue(_ context.Context, key string, val []byte, ttl time.Duration) error {
	k := l.kv()
	k.mu.Lock()
	defer k.mu.Unlock()
	k.set(key, val, ttl)
	return nil
}

// SetValueNX implements KV.
func (l *Local) SetValueNX(_ context.Context, key string, val []byte, ttl time.Duration) (bool, error) {
	k := l.kv()
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.get(key); ok {
		return false, nil
	}
	k.set(key, val, ttl)
	return true, nil
}

// DeleteValueIf implements KV.
func (l *Local) DeleteValueIf(_ context.Context, key string, expect []byte) (bool, error) {
	k := l.kv()
	k.mu.Lock()
	defer k.mu.Unlock()
	if v, ok := k.get(key); ok && bytes.Equal(v, expect) {
		delete(k.m, key)
		return true, nil
	}
	return false, nil
}

func (r *Redis) kvKey(key string) string { return r.prefix + "kv:" + key }

// GetValue implements KV.
func (r *Redis) GetValue(ctx context.Context, key string) ([]byte, bool, error) {
	v, err := r.c.Get(ctx, r.kvKey(key)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, r.fail("kv_get", err)
	}
	return v, true, nil
}

// SetValue implements KV.
func (r *Redis) SetValue(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	return r.fail("kv_set", r.c.Set(ctx, r.kvKey(key), val, ttl).Err())
}

// SetValueNX implements KV.
func (r *Redis) SetValueNX(ctx context.Context, key string, val []byte, ttl time.Duration) (bool, error) {
	ok, err := r.c.SetNX(ctx, r.kvKey(key), val, ttl).Result()
	return ok, r.fail("kv_setnx", err)
}

var deleteIfScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
return 0`)

// DeleteValueIf implements KV.
func (r *Redis) DeleteValueIf(ctx context.Context, key string, expect []byte) (bool, error) {
	n, err := deleteIfScript.Run(ctx, r.c, []string{r.kvKey(key)}, expect).Int()
	return n == 1, r.fail("kv_delete_if", err)
}
