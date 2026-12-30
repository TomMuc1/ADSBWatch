package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/zone"
)

func TestCopyToIsConsistentAndKeepsOriginal(t *testing.T) {
	w, _ := newW(t)
	if err := w.CopyTo(context.Background(), filepath.Join(t.TempDir(), "x.db"), t0); err != ErrNoDB {
		t.Fatalf("no db: %v", err)
	}
	w.Flush(t0)
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "abc123", 2), Samples: []zone.Sample{sample(0, 900), sample(1, 800)}}})
	dst := filepath.Join(t.TempDir(), "sub", "copy.db")
	os.MkdirAll(filepath.Dir(dst), 0o700)
	if err := w.CopyTo(context.Background(), dst, t0.Add(time.Second)); err != nil { // queued data is written before copying
		t.Fatal(err)
	}
	if err := w.CopyTo(context.Background(), dst, t0); err == nil {
		t.Error("existing target accepted")
	}
	d, err := Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if n := positions(t, d); n != 2 {
		t.Errorf("copy has %d positions", n)
	}
	if n := positions(t, w.db); n != 2 {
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

// slowDB has so much room that copying or compacting it takes a noticeable time.
func slowDB(t *testing.T) *Writer {
	t.Helper()
	w, _ := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	bigTracks(t, w, 2000000)
	return w
}

// While a backup is made, a page or the hourly write does not wait for it, and the end of the service stops
// it at once: everything that waits is stored, and nothing of the copy is left.
func TestCopyBesideWritingAndStopped(t *testing.T) {
	w := slowDB(t)
	path := w.db.Path
	dst := filepath.Join(t.TempDir(), "copy.db")
	ctx, end := context.WithCancel(context.Background())
	copied := make(chan error, 1)
	go func() { copied <- w.CopyTo(ctx, dst, t0) }()
	for {
		if n, ok := FileSize(dst); ok && n > 0 {
			break
		}
		select {
		case err := <-copied:
			t.Fatalf("over before the test could begin: %v", err)
		case <-time.After(time.Millisecond):
		}
	}
	addPass(w, 7, "abc777")
	if err := w.Flush(t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes WHERE hex = 'abc777'`); n != 1 {
		t.Error("not written")
	}
	select {
	case err := <-copied:
		t.Fatalf("the write waited for the copy: %v", err)
	default:
	}
	addPass(w, 8, "abc888")
	from := time.Now()
	end()
	if err := <-copied; err == nil {
		t.Error("not stopped")
	}
	w.Ending()
	if err := w.Close(t0.Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(from); d > time.Second {
		t.Errorf("stopping took %v", d)
	}
	if left, _ := filepath.Glob(dst + "*"); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if n := count(t, d, `SELECT COUNT(*) FROM passes WHERE hex LIKE 'abc%'`); n != 2 {
		t.Errorf("%d of 2 overflights stored", n)
	}
}

// The end of the service stops the nightly compacting; the file stays sound and is compacted another night.
func TestCompactingStopped(t *testing.T) {
	w := slowDB(t)
	w.db.SQL.Exec(`DELETE FROM tracks WHERE id % 3 = 0`)
	path, now := w.db.Path, t0.Add(100*24*time.Hour)
	w.db.copies.Add(1)
	if r, err := w.Maintain(now); err != nil || r.Vacuumed {
		t.Errorf("compacted during a copy: %+v %v", r, err)
	}
	w.db.copies.Add(-1)
	w.recalcWG.Wait()
	addPass(w, 7, "abc777")
	type result struct {
		r   MaintResult
		err error
	}
	done := make(chan result, 1)
	go func() { r, err := w.Maintain(now); done <- result{r, err} }()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if n, ok := FileSize(path + "-wal"); ok && n == 0 { // emptied, compacting comes next
			break
		}
	}
	from := time.Now()
	w.Ending()
	if x := <-done; x.err != nil || x.r.Vacuumed {
		t.Errorf("%+v", x)
	}
	if err := w.Close(now); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(from); d > time.Second {
		t.Errorf("stopping took %v", d)
	}
	if damage, err := CheckFile(context.Background(), path); damage != "" || err != nil {
		t.Errorf("%s %v", damage, err)
	}
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if n := count(t, d, `SELECT COUNT(*) FROM passes WHERE hex = 'abc777'`); n != 1 {
		t.Error("what waited is not stored")
	}
}
