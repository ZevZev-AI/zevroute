package server_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/secrets"
)

// memEtcd is an in-memory stand-in for etcd that serves both the admin
// (zrctl) and the gateway (watch) views.
type memEtcd struct {
	mu   sync.Mutex
	data map[string][]byte
	rev  int64
	subs []chan secrets.Event
}

func newMemEtcd() *memEtcd { return &memEtcd{data: map[string][]byte{}} }

func (m *memEtcd) emit(ev secrets.Event) {
	for _, c := range m.subs {
		c <- ev
	}
}

func (m *memEtcd) Get(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[key]
	return v, ok, nil
}

func (m *memEtcd) List(ctx context.Context, prefix string) (map[string][]byte, error) {
	out, _, err := m.ListPrefix(ctx, prefix)
	return out, err
}

func (m *memEtcd) Put(_ context.Context, key string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rev++
	m.data[key] = value
	m.emit(secrets.Event{Key: key, Value: value, Revision: m.rev})
	return nil
}

func (m *memEtcd) PutIfAbsent(ctx context.Context, key string, value []byte) (bool, error) {
	if _, ok, _ := m.Get(ctx, key); ok {
		return false, nil
	}
	return true, m.Put(ctx, key, value)
}

func (m *memEtcd) Delete(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[key]; !ok {
		return false, nil
	}
	m.rev++
	delete(m.data, key)
	m.emit(secrets.Event{Key: key, Deleted: true, Revision: m.rev})
	return true, nil
}

func (m *memEtcd) ListPrefix(_ context.Context, prefix string) (map[string][]byte, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string][]byte{}
	for k, v := range m.data {
		if strings.HasPrefix(k, prefix) {
			out[k] = v
		}
	}
	return out, m.rev, nil
}

// WatchPrefix delivers events synchronously (buffered), which is enough for
// a single watcher in tests.
func (m *memEtcd) WatchPrefix(ctx context.Context, prefix string, _ int64) <-chan secrets.Event {
	in := make(chan secrets.Event, 64)
	out := make(chan secrets.Event)
	m.mu.Lock()
	m.subs = append(m.subs, in)
	m.mu.Unlock()
	go func() {
		defer close(out)
		for {
			select {
			case ev := <-in:
				if !strings.HasPrefix(ev.Key, prefix) {
					continue
				}
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestManagedSecretCredentials(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const prefix = "/zevroute/v1"
	now := time.Now()
	etcd := newMemEtcd()
	kp, _ := secrets.GenerateKeyPair(now)
	if err := secrets.Init(ctx, etcd, prefix, kp, now); err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.Put(ctx, etcd, prefix, "relay-s1", "sk-managed-one", "ops", now); err != nil {
		t.Fatal(err)
	}

	h := newHarness(t)
	st := &secrets.Store{Source: etcd, Prefix: prefix, Ring: secrets.Keyring{kp.KID: kp.Private}}
	rev, err := st.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	go st.Run(ctx, rev)
	h.exec.Keys.Secrets = st

	// The sealed value reaches the upstream as a bearer token.
	r := h.call("secrets", text)
	expect(t, r, 200, "sec", "")
	if got := h.mock.LastHeader("m-sec").Get("Authorization"); got != "Bearer sk-managed-one" {
		t.Fatalf("authorization = %q", got)
	}

	// Deleting s1 and adding s2 takes effect without a release: the pool
	// passes over the unresolvable key.
	if _, err := secrets.Delete(ctx, etcd, prefix, "relay-s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.Put(ctx, etcd, prefix, "relay-s2", "sk-managed-two", "ops", now); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		_, has1 := st.Lookup("relay-s1")
		_, has2 := st.Lookup("relay-s2")
		return !has1 && has2
	})
	r = h.call("secrets", text)
	expect(t, r, 200, "sec", "")
	if got := h.mock.LastHeader("m-sec").Get("Authorization"); got != "Bearer sk-managed-two" {
		t.Fatalf("authorization after rotation = %q", got)
	}

	// With no usable secret the target is skipped, not attempted with an
	// empty key, and the chain degrades.
	if _, err := secrets.Delete(ctx, etcd, prefix, "relay-s2"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { _, ok := st.Lookup("relay-s2"); return !ok })
	calls := h.mock.Calls("m-sec")
	r = h.call("secrets", text)
	expect(t, r, 200, "c", "L2")
	if h.mock.Calls("m-sec") != calls {
		t.Fatal("target without a credential must not be attempted")
	}
	if !strings.Contains(outcomes(r.trace), "no_credential") {
		t.Fatalf("trace = %s", outcomes(r.trace))
	}
}
