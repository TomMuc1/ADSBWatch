package store

import (
	"database/sql"
	"testing"
	"time"

	"adsbwatch/internal/zone"
)

func hexes(t *testing.T, w *Writer) string {
	t.Helper()
	db, err := w.DB()
	if err != nil {
		t.Fatal(err)
	}
	var s sql.NullString
	if err := db.SQL.QueryRow(`SELECT group_concat(hex) FROM passes`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s.String
}

func filled(t *testing.T) (*Writer, string) {
	t.Helper()
	w, p := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "abc123", 2), Samples: []zone.Sample{sample(0, 900), sample(1, 800)}}})
	return w, *p
}

// What waits for a file that the next start replaces is dropped, also what comes while the service ends; the
// other file gets everything.
func TestDiscard(t *testing.T) {
	for _, c := range []struct {
		main, metrics bool
		hexes         string
		values        int
	}{{false, false, "abc123,def456", 2}, {true, false, "", 2}, {false, true, "abc123,def456", 0}, {true, true, "", 0}} {
		w, path := filled(t)
		w.recalcWG.Wait()
		w.AddBlocks(rec(0, 1))
		w.AddAlarm(AlarmRec{Rule: "r", Hex: "abc123", TS: t0})
		w.Discard(c.main, c.metrics)
		w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(2, "def456", 1), Samples: []zone.Sample{sample(5, 700)}}})
		w.AddBlocks(rec(1, 1))
		if err := w.Close(t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		o := NewWriter(func() string { return path })
		if err := o.Flush(t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if got := hexes(t, o); got != c.hexes {
			t.Errorf("%+v: overflights %q", c, got)
		}
		if n := count(t, o.db, `SELECT COUNT(*) FROM alarms`); (n == 0) != c.main {
			t.Errorf("%+v: %d alarms", c, n)
		}
		if n := count(t, o.mdb, `SELECT COUNT(*) FROM q1`); n != c.values {
			t.Errorf("%+v: %d values", c, n)
		}
		o.Close(t0.Add(time.Hour))
	}
}
