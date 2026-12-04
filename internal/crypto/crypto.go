// Package crypto handles master-key loading, AES-GCM encryption of upstream
// keys at rest, endpoint key generation, and hashing.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// LoadMasterKey returns the 32-byte master key. Order: explicit value (yaml),
// FASTGATEWAY_MASTER_KEY env (base64 or raw), or a generated key persisted to
// <dir>/master.key with 0600 so restarts keep stored ciphertext decryptable.
func LoadMasterKey(explicit, dir string) ([]byte, error) {
	if explicit != "" {
		return decodeKey(explicit)
	}
	if v := os.Getenv("FASTGATEWAY_MASTER_KEY"); v != "" {
		return decodeKey(v)
	}
	path := filepath.Join(dir, "master.key")
	if b, err := os.ReadFile(path); err == nil {
		return decodeKey(string(b))
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	enc := base64.StdEncoding.EncodeToString(k)
	if err := os.WriteFile(path, []byte(enc), 0o600); err != nil {
		return nil, fmt.Errorf("persist master key: %w", err)
	}
	fmt.Printf("fastgateway: generated new master key at %s (keep this file or set FASTGATEWAY_MASTER_KEY)\n", path)
	return k, nil
}

func decodeKey(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == 32 {
		return b, nil
	}
	b := []byte(s)
	if len(b) == 32 {
		return b, nil
	}
	return nil, errors.New("master key must be 32 bytes or base64 of 32 bytes")
}

type Cipher struct{ aead cipher.AEAD }

func NewCipher(key []byte) (*Cipher, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead}, nil
}

func (c *Cipher) Encrypt(plain []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return c.aead.Seal(nonce, nonce, plain, nil), nil
}

func (c *Cipher) Decrypt(blob []byte) ([]byte, error) {
	ns := c.aead.NonceSize()
	if len(blob) < ns {
		return nil, errors.New("ciphertext too short")
	}
	return c.aead.Open(nil, blob[:ns], blob[ns:], nil)
}

// HashKey returns the lowercase hex sha256 of a key string.
func HashKey(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

const keyAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// GenEndpointKey generates "fg-" + 43 base62 chars (256 bits).
func GenEndpointKey() (string, error) {
	b := make([]byte, 43)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, 43)
	for i, v := range b {
		out[i] = keyAlphabet[int(v)%len(keyAlphabet)]
	}
	return "fg-" + string(out), nil
}
