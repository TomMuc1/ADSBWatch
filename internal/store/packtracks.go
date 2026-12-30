package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/safe"
	"adsbwatch/internal/zone"
)

// The tracks of 1.x (table positions, one row per position) are packed into blocks in the
// background while the service runs (SPEC 8). Rows go in the transaction that stores their
// block, so an interrupted run simply goes on with the rows left.

const (
	packPositions   = 5000          // positions per transaction, at least one overflight
	packMinFree     = 200 << 20     // room needed besides packMinShare of the file
	packMinShare    = 0.05          //
	metaTracksCount = "tracks_done" // meta: tracks packed so far, until the table is dropped
)

// packPause is the rest between two transactions, so that the disk stays free for the other work.
var packPause = 100 * time.Millisecond

// packEncode packs a track; replaceable to test what happens if it does not read back equal.
var packEncode = func(p []Position, lat, lon float64) []byte { return encodeTrack(p, lat, lon, true) }

// levelCols are the columns of the altitude steps, in the order of zone.HeightLevelsM.
var levelCols = [8]string{"h1_m", "h2_m", "h5_m", "h10_m", "h20_m", "h50_m", "h100_m", "h200_m"}

// errPackRoom: not enough free space to pack the tracks now.
type errPackRoom struct{ need uint64 }

func (e errPackRoom) Error() string { return fmt.Sprintf("%d MB free space needed", e.need>>20) }

// errPackDiffers: a packed track did not read back equal.
type errPackDiffers struct{ pass int64 }

func (e errPackDiffers) Error() string {
	return fmt.Sprintf("track of overflight %d does not read back equal", e.pass)
}

// startPack packs in the background what is not in the dense form yet: the tracks of 1.x, if there are
// any, then the blocks of the first test versions of 2.0 and those the service wrote when it ended
// (densepack.go). It drops the empty table of a new file at once. It shares the wait group of the
// mission re-evaluation. Called with w.io held, after opening and after the nightly maintenance (for
// a run that had no room or failed); after a track that did not read back equal the tracks of 1.x wait
// for the next open.
func (w *Writer) startPack(db *DB) {
	old, err := hasOldTracks(db)
	if err == nil && old {
		if err = db.SQL.QueryRow(`SELECT EXISTS(SELECT 1 FROM positions)`).Scan(&old); err == nil && !old {
			_, err = finishPack(db)
		}
	}
	if err != nil {
		w.logf("packing the tracks: %v", err)
		return
	}
	if !db.packing.CompareAndSwap(false, true) {
		return
	}
	w.recalcWG.Add(1)
	safe.Go("pack tracks", func() {
		defer w.recalcWG.Done()
		defer db.packing.Store(false)
		guard := func(fn func() error) error {
			w.io.Lock()
			defer w.io.Unlock()
			if w.db != db {
				return errStale
			}
			return fn()
		}
		if old && !db.packDiffers.Load() {
			w.logf("packing the tracks of the previous version")
			n, err := db.PackTracks(w.House, guard)
			w.packed(db, n, err)
			if err != nil {
				return
			}
		}
		if n, err := db.DenseTracks(guard); err != nil || n > 0 {
			w.packed(db, n, err)
		}
	})
}

// packed reports the end of a run of startPack.
func (w *Writer) packed(db *DB, n int, err error) {
	w.mu.Lock()
	stale := err != nil && w.db != db // closed or switched meanwhile, whatever the error says
	w.mu.Unlock()
	var room errPackRoom
	var differs errPackDiffers
	switch {
	case err == nil:
		w.SystemEvent(w.now(), "info", i18n.PackKey("event.tracks_packed", "n", n))
	case stale || err == errStale:
		w.logf("packing the tracks stopped (database closed or switched)")
	case errors.As(err, &room):
		w.SystemEvent(w.now(), "warn", i18n.PackKey("event.tracks_no_room", "need", room.need>>20))
	case errors.As(err, &differs):
		db.packDiffers.Store(true)
		w.SystemEvent(w.now(), "error", i18n.PackKey("event.tracks_failed", "error", err))
	default:
		w.SystemEvent(w.now(), "warn", i18n.PackKey("event.tracks_failed", "error", err))
	}
}

// hasOldTracks reports whether the file still has the table of 1.x.
func hasOldTracks(d *DB) (bool, error) { return hasTable(d.SQL, "positions") }

// PackTracks packs all tracks of the table positions, fills the altitude steps of their
// overflights if they have none, drops the table and shrinks the file. It returns the number of
// tracks, also counting those of interrupted runs before. guard runs each transaction (nil = directly
// and without rests, for tools).
func (d *DB) PackTracks(house func() (lat, lon float64, ok bool), guard func(func() error) error) (int, error) {
	pause := packPause
	if guard == nil {
		pause = 0
		guard = func(fn func() error) error { return fn() }
	}
	if err := packRoom(d); err != nil {
		return 0, err
	}
	total, _, err := d.AllPasses()
	if err != nil {
		return 0, err
	}
	var before int64 // packed by interrupted runs
	if err := d.SQL.QueryRow(`SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM meta WHERE key = ?), 0)`, metaTracksCount).Scan(&before); err != nil {
		return 0, err
	}
	r := d.tracksRun.start(before, int64(total))
	defer d.tracksRun.end(r)
	for {
		var n int
		if err := guard(func() (err error) {
			var lat, lon float64
			if house != nil {
				lat, lon, _ = house()
			}
			n, err = packSome(d, lat, lon)
			return err
		}); err != nil {
			return 0, err
		}
		if n == 0 {
			break
		}
		r.done.Add(int64(n))
		time.Sleep(pause)
	}
	err = guard(func() (err error) {
		total, err = finishPack(d)
		return err
	})
	return total, err
}

// packRoom checks that there is room for the log and for blocks written before the pages of
// their rows are free again.
func packRoom(d *DB) error {
	pages, free, size, err := filePages(d)
	if err != nil {
		return err
	}
	fs, err := freeBytes(filepath.Dir(d.Path))
	if err != nil {
		return nil // unknown
	}
	if need := uint64(float64(pages*size)*packMinShare) + packMinFree; fs+uint64(free*size) < need {
		return errPackRoom{need}
	}
	return nil
}

func filePages(d *DB) (pages, free, size int64, err error) {
	for _, q := range []struct {
		name string
		to   *int64
	}{{"page_count", &pages}, {"freelist_count", &free}, {"page_size", &size}} {
		if err := d.SQL.QueryRow(`PRAGMA ` + q.name).Scan(q.to); err != nil {
			return 0, 0, 0, err
		}
	}
	return pages, free, size, nil
}

// packSome packs the tracks of the next overflights, about packPositions positions, in one
// transaction and returns their number (0 = none left).
func packSome(d *DB, lat, lon float64) (tracks int, err error) {
	tx, err := d.SQL.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for n := 0; n < packPositions; tracks++ {
		var id int64
		err := tx.QueryRow(`SELECT pass_id FROM positions ORDER BY pass_id LIMIT 1`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return 0, err
		}
		p, err := oldTrack(tx, id)
		if err != nil {
			return 0, err
		}
		data := packEncode(p, lat, lon)
		if back, err := decodeTrack(data); err != nil || !sameTrack(p, back) {
			return 0, errPackDiffers{id}
		}
		if err := insertTrack(tx, id, p[0].TS, data); err != nil {
			return 0, err
		}
		if err := fillLevels(tx, id, p); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM positions WHERE pass_id = ?`, id); err != nil {
			return 0, err
		}
		n += len(p)
	}
	if tracks == 0 {
		return 0, nil
	}
	if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = value + excluded.value`,
		metaTracksCount, strconv.Itoa(tracks)); err != nil {
		return 0, err
	}
	return tracks, tx.Commit()
}

// fillLevels stores the altitude steps of an overflight from its track; steps the service has
// written stay. Without a position within 200 km they stay empty.
func fillLevels(tx *sql.Tx, id int64, p []Position) error {
	var l zone.LevelHeights
	for i := range p {
		if p[i].DistM != nil && p[i].HeightM != nil {
			l.Add(*p[i].DistM, *p[i].HeightM)
		}
	}
	if l[7] == nil {
		return nil
	}
	a := make([]any, 0, 9)
	for _, h := range l {
		a = append(a, nf(h))
	}
	_, err := tx.Exec(`UPDATE passes SET h1_m=?, h2_m=?, h5_m=?, h10_m=?, h20_m=?, h50_m=?, h100_m=?, h200_m=?
		WHERE id=? AND h200_m IS NULL`, append(a, id)...)
	return err
}

// finishPack drops the empty table positions and gives its room back: VACUUM if much of the
// file is free and the file system has twice the room of the pages in use (otherwise the
// nightly maintenance does it when it can). It returns the number of tracks packed.
func finishPack(d *DB) (int, error) {
	var v string
	if err := d.SQL.QueryRow(`SELECT value FROM meta WHERE key = ?`, metaTracksCount).Scan(&v); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	n, _ := strconv.Atoi(v)
	tx, err := d.SQL.Begin()
	if err != nil {
		return n, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DROP TABLE positions`); err != nil {
		return n, err
	}
	if _, err := tx.Exec(`DELETE FROM meta WHERE key = ?`, metaTracksCount); err != nil {
		return n, err
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	pages, free, _, err := filePages(d)
	if err != nil || float64(free) <= float64(pages)*vacuumMinFree || d.damaged != nil && d.damaged() || d.copies.Load() > 0 {
		return n, err
	}
	if ok, err := vacuumRoom(d); err != nil || !ok {
		return n, err
	}
	_, err = d.vacuum()
	return n, err
}

// sameTrack compares bit for bit, the distances to distTol.
func sameTrack(a, b []Position) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !samePosition(a[i], b[i]) {
			return false
		}
	}
	return true
}

func samePosition(a, b Position) bool {
	return a.TS == b.TS && sameFloat(&a.Lat, &b.Lat) && sameFloat(&a.Lon, &b.Lon) &&
		sameInt(a.AltBaroFt, b.AltBaroFt) && sameInt(a.AltGeomFt, b.AltGeomFt) && sameFloat(a.HeightM, b.HeightM) &&
		a.HeightSrc == b.HeightSrc && sameFloat(a.GSKt, b.GSKt) && sameFloat(a.Track, b.Track) &&
		sameInt(a.VRateFpm, b.VRateFpm) && a.Squawk == b.Squawk && sameFloat(a.RSSI, b.RSSI) && a.Src == b.Src &&
		(sameFloat(a.DistM, b.DistM) || (a.DistM != nil && b.DistM != nil && math.Abs(*a.DistM-*b.DistM) <= distTol))
}

func sameFloat(a, b *float64) bool {
	return (a == nil) == (b == nil) && (a == nil || math.Float64bits(*a) == math.Float64bits(*b))
}

func sameInt(a, b *int64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
