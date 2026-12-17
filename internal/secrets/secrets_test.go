package secrets

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudflare/circl/hpke"
)

var suite = hpke.NewSuite(hpke.KEM_X25519_HKDF_SHA256, hpke.KDF_HKDF_SHA256, hpke.AEAD_ChaCha20Poly1305)

// Interoperability with an independent RFC 9180 implementation, both ways.
func TestHPKEInteropWithCircl(t *testing.T) {
	sk, _ := ecdh.X25519().GenerateKey(rand.Reader)
	infoB, aadB, msg := []byte("info"), []byte("aad"), []byte("upstream-api-key-123456")

	enc, ct, err := hpkeSeal(sk.PublicKey(), infoB, aadB, msg)
	if err != nil {
		t.Fatal(err)
	}
	kem := hpke.KEM_X25519_HKDF_SHA256.Scheme()
	skC, err := kem.UnmarshalBinaryPrivateKey(sk.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	recv, err := suite.NewReceiver(skC, infoB)
	if err != nil {
		t.Fatal(err)
	}
	opener, err := recv.Setup(enc)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := opener.Open(ct, aadB)
	if err != nil || !bytes.Equal(pt, msg) {
		t.Fatalf("circl could not open our ciphertext: %v", err)
	}

	pkC, _ := kem.UnmarshalBinaryPublicKey(sk.PublicKey().Bytes())
	sender, _ := suite.NewSender(pkC, infoB)
	enc2, sealer, err := sender.Setup(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ct2, _ := sealer.Seal(msg, aadB)
	pt2, err := hpkeOpen(sk, enc2, infoB, aadB, ct2)
	if err != nil || !bytes.Equal(pt2, msg) {
		t.Fatalf("we could not open circl's ciphertext: %v", err)
	}
}

func TestSealBindsIDAndKey(t *testing.T) {
	now := time.Now()
	kp, _ := GenerateKeyPair(now)
	ring := Keyring{kp.KID: kp.Private}
	s, err := Seal(kp.Public(now), "relay-key", "  sk-live-abcdef123456  ", "alice", now)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s.Ciphertext, "abcdef") || s.Last4 != "3456" {
		t.Fatalf("sealed = %+v", s)
	}
	if v, err := ring.Open("relay-key", s); err != nil || v != "sk-live-abcdef123456" {
		t.Fatalf("open = %q %v", v, err)
	}
	if _, err := ring.Open("other-id", s); err == nil {
		t.Fatal("a ciphertext moved to another id must not decrypt")
	}
	other, _ := GenerateKeyPair(now)
	if _, err := (Keyring{other.KID: other.Private}).Open("relay-key", s); err == nil {
		t.Fatal("unknown kid must fail")
	}
	s.KID = other.KID
	if _, err := (Keyring{other.KID: other.Private}).Open("relay-key", s); err == nil {
		t.Fatal("a relabelled kid must not decrypt")
	}
	// PEM round trip.
	pairs, err := ParsePEM(kp.MarshalPEM())
	if err != nil || len(pairs) != 1 || pairs[0].KID != kp.KID || !pairs[0].Private.Equal(kp.Private) {
		t.Fatalf("pem: %v", err)
	}
}

type memKV struct {
	mu   sync.Mutex
	data map[string][]byte
	rev  int64
	subs []chan Event
}

func newMem() *memKV { return &memKV{data: map[string][]byte{}} }

func (m *memKV) Get(_ context.Context, k string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[k]
	return v, ok, nil
}
func (m *memKV) List(_ context.Context, p string) (map[string][]byte, error) {
	out, _, err := m.ListPrefix(context.Background(), p)
	return out, err
}
func (m *memKV) ListPrefix(_ context.Context, p string) (map[string][]byte, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string][]byte{}
	for k, v := range m.data {
		if strings.HasPrefix(k, p) {
			out[k] = v
		}
	}
	return out, m.rev, nil
}
func (m *memKV) emit(ev Event) {
	m.rev++
	ev.Revision = m.rev
	for _, c := range m.subs {
		c <- ev
	}
}
func (m *memKV) Put(_ context.Context, k string, v []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[k] = v
	m.emit(Event{Key: k, Value: v})
	return nil
}
func (m *memKV) PutIfAbsent(ctx context.Context, k string, v []byte) (bool, error) {
	m.mu.Lock()
	if _, ok := m.data[k]; ok {
		m.mu.Unlock()
		return false, nil
	}
	m.mu.Unlock()
	return true, m.Put(ctx, k, v)
}
func (m *memKV) Delete(_ context.Context, k string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.data[k]
	delete(m.data, k)
	m.emit(Event{Key: k, Deleted: true})
	return ok, nil
}
func (m *memKV) WatchPrefix(ctx context.Context, _ string, _ int64) <-chan Event {
	c := make(chan Event, 16)
	m.mu.Lock()
	m.subs = append(m.subs, c)
	m.mu.Unlock()
	return c
}

const prefix = "/zevroute/v1"

func TestAdminLifecycleAndRotation(t *testing.T) {
	ctx := context.Background()
	kv := newMem()
	now := time.Now()
	if _, err := Put(ctx, kv, prefix, "a", "value-aaaaaaaaaaaa", "u", now); err != ErrNotInitialized {
		t.Fatalf("put before init: %v", err)
	}
	k1, _ := GenerateKeyPair(now)
	if err := Init(ctx, kv, prefix, k1, now); err != nil {
		t.Fatal(err)
	}
	again, _ := GenerateKeyPair(now)
	if err := Init(ctx, kv, prefix, again, now); err == nil {
		t.Fatal("second init must fail")
	}
	if _, err := Put(ctx, kv, prefix, "relay-1", "sk-relay-one-000001", "alice", now); err != nil {
		t.Fatal(err)
	}
	if _, err := Put(ctx, kv, prefix, "Bad/ID", "x", "alice", now); err == nil {
		t.Fatal("invalid ids must be rejected")
	}
	infos, _ := List(ctx, kv, prefix)
	if len(infos) != 1 || infos[0].ID != "relay-1" || infos[0].KID != k1.KID || infos[0].Last4 != "0001" {
		t.Fatalf("list = %+v", infos)
	}
	raw, _, _ := kv.Get(ctx, SecretKey(prefix, "relay-1"))
	if bytes.Contains(raw, []byte("sk-relay")) {
		t.Fatal("plaintext stored")
	}

	k2, _ := GenerateKeyPair(now)
	if err := AddKey(ctx, kv, prefix, k2, now); err != nil || k2.KID == k1.KID {
		t.Fatal(err)
	}
	if err := AddKey(ctx, kv, prefix, k2, now); err == nil {
		t.Fatal("re-registering a kid must fail")
	}
	// A standby key does not change where new secrets are sealed.
	if s, _ := Put(ctx, kv, prefix, "standby", "value-standby-0001", "u", now); s.KID != k1.KID {
		t.Fatalf("sealed to %s before activation", s.KID)
	}
	_, _ = Delete(ctx, kv, prefix, "standby")
	if err := Activate(ctx, kv, prefix, "k-unknown"); err == nil {
		t.Fatal("activating an unregistered key must fail")
	}
	if err := Activate(ctx, kv, prefix, k2.KID); err != nil {
		t.Fatal(err)
	}
	if _, err := Put(ctx, kv, prefix, "relay-2", "sk-relay-two-000002", "bob", now); err != nil {
		t.Fatal(err)
	}
	// Reseal with only the new key fails for the old entry...
	n, failed, err := Reseal(ctx, kv, prefix, Keyring{k2.KID: k2.Private}, "ops", now)
	if err != nil || n != 0 || len(failed) != 1 || failed[0] != "relay-1" {
		t.Fatalf("reseal without old key: n=%d failed=%v err=%v", n, failed, err)
	}
	// ...and succeeds with both, after which the new key alone opens all.
	n, failed, err = Reseal(ctx, kv, prefix, Keyring{k1.KID: k1.Private, k2.KID: k2.Private}, "ops", now)
	if err != nil || n != 1 || len(failed) != 0 {
		t.Fatalf("reseal: n=%d failed=%v err=%v", n, failed, err)
	}
	ring := Keyring{k2.KID: k2.Private}
	for _, id := range []string{"relay-1", "relay-2"} {
		raw, _, _ := kv.Get(ctx, SecretKey(prefix, id))
		s, _ := DecodeSealed(raw)
		if _, err := ring.Open(id, s); err != nil {
			t.Fatalf("%s after reseal: %v", id, err)
		}
		if id == "relay-1" && s.CreatedBy != "alice" {
			t.Fatal("reseal keeps provenance")
		}
	}
	missing, _ := Missing(ctx, kv, prefix, []string{"relay-1", "nope"})
	if len(missing) != 1 || missing[0] != "nope" {
		t.Fatalf("missing = %v", missing)
	}
}

func TestStoreFollowsChanges(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kv := newMem()
	now := time.Now()
	kp, _ := GenerateKeyPair(now)
	_ = Init(ctx, kv, prefix, kp, now)
	_, _ = Put(ctx, kv, prefix, "a", "secret-value-a-0001", "u", now)
	// An entry sealed to a key the gateway lacks is reported, not fatal.
	foreign, _ := GenerateKeyPair(now)
	bad, _ := Seal(foreign.Public(now), "b", "secret-value-b-0002", "u", now)
	raw, _ := json.Marshal(bad)
	_ = kv.Put(ctx, SecretKey(prefix, "b"), raw)

	var loaded, failedN int
	var mu sync.Mutex
	st := &Store{Source: kv, Prefix: prefix, Ring: Keyring{kp.KID: kp.Private}, OnChange: func(l, f int) {
		mu.Lock()
		loaded, failedN = l, f
		mu.Unlock()
	}}
	rev, err := st.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := st.Lookup("a"); !ok || v != "secret-value-a-0001" {
		t.Fatal("a must load")
	}
	if _, ok := st.Lookup("b"); ok {
		t.Fatal("b must not load")
	}
	if _, failed := st.Status(); !strings.Contains(failed["b"], "does not hold") {
		t.Fatalf("status = %v", failed)
	}
	go st.Run(ctx, rev)
	time.Sleep(10 * time.Millisecond)
	_, _ = Put(ctx, kv, prefix, "c", "secret-value-c-0003", "u", now)
	_, _ = Delete(ctx, kv, prefix, "a")
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		_, hasA := st.Lookup("a")
		_, hasC := st.Lookup("c")
		if !hasA && hasC {
			mu.Lock()
			l, f := loaded, failedN
			mu.Unlock()
			if l != 1 || f != 1 {
				t.Fatalf("counts loaded=%d failed=%d", l, f)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("store did not follow put/delete")
}

// A gateway that has not received a new key keeps serving the last value it
// could open, across watch updates and full resyncs.
func TestStoreKeepsLastGoodValue(t *testing.T) {
	ctx := context.Background()
	kv := newMem()
	now := time.Now()
	k1, _ := GenerateKeyPair(now)
	_ = Init(ctx, kv, prefix, k1, now)
	_, _ = Put(ctx, kv, prefix, "a", "secret-value-a-0001", "u", now)
	st := &Store{Source: kv, Prefix: prefix, Ring: Keyring{k1.KID: k1.Private}}
	if _, err := st.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	k2, _ := GenerateKeyPair(now)
	_ = AddKey(ctx, kv, prefix, k2, now)
	_ = Activate(ctx, kv, prefix, k2.KID)
	if n, _, _ := Reseal(ctx, kv, prefix, Keyring{k1.KID: k1.Private}, "ops", now); n != 1 {
		t.Fatal("reseal")
	}
	raw, _, _ := kv.Get(ctx, SecretKey(prefix, "a"))
	st.mu.Lock()
	st.apply(SecretKey(prefix, "a"), raw, false)
	st.mu.Unlock()
	if v, ok := st.Lookup("a"); !ok || v != "secret-value-a-0001" {
		t.Fatal("watch update to an unknown key dropped the last good value")
	}
	if _, err := st.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if v, ok := st.Lookup("a"); !ok || v != "secret-value-a-0001" {
		t.Fatal("resync dropped the last good value")
	}
	if _, failed := st.Status(); failed["a"] == "" {
		t.Fatal("the problem must still be reported")
	}
	// Deletion is honoured on resync.
	_, _ = kv.Delete(ctx, SecretKey(prefix, "a"))
	if _, err := st.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Lookup("a"); ok {
		t.Fatal("deleted secret survived resync")
	}
}
