package web

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"adsbwatch/internal/alarm"
	"adsbwatch/internal/store"
	"adsbwatch/internal/zone"
)

// A page learns from the counter that waiting data was written after its query, even if that was too fast to be
// seen as running (static/afterwrite.js).
func TestWritesCounter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.db")
	var clock atomic.Int64 // read by the write in the background, too
	clock.Store(1_700_000_000)
	later := func() { clock.Add(120) }
	now := func() time.Time { return time.Unix(clock.Load(), 0) }
	w := store.NewWriter(func() string { return path })
	w.Now = now
	w.FlushOnRead = time.Minute
	if err := w.Flush(now()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close(now()) })
	s := newServer()
	s.DB = w.DB
	s.AlarmList = func(pg store.AlarmPaging) ([]alarm.Entry, int, error) {
		_, n, err := w.ListAlarms(pg)
		return nil, n, err
	}
	s.DBStatus = func() DBStatusDTO {
		st := w.Status()
		return DBStatusDTO{OK: st.OK, Writing: st.Writing, Writes: st.Writes}
	}
	status := func() uint64 {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			var st struct {
				DB struct {
					Writing bool
					Writes  *uint64
				}
			}
			getJSON(t, s, "/api/status", &st)
			if st.DB.Writes == nil {
				t.Fatal("no counter in /api/status")
			}
			if !st.DB.Writing {
				return *st.DB.Writes
			}
		}
		t.Fatal("still writing")
		return 0
	}
	ask := func(page string) uint64 {
		t.Helper()
		var a struct{ Writes *uint64 }
		if c := getJSON(t, s, page, &a); c != 200 || a.Writes == nil {
			t.Fatalf("%s: %d, no counter", page, c)
		}
		return *a.Writes
	}
	for i, page := range []string{"/api/passes", "/api/alarms?sort=time"} {
		later()
		if a, b := ask(page), status(); a != b {
			t.Errorf("%s: %d, then %d with nothing to write", page, a, b)
		}
		w.Add([]zone.Event{{Kind: zone.Closed, Pass: zone.Pass{Key: uint64(i + 1), Hex: "abc123", ZoneEnterTS: now(), FirstTS: now(), LastTS: now()}}})
		later()
		if a, b := ask(page), status(); a+1 != b {
			t.Errorf("%s: %d, then %d after a write", page, a, b)
		}
		if a, b := ask(page), status(); a != b {
			t.Errorf("%s: %d, then %d on the reload", page, a, b)
		}
	}
}
