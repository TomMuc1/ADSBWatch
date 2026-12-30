package store

import (
	"context"
	"strconv"
	"testing"
	"time"

	"adsbwatch/internal/figures"
)

// jobNow is the state of p as the pages get it, without the wait at the beginning.
func jobNow(p *progress) (done, total int64, ok bool) {
	r := p.now.Load()
	if r == nil {
		return 0, 0, false
	}
	return r.done.Load(), r.total, true
}

func TestDeletingProgress(t *testing.T) {
	now := time.Date(2026, 12, 28, 3, 30, 0, 0, time.UTC)
	w := limitDB(t, now, 30, 20)
	begun := 0
	w.BeforeDelete = func() { begun++ }
	agreed := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	want := int64(count(t, w.db, `SELECT COUNT(*) FROM passes WHERE first_ts < `+strconv.FormatInt(agreed.UnixMilli(), 10)))
	var seen int64
	n, _, err := w.DeleteOver(context.Background(), now, func() (int64, time.Time) {
		done, total, ok := jobNow(&w.deleting)
		if ok && (total != want || done < seen) || ok != (seen > 0 || begun > 0) {
			t.Errorf("%d of %d, %v", done, total, ok)
		}
		seen = done
		return 1, agreed
	})
	if err != nil || int64(n) != want || seen != want || begun != 1 {
		t.Errorf("%d deleted, %d seen, %v; want %d", n, seen, err, want)
	}
	if _, _, ok := jobNow(&w.deleting); ok || len(w.Jobs()) != 0 {
		t.Error("still shown")
	}
	if n, _, err := w.DeleteOver(context.Background(), now, fixed(noLimit)); n != 0 || err != nil || begun != 1 {
		t.Errorf("nothing to delete: %d, %v, begun %d", n, err, begun)
	}
	// Shown only after a moment, and never more than all.
	r := w.deleting.start(7, 5)
	if len(w.Jobs()) != 0 {
		t.Error("shown at once")
	}
	r.since = r.since.Add(-prepareSoon - time.Second)
	if j := w.Jobs(); len(j) != 1 || j[0] != (Job{JobDeleting, 5, 5}) {
		t.Errorf("%+v", j)
	}
	r.total = 0
	if j := w.Jobs(); len(j) != 1 || j[0] != (Job{JobDeleting, 7, 0}) {
		t.Errorf("unknown total: %+v", j)
	}
}

// Packing the tracks of 1.x and evaluating the missions say how far they are, also after an interruption.
func TestPackAndMissionProgress(t *testing.T) {
	path, _ := v8Tracks(t, 60)
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var last int64
	stop := false
	guard := func(fn func() error) error {
		if err := fn(); err != nil {
			return err
		}
		done, total, ok := jobNow(&d.tracksRun)
		if !ok || total != 60 || done < last {
			t.Errorf("%d of %d, %v", done, total, ok)
		}
		if last = done; stop && done > 0 {
			return errStale
		}
		return nil
	}
	stop = true
	d.PackTracks(oldHouse, guard)
	stop = false
	if _, err := d.PackTracks(oldHouse, guard); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := jobNow(&d.tracksRun); ok || last < 50 {
		t.Errorf("ended with %d, still shown: %v", last, ok)
	}
	calls := 0
	if _, _, err := recalcPasses(d, true, func(string) (string, string, string) {
		if _, total, ok := jobNow(&d.missionsRun); !ok || total != 60 {
			t.Errorf("missions: of %d, %v", total, ok)
		}
		calls++
		return "", "", ""
	}, nil); err != nil || calls != 60 {
		t.Error(calls, err)
	}
	if _, _, ok := jobNow(&d.missionsRun); ok {
		t.Error("missions: still shown")
	}
}

// A panic while a day is formed does not end the service; the job tries again after a rest.
func TestDayJobPanic(t *testing.T) {
	old := panicRest
	panicRest = 10 * time.Millisecond
	defer func() { panicRest = old }()
	w, _ := newW(t)
	calls := make(chan int, 10)
	n := 0
	w.FormDay = func(read func(from, to, res int64, ac bool) ([]*figures.Block, error), from, to int64) (*DayRow, error) {
		n++
		calls <- n
		if n == 1 {
			panic("test")
		}
		return nil, nil
	}
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	exec(t, w.mdb, `INSERT INTO q60(ts, span_s, old, messages, pos_adsb, pos_mlat) VALUES (?, 3600, 0, 1, 0, 0)`, t0.Add(-72*time.Hour).Truncate(time.Hour).Unix())
	exec(t, w.mdb, `INSERT OR REPLACE INTO meta(key, value) VALUES ('qd_dirty', '0')`)
	for i := 1; i <= 2; i++ {
		w.mu.Lock()
		w.kickDays()
		w.mu.Unlock()
		select {
		case <-calls:
		case <-time.After(5 * time.Second):
			t.Fatalf("call %d is missing", i)
		}
		time.Sleep(50 * time.Millisecond)
	}
	w.stopDays()
}

// An hour that is just being written makes its day out of date like one that waits.
func TestReadDaysWhileWriting(t *testing.T) {
	w, _ := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	ts := t0.Unix()
	w.mu.Lock()
	w.wBlocks = map[blockKey]*figures.Block{{span: figures.Hour, ts: ts}: {}}
	w.mu.Unlock()
	r, ok, err := w.ReadDays(ts-86400, ts+86400, 0)
	if err != nil || !ok || !r.Pending || r.Dirty != ts {
		t.Errorf("%+v %v %v", r, ok, err)
	}
	w.mu.Lock()
	w.wBlocks = nil
	w.mu.Unlock()
}
