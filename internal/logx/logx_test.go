package logx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotation(t *testing.T) {
	dir := t.TempDir()
	r, err := NewRotator(dir, "x.log", 100, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	line := strings.Repeat("a", 40) + "\n"
	for i := 0; i < 20; i++ {
		r.Write([]byte(line))
	}
	for _, n := range []string{"x.log", "x.log.1", "x.log.2"} {
		st, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			t.Fatalf("%s missing: %v", n, err)
		}
		if st.Size() > 100 {
			t.Errorf("%s too large: %d", n, st.Size())
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s Rechte %v", n, st.Mode().Perm())
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "x.log.3")); err == nil {
		t.Error("x.log.3 must not exist (only 3 files)")
	}
}

func TestReopenAppends(t *testing.T) {
	dir := t.TempDir()
	r, _ := NewRotator(dir, "x.log", 1000, 3)
	r.Write([]byte("eins\n"))
	r.Close()
	r, _ = NewRotator(dir, "x.log", 1000, 3)
	r.Write([]byte("zwei\n"))
	r.Close()
	b, _ := os.ReadFile(filepath.Join(dir, "x.log"))
	if string(b) != "eins\nzwei\n" {
		t.Errorf("Inhalt: %q", b)
	}
}

func TestLevel(t *testing.T) {
	if err := SetLevel("debug"); err != nil || !debug.Load() {
		t.Error("debug not enabled")
	}
	if err := SetLevel("info"); err != nil || debug.Load() {
		t.Error("info not enabled")
	}
	if SetLevel("laut") == nil {
		t.Error("invalid level must be rejected")
	}
}
