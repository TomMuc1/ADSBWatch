package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/zone"
)

func levelsOf(t *testing.T, d *DB, id int64) [8]sql.NullFloat64 {
	t.Helper()
	var l [8]sql.NullFloat64
	if err := d.SQL.QueryRow(`SELECT h1_m, h2_m, h5_m, h10_m, h20_m, h50_m, h100_m, h200_m FROM passes WHERE id = ?`, id).
		Scan(&l[0], &l[1], &l[2], &l[3], &l[4], &l[5], &l[6], &l[7]); err != nil {
		t.Fatal(err)
	}
	return l
}

func oldHouse() (float64, float64, bool) { return tbLat, tbLon, true }

// insertOld stores a track in the table of 1.x.
func insertOld(t *testing.T, d *DB, id int64, p []Position) {
	t.Helper()
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	null := func(s string) any { return ns(s) }
	for _, x := range p {
		if _, err := tx.Exec(`INSERT INTO positions(pass_id, ts, lat, lon, alt_baro_ft, alt_geom_ft, height_m, height_src,
			dist_m, gs_kt, track, vrate_fpm, squawk, rssi, src) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, x.TS, x.Lat, x.Lon, x.AltBaroFt,
			x.AltGeomFt, x.HeightM, null(x.HeightSrc), x.DistM, x.GSKt, x.Track, x.VRateFpm, null(x.Squawk), x.RSSI, null(x.Src)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// v8Tracks makes a file of release 1.14 (schema 8) with n overflights; every tenth has no track.
func v8Tracks(t *testing.T, n int) (path string, tracks map[int64][]Position) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "adsbwatch.db")
	d := openAt(t, path, 8)
	defer d.Close()
	rnd := rand.New(rand.NewSource(3))
	tracks = map[int64][]Position{}
	for id := int64(1); id <= int64(n); id++ {
		if _, err := d.SQL.Exec(`INSERT INTO passes(id, hex, first_ts, last_ts, zone_leave_ts) VALUES (?, ?, ?, ?, ?)`,
			id, fmt.Sprintf("%06x", id), id, id, id); err != nil {
			t.Fatal(err)
		}
		if id%10 != 0 {
			tracks[id] = randomTrack(rnd, 1+rnd.Intn(900))
			for _, x := range tracks[id] {
				if x.RSSI != nil && *x.RSSI == 0 {
					*x.RSSI = 0 // SQLite does not keep the sign of -0
				}
			}
			insertOld(t, d, id, tracks[id])
		}
	}
	return path, tracks
}

func checkTracks(t *testing.T, d *DB, want map[int64][]Position) {
	t.Helper()
	for id, p := range want {
		if got, err := d.PassTrack(id); err != nil || !sameTrack(p, got) {
			t.Fatalf("track %d: %d positions, want %d, %v", id, len(got), len(p), err)
		}
	}
}

// All tracks and values stay, also when the run is interrupted; the table goes and the file shrinks.
func TestPackTracks(t *testing.T) {
	packPause = 0
	path, want := v8Tracks(t, 60)
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.SQL.Exec(`UPDATE passes SET h200_m = 42 WHERE id = 7`) // written by the service
	stop := errors.New("stop")
	runs := 0
	if _, err := d.PackTracks(oldHouse, func(fn func() error) error {
		if runs++; runs > 2 {
			return stop
		}
		return fn()
	}); err != stop {
		t.Fatal(err)
	}
	if n := blocks(t, d); n == 0 || n >= len(want) || count(t, d, `SELECT count(*) FROM tracks JOIN positions USING(pass_id)`) != 0 {
		t.Fatalf("%d blocks after the interruption", n)
	}
	checkTracks(t, d, want) // from both places
	before, _ := os.Stat(path)
	n, err := d.PackTracks(oldHouse, nil)
	if err != nil || n != len(want) {
		t.Fatalf("%d tracks, want %d, %v", n, len(want), err)
	}
	checkTracks(t, d, want)
	if has, _ := hasOldTracks(d); has || blocks(t, d) != len(want) || count(t, d, `SELECT count(*) FROM meta WHERE key = 'tracks_done'`) != 0 {
		t.Error("table, blocks or counter")
	}
	if after, _ := os.Stat(path); after.Size() > before.Size()/3 {
		t.Errorf("file %d, before %d", after.Size(), before.Size())
	}
	// The altitude steps come from the track.
	for id, p := range want {
		var l zone.LevelHeights
		for _, x := range p {
			if x.HeightM != nil {
				l.Add(*x.DistM, *x.HeightM)
			}
		}
		got := levelsOf(t, d, id)
		if id == 7 {
			if got[7].Float64 != 42 || got[0].Valid {
				t.Errorf("steps of the service overwritten: %+v", got)
			}
			continue
		}
		for i := range l {
			if got[i].Valid != (l[i] != nil) || (l[i] != nil && got[i].Float64 != *l[i]) {
				t.Errorf("pass %d step %d: %+v", id, i, got[i])
			}
		}
	}
	if l := levelsOf(t, d, 10); l[7].Valid {
		t.Error("without track the steps stay empty")
	}
}

// An abort inside a transaction leaves every track in exactly one place.
func TestPackTracksAbortInside(t *testing.T) {
	path, want := v8Tracks(t, 30)
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.SQL.Exec(`CREATE TRIGGER no BEFORE DELETE ON positions WHEN old.pass_id = 4 BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PackTracks(oldHouse, nil); err == nil {
		t.Fatal("no error")
	}
	if n := blocks(t, d); n != 0 {
		t.Errorf("%d blocks left by the aborted transaction", n)
	}
	checkTracks(t, d, want)
}

// The writer packs in the background after the open while it keeps writing.
func TestWriterPacksInBackground(t *testing.T) {
	packPause = 0
	path, want := v8Tracks(t, 40)
	w := NewWriter(func() string { return path })
	w.House = oldHouse
	t.Cleanup(w.recalcWG.Wait)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(9, "ddddd9", 3), Samples: []zone.Sample{sample(0, 100)}}})
	if err := w.Flush(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	checkTracks(t, w.db, want)
	if has, _ := hasOldTracks(w.db); has || positionsOf(t, w.db, 41) != 1 {
		t.Error("table left or new track missing")
	}
	if n := evCount(t, w, fmt.Sprintf(`%%event.tracks_packed%%"%d"%%`, len(want))); n != 1 {
		t.Errorf("%d events", n)
	}
}

// A track that does not read back equal stops the run: event, the old rows stay, no new try
// until the next open.
func TestPackDiffers(t *testing.T) {
	defer func(f func([]Position, float64, float64) []byte) { packEncode = f }(packEncode)
	packEncode = func(p []Position, lat, lon float64) []byte {
		q := append([]Position(nil), p...)
		q[len(q)-1].Lat = math.Nextafter(q[len(q)-1].Lat, 0)
		return encodeTrack(q, lat, lon, true)
	}
	path, want := v8Tracks(t, 5)
	w := NewWriter(func() string { return path })
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	if _, err := w.Maintain(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	if blocks(t, w.db) != 0 || evCount(t, w, `%event.tracks_failed%`) != 1 {
		t.Errorf("%d blocks, %d events", blocks(t, w.db), evCount(t, w, `%event.tracks_failed%`))
	}
	checkTracks(t, w.db, want)
}

// Without room nothing starts; the nightly maintenance tries again.
func TestPackWaitsForRoom(t *testing.T) {
	packPause = 0
	free := uint64(100 << 20)
	defer setSpace(func() uint64 { return free })()
	path, want := v8Tracks(t, 5)
	w := NewWriter(func() string { return path })
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	if blocks(t, w.db) != 0 || evCount(t, w, `%event.tracks_no_room%`) != 1 {
		t.Fatalf("%d blocks without room", blocks(t, w.db))
	}
	free = 10 << 30
	if _, err := w.Maintain(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	if n := blocks(t, w.db); n != len(want) {
		t.Errorf("%d blocks", n)
	}
	checkTracks(t, w.db, want)
}

// TestPackedFile compares a packed file with its original: ADSB_PACKED_DB=<file>
// ADSB_ORIGINAL_DB=<copy of the file of 1.x, is migrated but not packed>.
func TestPackedFile(t *testing.T) {
	a, b := os.Getenv("ADSB_PACKED_DB"), os.Getenv("ADSB_ORIGINAL_DB")
	if a == "" || b == "" {
		t.Skip("ADSB_PACKED_DB and ADSB_ORIGINAL_DB not set")
	}
	packed, err := Open(a)
	if err != nil {
		t.Fatal(err)
	}
	defer packed.Close()
	orig, err := Open(b)
	if err != nil {
		t.Fatal(err)
	}
	defer orig.Close()
	if has, _ := hasOldTracks(packed); has {
		t.Fatal("not packed to the end")
	}
	rows, err := orig.SQL.Query(`SELECT DISTINCT pass_id FROM positions`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	n, bad := 0, 0
	for _, id := range ids {
		p, err := orig.PassTrack(id)
		if err != nil {
			t.Fatal(err)
		}
		q, err := packed.PassTrack(id)
		if err != nil {
			t.Fatal(err)
		}
		if n += len(p); !sameTrack(p, q) {
			bad++
		}
	}
	t.Logf("%d tracks, %d positions, %d tracks differ", len(ids), n, bad)
	if bad > 0 || n != count(t, orig, `SELECT count(*) FROM positions`) || count(t, packed, `SELECT count(*) FROM passes`) != count(t, orig, `SELECT count(*) FROM passes`) {
		t.Error("the files differ")
	}
}
