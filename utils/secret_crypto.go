package utils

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
	"strings"
	"sync"
)

const (
	encryptedSecretPrefix = "enc:v1:"
	secretDerivationSalt  = "navmesh-secret-v1:"
	secretNonceSize       = 12
)

var secretCipherState struct {
	mu          sync.RWMutex
	key         []byte
	initialized bool
}

// InitSecretKey configures the process-wide at-rest encryption key.
// If configuredKey is empty and keyFilePath is provided, a durable 32-byte key
// is loaded from or generated into keyFilePath with 0600 permissions.
func InitSecretKey(configuredKey string, keyFilePath string) error {
	configuredKey = strings.TrimSpace(configuredKey)
	if configuredKey != "" {
		SetSecretKey(configuredKey)
		return nil
	}
	keyFilePath = strings.TrimSpace(keyFilePath)
	if keyFilePath == "" {
		return errors.New("secret key or key file path required")
	}
	if data, err := os.ReadFile(keyFilePath); err == nil {
		if stored := strings.TrimSpace(string(data)); stored != "" {
			SetSecretKey(stored)
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read secret key file: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(keyFilePath), 0o700); err != nil {
		return fmt.Errorf("create secret key dir: %w", err)
	}
	generated, err := randomConfigSecret(32)
	if err != nil {
		return fmt.Errorf("generate secret key: %w", err)
	}
	tmpPath := keyFilePath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(generated+"\n"), 0o600); err != nil {
		return fmt.Errorf("write secret key temp file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod secret key temp file: %w", err)
	}
	if err := os.Rename(tmpPath, keyFilePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("persist secret key file: %w", err)
	}
	SetSecretKey(generated)
	return nil
}

// SetSecretKey derives and installs a 32-byte AES-256 key from masterKey.
func SetSecretKey(masterKey string) {
	derived := deriveSecretKey(masterKey)
	secretCipherState.mu.Lock()
	secretCipherState.key = derived
	secretCipherState.initialized = len(derived) == 32
	secretCipherState.mu.Unlock()
}

// ResetSecretKey clears the active key (primarily for unit tests).
func ResetSecretKey() {
	secretCipherState.mu.Lock()
	secretCipherState.key = nil
	secretCipherState.initialized = false
	secretCipherState.mu.Unlock()
}

// SecretKeyInitialized reports whether an explicit/persisted secret key is active.
func SecretKeyInitialized() bool {
	secretCipherState.mu.RLock()
	defer secretCipherState.mu.RUnlock()
	return secretCipherState.initialized
}

// IsEncryptedSecret reports whether value carries the encrypted envelope prefix.
func IsEncryptedSecret(value string) bool {
	return strings.HasPrefix(strings.TrimSpace(value), encryptedSecretPrefix)
}

// EncryptSecret encrypts plaintext with AES-256-GCM. Empty values and values
// already encrypted with the current envelope prefix are returned as-is.
func EncryptSecret(plaintext string) (string, error) {
	if plaintext == "" || IsEncryptedSecret(plaintext) {
		return plaintext, nil
	}
	gcm, err := activeSecretGCM()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, secretNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate secret nonce: %w", err)
	}
	ciphertext := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return encryptedSecretPrefix + base64.RawStdEncoding.EncodeToString(ciphertext), nil
}

// DecryptSecret decrypts an AES-256-GCM envelope. Legacy unencrypted values
// (without the "enc:v1:" prefix) are returned unchanged for backward compatibility.
func DecryptSecret(stored string) (string, error) {
	if stored == "" || !IsEncryptedSecret(stored) {
		return stored, nil
	}
	gcm, err := activeSecretGCM()
	if err != nil {
		return "", err
	}
	encoded := strings.TrimPrefix(strings.TrimSpace(stored), encryptedSecretPrefix)
	raw, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("decode encrypted secret: %w", err)
	}
	if len(raw) < secretNonceSize+gcm.Overhead() {
		return "", errors.New("encrypted secret truncated")
	}
	nonce := raw[:secretNonceSize]
	ciphertext := raw[secretNonceSize:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("decrypt secret: %w", err)
	}
	return string(plaintext), nil
}

func activeSecretGCM() (cipher.AEAD, error) {
	secretCipherState.mu.RLock()
	key := secretCipherState.key
	initialized := secretCipherState.initialized
	secretCipherState.mu.RUnlock()
	if !initialized || len(key) != 32 {
		// Auto-initialize an ephemeral process key when running isolated tests
		// without full server startup.
		var fallback [32]byte
		if _, err := rand.Read(fallback[:]); err != nil {
			return nil, err
		}
		SetSecretKey(hex.EncodeToString(fallback[:]))
		secretCipherState.mu.RLock()
		key = secretCipherState.key
		secretCipherState.mu.RUnlock()
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func deriveSecretKey(masterKey string) []byte {
	masterKey = strings.TrimSpace(masterKey)
	if masterKey == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(secretDerivationSalt + masterKey))
	return sum[:]
}
