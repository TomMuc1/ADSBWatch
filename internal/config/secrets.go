package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
)

// SecretsFileName is the old separate password file (before K7-3a). It is
// merged into config.json and deleted when the store is opened.
const SecretsFileName = "secrets.json"

// fileData is the on-disk format of config.json: all settings plus the mail
// password and the settings lock (lock.go). Config itself has no such fields, so the API
// can never leak them.
type fileData struct {
	Config
	MailPassword     string `json:"mail_password,omitempty"`
	SettingsPassword string `json:"settings_password,omitempty"`
	SettingsSecret   string `json:"settings_secret,omitempty"`
}

// data is what config.json holds for c. Callers hold s.mu (or own s exclusively).
func (s *Store) data(c Config) fileData {
	return fileData{Config: c, MailPassword: s.pw, SettingsPassword: s.lockHash, SettingsSecret: s.lockSecret}
}

type secrets struct {
	MailPassword string `json:"mail_password"`
}

// MailPassword returns the SMTP password ("" if not set). It is never part of Config.
func (s *Store) MailPassword() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pw
}

// MailPasswordSet reports whether a password is stored.
func (s *Store) MailPasswordSet() bool { return s.MailPassword() != "" }

// SetMailPassword stores the password in config.json. "" removes it.
func (s *Store) SetMailPassword(p string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fd := s.data(s.cur)
	fd.MailPassword = p
	if err := writeAtomic(s.path, fd); err != nil {
		return err
	}
	s.pw = p
	return nil
}

// readOldSecrets reads dir/secrets.json. ok is false if the file does not exist.
func readOldSecrets(dir string) (sec secrets, ok bool, err error) {
	b, err := os.ReadFile(filepath.Join(dir, SecretsFileName))
	if errors.Is(err, os.ErrNotExist) {
		return sec, false, nil
	}
	if err != nil {
		return sec, false, fmt.Errorf("%s is not readable: %v", SecretsFileName, err)
	}
	if err := json.Unmarshal(b, &sec); err != nil {
		return sec, false, fmt.Errorf("%s is not a valid JSON file: %v", SecretsFileName, err)
	}
	return sec, true, nil
}

// migrateSecrets merges an old secrets.json into config.json: the password is
// taken over if config.json has none, config.json is rewritten, and only then
// secrets.json is deleted. The password itself is never logged.
func (s *Store) migrateSecrets() error {
	dir := filepath.Dir(s.path)
	sec, ok, err := readOldSecrets(dir)
	if err != nil || !ok {
		return err
	}
	if s.pw == "" {
		s.pw = sec.MailPassword
	}
	if err := writeAtomic(s.path, s.data(s.cur)); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, SecretsFileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	log.Printf("Settings: %s merged into %s and deleted (mail password %s)",
		SecretsFileName, FileName, map[bool]string{true: "set", false: "empty"}[s.pw != ""])
	return nil
}
