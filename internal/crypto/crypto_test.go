package crypto

import (
	"errors"
	"strings"
	"testing"
)

func setTestEncryptionKey(t *testing.T, val string) {
	t.Helper()
	t.Setenv(EncryptionKeyEnv, val)
}

func TestEncryptDecrypt_Roundtrip(t *testing.T) {
	setTestEncryptionKey(t, "01234567890123456789012345678901")

	tests := []string{
		"hello",
		"password123!@#",
		"türkçe-parola-şğüöçıİ",
		"a",
		strings.Repeat("x", 10000),
	}

	for _, plaintext := range tests {
		encrypted, err := EncryptString(plaintext)
		if err != nil {
			t.Fatalf("EncryptString(%q) error: %v", plaintext, err)
		}
		if !IsEncrypted(encrypted) {
			t.Errorf("encrypted value should start with %q", EncryptionPrefix)
		}
		if encrypted == plaintext {
			t.Error("encrypted value should differ from plaintext")
		}

		decrypted, err := DecryptString(encrypted)
		if err != nil {
			t.Fatalf("DecryptString error: %v", err)
		}
		if decrypted != plaintext {
			t.Errorf("DecryptString = %q, want %q", decrypted, plaintext)
		}
	}
}

func TestEncryptDecrypt_EmptyString(t *testing.T) {
	setTestEncryptionKey(t, "01234567890123456789012345678901")

	encrypted, err := EncryptString("")
	if err != nil {
		t.Fatalf("EncryptString('') error: %v", err)
	}
	if encrypted != "" {
		t.Errorf("EncryptString('') = %q, want ''", encrypted)
	}

	decrypted, err := DecryptString("")
	if err != nil {
		t.Fatalf("DecryptString('') error: %v", err)
	}
	if decrypted != "" {
		t.Errorf("DecryptString('') = %q, want ''", decrypted)
	}
}

func TestEncrypt_UniqueNonce(t *testing.T) {
	setTestEncryptionKey(t, "01234567890123456789012345678901")

	enc1, err := EncryptString("same-input")
	if err != nil {
		t.Fatalf("EncryptString error: %v", err)
	}
	enc2, err := EncryptString("same-input")
	if err != nil {
		t.Fatalf("EncryptString error: %v", err)
	}
	if enc1 == enc2 {
		t.Error("two encryptions of same plaintext should produce different ciphertexts")
	}
}

func TestDecrypt_NotEncrypted(t *testing.T) {
	setTestEncryptionKey(t, "01234567890123456789012345678901")

	_, err := DecryptString("plaintext-without-prefix")
	if !errors.Is(err, ErrValueNotEncrypted) {
		t.Errorf("expected ErrValueNotEncrypted, got: %v", err)
	}
}

func TestDecrypt_InvalidBase64(t *testing.T) {
	setTestEncryptionKey(t, "01234567890123456789012345678901")

	if _, err := DecryptString(EncryptionPrefix + "not-valid-base64!!!"); err == nil {
		t.Error("expected error for invalid base64")
	}
}

func TestDecrypt_ShortCiphertext(t *testing.T) {
	setTestEncryptionKey(t, "01234567890123456789012345678901")

	if _, err := DecryptString(EncryptionPrefix + "AAAA"); err == nil {
		t.Error("expected error for short ciphertext")
	}
}

func TestDecrypt_TamperedCiphertext(t *testing.T) {
	setTestEncryptionKey(t, "01234567890123456789012345678901")

	encrypted, err := EncryptString("secret")
	if err != nil {
		t.Fatalf("EncryptString error: %v", err)
	}

	tampered := encrypted[:len(encrypted)-2] + "XX"
	if _, err := DecryptString(tampered); err == nil {
		t.Error("expected error for tampered ciphertext")
	}
}

func TestDecrypt_WrongKey(t *testing.T) {
	setTestEncryptionKey(t, "01234567890123456789012345678901")
	encrypted, err := EncryptString("secret")
	if err != nil {
		t.Fatalf("EncryptString error: %v", err)
	}

	setTestEncryptionKey(t, "99999999999999999999999999999999")
	if _, err := DecryptString(encrypted); err == nil {
		t.Error("expected error when decrypting with a different key")
	}
}

func TestKeyValidation(t *testing.T) {
	t.Setenv(EncryptionKeyEnv, "")
	if IsEncryptionConfigured() {
		t.Error("IsEncryptionConfigured should be false when key is missing")
	}
	if err := ValidateKey(); !errors.Is(err, ErrEncryptionKeyMissing) {
		t.Errorf("ValidateKey = %v, want ErrEncryptionKeyMissing", err)
	}
	if _, err := EncryptString("test"); !errors.Is(err, ErrEncryptionKeyMissing) {
		t.Errorf("EncryptString = %v, want ErrEncryptionKeyMissing", err)
	}

	t.Setenv(EncryptionKeyEnv, "tooshort")
	if IsEncryptionConfigured() {
		t.Error("IsEncryptionConfigured should be false for short key")
	}
	if err := ValidateKey(); err == nil {
		t.Error("ValidateKey should fail for short key")
	}

	// Base64-encoded 16-byte key should fail length check.
	t.Setenv(EncryptionKeyEnv, "AAAAAAAAAAAAAAAAAAAAAA==")
	if err := ValidateKey(); err == nil {
		t.Error("ValidateKey should fail for 16-byte base64 key")
	}

	// Valid base64-encoded 32-byte key.
	t.Setenv(EncryptionKeyEnv, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	if !IsEncryptionConfigured() {
		t.Error("IsEncryptionConfigured should be true for 32-byte base64 key")
	}
	encrypted, err := EncryptString("base64-key-test")
	if err != nil {
		t.Fatalf("EncryptString error: %v", err)
	}
	decrypted, err := DecryptString(encrypted)
	if err != nil {
		t.Fatalf("DecryptString error: %v", err)
	}
	if decrypted != "base64-key-test" {
		t.Errorf("roundtrip failed: got %q", decrypted)
	}
}
