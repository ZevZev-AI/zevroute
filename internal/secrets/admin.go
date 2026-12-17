package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// AdminKV is the control plane's view of the store (zrctl, Console).
type AdminKV interface {
	Get(ctx context.Context, key string) ([]byte, bool, error)
	List(ctx context.Context, prefix string) (map[string][]byte, error)
	Put(ctx context.Context, key string, value []byte) error
	// PutIfAbsent writes only when key does not exist.
	PutIfAbsent(ctx context.Context, key string, value []byte) (bool, error)
	Delete(ctx context.Context, key string) (bool, error)
}

// ErrNotInitialized means no active public key exists yet.
var ErrNotInitialized = errors.New("secret store is not initialized: run zrctl secrets init")

// Init registers kp as the first active key. Generate kp with
// GenerateKeyPair and save its private half before calling Init, so an active
// key never exists without a private key on disk.
func Init(ctx context.Context, kv AdminKV, prefix string, kp KeyPair, now time.Time) error {
	if _, ok, err := kv.Get(ctx, prefix+ActiveKey); err != nil {
		return err
	} else if ok {
		return errors.New("secret store already initialized (use rotate for a new key pair)")
	}
	if err := addKey(ctx, kv, prefix, kp, now); err != nil {
		return err
	}
	ok, err := kv.PutIfAbsent(ctx, prefix+ActiveKey, []byte(kp.KID))
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("secret store was initialized concurrently")
	}
	return nil
}

// AddKey registers kp as a standby key; secrets are still sealed to the
// active key. Rotation is AddKey, deploy the private key to every gateway,
// Activate, then Reseal.
func AddKey(ctx context.Context, kv AdminKV, prefix string, kp KeyPair, now time.Time) error {
	if _, ok, err := kv.Get(ctx, prefix+ActiveKey); err != nil {
		return err
	} else if !ok {
		return ErrNotInitialized
	}
	return addKey(ctx, kv, prefix, kp, now)
}

// Activate makes a registered key the one new secrets are sealed to.
func Activate(ctx context.Context, kv AdminKV, prefix, kid string) error {
	if _, ok, err := kv.Get(ctx, prefix+ActiveKey); err != nil {
		return err
	} else if !ok {
		return ErrNotInitialized
	}
	if _, ok, err := kv.Get(ctx, PublicKeyKey(prefix, kid)); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("key %s is not registered", kid)
	}
	return kv.Put(ctx, prefix+ActiveKey, []byte(kid))
}

func addKey(ctx context.Context, kv AdminKV, prefix string, kp KeyPair, now time.Time) error {
	pub, _ := json.Marshal(kp.Public(now))
	ok, err := kv.PutIfAbsent(ctx, PublicKeyKey(prefix, kp.KID), pub)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("key id " + kp.KID + " already registered")
	}
	return nil
}

// ActivePublic returns the key new secrets are sealed to.
func ActivePublic(ctx context.Context, kv AdminKV, prefix string) (PublicKey, error) {
	kid, ok, err := kv.Get(ctx, prefix+ActiveKey)
	if err != nil {
		return PublicKey{}, err
	}
	if !ok {
		return PublicKey{}, ErrNotInitialized
	}
	raw, ok, err := kv.Get(ctx, PublicKeyKey(prefix, string(kid)))
	if err != nil {
		return PublicKey{}, err
	}
	if !ok {
		return PublicKey{}, fmt.Errorf("active key %s has no public key", kid)
	}
	var pub PublicKey
	if err := json.Unmarshal(raw, &pub); err != nil {
		return PublicKey{}, err
	}
	return pub, nil
}

// Put seals value to the active key and stores it as id (create or replace).
func Put(ctx context.Context, kv AdminKV, prefix, id, value, by string, now time.Time) (Sealed, error) {
	pub, err := ActivePublic(ctx, kv, prefix)
	if err != nil {
		return Sealed{}, err
	}
	s, err := Seal(pub, id, value, by, now)
	if err != nil {
		return Sealed{}, err
	}
	data, _ := json.Marshal(s)
	return s, kv.Put(ctx, SecretKey(prefix, id), data)
}

// Info describes a stored secret without its value.
type Info struct {
	ID        string    `json:"id"`
	KID       string    `json:"kid"`
	Last4     string    `json:"last4,omitempty"`
	CreatedBy string    `json:"created_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// List returns every stored secret's metadata, sorted by id.
func List(ctx context.Context, kv AdminKV, prefix string) ([]Info, error) {
	all, err := kv.List(ctx, prefix+Prefix)
	if err != nil {
		return nil, err
	}
	var out []Info
	for key, data := range all {
		id := strings.TrimPrefix(key, prefix+Prefix)
		if strings.HasPrefix(id, "_") || !ValidID(id) {
			continue
		}
		s, err := DecodeSealed(data)
		if err != nil {
			continue
		}
		out = append(out, Info{ID: id, KID: s.KID, Last4: s.Last4, CreatedBy: s.CreatedBy, CreatedAt: s.CreatedAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Delete removes a secret.
func Delete(ctx context.Context, kv AdminKV, prefix, id string) (bool, error) {
	if !ValidID(id) {
		return false, fmt.Errorf("invalid secret id %q", id)
	}
	return kv.Delete(ctx, SecretKey(prefix, id))
}

// Missing returns the ids among ids that are not stored.
func Missing(ctx context.Context, kv AdminKV, prefix string, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		_, ok, err := kv.Get(ctx, SecretKey(prefix, id))
		if err != nil {
			return nil, err
		}
		if !ok {
			out = append(out, id)
		}
	}
	return out, nil
}

// Reseal re-encrypts every secret not sealed to the active key. ring must
// hold the old private keys. It returns how many secrets were resealed and
// the ids it could not open.
func Reseal(ctx context.Context, kv AdminKV, prefix string, ring Keyring, by string, now time.Time) (int, []string, error) {
	pub, err := ActivePublic(ctx, kv, prefix)
	if err != nil {
		return 0, nil, err
	}
	all, err := kv.List(ctx, prefix+Prefix)
	if err != nil {
		return 0, nil, err
	}
	n := 0
	var failed []string
	for key, data := range all {
		id := strings.TrimPrefix(key, prefix+Prefix)
		if strings.HasPrefix(id, "_") || !ValidID(id) {
			continue
		}
		s, err := DecodeSealed(data)
		if err != nil || s.KID == pub.KID {
			continue
		}
		value, err := ring.Open(id, s)
		if err != nil {
			failed = append(failed, id)
			continue
		}
		ns, err := Seal(pub, id, value, by, now)
		if err != nil {
			return n, failed, err
		}
		ns.CreatedBy, ns.CreatedAt = s.CreatedBy, s.CreatedAt
		out, _ := json.Marshal(ns)
		if err := kv.Put(ctx, key, out); err != nil {
			return n, failed, err
		}
		n++
	}
	sort.Strings(failed)
	return n, failed, nil
}
