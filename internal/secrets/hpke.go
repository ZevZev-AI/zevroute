package secrets

import (
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"

	"golang.org/x/crypto/chacha20poly1305"
)

// HPKE (RFC 9180) base mode, single shot, with the one suite ZevRoute uses:
// DHKEM(X25519, HKDF-SHA256), HKDF-SHA256, ChaCha20-Poly1305.
const (
	kemID   = 0x0020
	kdfID   = 0x0001
	aeadID  = 0x0003
	nSecret = 32
	nKey    = chacha20poly1305.KeySize
	nNonce  = chacha20poly1305.NonceSize
)

var (
	kemSuite  = append([]byte("KEM"), i2osp(kemID, 2)...)
	hpkeSuite = append(append(append([]byte("HPKE"), i2osp(kemID, 2)...), i2osp(kdfID, 2)...), i2osp(aeadID, 2)...)
)

func i2osp(v, n int) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(v))
	return b[8-n:]
}

func labeledExtract(suite, salt []byte, label string, ikm []byte) []byte {
	in := append(append(append([]byte("HPKE-v1"), suite...), label...), ikm...)
	prk, err := hkdf.Extract(sha256.New, in, salt)
	if err != nil {
		panic(err) // only fails for unusable hash functions
	}
	return prk
}

func labeledExpand(suite, prk []byte, label string, info []byte, l int) ([]byte, error) {
	in := append(append(append(append(i2osp(l, 2), "HPKE-v1"...), suite...), label...), info...)
	return hkdf.Expand(sha256.New, prk, string(in), l)
}

func extractAndExpand(dh, kemContext []byte) ([]byte, error) {
	prk := labeledExtract(kemSuite, nil, "eae_prk", dh)
	return labeledExpand(kemSuite, prk, "shared_secret", kemContext, nSecret)
}

func keySchedule(shared, info []byte) (key, nonce []byte, err error) {
	pskIDHash := labeledExtract(hpkeSuite, nil, "psk_id_hash", nil)
	infoHash := labeledExtract(hpkeSuite, nil, "info_hash", info)
	ctx := append(append([]byte{0x00}, pskIDHash...), infoHash...) // mode_base
	secret := labeledExtract(hpkeSuite, shared, "secret", nil)
	if key, err = labeledExpand(hpkeSuite, secret, "key", ctx, nKey); err != nil {
		return nil, nil, err
	}
	nonce, err = labeledExpand(hpkeSuite, secret, "base_nonce", ctx, nNonce)
	return key, nonce, err
}

// hpkeSeal encrypts pt to pkR; it returns the encapsulated key and the
// ciphertext.
func hpkeSeal(pkR *ecdh.PublicKey, info, aad, pt []byte) (enc, ct []byte, err error) {
	skE, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	dh, err := skE.ECDH(pkR)
	if err != nil {
		return nil, nil, err
	}
	enc = skE.PublicKey().Bytes()
	shared, err := extractAndExpand(dh, append(append([]byte(nil), enc...), pkR.Bytes()...))
	if err != nil {
		return nil, nil, err
	}
	key, nonce, err := keySchedule(shared, info)
	if err != nil {
		return nil, nil, err
	}
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return nil, nil, err
	}
	return enc, aead.Seal(nil, nonce, pt, aad), nil
}

// errOpen hides why decryption failed.
var errOpen = errors.New("secret cannot be decrypted with this key")

func hpkeOpen(skR *ecdh.PrivateKey, enc, info, aad, ct []byte) ([]byte, error) {
	pkE, err := ecdh.X25519().NewPublicKey(enc)
	if err != nil {
		return nil, errOpen
	}
	dh, err := skR.ECDH(pkE)
	if err != nil {
		return nil, errOpen
	}
	shared, err := extractAndExpand(dh, append(append([]byte(nil), enc...), skR.PublicKey().Bytes()...))
	if err != nil {
		return nil, errOpen
	}
	key, nonce, err := keySchedule(shared, info)
	if err != nil {
		return nil, errOpen
	}
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return nil, errOpen
	}
	pt, err := aead.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, errOpen
	}
	return pt, nil
}
