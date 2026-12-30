package store

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Events are read without the lock of the writer, while they are being written: none is missing, none counts twice.
func TestEventsWhileWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "e.db")
	w := NewWriter(func() string { return path })
	defer w.Close(t0)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	base, err := w.EventCounts(t0)
	if err != nil {
		t.Fatal(err)
	}
	const n = 150
	var mu sync.Mutex
	added := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i <= n; i++ {
			mu.Lock()
			w.SystemEvent(t0.Add(time.Duration(i)*time.Second), "warn", fmt.Sprintf("event %d", i))
			added = i
			mu.Unlock()
			if err := w.Flush(t0.Add(time.Duration(i) * time.Second)); err != nil {
				t.Error(err)
			}
		}
	}()
	get := func() int { mu.Lock(); defer mu.Unlock(); return added }
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		low := get()
		c, err := w.EventCounts(t0)
		if high := get(); err != nil || c.Warn.N-base.Warn.N < low || c.Warn.N-base.Warn.N > high {
			t.Fatalf("%d warnings, %d to %d were added (%v)", c.Warn.N-base.Warn.N, low, high, err)
		}
		evs, err := w.ImportantEvents(1000)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, e := range evs {
			if seen[e.Message] {
				t.Fatalf("%s twice", e.Message)
			}
			seen[e.Message] = true
		}
	}
}

// Only events were being written when it failed, and figures came meanwhile.
func TestFailedEventsKeepNewFigures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	w := NewWriter(func() string { return path })
	defer w.Close(t0)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if _, err := w.mdb.SQL.Exec(`CREATE TRIGGER fail_ev BEFORE INSERT ON events BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	w.SystemEvent(t0, "info", "ev")
	w.mu.Lock()
	w.blocks = nil
	w.mu.Unlock()
	release := holdWriteLock(t, MetricsPath(path))
	done := make(chan error, 1)
	go func() { done <- w.Flush(t0.Add(time.Second)) }()
	waitUntil(t, w, "the write of metrics.db", func() bool { return len(w.wSys) > 0 })
	w.AddBlocks(rec(0, 1))
	release()
	if err := <-done; err == nil {
		t.Fatal("no failure")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.blocks) != 1 || len(w.sys) == 0 {
		t.Errorf("%d figures, %d events wait", len(w.blocks), len(w.sys))
	}
}
