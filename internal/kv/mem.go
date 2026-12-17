package kv

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// Mem is an in-memory Store for tests. TTL keys expire when Expire is called.
type Mem struct {
	mu      sync.Mutex
	data    map[string]Entry
	expires map[string]time.Time
	rev     int64
	subs    map[chan Event]string
	history []Event // recent events, replayed to watchers like etcd does
	// Fail makes every call return this error while set.
	fail error
}

// NewMem creates an empty store.
func NewMem() *Mem {
	// Like etcd, the store starts at revision 1.
	return &Mem{data: map[string]Entry{}, expires: map[string]time.Time{}, subs: map[chan Event]string{}, rev: 1}
}

// SetFail makes every operation fail with err (nil restores), and breaks
// open watches, to simulate an unreachable store.
func (m *Mem) SetFail(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fail = err
	if err != nil {
		for c := range m.subs {
			select {
			case c <- Event{Err: err}:
			default:
			}
		}
	}
}

// Expire deletes TTL keys whose deadline is not after now.
func (m *Mem) Expire(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, at := range m.expires {
		if !at.After(now) {
			m.del(k)
		}
	}
}

func (m *Mem) emit(ev Event) {
	m.history = append(m.history, ev)
	if len(m.history) > 4096 {
		m.history = m.history[len(m.history)-4096:]
	}
	for c, prefix := range m.subs {
		if strings.HasPrefix(ev.Key, prefix) {
			select {
			case c <- ev:
			default: // a stuck test watcher must not block writers
			}
		}
	}
}

func (m *Mem) put(key string, value []byte) {
	m.rev++
	e, ok := m.data[key]
	if !ok {
		e.CreateRev = m.rev
	}
	e.Key, e.Value, e.ModRev = key, append([]byte(nil), value...), m.rev
	m.data[key] = e
	delete(m.expires, key)
	m.emit(Event{Key: key, Value: e.Value, Revision: m.rev})
}

func (m *Mem) del(key string) bool {
	if _, ok := m.data[key]; !ok {
		return false
	}
	m.rev++
	delete(m.data, key)
	delete(m.expires, key)
	m.emit(Event{Key: key, Deleted: true, Revision: m.rev})
	return true
}

// ListPrefix implements Source.
func (m *Mem) ListPrefix(_ context.Context, prefix string) (map[string][]byte, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return nil, 0, m.fail
	}
	out := map[string][]byte{}
	for k, e := range m.data {
		if strings.HasPrefix(k, prefix) {
			out[k] = e.Value
		}
	}
	return out, m.rev, nil
}

// WatchPrefix implements Source, replaying recent events after
// afterRevision first.
func (m *Mem) WatchPrefix(ctx context.Context, prefix string, afterRevision int64) <-chan Event {
	out := make(chan Event)
	m.mu.Lock()
	var backlog []Event
	for _, ev := range m.history {
		if ev.Revision > afterRevision && strings.HasPrefix(ev.Key, prefix) {
			backlog = append(backlog, ev)
		}
	}
	in := make(chan Event, 256+len(backlog))
	for _, ev := range backlog {
		in <- ev
	}
	m.subs[in] = prefix
	m.mu.Unlock()
	go func() {
		defer close(out)
		defer func() {
			m.mu.Lock()
			delete(m.subs, in)
			m.mu.Unlock()
		}()
		for {
			select {
			case ev := <-in:
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				}
				if ev.Err != nil {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// Get implements Store.
func (m *Mem) Get(ctx context.Context, key string) ([]byte, bool, error) {
	e, ok, err := m.GetEntry(ctx, key)
	return e.Value, ok, err
}

// GetEntry implements Store.
func (m *Mem) GetEntry(_ context.Context, key string) (Entry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return Entry{}, false, m.fail
	}
	e, ok := m.data[key]
	return e, ok, nil
}

// List implements Store.
func (m *Mem) List(ctx context.Context, prefix string) (map[string][]byte, error) {
	out, _, err := m.ListPrefix(ctx, prefix)
	return out, err
}

// Entries implements Store, sorted by key.
func (m *Mem) Entries(_ context.Context, prefix string) ([]Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return nil, m.fail
	}
	var out []Entry
	for k, e := range m.data {
		if strings.HasPrefix(k, prefix) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// Put implements Store.
func (m *Mem) Put(_ context.Context, key string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return m.fail
	}
	m.put(key, value)
	return nil
}

// PutTTL implements Store.
func (m *Mem) PutTTL(_ context.Context, key string, value []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return m.fail
	}
	m.put(key, value)
	m.expires[key] = time.Now().Add(ttl)
	return nil
}

// PutIfAbsent implements Store.
func (m *Mem) PutIfAbsent(_ context.Context, key string, value []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return false, m.fail
	}
	if _, ok := m.data[key]; ok {
		return false, nil
	}
	m.put(key, value)
	return true, nil
}

// Delete implements Store.
func (m *Mem) Delete(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return false, m.fail
	}
	return m.del(key), nil
}

// Txn implements Store.
func (m *Mem) Txn(_ context.Context, conds []Cond, ops []Op) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return false, m.fail
	}
	for _, c := range conds {
		if m.data[c.Key].ModRev != c.ModRev {
			return false, nil
		}
	}
	for _, o := range ops {
		if o.Delete {
			m.del(o.Key)
		} else {
			m.put(o.Key, o.Value)
		}
	}
	return true, nil
}
