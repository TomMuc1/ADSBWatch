package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// SecretsFileName is the old separate password file (before K7-3a). It is
// merged into config.json and deleted when the store is opened.
const SecretsFileName = "secrets.json"

// fileData is the on-disk format of config.json: all settings plus the mail
// password and the settings lock (lock.go). Config itself has no such fields, so the API
// can never leak them. LinksVersion is kept out of Config for the same reason.
type fileData struct {
	Config
	LinksVersion     int    `json:"links_version"`
	MailPassword     string `json:"mail_password,omitempty"`
	SettingsPassword string `json:"settings_password,omitempty"`
	SettingsSecret   string `json:"settings_secret,omitempty"`
}

// data is what config.json holds for c. Callers hold s.mu (or own s exclusively).
func (s *Store) data(c Config) fileData {
	return fileData{Config: c, LinksVersion: linksVersion, MailPassword: s.pw, SettingsPassword: s.lockHash, SettingsSecret: s.lockSecret}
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

// writeFields saves fd after a change of the named fields ("mail_password", "reflist.urls"). While the file
// holds values that Open had to replace, only these fields are changed in it, so that
// the others are not overwritten before the settings are saved. Callers hold s.mu.
func (s *Store) writeFields(fd fileData, fields ...string) error {
	if len(s.problems) == 0 {
		return writeAtomic(s.path, fd)
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	file, values := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	if err := json.Unmarshal(TrimBOM(b), &file); err != nil {
		return err
	}
	if b, err = json.Marshal(fd); err != nil {
		return err
	}
	if err := json.Unmarshal(b, &values); err != nil {
		return err
	}
	for _, f := range fields {
		if err := takeField(file, values, strings.Split(f, ".")); err != nil {
			return err
		}
	}
	return writeAtomic(s.path, file)
}

// takeField copies the field with this path from one JSON object to another; one that is missing there goes.
func takeField(to, from map[string]json.RawMessage, path []string) error {
	name := path[0]
	v, ok := from[name]
	switch {
	case !ok:
		delete(to, name)
		return nil
	case len(path) == 1:
		to[name] = v
		return nil
	}
	inTo, inFrom := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	if err := json.Unmarshal(v, &inFrom); err != nil {
		return err
	}
	if json.Unmarshal(to[name], &inTo) != nil || inTo == nil { // missing or no object
		inTo = map[string]json.RawMessage{}
	}
	if err := takeField(inTo, inFrom, path[1:]); err != nil {
		return err
	}
	b, err := json.Marshal(inTo)
	to[name] = b
	return err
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
	if len(s.problems) > 0 { // merged once the settings have been saved
		return nil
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
