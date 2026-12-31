package web

import (
	"strings"
	"testing"

	"adsbwatch/internal/reflist"
)

// The addresses of the list may hold a key of the user: not while the settings are locked.
func TestReflistAddressesLocked(t *testing.T) {
	s := cfgServer(t)
	dir := t.TempDir()
	m, _ := restoreServer(t, s, dir)
	const list = "004001;Z-WPF;;;;;\n"
	if err := m.Upload("secret-name.csv", strings.NewReader(list), int64(len(list))); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	if st := m.State(); !st.Loaded {
		t.Fatalf("%+v", st)
	}
	shown := func() bool {
		return strings.Contains(get(s.Handler(), "/api/reflist", "127.0.0.1:1").Body.String(), "secret-name")
	}
	if !shown() {
		t.Error("source missing")
	}
	if err := s.Config.SetSettingsPassword("test-pass"); err != nil {
		t.Fatal(err)
	}
	if shown() || m.State().Origin.Sources[0] == (reflist.SourceInfo{}) || m.State().Origin.Sources[0].Source != "secret-name.csv" {
		t.Error("source shown while locked, or lost")
	}
}
