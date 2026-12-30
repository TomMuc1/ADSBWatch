package store

import (
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/sqlitedrv"
	"adsbwatch/internal/zone"
)

// fillDisk lets SQLite find no room for another page in either file; the function returned frees it.
func fillDisk(t *testing.T, w *Writer) (free func()) {
	t.Helper()
	set := func(d *DB, max string) {
		d.SQL.SetMaxOpenConns(1) // the setting belongs to the connection
		if _, err := d.SQL.Exec(`PRAGMA max_page_count = ` + max); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []*DB{w.db, w.mdb} {
		if _, err := d.SQL.Exec(`VACUUM`); err != nil { // no free pages inside the file either
			t.Fatal(err)
		}
		set(d, "1")
	}
	return func() {
		for _, d := range []*DB{w.db, w.mdb} {
			set(d, "1000000")
		}
	}
}

func bigPass(key uint64) []zone.Event {
	var s []zone.Sample
	for i := 0; i < 3000; i++ {
		s = append(s, sample(i, float64(i*7919%5000)))
	}
	return []zone.Event{{Kind: zone.Closed, Pass: pass(key, "abc123", 3000), Samples: s}}
}

// On a full card reading goes on, the reason is named once, and what waited is written when there is room.
func TestFullCard(t *testing.T) {
	w, _ := newW(t)
	addPass(w, 1, "abc001")
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	free := fillDisk(t, w)
	for i := 0; i < 60; i++ { // half an hour of tries
		w.Add(bigPass(uint64(10 + i)))
		for m := 0; m < 40; m++ {
			w.AddBlocks(rec(i*40+m, 1))
		}
		if err := w.Flush(t0.Add(time.Duration(i) * RetryEvery)); err == nil {
			t.Fatal("written without room")
		}
		if db, err := w.DB(); err != nil || count(t, db, `SELECT COUNT(*) FROM passes`) != 1 {
			t.Fatalf("not readable: %v", err)
		}
	}
	st := w.Status()
	if st.OK || !st.Full || !st.Connected || st.Buffered == 0 || !strings.Contains(i18n.Unpack("en", st.Error), "memory card is full") {
		t.Errorf("%+v", st)
	}
	free()
	if err := w.Flush(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if st := w.Status(); !st.OK || st.Full || st.Buffered != 0 || st.Error != "" {
		t.Errorf("with room: %+v", st)
	}
	if count(t, w.db, `SELECT COUNT(*) FROM passes`) < 2 {
		t.Error("what waited is lost")
	}
	for key, want := range map[string]int{"disk_full": 1, "buffer_full": 1, "db_opened": 1, "db_back": 1, "db_unreachable": 0, "metricsdb_unreachable": 0} {
		if n := evCount(t, w, `{"k":"event.`+key+`"%`); n != want {
			t.Errorf("event.%s: %d, want %d", key, n, want)
		}
	}
}

// Started on a full card, the service does not open the files, which would end it, and tries again.
func TestFullCardAtStart(t *testing.T) {
	w, p := newW(t)
	addPass(w, 1, "abc001")
	if err := w.Close(t0); err != nil {
		t.Fatal(err)
	}
	old := sqlitedrv.FreeIn
	defer func() { sqlitedrv.FreeIn = old }()
	sqlitedrv.FreeIn = func(string) (uint64, error) { return 1 << 20, nil }
	n := NewWriter(func() string { return *p })
	if err := n.OpenFiles(t0); err != sqlitedrv.ErrFull {
		t.Fatal(err)
	}
	if st := n.Status(); !st.Full || st.Connected {
		t.Errorf("%+v", st)
	}
	addPass(n, 2, "abc002")
	if n.Tick(t0.Add(RetryEvery)); n.db != nil || n.mdb != nil {
		t.Error("opened on a full card")
	}
	sqlitedrv.FreeIn = old
	if err := n.Tick(t0.Add(2 * RetryEvery)); err != nil {
		t.Fatal(err)
	}
	if c := count(t, n.db, `SELECT COUNT(*) FROM passes`); c != 2 {
		t.Errorf("%d overflights", c)
	}
	n.recalcWG.Wait()
	n.Close(t0.Add(time.Hour))
}

// VACUUM needs twice the pages in use, not the size of the file.
func TestCompactingRoom(t *testing.T) {
	w, _ := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	bigTracks(t, w, 100000)
	w.db.SQL.Exec(`DELETE FROM tracks WHERE id % 4 = 0`)
	pages, freePages, size, err := filePages(w.db)
	if err != nil {
		t.Fatal(err)
	}
	need := uint64(2 * (pages - freePages) * size)
	if need <= uint64(pages*size) {
		t.Fatal("the test needs a file less than half empty")
	}
	now := t0.Add(100 * 24 * time.Hour)
	room := need - uint64(8*size)
	defer setSpace(func() uint64 { return room })()
	if r, err := w.Maintain(now); err != nil || r.Vacuumed {
		t.Errorf("compacted with too little room: %+v %v", r, err)
	}
	w.recalcWG.Wait()
	room = need + uint64(64*size)
	if r, err := w.Maintain(now); err != nil || !r.Vacuumed {
		t.Errorf("not compacted: %+v %v", r, err)
	}
}
