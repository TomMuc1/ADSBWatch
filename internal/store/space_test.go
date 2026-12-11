package store

import (
	"testing"
	"time"
)

// spacePasses fills three passes (oldest first) with n positions each.
func spacePasses(t *testing.T, w *Writer, n int) {
	t.Helper()
	w.Flush(t0)
	for id := int64(1); id <= 3; id++ {
		ts := t0.Add(time.Duration(id) * time.Hour).UnixMilli()
		w.db.SQL.Exec(`INSERT INTO passes(id, hex, first_ts, last_ts) VALUES (?, 'a', ?, ?)`, id, ts, ts)
		tx, _ := w.db.SQL.Begin()
		for i := 0; i < n; i++ {
			tx.Exec(`INSERT INTO positions(pass_id, ts, lat, lon, src, squawk) VALUES (?, ?, 50, 8, 'adsb', '1234')`, id, ts+int64(i))
		}
		tx.Commit()
	}
}

func setSpace(free func() uint64, total uint64) func() {
	of, ot := freeBytes, totalBytes
	freeBytes = func(string) (uint64, error) { return free(), nil }
	totalBytes = func(string) (uint64, error) { return total, nil }
	return func() { freeBytes, totalBytes = of, ot }
}

func posOf(t *testing.T, w *Writer, id int) int {
	return count(t, w.db, `SELECT COUNT(*) FROM positions WHERE pass_id = `+string(rune('0'+id)))
}

func TestMaintainFreesSpaceOldestFirst(t *testing.T) {
	w, _ := newW(t)
	spacePasses(t, w, 1000)
	defer setSpace(func() uint64 { return 0 }, 10<<30)() // never enough: everything goes, oldest first
	r, err := w.Maintain(t0.Add(24*time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.SpaceDeleted != 3000 || posOf(t, w, 1)+posOf(t, w, 2)+posOf(t, w, 3) != 0 {
		t.Fatalf("deleted %d", r.SpaceDeleted)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 3 {
		t.Errorf("overflights must stay: %d", n)
	}
	if err := w.Flush(t0.Add(25 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.mdb, `SELECT COUNT(*) FROM events WHERE message LIKE '%event.space_positions%'`); n != 1 {
		t.Errorf("event of the deletion: %d", n)
	}
}

func TestMaintainEnoughSpaceDeletesNothing(t *testing.T) {
	w, _ := newW(t)
	spacePasses(t, w, 500)
	defer setSpace(func() uint64 { return 2 << 30 }, 10<<30)()
	r, err := w.Maintain(t0.Add(24*time.Hour), 0)
	if err != nil || r.SpaceDeleted != 0 || posOf(t, w, 1) != 500 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestMaintainFreePagesCount(t *testing.T) {
	w, _ := newW(t)
	spacePasses(t, w, 5000)
	// 100 KB short of the 1 GB target: the pages freed by the oldest overflight are enough.
	defer setSpace(func() uint64 { return 1<<30 - 100<<10 }, 5<<30)()
	r, err := w.Maintain(t0.Add(24*time.Hour), 0)
	if err != nil || r.SpaceDeleted != 5000 || posOf(t, w, 1) != 0 || posOf(t, w, 2) != 5000 {
		t.Fatalf("%+v %v", r, err)
	}
}
