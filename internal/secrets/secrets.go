// Package secrets is the managed secret store (design §2.9.5): upstream keys
// are sealed to a public key with HPKE and kept in etcd as ciphertext. Only
// the gateway holds the private key; the control plane (zrctl, Console) can
// add or replace secrets but never read them back.
//
// etcd layout under the release prefix:
//
//	/secrets/<id>              sealed secret (JSON)
//	/secrets/_keys/<kid>.pub   public key (JSON)
//	/secrets/_keys/active      kid new secrets are sealed to
package secrets

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Key layout relative to the release prefix.
const (
	Prefix     = "/secrets/"
	KeysPrefix = "/secrets/_keys/"
	ActiveKey  = "/secrets/_keys/active"
)

// RefScheme is the credential reference scheme for managed secrets.
const RefScheme = "secret://"

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// ValidID reports whether id can name a secret.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// SecretKey is where the sealed secret id lives.
func SecretKey(prefix, id string) string { return prefix + Prefix + id }

// PublicKeyKey is where the public key kid lives.
func PublicKeyKey(prefix, kid string) string { return prefix + KeysPrefix + kid + ".pub" }

const (
	pemType = "ZEVROUTE SECRET KEY"
	info    = "zevroute/v1 sealed secret"
)

// aad binds a ciphertext to its secret id and key id, so a ciphertext
// copied under another id does not decrypt.
func aad(id, kid string) []byte { return []byte("zevroute/v1\x00" + id + "\x00" + kid) }

// KeyPair is one sealing key pair.
type KeyPair struct {
	KID     string
	Private *ecdh.PrivateKey
}

// PublicKey is the stored public half.
type PublicKey struct {
	KID       string    `json:"kid"`
	Key       string    `json:"public_key"` // base64
	CreatedAt time.Time `json:"created_at"`
}

// Sealed is one stored secret.
type Sealed struct {
	Version    int       `json:"v"`
	KID        string    `json:"kid"`
	Enc        string    `json:"enc"`
	Ciphertext string    `json:"ct"`
	Last4      string    `json:"last4,omitempty"`
	CreatedBy  string    `json:"created_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// GenerateKeyPair creates a key pair with a fresh kid.
func GenerateKeyPair(now time.Time) (KeyPair, error) {
	sk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return KeyPair{}, err
	}
	var r [3]byte
	_, _ = rand.Read(r[:])
	return KeyPair{KID: "k" + now.UTC().Format("20060102") + "-" + hex.EncodeToString(r[:]), Private: sk}, nil
}

// Public returns the storable public key.
func (k KeyPair) Public(now time.Time) PublicKey {
	return PublicKey{KID: k.KID, Key: base64.StdEncoding.EncodeToString(k.Private.PublicKey().Bytes()), CreatedAt: now.UTC()}
}

// MarshalPEM encodes the private key for the key file.
func (k KeyPair) MarshalPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: pemType, Headers: map[string]string{"Kid": k.KID}, Bytes: k.Private.Bytes()})
}

// ParsePEM decodes every key in a key file.
func ParsePEM(data []byte) ([]KeyPair, error) {
	var out []KeyPair
	for {
		var b *pem.Block
		b, data = pem.Decode(data)
		if b == nil {
			break
		}
		if b.Type != pemType {
			continue
		}
		sk, err := ecdh.X25519().NewPrivateKey(b.Bytes)
		if err != nil || b.Headers["Kid"] == "" {
			return nil, errors.New("malformed secret key")
		}
		out = append(out, KeyPair{KID: b.Headers["Kid"], Private: sk})
	}
	if len(out) == 0 {
		return nil, errors.New("no " + pemType + " found")
	}
	return out, nil
}

// Keyring holds private keys by kid.
type Keyring map[string]*ecdh.PrivateKey

// LoadKeyring reads one or more key files.
func LoadKeyring(paths ...string) (Keyring, error) {
	k := Keyring{}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		pairs, err := ParsePEM(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		for _, kp := range pairs {
			k[kp.KID] = kp.Private
		}
	}
	return k, nil
}

func last4(v string) string {
	if utf8.RuneCountInString(v) < 12 {
		return ""
	}
	r := []rune(v)
	return string(r[len(r)-4:])
}

// Seal encrypts value for id with pub.
func Seal(pub PublicKey, id, value, by string, now time.Time) (Sealed, error) {
	if !ValidID(id) {
		return Sealed{}, fmt.Errorf("invalid secret id %q", id)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return Sealed{}, errors.New("empty secret")
	}
	raw, err := base64.StdEncoding.DecodeString(pub.Key)
	if err != nil {
		return Sealed{}, err
	}
	pk, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return Sealed{}, err
	}
	enc, ct, err := hpkeSeal(pk, []byte(info), aad(id, pub.KID), []byte(value))
	if err != nil {
		return Sealed{}, err
	}
	return Sealed{Version: 1, KID: pub.KID, Enc: base64.StdEncoding.EncodeToString(enc), Ciphertext: base64.StdEncoding.EncodeToString(ct),
		Last4: last4(value), CreatedBy: by, CreatedAt: now.UTC()}, nil
}

// ErrUnknownKey means the secret was sealed to a key this gateway lacks.
var ErrUnknownKey = errors.New("sealed to a key this instance does not hold")

// Open decrypts a sealed secret.
func (k Keyring) Open(id string, s Sealed) (string, error) {
	if s.Version != 1 {
		return "", fmt.Errorf("unsupported sealed secret version %d", s.Version)
	}
	sk, ok := k[s.KID]
	if !ok {
		return "", fmt.Errorf("%w (kid %s)", ErrUnknownKey, s.KID)
	}
	enc, err1 := base64.StdEncoding.DecodeString(s.Enc)
	ct, err2 := base64.StdEncoding.DecodeString(s.Ciphertext)
	if err1 != nil || err2 != nil {
		return "", errors.New("malformed sealed secret")
	}
	pt, err := hpkeOpen(sk, enc, []byte(info), aad(id, s.KID), ct)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

// DecodeSealed parses a stored secret.
func DecodeSealed(data []byte) (Sealed, error) {
	var s Sealed
	err := json.Unmarshal(data, &s)
	return s, err
}
