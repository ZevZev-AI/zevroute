// Package state holds counters that bound traffic (window quotas and
// concurrency) and the shared breaker state. Local is the process-local
// implementation for single instances and tests; Redis shares window quotas
// and breakers across replicas.
package state

import (
	"sync"
	"time"
)

// Store reserves capacity. Release functions are idempotent.
type Store interface {
	// ReserveWindow reserves one request in a fixed UTC-aligned window.
	ReserveWindow(key string, limit int, window time.Duration, now time.Time) (release func(), ok bool, err error)
	// AcquireConcurrency takes one concurrency slot.
	AcquireConcurrency(key string, limit int) (release func(), ok bool)
}

// Local is a process-local Store.
type Local struct {
	mu      sync.Mutex
	windows map[string]*windowCount
	active  map[string]int
	kvOnce  sync.Once
	kvs     *localKV
}

type windowCount struct {
	start time.Time
	n     int
}

// NewLocal creates a process-local store.
func NewLocal() *Local {
	return &Local{windows: map[string]*windowCount{}, active: map[string]int{}}
}

// ReserveWindow implements Store.
func (l *Local) ReserveWindow(key string, limit int, window time.Duration, now time.Time) (func(), bool, error) {
	start := now.UTC().Truncate(window)
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.windows[key]
	if w == nil || !w.start.Equal(start) {
		w = &windowCount{start: start}
		l.windows[key] = w
	}
	if w.n >= limit {
		return func() {}, false, nil
	}
	w.n++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if w.start.Equal(start) && w.n > 0 {
				w.n--
			}
		})
	}, true, nil
}

// AcquireConcurrency implements Store.
func (l *Local) AcquireConcurrency(key string, limit int) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active[key] >= limit {
		return func() {}, false
	}
	l.active[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.active[key]--
			l.mu.Unlock()
		})
	}, true
}
