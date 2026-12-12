package config

// The optional password of the settings page (SPEC 4). config.json holds a salted hash
// and the key that signs the unlock cookies; like the mail password neither is part of
// Config, so they never reach the API, logs or a backup.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// ResetPasswordFile removes the settings password at the next start when it exists in the
// settings folder.
const ResetPasswordFile = "reset-settings-password"

const (
	saltBytes   = 16
	secretBytes = 32
	hashRounds  = 100000
)

var b64 = base64.RawStdEncoding

// hashPassword iterates SHA-256 over salt and password.
func hashPassword(salt []byte, password string) []byte {
	buf := append(append([]byte{}, salt...), password...)
	sum := sha256.Sum256(buf)
	next := make([]byte, 0, sha256.Size+len(password))
	for i := 1; i < hashRounds; i++ {
		next = append(append(next[:0], sum[:]...), password...)
		sum = sha256.Sum256(next)
	}
	return sum[:]
}

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := rand.Read(b)
	return b, err
}

// SettingsPasswordSet reports whether the settings are protected.
func (s *Store) SettingsPasswordSet() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lockHash != ""
}

// SettingsSecret returns the key of the unlock cookies; nil without a password.
func (s *Store) SettingsSecret() []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.lockHash == "" {
		return nil
	}
	b, err := b64.DecodeString(s.lockSecret)
	if err != nil || len(b) == 0 {
		return nil
	}
	return b
}

// CheckSettingsPassword reports whether p is the settings password.
func (s *Store) CheckSettingsPassword(p string) bool {
	s.mu.RLock()
	stored := s.lockHash
	s.mu.RUnlock()
	parts := strings.Split(stored, ":")
	if len(parts) != 2 {
		return false
	}
	salt, err1 := b64.DecodeString(parts[0])
	want, err2 := b64.DecodeString(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return hmac.Equal(hashPassword(salt, p), want)
}

// SetSettingsPassword stores a new password with a new cookie key, so every unlocked
// device is locked again. "" removes the password.
func (s *Store) SetSettingsPassword(p string) error {
	var hash, secret string
	if p != "" {
		salt, err := randomBytes(saltBytes)
		if err != nil {
			return err
		}
		key, err := randomBytes(secretBytes)
		if err != nil {
			return err
		}
		hash = b64.EncodeToString(salt) + ":" + b64.EncodeToString(hashPassword(salt, p))
		secret = b64.EncodeToString(key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fd := s.data(s.cur)
	fd.SettingsPassword, fd.SettingsSecret = hash, secret
	if err := s.writeSecrets(fd, "settings_password", "settings_secret"); err != nil {
		return err
	}
	s.lockHash, s.lockSecret = hash, secret
	return nil
}

// ResetSettingsPassword removes the password if the reset file exists, then deletes the
// file. done reports that the file was there and the password is gone.
func (s *Store) ResetSettingsPassword() (done bool, err error) {
	file := filepath.Join(filepath.Dir(s.path), ResetPasswordFile)
	if _, err := os.Lstat(file); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := s.SetSettingsPassword(""); err != nil {
		return false, err
	}
	return true, os.Remove(file)
}
