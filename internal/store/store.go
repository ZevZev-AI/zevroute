// Package store loads releases into the data plane: etcd (active pointer +
// immutable release), a local last-known-good file, and a bootstrap file.
// The control plane is never on the request path; on etcd failure the
// current snapshot keeps serving (layer L7).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
)

// Key layout under the configurable prefix (default /zevroute/v1).
const (
	ActiveKey      = "/config/active"
	ReleasesPrefix = "/config/releases/"
)

// Active is the value of the active pointer.
type Active struct {
	Release string    `json:"release"`
	By      string    `json:"by,omitempty"`
	At      time.Time `json:"at,omitempty"`
	Note    string    `json:"note,omitempty"`
	// Previous is the release this one replaced (the default rollback target).
	Previous string `json:"previous,omitempty"`
}

// KV is the subset of etcd the loader needs; tests provide a fake.
type KV interface {
	Get(ctx context.Context, key string) (value []byte, modRevision int64, found bool, err error)
	// Watch delivers the new value of key each time it changes. The channel
	// closes when ctx ends or the watch breaks.
	Watch(ctx context.Context, key string, afterRevision int64) <-chan WatchEvent
}

// WatchEvent is one observed change.
type WatchEvent struct {
	Value    []byte
	Revision int64
	Deleted  bool
}

// Loader owns the active snapshot.
type Loader struct {
	KV        KV
	Prefix    string
	LKGPath   string
	Bootstrap string
	OnLoad    func(*config.Snapshot)
	// Prepare readies runtime resources a snapshot needs (plugins) before
	// it is activated; an error rejects the snapshot.
	Prepare  func(context.Context, *config.Snapshot) error
	OnReject func(release string, err error)
	Log      *slog.Logger

	current atomic.Pointer[config.Snapshot]
}

// Current returns the active snapshot (nil before the first load).
func (l *Loader) Current() *config.Snapshot { return l.current.Load() }

// lkg is the on-disk format of the last-known-good file.
type lkg struct {
	Release  string `json:"release"`
	Revision int64  `json:"revision"`
	Document []byte `json:"document"`
}

// Start performs the initial load: etcd, then LKG, then bootstrap.
func (l *Loader) Start(ctx context.Context) error {
	if l.KV != nil {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := l.loadFromKV(cctx)
		cancel()
		if err == nil {
			return nil
		}
		l.Log.Warn("etcd load failed, trying last-known-good", "error", err)
	}
	if l.LKGPath != "" {
		if err := l.loadLKG(ctx); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			l.Log.Warn("last-known-good unusable", "error", err)
		}
	}
	if l.Bootstrap != "" {
		data, err := os.ReadFile(l.Bootstrap)
		if err != nil {
			return fmt.Errorf("read bootstrap: %w", err)
		}
		snap, err := config.Load(data, "bootstrap", 0, "bootstrap")
		if err == nil {
			err = l.prepare(ctx, snap)
		}
		if err != nil {
			return fmt.Errorf("bootstrap: %w", err)
		}
		l.activate(snap, false)
		return nil
	}
	return errors.New("no configuration available (etcd, last-known-good and bootstrap all missing)")
}

func (l *Loader) loadFromKV(ctx context.Context) error {
	val, rev, found, err := l.KV.Get(ctx, l.Prefix+ActiveKey)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("no active release published")
	}
	return l.applyActive(ctx, val, rev)
}

func (l *Loader) applyActive(ctx context.Context, val []byte, rev int64) error {
	var a Active
	if err := json.Unmarshal(val, &a); err != nil || a.Release == "" {
		return fmt.Errorf("malformed active pointer")
	}
	if cur := l.current.Load(); cur != nil && cur.Release == a.Release && cur.Source == "etcd" {
		return nil
	}
	doc, _, found, err := l.KV.Get(ctx, l.Prefix+ReleasesPrefix+a.Release)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("release %q not found", a.Release)
	}
	snap, err := config.Load(doc, a.Release, rev, "etcd")
	if err == nil {
		err = l.prepare(ctx, snap)
	}
	if err != nil {
		if l.OnReject != nil {
			l.OnReject(a.Release, err)
		}
		return fmt.Errorf("release %q rejected: %w", a.Release, err)
	}
	l.activate(snap, true)
	return nil
}

func (l *Loader) activate(snap *config.Snapshot, persist bool) {
	l.current.Store(snap)
	l.Log.Info("configuration activated", "release", snap.Release, "source", snap.Source)
	if persist && l.LKGPath != "" {
		if err := l.writeLKG(snap); err != nil {
			l.Log.Warn("write last-known-good failed", "error", err)
		}
	}
	if l.OnLoad != nil {
		l.OnLoad(snap)
	}
}

func (l *Loader) writeLKG(snap *config.Snapshot) error {
	data, err := json.Marshal(lkg{Release: snap.Release, Revision: snap.Revision, Document: snap.Raw})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.LKGPath), 0o700); err != nil {
		return err
	}
	tmp := l.LKGPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.LKGPath)
}

func (l *Loader) prepare(ctx context.Context, snap *config.Snapshot) error {
	if l.Prepare == nil || len(snap.Plugins) == 0 {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return l.Prepare(pctx, snap)
}

func (l *Loader) loadLKG(ctx context.Context) error {
	data, err := os.ReadFile(l.LKGPath)
	if err != nil {
		return err
	}
	var f lkg
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	snap, err := config.Load(f.Document, f.Release, f.Revision, "lkg")
	if err == nil {
		err = l.prepare(ctx, snap)
	}
	if err != nil {
		return err
	}
	l.activate(snap, false)
	return nil
}

// Run keeps the snapshot in sync with etcd until ctx ends. Failures keep the
// current snapshot and retry with backoff.
func (l *Loader) Run(ctx context.Context) {
	if l.KV == nil {
		return
	}
	backoff := time.Second
	for ctx.Err() == nil {
		gctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		val, rev, found, err := l.KV.Get(gctx, l.Prefix+ActiveKey)
		if err == nil && found {
			if aerr := l.applyActive(gctx, val, rev); aerr != nil {
				l.Log.Warn("apply active release failed", "error", aerr)
			}
		}
		cancel()
		if err != nil {
			l.Log.Warn("etcd read failed; serving current snapshot", "error", err)
		} else {
			backoff = time.Second
			for ev := range l.KV.Watch(ctx, l.Prefix+ActiveKey, rev) {
				if ev.Deleted {
					l.Log.Warn("active pointer deleted; keeping current snapshot")
					continue
				}
				actx, acancel := context.WithTimeout(ctx, 5*time.Second)
				if err := l.applyActive(actx, ev.Value, ev.Revision); err != nil {
					l.Log.Warn("apply active release failed", "error", err)
				}
				acancel()
			}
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
