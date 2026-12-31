package store

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"adsbwatch/internal/zone"
)

func addPass(w *Writer, key uint64, hex string) {
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(key, hex, 1), Samples: []zone.Sample{sample(0, 900)}}})
}

func TestTickWritesOnlyAfterFlushEvery(t *testing.T) {
	w, _ := newW(t)
	w.FlushEvery = time.Hour
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	addPass(w, 1, "abc123")
	if err := w.Tick(t0.Add(59 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 0 {
		t.Fatalf("written too early: %d", n)
	}
	if st := w.Status(); !st.NextFlush.Equal(t0.Add(time.Hour)) {
		t.Errorf("next flush %v", st.NextFlush)
	}
	if err := w.Tick(t0.Add(61 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 1 {
		t.Fatalf("not written after FlushEvery: %d", n)
	}
	// The interval restarts after the successful write.
	addPass(w, 2, "def456")
	w.Tick(t0.Add(62 * time.Minute))
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 1 {
		t.Fatalf("second write too early: %d", n)
	}
}

func TestTickRetriesAfterFailureWithoutWaitingFlushEvery(t *testing.T) {
	cur := "/dev/null/nope/a.db"
	good := filepath.Join(t.TempDir(), "g.db")
	w := NewWriter(func() string { return cur })
	w.FlushEvery = time.Hour
	addPass(w, 1, "abc123")
	if err := w.Tick(t0); err == nil {
		t.Fatal("expected failure")
	}
	cur = good
	if err := w.Tick(t0.Add(10 * time.Second)); err == nil {
		t.Fatal("must not retry within RetryEvery")
	}
	if err := w.Tick(t0.Add(RetryEvery + time.Second)); err != nil {
		t.Fatalf("retry after RetryEvery: %v", err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 1 {
		t.Fatalf("buffer not written: %d", n)
	}
}

func TestFlushOnRead(t *testing.T) {
	w, _ := newW(t)
	// the clock is read by the background recalculation too: not a plain variable
	var clock atomic.Int64
	setNow := func(t time.Time) { clock.Store(t.UnixNano()) }
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	setNow(t0)
	w.Now = now
	w.FlushEvery = time.Hour
	w.FlushOnRead = time.Minute
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	passes := func() int { return count(t, w.db, `SELECT COUNT(*) FROM passes`) }

	// Nothing buffered: no write, even long after the last one.
	setNow(t0.Add(10 * time.Minute))
	last := w.lastAttempt
	if _, err := w.DB(); err != nil || !w.lastAttempt.Equal(last) {
		t.Fatalf("write without pending data: %v", err)
	}

	// Pending data: DB() starts writing it; Status says so until it is done.
	addPass(w, 1, "abc123")
	if _, err := w.DB(); err != nil {
		t.Fatal(err)
	}
	written(t, w)
	if passes() != 1 {
		t.Fatal("pass not written after DB()")
	}
	// Second read within a minute does not write.
	setNow(t0.Add(10*time.Minute + 30*time.Second))
	addPass(w, 2, "def456")
	w.DB()
	written(t, w)
	if passes() != 1 {
		t.Fatal("wrote again within FlushOnRead")
	}
	// After a minute it does (ListAlarms too).
	setNow(t0.Add(12 * time.Minute))
	if _, err := newestAlarms(w, 5); err != nil {
		t.Fatal(err)
	}
	written(t, w)
	if passes() != 2 {
		t.Fatal("pending data not written by ListAlarms")
	}
	// A pending alarm alone also counts.
	w.AddAlarm(AlarmRec{Rule: "R", Hex: "abc123", TS: now(), Trigger: now(), Status: "sent"})
	setNow(t0.Add(14 * time.Minute))
	newestAlarms(w, 5)
	written(t, w)
	l, err := newestAlarms(w, 5)
	if err != nil || len(l) != 1 {
		t.Fatalf("alarm not visible: %v %v", err, l)
	}
}

// written waits until the write started by a reader is done.
func written(t *testing.T, w *Writer) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); w.Status().Writing; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("write not finished")
		}
	}
}

// A page does not wait for the disk, Current does.
func TestReadDoesNotWaitForWrite(t *testing.T) {
	w, _ := newW(t)
	w.Now = func() time.Time { return t0.Add(5 * time.Minute) }
	w.FlushOnRead = time.Minute
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	addPass(w, 1, "abc123")
	w.io.Lock() // a slow disk
	if _, err := w.DB(); err != nil {
		t.Fatal(err)
	}
	if !w.Status().Writing {
		t.Fatal("no write started")
	}
	got := make(chan int, 1)
	go func() {
		db, err := w.Current()
		if err != nil {
			got <- -1
			return
		}
		n := 0
		db.SQL.QueryRow(`SELECT COUNT(*) FROM passes`).Scan(&n)
		got <- n
	}()
	select {
	case n := <-got:
		t.Fatalf("Current did not wait: %d", n)
	case <-time.After(50 * time.Millisecond):
	}
	w.io.Unlock()
	if n := <-got; n != 1 {
		t.Fatalf("Current without the waiting pass: %d", n)
	}
}

func TestFlushOnReadZeroNeverWrites(t *testing.T) {
	w, _ := newW(t)
	w.FlushOnRead = 0
	w.Now = func() time.Time { return t0.Add(time.Hour) } // before the first write, which starts work that reads it
	w.Flush(t0)
	addPass(w, 1, "abc123")
	w.DB()
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 0 {
		t.Fatalf("wrote with FlushOnRead = 0: %d", n)
	}
}

func TestFlushOnReadWebVisibility(t *testing.T) {
	// The lookup used by the mail link must find a brand-new pass after Current().
	w, _ := newW(t)
	w.Now = func() time.Time { return t0.Add(5 * time.Minute) }
	w.FlushOnRead = time.Minute
	w.Flush(t0)
	addPass(w, 1, "abc123")
	db, err := w.Current()
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM passes WHERE hex='abc123'`); n != 1 {
		t.Fatalf("pass not found: %d", n)
	}
}

func TestTickWritesEarlyWhenManyPositionsWait(t *testing.T) {
	w, _ := newW(t)
	w.FlushEvery = time.Hour
	w.EarlyFlushAt, w.EarlyFlushGap, w.MaxBuffered = 100000, time.Minute, 400000 // as on a Pi
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	ss := make([]zone.Sample, 100000)
	for i := range ss {
		ss[i] = sample(i, 900)
	}
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(1, "abc123", 1), Samples: ss}})
	if err := w.Tick(t0.Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 0 {
		t.Fatalf("written before the gap: %d", n)
	}
	if err := w.Tick(t0.Add(61 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 1 {
		t.Fatalf("not written early: %d", n)
	}
	// below the limit: only after FlushEvery
	addPass(w, 2, "def456")
	w.Tick(t0.Add(10 * time.Minute))
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 1 {
		t.Fatalf("small buffer written early: %d", n)
	}
	w.Tick(t0.Add(62 * time.Minute))
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 2 {
		t.Fatalf("not written after FlushEvery: %d", n)
	}
}

// The link of an alert mail finds its overflight even if a page has started a write just before.
func TestNewestWritesAtOnce(t *testing.T) {
	w, _ := newW(t)
	w.FlushOnRead = time.Minute
	now := t0
	w.Now = func() time.Time { return now }
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	now = now.Add(20 * time.Second)
	addPass(w, 1, "abc123")
	if db, err := w.Current(); err != nil || count(t, db, `SELECT COUNT(*) FROM passes`) != 0 {
		t.Errorf("pages write once a minute at most: %v", err)
	}
	if db, err := w.Newest(); err != nil || count(t, db, `SELECT COUNT(*) FROM passes`) != 1 {
		t.Errorf("the link does not find it: %v", err)
	}
	if db, err := w.Newest(); err != nil || db == nil {
		t.Errorf("nothing waits: %v", err)
	}
}
