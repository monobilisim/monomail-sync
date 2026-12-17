package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"strings"
)

const (
	EncryptionPrefix = "enc:"
	EncryptionKeyEnv = "MONOMAIL_SYNC_ENCRYPTION_KEY"
)

var (
	ErrEncryptionKeyMissing = errors.New("encryption key missing")
	ErrValueNotEncrypted    = errors.New("value is not encrypted")
)

func GetEncryptionKey() ([]byte, error) {
	key := os.Getenv(EncryptionKeyEnv)
	if key == "" {
		return nil, ErrEncryptionKeyMissing
	}

	if len(key) == 32 {
		return []byte(key), nil
	}

	decoded, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return nil, errors.New("invalid encryption key format")
	}
	if len(decoded) != 32 {
		return nil, errors.New("invalid encryption key length")
	}

	return decoded, nil
}

func ValidateKey() error {
	_, err := GetEncryptionKey()
	return err
}

func IsEncryptionConfigured() bool {
	return ValidateKey() == nil
}

func IsEncrypted(value string) bool {
	return strings.HasPrefix(value, EncryptionPrefix)
}

func EncryptString(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}

	key, err := GetEncryptionKey()
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}

	ciphertext := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	encoded := base64.StdEncoding.EncodeToString(ciphertext)
	return EncryptionPrefix + encoded, nil
}

func DecryptString(ciphertext string) (string, error) {
	if ciphertext == "" {
		return "", nil
	}

	if !IsEncrypted(ciphertext) {
		return "", ErrValueNotEncrypted
	}

	key, err := GetEncryptionKey()
	if err != nil {
		return "", err
	}

	encoded := ciphertext[len(EncryptionPrefix):]
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonceSize := gcm.NonceSize()
	if len(raw) < nonceSize {
		return "", errors.New("ciphertext too short")
	}

	nonce, data := raw[:nonceSize], raw[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, data, nil)
	if err != nil {
		return "", err
	}

	return string(plaintext), nil
}
