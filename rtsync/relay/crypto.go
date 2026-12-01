// Package relay is the end-to-end encrypted mailbox the two laptops use to
// reach each other from anywhere. The laptops seal every change batch with a
// key derived from the store's shared key before it leaves the machine; the
// relay server (cmd/arsync-relay) only stores and forwards ciphertext and can
// read nothing.
//
// Everything the relay needs is derived from the shared key with HKDF, each
// with its own label, so no derived value reveals the key or another value:
//
//	enc        AES-256-GCM key for sealing (never leaves the laptops)
//	store-id   the store's mailbox name on the relay
//	auth:<N>   laptop N's bearer token; the relay keeps only sha256(token)
package relay

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
)

const (
	hkdfSalt = "ar-sync rtsync relay v1"
	aadTag   = "rtsync-relay-v1"
	// MaxPlain caps a decompressed envelope (zip-bomb guard).
	MaxPlain = 256 << 20
)

// ErrOpen means a sealed envelope failed authentication: wrong key, or the
// bytes or their label (store, origin, kind, seq range) were changed.
var ErrOpen = errors.New("relay: envelope does not authenticate (wrong key or tampered)")

// Keys are the values derived from one store's shared key.
type Keys struct {
	StoreID string // hex, 32 chars
	enc     []byte
	secret  []byte
}

// keyBytes reads the shared key the same way node's HMAC does: hex if it
// parses, else the raw string.
func keyBytes(key string) []byte {
	if b, err := hex.DecodeString(key); err == nil && len(b) > 0 {
		return b
	}
	return []byte(key)
}

func derive(secret []byte, label string, n int) []byte {
	out, err := hkdf.Key(sha256.New, secret, []byte(hkdfSalt), label, n)
	if err != nil {
		panic(err) // only fails for absurd lengths
	}
	return out
}

// Derive computes a store's relay keys from its shared key.
func Derive(key string) (*Keys, error) {
	s := keyBytes(key)
	if len(s) < 16 {
		return nil, errors.New("relay: shared key is too short (want 32 random bytes as hex)")
	}
	return &Keys{StoreID: hex.EncodeToString(derive(s, "store-id", 16)), enc: derive(s, "enc", 32), secret: s}, nil
}

// Token is laptop node's bearer token for the relay.
func (k *Keys) Token(node string) string {
	return hex.EncodeToString(derive(k.secret, "auth:"+node, 32))
}

// Epoch names one seeding of the two databases. Mailboxes are kept per
// epoch, so after both laptops are seeded again nothing left on the relay
// from the old seeding (segments, status, acks) is mixed with the new one.
func (k *Keys) Epoch(seedTag string) string {
	return hex.EncodeToString(derive(k.secret, "epoch:"+seedTag, 8))
}

// TokenHash is what the relay's config holds for a token.
func TokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func (k *Keys) aad(origin, kind string, from, to int64) []byte {
	return []byte(aadTag + "|" + k.StoreID + "|" + origin + "|" + kind + "|" +
		strconv.FormatInt(from, 10) + "|" + strconv.FormatInt(to, 10))
}

func (k *Keys) gcm() cipher.AEAD {
	blk, err := aes.NewCipher(k.enc)
	if err != nil {
		panic(err)
	}
	g, err := cipher.NewGCM(blk)
	if err != nil {
		panic(err)
	}
	return g
}

// Seal compresses and encrypts plain. The store, origin laptop, kind and seq
// range are bound into the authentication tag, so the relay cannot relabel,
// reorder or move an envelope without Open failing.
func (k *Keys) Seal(origin, kind string, from, to int64, plain []byte) ([]byte, error) {
	var z bytes.Buffer
	zw := gzip.NewWriter(&z)
	if _, err := zw.Write(plain); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	g := k.gcm()
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, z.Bytes(), k.aad(origin, kind, from, to)), nil
}

// Open authenticates, decrypts and decompresses an envelope made by Seal with
// the same labels.
func (k *Keys) Open(origin, kind string, from, to int64, sealed []byte) ([]byte, error) {
	g := k.gcm()
	if len(sealed) < g.NonceSize()+g.Overhead() {
		return nil, ErrOpen
	}
	z, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], k.aad(origin, kind, from, to))
	if err != nil {
		return nil, ErrOpen
	}
	zr, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		return nil, fmt.Errorf("relay: %w", err)
	}
	out, err := io.ReadAll(io.LimitReader(zr, MaxPlain+1))
	if err != nil {
		return nil, fmt.Errorf("relay: %w", err)
	}
	if len(out) > MaxPlain {
		return nil, errors.New("relay: envelope too large")
	}
	return out, nil
}
