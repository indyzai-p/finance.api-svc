// Package secure encrypts sensitive fields with AES-256-GCM and makes keyed digests of them.
package secure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Keyring seals with the active key and opens with any key it holds, so keys can be rotated.
type Keyring struct {
	active string
	keys   map[string]cipher.AEAD
	index  []byte
}

// New reads keysJSON, {"<id>": "<base64 of 32 bytes>"}, the id to encrypt with, and the base64 key
// of the digests. The digest key is never rotated: stored digests could not be checked any more.
func New(keysJSON, active, indexKey string) (*Keyring, error) {
	var raw map[string]string
	if json.Unmarshal([]byte(keysJSON), &raw) != nil {
		return nil, errors.New("FINANCE_ENCRYPTION_KEYS must be a JSON object of key id to base64 key")
	}
	k := &Keyring{active: active, keys: map[string]cipher.AEAD{}}
	for id, encoded := range raw {
		key, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(key) != 32 || id == "" || len(id) > 32 || strings.Contains(id, ":") {
			return nil, fmt.Errorf("FINANCE_ENCRYPTION_KEYS: key %q must be base64 of 32 bytes (id up to 32 characters, no colon)", id)
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		if k.keys[id], err = cipher.NewGCM(block); err != nil {
			return nil, err
		}
	}
	if k.keys[active] == nil {
		return nil, errors.New("FINANCE_ENCRYPTION_ACTIVE_KEY_ID must name a key of FINANCE_ENCRYPTION_KEYS")
	}
	var err error
	if k.index, err = base64.StdEncoding.DecodeString(indexKey); err != nil || len(k.index) < 32 {
		return nil, errors.New("FINANCE_INDEX_KEY must be base64 of at least 32 bytes")
	}
	return k, nil
}

// aad binds a ciphertext to where it is stored, so it cannot be copied to another row or tenant.
func aad(context []string) []byte {
	b, _ := json.Marshal(context)
	return b
}

// Seal encrypts plain for the place named by context (table, organization, row).
func (k *Keyring) Seal(plain []byte, context ...string) string {
	aead := k.keys[k.active]
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce) // never fails
	return "v1:" + k.active + ":" + base64.RawStdEncoding.EncodeToString(aead.Seal(nonce, nonce, plain, aad(context)))
}

// Open decrypts a value made by Seal with the same context.
func (k *Keyring) Open(sealed string, context ...string) ([]byte, error) {
	parts := strings.SplitN(sealed, ":", 3)
	if len(parts) != 3 || parts[0] != "v1" {
		return nil, errors.New("sealed value is damaged")
	}
	aead := k.keys[parts[1]]
	if aead == nil {
		return nil, fmt.Errorf("value is encrypted with unknown key %q", parts[1])
	}
	raw, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(raw) < aead.NonceSize() {
		return nil, errors.New("sealed value is damaged")
	}
	return aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], aad(context))
}

// Digest is a keyed SHA-256, used to find equal values and to chain the audit log.
func (k *Keyring) Digest(parts ...string) string {
	mac := hmac.New(sha256.New, k.index)
	mac.Write(aad(parts))
	return hex.EncodeToString(mac.Sum(nil))
}
