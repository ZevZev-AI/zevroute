package kv

import (
	"context"
	"errors"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// Etcd adapts an etcd client to Store.
type Etcd struct{ Client *clientv3.Client }

// ListPrefix implements Source.
func (e Etcd) ListPrefix(ctx context.Context, prefix string) (map[string][]byte, int64, error) {
	resp, err := e.Client.Get(ctx, prefix, clientv3.WithPrefix())
	if err != nil {
		return nil, 0, err
	}
	out := make(map[string][]byte, len(resp.Kvs))
	for _, kv := range resp.Kvs {
		out[string(kv.Key)] = kv.Value
	}
	return out, resp.Header.Revision, nil
}

// WatchPrefix implements Source.
func (e Etcd) WatchPrefix(ctx context.Context, prefix string, afterRevision int64) <-chan Event {
	out := make(chan Event)
	go func() {
		defer close(out)
		wctx, cancel := context.WithCancel(clientv3.WithRequireLeader(ctx))
		defer cancel()
		send := func(ev Event) bool {
			select {
			case out <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for resp := range e.Client.Watch(wctx, prefix, clientv3.WithPrefix(), clientv3.WithRev(afterRevision+1)) {
			if err := resp.Err(); err != nil {
				send(Event{Err: err})
				return
			}
			for _, ev := range resp.Events {
				se := Event{Key: string(ev.Kv.Key), Revision: ev.Kv.ModRevision, Deleted: ev.Type == clientv3.EventTypeDelete}
				if !se.Deleted {
					se.Value = ev.Kv.Value
				}
				if !send(se) {
					return
				}
			}
		}
		if ctx.Err() == nil {
			send(Event{Err: errors.New("etcd watch closed")})
		}
	}()
	return out
}

// Get implements Store.
func (e Etcd) Get(ctx context.Context, key string) ([]byte, bool, error) {
	en, ok, err := e.GetEntry(ctx, key)
	return en.Value, ok, err
}

// GetEntry implements Store.
func (e Etcd) GetEntry(ctx context.Context, key string) (Entry, bool, error) {
	resp, err := e.Client.Get(ctx, key)
	if err != nil || len(resp.Kvs) == 0 {
		return Entry{}, false, err
	}
	k := resp.Kvs[0]
	return Entry{Key: key, Value: k.Value, CreateRev: k.CreateRevision, ModRev: k.ModRevision}, true, nil
}

// List implements Store.
func (e Etcd) List(ctx context.Context, prefix string) (map[string][]byte, error) {
	m, _, err := e.ListPrefix(ctx, prefix)
	return m, err
}

// Entries implements Store, sorted by key.
func (e Etcd) Entries(ctx context.Context, prefix string) ([]Entry, error) {
	resp, err := e.Client.Get(ctx, prefix, clientv3.WithPrefix(), clientv3.WithSort(clientv3.SortByKey, clientv3.SortAscend))
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(resp.Kvs))
	for _, k := range resp.Kvs {
		out = append(out, Entry{Key: string(k.Key), Value: k.Value, CreateRev: k.CreateRevision, ModRev: k.ModRevision})
	}
	return out, nil
}

// Put implements Store.
func (e Etcd) Put(ctx context.Context, key string, value []byte) error {
	_, err := e.Client.Put(ctx, key, string(value))
	return err
}

// PutTTL implements Store with a fresh lease; the key vanishes when the
// lease expires.
func (e Etcd) PutTTL(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	secs := int64((ttl + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	lease, err := e.Client.Grant(ctx, secs)
	if err != nil {
		return err
	}
	_, err = e.Client.Put(ctx, key, string(value), clientv3.WithLease(lease.ID))
	return err
}

// PutIfAbsent implements Store.
func (e Etcd) PutIfAbsent(ctx context.Context, key string, value []byte) (bool, error) {
	return e.Txn(ctx, []Cond{{Key: key}}, []Op{{Key: key, Value: value}})
}

// Delete implements Store.
func (e Etcd) Delete(ctx context.Context, key string) (bool, error) {
	resp, err := e.Client.Delete(ctx, key)
	if err != nil {
		return false, err
	}
	return resp.Deleted > 0, nil
}

// Txn implements Store.
func (e Etcd) Txn(ctx context.Context, conds []Cond, ops []Op) (bool, error) {
	cmps := make([]clientv3.Cmp, 0, len(conds))
	for _, c := range conds {
		cmps = append(cmps, clientv3.Compare(clientv3.ModRevision(c.Key), "=", c.ModRev))
	}
	puts := make([]clientv3.Op, 0, len(ops))
	for _, o := range ops {
		if o.Delete {
			puts = append(puts, clientv3.OpDelete(o.Key))
		} else {
			puts = append(puts, clientv3.OpPut(o.Key, string(o.Value)))
		}
	}
	resp, err := e.Client.Txn(ctx).If(cmps...).Then(puts...).Commit()
	if err != nil {
		return false, err
	}
	return resp.Succeeded, nil
}
