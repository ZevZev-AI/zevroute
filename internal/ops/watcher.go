package ops

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/kv"
)

// Watcher keeps the data plane's copy of the switches. It watches for
// changes and re-reads the whole prefix periodically, which also proves the
// store is reachable: after StaleAfter without a successful read the view
// turns stale and fail-open switches stop applying.
type Watcher struct {
	Source      kv.Source
	Prefix      string
	StaleAfter  time.Duration // default 60s
	ResyncEvery time.Duration // default 10s
	Log         *slog.Logger
	OnChange    func(n int)
	Now         func() time.Time

	mu       sync.RWMutex
	switches map[string]Switch
	lastOK   time.Time
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) staleAfter() time.Duration {
	if w.StaleAfter > 0 {
		return w.StaleAfter
	}
	return 60 * time.Second
}

// Current returns the switches in force now.
func (w *Watcher) Current() *View {
	if w == nil {
		return nil
	}
	now := w.now()
	w.mu.RLock()
	defer w.mu.RUnlock()
	list := make([]Switch, 0, len(w.switches))
	for _, s := range w.switches {
		list = append(list, s)
	}
	return NewView(list, now.Sub(w.lastOK) > w.staleAfter())
}

// Status reports how many switches are held and whether they are stale.
func (w *Watcher) Status() (n int, lastOK time.Time, stale bool) {
	now := w.now()
	w.mu.RLock()
	defer w.mu.RUnlock()
	return len(w.switches), w.lastOK, now.Sub(w.lastOK) > w.staleAfter()
}

// Sync reads every switch once. A read that hangs (an unreachable store
// often hangs rather than fails) is abandoned after 5s.
func (w *Watcher) Sync(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	all, rev, err := w.Source.ListPrefix(ctx, w.Prefix+SwitchesPrefix)
	if err != nil {
		return 0, err
	}
	m := map[string]Switch{}
	for k, data := range all {
		s, err := Decode(data)
		if err != nil {
			if w.Log != nil {
				w.Log.Warn("ignoring malformed switch", "key", k, "error", err)
			}
			continue
		}
		m[k] = s
	}
	w.mu.Lock()
	w.switches, w.lastOK = m, w.now()
	w.mu.Unlock()
	w.changed(len(m))
	return rev, nil
}

func (w *Watcher) apply(ev kv.Event) {
	w.mu.Lock()
	if ev.Deleted {
		delete(w.switches, ev.Key)
	} else if s, err := Decode(ev.Value); err == nil {
		w.switches[ev.Key] = s
	} else if w.Log != nil {
		w.Log.Warn("ignoring malformed switch", "key", ev.Key, "error", err)
	}
	w.lastOK = w.now()
	n := len(w.switches)
	w.mu.Unlock()
	w.changed(n)
}

func (w *Watcher) changed(n int) {
	if w.OnChange != nil {
		w.OnChange(n)
	}
}

// Run follows changes until ctx ends. rev <= 0 means Run syncs first.
func (w *Watcher) Run(ctx context.Context, rev int64) {
	every := w.ResyncEvery
	if every <= 0 {
		every = 10 * time.Second
	}
	backoff := time.Second
	for ctx.Err() == nil {
		if rev <= 0 {
			if r, err := w.Sync(ctx); err == nil {
				rev, backoff = r, time.Second
			}
		}
		if rev > 0 {
			w.follow(ctx, rev, every)
			rev = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 4*time.Second {
			backoff *= 2
		}
	}
}

// follow watches until the watch breaks or a periodic read fails.
func (w *Watcher) follow(ctx context.Context, rev int64, every time.Duration) {
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := w.Source.WatchPrefix(wctx, w.Prefix+SwitchesPrefix, rev)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok || ev.Err != nil {
				if w.Log != nil && ctx.Err() == nil {
					w.Log.Warn("switch watch interrupted; resynchronizing")
				}
				return
			}
			w.apply(ev)
		case <-tick.C:
			if _, err := w.Sync(ctx); err != nil {
				if w.Log != nil {
					w.Log.Warn("switch store unreachable", "error", err)
				}
				return
			}
		}
	}
}
