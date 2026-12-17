package secrets

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Event is one change under the secrets prefix.
type Event struct {
	Key      string
	Value    []byte
	Deleted  bool
	Revision int64
	// Err ends the watch; the store resynchronizes.
	Err error
}

// Source is the gateway's read-only view of the store.
type Source interface {
	ListPrefix(ctx context.Context, prefix string) (map[string][]byte, int64, error)
	WatchPrefix(ctx context.Context, prefix string, afterRevision int64) <-chan Event
}

// Store keeps decrypted secrets in memory and follows changes. Plaintext
// never leaves the process.
type Store struct {
	Source Source
	Prefix string // release prefix, e.g. /zevroute/v1
	Ring   Keyring
	Log    *slog.Logger
	// OnChange reports how many secrets are usable and how many are not.
	OnChange func(loaded, failed int)

	mu     sync.RWMutex
	values map[string]string
	errs   map[string]string
}

// Lookup returns the plaintext of id.
func (s *Store) Lookup(id string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.values[id]
	return v, ok
}

// Status lists unusable secrets and why (no values).
func (s *Store) Status() (loaded int, failed map[string]string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	failed = make(map[string]string, len(s.errs))
	for k, v := range s.errs {
		failed[k] = v
	}
	return len(s.values), failed
}

func (s *Store) idOf(key string) (string, bool) {
	id := strings.TrimPrefix(key, s.Prefix+Prefix)
	if id == key || strings.HasPrefix(id, "_") || !ValidID(id) {
		return "", false
	}
	return id, true
}

// apply decrypts one entry; caller holds the lock.
func (s *Store) apply(key string, data []byte, deleted bool) {
	id, ok := s.idOf(key)
	if !ok {
		return
	}
	delete(s.errs, id)
	if deleted {
		delete(s.values, id)
		return
	}
	sealed, err := DecodeSealed(data)
	if err == nil {
		var v string
		if v, err = s.Ring.Open(id, sealed); err == nil {
			s.values[id] = v
			return
		}
	}
	// Keep serving the last value that opened (e.g. after a reseal to a key
	// this instance does not hold yet) and report the problem.
	s.errs[id] = err.Error()
	if s.Log != nil {
		s.Log.Warn("managed secret unusable", "id", id, "error", err)
	}
}

func (s *Store) changed() {
	if s.OnChange != nil {
		s.OnChange(len(s.values), len(s.errs))
	}
}

// Sync loads every secret once and returns the revision to watch from.
func (s *Store) Sync(ctx context.Context) (int64, error) {
	all, rev, err := s.Source.ListPrefix(ctx, s.Prefix+Prefix)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values = map[string]string{}
	}
	s.errs = map[string]string{}
	present := map[string]bool{}
	for k, v := range all {
		if id, ok := s.idOf(k); ok {
			present[id] = true
		}
		s.apply(k, v, false)
	}
	for id := range s.values {
		if !present[id] {
			delete(s.values, id)
		}
	}
	s.changed()
	return rev, nil
}

// Run follows changes until ctx ends, resynchronizing after watch errors.
// rev <= 0 means the initial Sync failed; Run syncs before watching. The last
// good values stay usable while the source is unreachable.
func (s *Store) Run(ctx context.Context, rev int64) {
	backoff := time.Second
	for ctx.Err() == nil {
		if rev <= 0 {
			if r, err := s.Sync(ctx); err == nil {
				rev = r
				backoff = time.Second
			}
		}
		if rev > 0 {
			for ev := range s.Source.WatchPrefix(ctx, s.Prefix+Prefix, rev) {
				if ev.Err != nil {
					if s.Log != nil {
						s.Log.Warn("secrets watch interrupted; resynchronizing", "error", ev.Err)
					}
					break
				}
				s.mu.Lock()
				s.apply(ev.Key, ev.Value, ev.Deleted)
				s.changed()
				s.mu.Unlock()
				rev = ev.Revision
				backoff = time.Second
			}
			// Resync after any interruption: events may have been missed.
			rev = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}
