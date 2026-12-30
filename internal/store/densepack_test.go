package store

import (
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/geo"
	"adsbwatch/internal/zone"
)

// v13Tracks makes a file of the test versions 2.0 (schema 13) with n overflights, every fifth with
// its track in two blocks.
func v13Tracks(t *testing.T, n int) (path string, tracks map[int64][]Position) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "adsbwatch.db")
	d := openAt(t, path, 13)
	defer d.Close()
	rnd := rand.New(rand.NewSource(7))
	tracks = map[int64][]Position{}
	put := func(id int64, p []Position) {
		if _, err := d.SQL.Exec(`INSERT INTO tracks(pass_id, ts, data) VALUES (?,?,?)`, id, p[0].TS, encodeTrack(p, tbLat, tbLon, false)); err != nil {
			t.Fatal(err)
		}
	}
	for id := int64(1); id <= int64(n); id++ {
		if _, err := d.SQL.Exec(`INSERT INTO passes(id, hex, callsign, first_ts, last_ts, zone_leave_ts) VALUES (?, ?, 'ABC1', ?, ?, ?)`,
			id, fmt.Sprintf("%06x", id), id, id, id); err != nil {
			t.Fatal(err)
		}
		p := cprTrack(rnd, 20+rnd.Intn(200), 50, 8)
		tracks[id] = p
		if id%5 == 0 {
			put(id, p[:10])
			p = p[10:]
		}
		put(id, p)
	}
	return path, tracks
}

// flown is a sample whose height and distance follow from the rest, as in all real ones.
func flown(at int) zone.Sample {
	alt := 3000.0
	x := zone.Sample{TS: t0.Add(time.Duration(at) * time.Second), Lat: 50.1, Lon: float64(8100+at) / 1000, AltBaroFt: &alt, HeightSrc: "baro", Src: "adsb"}
	h := alt * geo.FeetToM
	x.HeightM, x.DistM = &h, geo.Haversine(tbLat, tbLon, x.Lat, x.Lon)
	return x
}

func plainBlocksLeft(t *testing.T, d *DB) int {
	return count(t, d, `SELECT count(*) FROM tracks WHERE substr(data, 1, 1) = x'01'`)
}

func noGuard(fn func() error) error { return fn() }

// Schema 13 to 15: all tracks and values stay, also when the run is interrupted, and what a version
// before 14 wrote ends in the dense form; the room is free for the nightly VACUUM.
func TestMigrationV13ToV14Dense(t *testing.T) {
	packPause = 0
	path, want := v13Tracks(t, 400)
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := d.Version(); v != SchemaVersion() {
		t.Fatalf("version %d", v)
	}
	checkTracks(t, d, want)
	stop := errors.New("stop")
	runs := 0
	if _, err := d.DenseTracks(func(fn func() error) error {
		if runs++; runs > 2 {
			return stop
		}
		return fn()
	}); err != stop {
		t.Fatal(err)
	}
	if n := plainBlocksLeft(t, d); n != 280 {
		t.Errorf("%d plain blocks after two of five transactions", n)
	}
	checkTracks(t, d, want)
	d.Close()
	if d, err = Open(path); err != nil { // goes on where it was
		t.Fatal(err)
	}
	defer d.Close()
	before, _, _, _ := filePages(d)
	n, err := d.DenseTracks(noGuard)
	if err != nil || n != 480 || plainBlocksLeft(t, d) != 0 || blocks(t, d) != 480 {
		t.Fatalf("%d blocks, %d plain ones left, %v", n, plainBlocksLeft(t, d), err)
	}
	checkTracks(t, d, want)
	if pages, free, _, _ := filePages(d); pages > before+20 || float64(free) < 0.25*float64(pages) {
		t.Errorf("%d pages, %d of them free, before %d", pages, free, before)
	}
	if n, err := d.DenseTracks(func(func() error) error { return stop }); n != 0 || err != nil {
		t.Errorf("again: %d, %v", n, err)
	}
}

// A block that is damaged or does not fit stays as it is, and one replaced meanwhile too.
func TestDenseTracksLeavesOthers(t *testing.T) {
	packPause = 0
	path, want := v13Tracks(t, 6) // 7 blocks
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.SQL.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE tracks SET data = substr(data, 1, 30) WHERE pass_id = 1`)
	odd := want[2]
	odd[3].Lat = 50.123456789
	for i := range odd {
		derive(&odd[i])
	}
	exec(`UPDATE tracks SET data = ? WHERE pass_id = 2`, encodeTrack(odd, tbLat, tbLon, false))
	first := true
	n, err := d.DenseTracks(func(fn func() error) error {
		if first { // the service joins the blocks of pass 5 and loses pass 6 while they are packed
			first = false
			tx, _ := d.SQL.Begin()
			if err := storeTracks(tx, []*passTrack{{id: 5, closed: true}}, func() bool { return false }, tbLat, tbLon); err != nil {
				t.Fatal(err)
			}
			tx.Exec(`DELETE FROM passes WHERE id = 6`)
			tx.Commit()
		}
		return fn()
	})
	if err != nil || n != 2 {
		t.Errorf("%d blocks packed, %v", n, err)
	}
	if n := plainBlocksLeft(t, d); n != 2 {
		t.Errorf("%d plain blocks", n)
	}
	delete(want, 1)
	delete(want, 6)
	checkTracks(t, d, want)
	if n := count(t, d, `SELECT count(*) FROM tracks WHERE pass_id = 5`); n != 1 {
		t.Errorf("pass 5: %d blocks", n)
	}
	if n := count(t, d, `SELECT count(*) FROM tracks WHERE pass_id = 6`); n != 0 {
		t.Errorf("pass 6: %d blocks", n)
	}
}

// The writer does it in the background, while pages read the same tracks and new ones are written;
// closing meanwhile ends it, and the next start goes on.
func TestWriterDenseInBackground(t *testing.T) {
	old := packPause
	defer func() { packPause = old }()
	packPause = time.Millisecond
	path, want := v13Tracks(t, 600)
	w := NewWriter(func() string { return path })
	w.House = oldHouse
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	for id := int64(1); id <= 60; id++ {
		checkTracks(t, w.db, map[int64][]Position{id: want[id]})
	}
	began := time.Now()
	if err := w.Close(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("closing took %v", d)
	}
	w.recalcWG.Wait()

	w = NewWriter(func() string { return path })
	w.House = oldHouse
	if err := w.Flush(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() { // a page
		defer close(stopped)
		for id := int64(1); ; id = id%600 + 1 {
			select {
			case <-stop:
				return
			default:
			}
			if p, err := w.db.PassTrack(id); err != nil || !sameTrack(p, want[id]) {
				t.Errorf("track %d while packing: %d positions, %v", id, len(p), err)
				return
			}
		}
	}()
	for i := 0; i < 5; i++ {
		w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(uint64(i+1), "ddddd9", 3), Samples: []zone.Sample{flown(i)}}})
		if err := w.Flush(t0.Add(time.Hour + time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	w.recalcWG.Wait()
	close(stop)
	<-stopped
	checkTracks(t, w.db, want)
	if n := plainBlocksLeft(t, w.db); n != 0 {
		t.Errorf("%d plain blocks", n)
	}
	if err := w.Flush(t0.Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := evCount(t, w, `%event.tracks_packed%720%`); n != 1 {
		t.Errorf("%d events", n)
	}
	w.Close(t0.Add(3 * time.Hour))
}

// An ended overflight is dense at once, only the last write of the service is quick; the next
// start packs that, without an event.
func TestDenseAtTheEnd(t *testing.T) {
	packPause = 0
	w, path := newW(t)
	w.House = oldHouse
	version := func(d *DB, hex string) (v int) {
		if err := d.SQL.QueryRow(`SELECT unicode(substr(CAST(data AS TEXT), 1, 1)) FROM tracks JOIN passes p ON p.id = pass_id WHERE hex = ?`, hex).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	add := func(key uint64, hex string, kind zone.Kind, at int) {
		w.Add([]zone.Event{{Kind: kind, Pass: pass(key, hex, 1), Samples: []zone.Sample{flown(at), flown(at + 1)}}})
	}
	if err := w.Flush(t0); err != nil { // opens the file; what it packs after that is not to be the test's
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	add(1, "aaaaaa", zone.Closed, 0)
	add(2, "bbbbbb", zone.Updated, 0)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if a, b := version(w.db, "aaaaaa"), version(w.db, "bbbbbb"); a != trackDense || b != trackVersion {
		t.Errorf("versions %d (ended) and %d (in flight)", a, b)
	}
	w.recalcWG.Wait()
	if _, err := w.Maintain(t0); err != nil { // the block in flight counts as done
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	add(2, "bbbbbb", zone.Closed, 5)
	if err := w.Close(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	d := openAt(t, *path, SchemaVersion())
	if v := version(d, "bbbbbb"); v != trackVersion {
		t.Errorf("last write: version %d", v)
	}
	d.Close()
	w = NewWriter(func() string { return *path })
	if err := w.Flush(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	if n := plainBlocksLeft(t, w.db); n != 0 || positionsOf(t, w.db, 2) != 4 {
		t.Errorf("after the start: %d plain blocks, %d positions", n, positionsOf(t, w.db, 2))
	}
	if n := evCount(t, w, `%event.tracks_packed%`); n != 0 {
		t.Errorf("%d events", n)
	}
	w.Close(t0.Add(2 * time.Hour))
}
