package config

import (
	"os"
	"path/filepath"
	"testing"
)

// A config.json of an earlier version has no "send": mails stay switched on.
func TestMailSendDefaultsToOn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(`{"mail":{"preset":"web.de","max_per_hour":5}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m := s.Get().Mail; !m.Send || m.MaxPerHour != 5 {
		t.Fatalf("mail = %+v", m)
	}
}
