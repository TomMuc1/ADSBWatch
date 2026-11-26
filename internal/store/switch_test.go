package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/zone"
)

func TestCopyToIsConsistentAndKeepsOriginal(t *testing.T) {
	w, _ := newW(t)
	if err := w.CopyTo(filepath.Join(t.TempDir(), "x.db"), t0); err != ErrNoDB {
		t.Fatalf("no db: %v", err)
	}
	w.Flush(t0)
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "abc123", 2), Samples: []zone.Sample{sample(0, 900), sample(1, 800)}}})
	dst := filepath.Join(t.TempDir(), "sub", "copy.db")
	os.MkdirAll(filepath.Dir(dst), 0o700)
	if err := w.CopyTo(dst, t0.Add(time.Second)); err != nil { // queued data is written before copying
		t.Fatal(err)
	}
	if err := w.CopyTo(dst, t0); err == nil {
		t.Error("existing target accepted")
	}
	d, err := Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if n := count(t, d, `SELECT COUNT(*) FROM positions`); n != 2 {
		t.Errorf("copy has %d positions", n)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM positions`); n != 2 {
		t.Errorf("original has %d positions", n)
	}
	if st, _ := os.Stat(dst); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
}

func TestInspect(t *testing.T) {
	dir := t.TempDir()
	if fi := Inspect(filepath.Join(dir, "none.db")); fi.Exists || fi.Valid {
		t.Errorf("missing: %+v", fi)
	}
	good := filepath.Join(dir, "good.db")
	d, _ := Open(good)
	d.SQL.Exec(`INSERT INTO passes(hex) VALUES ('a'),('b')`)
	d.Close()
	if fi := Inspect(good); !fi.Exists || !fi.Valid || fi.Passes != 2 || fi.Size == 0 {
		t.Errorf("good: %+v", fi)
	}
	empty := filepath.Join(dir, "empty.db")
	os.WriteFile(empty, nil, 0o600)
	if fi := Inspect(empty); !fi.Valid {
		t.Errorf("empty: %+v", fi)
	}
	junk := filepath.Join(dir, "junk.db")
	os.WriteFile(junk, []byte("this is not a database, just text that is long enough to look like a file header"), 0o600)
	if fi := Inspect(junk); fi.Valid || fi.Error == "" {
		t.Errorf("junk: %+v", fi)
	}
	other := filepath.Join(dir, "other.db")
	o, _ := Open(other)
	o.SQL.Exec(`PRAGMA user_version = 99`)
	o.Close()
	if fi := Inspect(other); fi.Valid || fi.Error == "" {
		t.Errorf("newer: %+v", fi)
	}
	if fi := Inspect(dir); fi.Valid || fi.Error == "" {
		t.Errorf("dir: %+v", fi)
	}
	x, _ := Open(good)
	defer x.Close()
	if v, _ := x.Version(); v != SchemaVersion() {
		t.Error("Inspect must not alter the file")
	}
}
