package store

import (
	"testing"
	"time"
)

func setSpace(free func() uint64) func() {
	old := freeBytes
	freeBytes = func(string) (uint64, error) { return free(), nil }
	return func() { freeBytes = old }
}

// Nothing is deleted by itself, not even with a full disk.
func TestMaintainDeletesNothing(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	for id := int64(1); id <= 3; id++ {
		ts := t0.Add(time.Duration(id) * time.Hour).UnixMilli()
		exec(t, w.db, `INSERT INTO passes(id, hex, first_ts, last_ts) VALUES (?, 'a', ?, ?)`, id, ts, ts)
		putTrack(t, w.db.SQL, id, ts, 1000)
	}
	defer setSpace(func() uint64 { return 0 })()
	if _, err := w.Maintain(t0.Add(24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 3 || positions(t, w.db) != 3000 {
		t.Errorf("%d overflights, %d positions left", n, positions(t, w.db))
	}
}
