package store

import (
	"context"
	"errors"

	"github.com/ZevZev-AI/zevroute/internal/secrets"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// EtcdKV adapts an etcd client to KV.
type EtcdKV struct{ Client *clientv3.Client }

// Get implements KV.
func (e EtcdKV) Get(ctx context.Context, key string) ([]byte, int64, bool, error) {
	resp, err := e.Client.Get(ctx, key)
	if err != nil {
		return nil, 0, false, err
	}
	if len(resp.Kvs) == 0 {
		return nil, resp.Header.Revision, false, nil
	}
	return resp.Kvs[0].Value, resp.Header.Revision, true, nil
}

// Watch implements KV.
func (e EtcdKV) Watch(ctx context.Context, key string, afterRevision int64) <-chan WatchEvent {
	out := make(chan WatchEvent)
	go func() {
		defer close(out)
		wctx, cancel := context.WithCancel(clientv3.WithRequireLeader(ctx))
		defer cancel()
		for resp := range e.Client.Watch(wctx, key, clientv3.WithRev(afterRevision+1)) {
			if resp.Err() != nil {
				return
			}
			for _, ev := range resp.Events {
				we := WatchEvent{Revision: ev.Kv.ModRevision, Deleted: ev.Type == clientv3.EventTypeDelete}
				if !we.Deleted {
					we.Value = ev.Kv.Value
				}
				select {
				case out <- we:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

// ListPrefix returns every key under prefix and the store revision it was
// read at (secrets.Source).
func (e EtcdKV) ListPrefix(ctx context.Context, prefix string) (map[string][]byte, int64, error) {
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

// WatchPrefix streams changes under prefix after afterRevision
// (secrets.Source). A broken watch yields one event with Err set.
func (e EtcdKV) WatchPrefix(ctx context.Context, prefix string, afterRevision int64) <-chan secrets.Event {
	out := make(chan secrets.Event)
	go func() {
		defer close(out)
		wctx, cancel := context.WithCancel(clientv3.WithRequireLeader(ctx))
		defer cancel()
		send := func(ev secrets.Event) bool {
			select {
			case out <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for resp := range e.Client.Watch(wctx, prefix, clientv3.WithPrefix(), clientv3.WithRev(afterRevision+1)) {
			if err := resp.Err(); err != nil {
				send(secrets.Event{Err: err})
				return
			}
			for _, ev := range resp.Events {
				se := secrets.Event{Key: string(ev.Kv.Key), Revision: ev.Kv.ModRevision, Deleted: ev.Type == clientv3.EventTypeDelete}
				if !se.Deleted {
					se.Value = ev.Kv.Value
				}
				if !send(se) {
					return
				}
			}
		}
		if ctx.Err() == nil {
			send(secrets.Event{Err: errors.New("etcd watch closed")})
		}
	}()
	return out
}

// EtcdAdmin adapts an etcd client to secrets.AdminKV.
type EtcdAdmin struct{ Client *clientv3.Client }

// Get implements secrets.AdminKV.
func (e EtcdAdmin) Get(ctx context.Context, key string) ([]byte, bool, error) {
	resp, err := e.Client.Get(ctx, key)
	if err != nil || len(resp.Kvs) == 0 {
		return nil, false, err
	}
	return resp.Kvs[0].Value, true, nil
}

// List implements secrets.AdminKV.
func (e EtcdAdmin) List(ctx context.Context, prefix string) (map[string][]byte, error) {
	m, _, err := EtcdKV(e).ListPrefix(ctx, prefix)
	return m, err
}

// Put implements secrets.AdminKV.
func (e EtcdAdmin) Put(ctx context.Context, key string, value []byte) error {
	_, err := e.Client.Put(ctx, key, string(value))
	return err
}

// PutIfAbsent implements secrets.AdminKV with a create-revision guard.
func (e EtcdAdmin) PutIfAbsent(ctx context.Context, key string, value []byte) (bool, error) {
	resp, err := e.Client.Txn(ctx).
		If(clientv3.Compare(clientv3.CreateRevision(key), "=", 0)).
		Then(clientv3.OpPut(key, string(value))).
		Commit()
	if err != nil {
		return false, err
	}
	return resp.Succeeded, nil
}

// Delete implements secrets.AdminKV.
func (e EtcdAdmin) Delete(ctx context.Context, key string) (bool, error) {
	resp, err := e.Client.Delete(ctx, key)
	if err != nil {
		return false, err
	}
	return resp.Deleted > 0, nil
}
