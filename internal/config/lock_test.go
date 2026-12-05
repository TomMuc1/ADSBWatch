package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestSettingsPassword(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.SettingsPasswordSet() || s.SettingsSecret() != nil || s.CheckSettingsPassword("") {
		t.Fatal("a password out of the box")
	}
	if err := s.SetSettingsPassword("test-pass-1"); err != nil {
		t.Fatal(err)
	}
	first := s.SettingsSecret()
	// Other writes of config.json keep the lock.
	if err := s.SetMailPassword("test-mail"); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(s.Get()); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !s.CheckSettingsPassword("test-pass-1") || s.CheckSettingsPassword("test-pass-2") || !bytes.Equal(first, s.SettingsSecret()) {
		t.Fatal("password or key not kept")
	}
	b, _ := os.ReadFile(filepath.Join(dir, FileName))
	if bytes.Contains(b, []byte("test-pass-1")) {
		t.Fatal("password stored in clear text")
	}

	// A backup carries neither, and restoring keeps those of the device.
	exp, err := s.Export()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"settings_password", "settings_secret"} {
		if bytes.Contains(exp, []byte(k)) {
			t.Errorf("backup contains %s", k)
		}
	}
	apply, err := s.PrepareImport([]byte(`{"settings_password":"x:y","settings_secret":"z","timezone":""}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := apply(); err != nil {
		t.Fatal(err)
	}
	if !s.CheckSettingsPassword("test-pass-1") || !bytes.Equal(first, s.SettingsSecret()) {
		t.Error("restore changed the lock")
	}

	if err := s.SetSettingsPassword("test-pass-1"); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first, s.SettingsSecret()) {
		t.Error("same key after setting the password again")
	}
}

func TestSettingsPasswordReset(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetSettingsPassword("test-pass-1"); err != nil {
		t.Fatal(err)
	}
	if done, err := s.ResetSettingsPassword(); done || err != nil || !s.SettingsPasswordSet() {
		t.Fatalf("without the file: %v %v", done, err)
	}
	file := filepath.Join(dir, ResetPasswordFile)
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if done, err := s.ResetSettingsPassword(); !done || err != nil {
		t.Fatalf("with the file: %v %v", done, err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Error("reset file left behind")
	}
	if s, err = Open(dir); err != nil || s.SettingsPasswordSet() {
		t.Error("password still there", err)
	}
}
