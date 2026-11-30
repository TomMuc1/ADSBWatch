package store

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/zone"
)

func TestRotateArchivesAndStartsEmpty(t *testing.T) {
	w, p := newW(t)
	if _, err := w.Rotate(t0); err != ErrNoDB {
		t.Fatalf("no db: %v", err)
	}
	w.Flush(t0)
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "abc123", 2), Samples: []zone.Sample{sample(0, 900), sample(1, 800)}}})
	dir := filepath.Dir(*p)
	air := filepath.Join(dir, "aircraft.db")
	os.WriteFile(air, []byte("untouched"), 0o600)

	info, err := w.Rotate(t0.Add(time.Second)) // queued data is written first
	if err != nil {
		t.Fatal(err)
	}
	if err := <-info.Done; err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(info.Archive, ".zip") || filepath.Dir(info.Archive) != dir {
		t.Errorf("archive %q", info.Archive)
	}
	if _, err := os.Stat(info.OldDB); !os.IsNotExist(err) {
		t.Error("old .db not removed after packing")
	}
	// the old data is in the ZIP
	zr, err := zip.OpenReader(info.Archive)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	f, _ := zr.File[0].Open()
	b, _ := io.ReadAll(f)
	f.Close()
	restored := filepath.Join(t.TempDir(), "restored.db")
	os.WriteFile(restored, b, 0o600)
	old, err := Open(restored)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if n := count(t, old, `SELECT COUNT(*) FROM positions`); n != 2 {
		t.Errorf("archive has %d positions", n)
	}
	// the new database is empty with schema and the writer keeps working
	db, err := w.DB()
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM passes`); n != 0 {
		t.Errorf("new db has %d passes", n)
	}
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(2, "def456", 1), Samples: []zone.Sample{sample(5, 700)}}})
	if err := w.Flush(t0.Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM passes`); n != 1 {
		t.Errorf("new db has %d passes after write", n)
	}
	if b, _ := os.ReadFile(air); string(b) != "untouched" {
		t.Error("aircraft.db changed")
	}
	if a := ListArchives(dir); len(a) != 1 || !strings.HasSuffix(a[0].Name, ".zip") || a[0].Packing {
		t.Errorf("archives %+v", a)
	}
}

func TestRotateNotEnoughSpaceChangesNothing(t *testing.T) {
	w, p := newW(t)
	w.Flush(t0)
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "abc123", 1), Samples: []zone.Sample{sample(0, 900)}}})
	old := freeBytes
	freeBytes = func(string) (uint64, error) { return 100, nil }
	defer func() { freeBytes = old }()
	if _, err := w.Rotate(t0.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "Not enough free space") {
		t.Fatalf("err %v", err)
	}
	db, err := w.DB()
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM passes`); n != 1 {
		t.Errorf("data lost: %d passes", n)
	}
	if ents, _ := os.ReadDir(filepath.Dir(*p)); len(ents) > 3 {
		t.Errorf("unexpected files: %v", ents)
	}
}

func TestRotateSameMinuteRefused(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	info, err := w.Rotate(t0)
	if err != nil {
		t.Fatal(err)
	}
	<-info.Done
	if _, err := w.Rotate(t0.Add(5 * time.Second)); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err %v", err)
	}
	if _, err := w.DB(); err != nil {
		t.Error("db closed after refused rotate")
	}
}

func TestRotateWhileWriting(t *testing.T) { // run with -race
	w, _ := newW(t)
	w.Flush(t0)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(uint64(100+i), "abc123", 1), Samples: []zone.Sample{sample(i, 900)}}})
			w.Flush(t0.Add(time.Duration(i+1) * time.Second))
		}
	}()
	info, err := w.Rotate(t0.Add(30 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if err := <-info.Done; err != nil {
		t.Fatal(err)
	}
}

// A page still reading keeps its connection to the old file. Closing it later must not
// take the log of the new database away, so nothing is archived until it is done.
func TestRotateWaitsForReaders(t *testing.T) {
	defer func(d time.Duration) { readersWait = d }(readersWait)
	readersWait = 100 * time.Millisecond
	w, p := newW(t)
	w.Flush(t0)
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "abc123", 2), Samples: []zone.Sample{sample(0, 900), sample(1, 800)}}})
	w.Flush(t0.Add(time.Second))
	w.recalcWG.Wait()
	rows, err := w.db.SQL.Query(`SELECT ts FROM positions`)
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatal("no rows")
	}
	// Written while the page is reading, so it cannot leave the log.
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(2, "def456", 1), Samples: []zone.Sample{sample(5, 900)}}})
	if _, err := w.Rotate(t0.Add(2 * time.Second)); err == nil {
		t.Fatal("archived while a page was reading")
	}
	if l := ListArchives(filepath.Dir(*p)); len(l) != 0 {
		t.Errorf("left behind: %v", l)
	}
	if err := w.Flush(t0.Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	w.recalcWG.Wait()
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != 2 {
		t.Errorf("%d passes after the refused archiving", n)
	}

	// A reader that finishes in time only delays it.
	readersWait = 10 * time.Second
	if rows, err = w.db.SQL.Query(`SELECT ts FROM positions`); err != nil {
		t.Fatal(err)
	}
	rows.Next()
	old := rows
	go func() { time.Sleep(200 * time.Millisecond); old.Close() }()
	info, err := w.Rotate(t0.Add(4 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := <-info.Done; err != nil {
		t.Fatal(err)
	}
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(3, "0a0b0c", 1), Samples: []zone.Sample{sample(9, 900)}}})
	if err := w.Flush(t0.Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(t0.Add(6 * time.Second)); err != nil {
		t.Fatal(err)
	}
	d, err := Open(*p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if n := count(t, d, `SELECT COUNT(*) FROM passes`); n != 1 {
		t.Errorf("%d passes in the new database", n)
	}
}
