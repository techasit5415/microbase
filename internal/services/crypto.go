package services

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

const encPrefixV1 = "enc:v1:"

var (
	encKeyMu sync.RWMutex
	encKey   []byte

	ErrEncryptionKeyRequired = errors.New("ENCRYPTION_KEY is required to decrypt stored secrets")
)

// SetEncryptionKey configures the AES-256-GCM master key (derived via SHA-256) used to encrypt
// sensitive secrets at rest in PostgreSQL (_settings, _oauth_providers, _webhooks).
// Passing an empty string disables encryption (existing plaintext rows remain readable).
func SetEncryptionKey(raw string) {
	trimmed := strings.TrimSpace(raw)
	encKeyMu.Lock()
	defer encKeyMu.Unlock()
	if trimmed == "" {
		encKey = nil
		return
	}
	sum := sha256.Sum256([]byte(trimmed))
	encKey = sum[:]
}

// HasEncryptionKey reports whether an at-rest encryption key is configured.
func HasEncryptionKey() bool {
	encKeyMu.RLock()
	defer encKeyMu.RUnlock()
	return len(encKey) == 32
}

// EncryptSecret encrypts plaintext with AES-256-GCM when ENCRYPTION_KEY is set.
// Empty values and already-encrypted values are returned unchanged.
func EncryptSecret(plain string) (string, error) {
	if plain == "" || strings.HasPrefix(plain, encPrefixV1) {
		return plain, nil
	}
	encKeyMu.RLock()
	key := encKey
	encKeyMu.RUnlock()
	if len(key) != 32 {
		return "", ErrEncryptionKeyRequired
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("init aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("init gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return encPrefixV1 + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// DecryptSecret decrypts an "enc:v1:..." ciphertext using ENCRYPTION_KEY.
// Plaintext values without the prefix are returned as-is for backwards compatibility.
func DecryptSecret(stored string) (string, error) {
	if !strings.HasPrefix(stored, encPrefixV1) {
		return stored, nil
	}
	encKeyMu.RLock()
	key := encKey
	encKeyMu.RUnlock()
	if len(key) != 32 {
		return "", ErrEncryptionKeyRequired
	}

	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(stored, encPrefixV1))
	if err != nil {
		return "", fmt.Errorf("decode encrypted secret: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("init aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("init gcm: %w", err)
	}
	nonceSize := gcm.NonceSize()
	if len(raw) < nonceSize {
		return "", fmt.Errorf("invalid encrypted secret payload")
	}
	plain, err := gcm.Open(nil, raw[:nonceSize], raw[nonceSize:], nil)
	if err != nil {
		return "", fmt.Errorf("decrypt secret failed (check ENCRYPTION_KEY): %w", err)
	}
	return string(plain), nil
}
