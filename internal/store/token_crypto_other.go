//go:build !windows

package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const (
	encPrefix       = "encv1:"
	tokenKeyBytes   = 32
	keychainService = "driftsync"
	keychainAccount = "token-master-key"
)

var (
	tokenKeyMu     sync.Mutex
	cachedTokenKey []byte
)

func tokenKeyFilePath() (string, error) {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "driftsync", ".token.key"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".driftsync", ".token.key"), nil
}

func loadKeyFromDarwinKeychain() ([]byte, bool) {
	if runtime.GOOS != "darwin" {
		return nil, false
	}
	out, err := exec.Command("security", "find-generic-password", "-s", keychainService, "-a", keychainAccount, "-w").Output()
	if err != nil {
		return nil, false
	}
	raw, err := hex.DecodeString(strings.TrimSpace(string(out)))
	if err != nil || len(raw) != tokenKeyBytes {
		return nil, false
	}
	return raw, true
}

func saveKeyToDarwinKeychain(key []byte) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	// Pass the secret via stdin (`security -i`) so the key never appears in process argv.
	cmd := exec.Command("security", "-i")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s %s -a %s -w %s\n", keychainService, keychainAccount, hex.EncodeToString(key)))
	return cmd.Run() == nil
}

func loadOrCreateTokenKey() ([]byte, error) {
	tokenKeyMu.Lock()
	defer tokenKeyMu.Unlock()

	if len(cachedTokenKey) == tokenKeyBytes {
		return cachedTokenKey, nil
	}

	if key, ok := loadKeyFromDarwinKeychain(); ok {
		cachedTokenKey = key
		return key, nil
	}

	keyPath, err := tokenKeyFilePath()
	if err != nil {
		return nil, fmt.Errorf("resolve token key path: %w", err)
	}
	if data, err := os.ReadFile(keyPath); err == nil {
		if raw, decErr := hex.DecodeString(strings.TrimSpace(string(data))); decErr == nil && len(raw) == tokenKeyBytes {
			cachedTokenKey = raw
			return raw, nil
		}
	}

	key := make([]byte, tokenKeyBytes)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate token key: %w", err)
	}

	if saveKeyToDarwinKeychain(key) {
		cachedTokenKey = key
		return key, nil
	}

	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return nil, fmt.Errorf("create token key dir: %w", err)
	}
	_ = os.Chmod(filepath.Dir(keyPath), 0o700)

	// O_EXCL avoids clobbering a concurrently created key file.
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			if data, rerr := os.ReadFile(keyPath); rerr == nil {
				if raw, decErr := hex.DecodeString(strings.TrimSpace(string(data))); decErr == nil && len(raw) == tokenKeyBytes {
					cachedTokenKey = raw
					return raw, nil
				}
			}
		}
		return nil, fmt.Errorf("write token key: %w", err)
	}
	_, werr := f.WriteString(hex.EncodeToString(key))
	cerr := f.Close()
	if werr != nil {
		_ = os.Remove(keyPath)
		return nil, fmt.Errorf("write token key: %w", werr)
	}
	if cerr != nil {
		return nil, fmt.Errorf("close token key: %w", cerr)
	}
	_ = os.Chmod(keyPath, 0o600)
	cachedTokenKey = key
	return key, nil
}

func protectSecret(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	key, err := loadOrCreateTokenKey()
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("aes gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return encPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

func unprotectSecret(stored string) (string, error) {
	if stored == "" || !strings.HasPrefix(stored, encPrefix) {
		// Backward compatibility: allow reading legacy plaintext tokens.
		return stored, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, encPrefix))
	if err != nil {
		return "", fmt.Errorf("token decode: %w", err)
	}
	key, err := loadOrCreateTokenKey()
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("aes gcm: %w", err)
	}
	nonceSize := gcm.NonceSize()
	if len(raw) < nonceSize {
		return "", errors.New("token ciphertext too short")
	}
	plain, err := gcm.Open(nil, raw[:nonceSize], raw[nonceSize:], nil)
	if err != nil {
		return "", fmt.Errorf("token decrypt: %w", err)
	}
	return string(plain), nil
}
