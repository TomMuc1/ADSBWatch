package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/i18n"
)

func TestEventsMergePendingAndStored(t *testing.T) {
	w, p := newW(t)
	good := *p
	*p = "/dev/null/gone/x.db"
	w.Flush(t0) // fails for both files: the outage events are pending
	ev, err := w.Events(10)
	if err != nil || len(ev) != 2 || ev[0].Level != "error" || ev[1].Level != "error" {
		t.Fatalf("pending only: %v %+v", err, ev)
	}
	*p = good
	w.Flush(t0.Add(time.Minute)) // opens, writes pending + info events
	for i := 0; i < 5; i++ {
		w.mdb.SQL.Exec(`INSERT INTO events(ts, level, message) VALUES (?, 'info', ?)`, t0.Add(time.Duration(10+i)*time.Minute).UnixMilli(), fmt.Sprint("e", i))
	}
	w.sysEvent(t0.Add(time.Hour), "warn", "new and not yet written")
	ev, err = w.Events(4)
	if err != nil || len(ev) != 4 || ev[0].Message != "new and not yet written" || ev[1].Message != "e4" || ev[3].Message != "e2" {
		t.Errorf("merged: %v %+v", err, ev)
	}
	all, _ := w.Events(200)
	if len(all) < 8 {
		t.Errorf("all: %d", len(all))
	}
}

func TestDisk(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.db")
	d, _ := Open(path)
	d.SQL.Exec(`INSERT INTO passes(hex) VALUES ('a')`)
	d.Close()
	i := Disk(path)
	if i.DBBytes <= 0 || i.FreeBytes == 0 || i.TotalBytes < i.FreeBytes || i.Error != "" {
		t.Errorf("%+v", i)
	}
	if j := Disk(filepath.Join(dir, "nope", "x.db")); j.Error == "" || j.DBBytes != 0 {
		t.Errorf("missing folder: %+v", j)
	}
}

func TestKeyEventsAcrossWeekBoundary(t *testing.T) {
	w, _ := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	from, to := t0.Add(24*time.Hour), t0.Add(8*24*time.Hour)
	off, on := "event.receiver_offline", "event.receiver_online"
	ins := func(ts time.Time, level, msg string) {
		if _, err := w.mdb.SQL.Exec(`INSERT INTO events(ts, level, message) VALUES (?, ?, ?)`, ts.UnixMilli(), level, msg); err != nil {
			t.Fatal(err)
		}
	}
	ins(t0.Add(time.Hour), "warn", i18n.PackKey(off, "since", 1))
	ins(t0.Add(2*time.Hour), "info", i18n.PackKey(on))
	ins(t0.Add(20*time.Hour), "warn", i18n.PackKey(off, "since", 2)) // outage across the week start
	ins(t0.Add(30*time.Hour), "info", i18n.PackKey(on))
	ins(t0.Add(40*time.Hour), "warn", i18n.PackKey("event.receiver_offline_x"))      // other key, same prefix
	ins(t0.Add(41*time.Hour), "warn", i18n.PackKey("event.receiver.offline"))        // '_' is no wildcard
	ins(t0.Add(42*time.Hour), "info", "Receiver unreachable event.receiver_offline") // not packed
	ins(t0.Add(9*24*time.Hour), "warn", i18n.PackKey(off, "since", 3))               // after the week
	w.sysEvent(to.Add(-time.Hour), "warn", i18n.PackKey(off, "since", 4))            // still waiting

	in, before, err := w.KeyEvents([]string{off, on}, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if before == nil || before.TS != t0.Add(20*time.Hour).UnixMilli() || i18n.PackedKey(before.Message) != off {
		t.Errorf("before: %+v", before)
	}
	if len(in) != 2 || in[0].TS != t0.Add(30*time.Hour).UnixMilli() || in[1].TS != to.Add(-time.Hour).UnixMilli() {
		t.Errorf("in: %+v", in)
	}
	// Only one key, nothing before.
	in, before, err = w.KeyEvents([]string{"event.undervoltage"}, from, to)
	if err != nil || len(in) != 0 || before != nil {
		t.Errorf("empty: %v %+v %+v", err, in, before)
	}
}

func TestEventCountsBoundaryAndPending(t *testing.T) {
	w, _ := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	since := t0.Add(time.Hour)
	w.sysEvent(since.Add(-time.Millisecond), "warn", "just before")
	w.sysEvent(since, "warn", "exactly at the start")
	w.sysEvent(since.Add(time.Minute), "info", "not counted")
	w.Flush(t0.Add(2 * time.Hour))
	w.sysEvent(since.Add(2*time.Minute), "error", "waiting")
	c, err := w.EventCounts(since)
	if err != nil {
		t.Fatal(err)
	}
	if c.Warn != (EventCount{1, since.UnixMilli()}) || c.Error != (EventCount{1, since.Add(2 * time.Minute).UnixMilli()}) {
		t.Errorf("%+v", c)
	}
	imp, _ := w.ImportantEvents(10)
	if len(imp) != 3 || imp[0].Message != "waiting" {
		t.Errorf("important %+v", imp)
	}
}
