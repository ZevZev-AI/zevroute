package store

import (
	"context"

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
