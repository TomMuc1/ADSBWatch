package store

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// damageFile overwrites a part in the middle of the file with zeros.
func damageFile(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || len(b) < 100_000 {
		t.Fatalf("%d bytes, %v", len(b), err)
	}
	copy(b[len(b)/2&^4095:], bytes.Repeat([]byte{0}, 5*4096))
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckFile(t *testing.T) {
	now := time.Date(2026, 12, 28, 3, 30, 0, 0, time.UTC)
	w := limitDB(t, now, 20, 20)
	path, ctx := w.db.Path, context.Background()
	if d, err := CheckFile(ctx, path); d != "" || err != nil { // open, with a log
		t.Errorf("sound file in use: %q %v", d, err)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if d, err := CheckFile(ended, path); d != "" || err == nil {
		t.Errorf("ended: %q %v", d, err)
	}
	if d, err := CheckFile(ctx, filepath.Join(t.TempDir(), "none.db")); d != "" || err == nil {
		t.Errorf("missing file: %q %v", d, err)
	}
	w.recalcWG.Wait()
	if err := w.Close(now); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if d, err := CheckFile(ctx, path); d != "" || err != nil {
		t.Errorf("sound file: %q %v", d, err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Error("the check has changed the file")
	}
	damageFile(t, path)
	if d, err := CheckFile(ctx, path); d == "" || err != nil {
		t.Errorf("damaged file: %q %v", d, err)
	}
	junk := filepath.Join(t.TempDir(), "junk.db")
	os.WriteFile(junk, bytes.Repeat([]byte("not a database "), 100), 0o600)
	if d, err := CheckFile(ctx, junk); d == "" || err != nil {
		t.Errorf("not a database: %q %v", d, err)
	}
	// Locked is not damaged.
	locked := statDB(t)
	exec(t, locked, `PRAGMA journal_mode = DELETE`)
	tx, err := locked.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO passes(hex, first_ts) VALUES ('a', 1)`); err != nil {
		t.Fatal(err)
	}
	short, cancel2 := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel2()
	if d, _ := CheckFile(short, locked.Path); d != "" {
		t.Errorf("locked: %q", d)
	}
}

// With damage nothing is deleted and nothing compacted.
func TestDamageStopsDeleting(t *testing.T) {
	now := time.Date(2026, 12, 28, 3, 30, 0, 0, time.UTC)
	w := limitDB(t, now, 20, 20)
	damaged := true
	w.Damaged = func() bool { return damaged }
	exec(t, w.mdb, `INSERT INTO q1(ts, span_s, old, messages, pos_adsb, pos_mlat) VALUES (60, 60, 0, 1, 1, 1)`)
	exec(t, w.db, `DELETE FROM passes WHERE id > 100`) // much room to give back
	left := func() int { return count(t, w.db, `SELECT COUNT(*) FROM passes`) }
	if n, _, err := w.DeleteOver(context.Background(), now, fixed(1)); n != 0 || err != nil || left() != 100 {
		t.Errorf("deleted %d (%v), %d left", n, err, left())
	}
	if r, err := w.Maintain(now); err != nil || r.Vacuumed || r.FreePercent < 20 {
		t.Errorf("maintenance: %+v %v", r, err)
	}
	if n := count(t, w.mdb, `SELECT COUNT(*) FROM q1`); n != 1 {
		t.Error("old minutes deleted")
	}
	damaged = false
	w.recalcWG.Wait() // no vacuum while the maintenance looks for tracks to pack
	if r, err := w.Maintain(now); err != nil || !r.Vacuumed {
		t.Errorf("after the repair: %+v %v", r, err)
	}
	if n := count(t, w.mdb, `SELECT COUNT(*) FROM q1`); n != 0 {
		t.Error("old minutes kept")
	}
	if n, _, err := w.DeleteOver(context.Background(), now, fixed(1)); n != 100 || err != nil {
		t.Errorf("deleted %d (%v) after the repair", n, err)
	}
}
