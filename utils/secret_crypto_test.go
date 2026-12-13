package utils

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecretCryptoRoundTripAndCompatibility(t *testing.T) {
	t.Cleanup(ResetSecretKey)
	SetSecretKey("unit-test-master-secret-key")

	plain := "nm_live_device_token_1234567890"
	enc1, err := EncryptSecret(plain)
	if err != nil {
		t.Fatalf("EncryptSecret: %v", err)
	}
	if !IsEncryptedSecret(enc1) {
		t.Fatalf("expected encrypted prefix, got %q", enc1)
	}
	if strings.Contains(enc1, plain) {
		t.Fatalf("ciphertext leaked plaintext")
	}

	enc2, err := EncryptSecret(plain)
	if err != nil {
		t.Fatalf("EncryptSecret second call: %v", err)
	}
	if enc1 == enc2 {
		t.Fatalf("expected unique nonces across encryptions")
	}

	// Idempotent encryption for already-encrypted envelopes.
	reEnc, err := EncryptSecret(enc1)
	if err != nil {
		t.Fatalf("EncryptSecret idempotent: %v", err)
	}
	if reEnc != enc1 {
		t.Fatalf("expected already encrypted secret to remain unchanged")
	}

	dec, err := DecryptSecret(enc1)
	if err != nil {
		t.Fatalf("DecryptSecret: %v", err)
	}
	if dec != plain {
		t.Fatalf("DecryptSecret = %q, want %q", dec, plain)
	}

	// Empty values pass through unchanged.
	if emptyEnc, err := EncryptSecret(""); err != nil || emptyEnc != "" {
		t.Fatalf("EncryptSecret empty = (%q, %v), want (\"\", nil)", emptyEnc, err)
	}
	if emptyDec, err := DecryptSecret(""); err != nil || emptyDec != "" {
		t.Fatalf("DecryptSecret empty = (%q, %v), want (\"\", nil)", emptyDec, err)
	}

	// Legacy plaintext values decrypt transparently.
	if legacy, err := DecryptSecret("legacy-plaintext-password"); err != nil || legacy != "legacy-plaintext-password" {
		t.Fatalf("DecryptSecret legacy = (%q, %v)", legacy, err)
	}

	// Wrong key fails authentication tag verification.
	SetSecretKey("different-master-key")
	if _, err := DecryptSecret(enc1); err == nil {
		t.Fatalf("expected DecryptSecret to fail with wrong key")
	}
}

func TestInitSecretKeyPersistsDurableFile(t *testing.T) {
	t.Cleanup(ResetSecretKey)
	keyPath := filepath.Join(t.TempDir(), "nested", ".secret.key")

	if err := InitSecretKey("", keyPath); err != nil {
		t.Fatalf("InitSecretKey create: %v", err)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key file mode = %o, want 600", perm)
	}

	encrypted, err := EncryptSecret("smtp-secret-password")
	if err != nil {
		t.Fatalf("EncryptSecret: %v", err)
	}

	// Simulate process restart reloading the same persisted key file.
	ResetSecretKey()
	if err := InitSecretKey("", keyPath); err != nil {
		t.Fatalf("InitSecretKey reload: %v", err)
	}
	decrypted, err := DecryptSecret(encrypted)
	if err != nil {
		t.Fatalf("DecryptSecret after reload: %v", err)
	}
	if decrypted != "smtp-secret-password" {
		t.Fatalf("DecryptSecret after reload = %q, want smtp-secret-password", decrypted)
	}
}

func TestMaterializeDefaultConfigGeneratesRandomSecrets(t *testing.T) {
	sample := []byte(`
jwt:
  signing-key: "navmesh"
navmesh:
  device-register-token: "navfirst@2020"
`)
	mgr := NewDefaultConfigManager(sample)
	rendered, err := mgr.MaterializeDefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("MaterializeDefaultConfig: %v", err)
	}
	text := string(rendered)
	if strings.Contains(text, `"navmesh"`) || strings.Contains(text, "navfirst@2020") {
		t.Fatalf("default insecure secrets were not rotated:\n%s", text)
	}
	if !strings.Contains(text, "secret-key:") {
		t.Fatalf("expected generated navmesh.secret-key in config:\n%s", text)
	}
}
