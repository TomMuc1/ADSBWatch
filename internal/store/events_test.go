package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestEventsMergePendingAndStored(t *testing.T) {
	w, p := newW(t)
	good := *p
	*p = filepath.Join(t.TempDir(), "gone", "\x00x.db")
	w.Flush(t0) // fails: the outage event is pending
	ev, err := w.Events(10)
	if err != nil || len(ev) != 1 || ev[0].Level != "error" {
		t.Fatalf("pending only: %v %+v", err, ev)
	}
	*p = good
	w.Flush(t0.Add(time.Minute)) // opens, writes pending + info events
	for i := 0; i < 5; i++ {
		w.db.SQL.Exec(`INSERT INTO events(ts, level, message) VALUES (?, 'info', ?)`, t0.Add(time.Duration(10+i)*time.Minute).UnixMilli(), fmt.Sprint("e", i))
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
