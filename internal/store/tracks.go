package store

import (
	"database/sql"
	"errors"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"

	"adsbwatch/internal/safe"
	"adsbwatch/internal/zone"
)

// Tracks are stored in blocks (trackblock.go): one per write and overflight, joined to a single
// one when the overflight ends (SPEC 8).

// sampleRow returns the stored form of a sample: altitudes and vertical rate in whole numbers,
// NaN as empty.
func sampleRow(s zone.Sample) Position {
	num := func(p *float64) *float64 {
		if v, ok := nf(p).(float64); ok {
			return &v
		}
		return nil
	}
	whole := func(p *float64) *int64 {
		if v, ok := ni(p).(int64); ok {
			return &v
		}
		return nil
	}
	return Position{TS: s.TS.UnixMilli(), Lat: s.Lat, Lon: s.Lon, AltBaroFt: whole(s.AltBaroFt), AltGeomFt: whole(s.AltGeomFt),
		HeightM: num(s.HeightM), HeightSrc: string(s.HeightSrc), DistM: num(&s.DistM), GSKt: num(s.GSKt), Track: num(s.Track),
		VRateFpm: whole(s.VRateFpm), Squawk: s.Squawk, RSSI: num(s.RSSI), Src: s.Src}
}

// inOrder sorts positions by time; of several with the same time the first one given stays.
func inOrder(p []Position) []Position {
	sort.SliceStable(p, func(i, j int) bool { return p[i].TS < p[j].TS })
	out := p[:0]
	for _, x := range p {
		if len(out) == 0 || out[len(out)-1].TS != x.TS {
			out = append(out, x)
		}
	}
	return out
}

// passTrack is what one write has of the track of a pass.
type passTrack struct {
	id     int64
	pos    []Position
	closed bool // the last event of the pass in this write ends it
}

// storeTracks writes the positions of passes, a block each. At the end of a pass (closed) its blocks
// are joined to one in the dense form, unless one of them is damaged: then all stay as they are.
// Packing takes most of the time, so all processors do it; plain, asked before each track, does
// without the dense form.
func storeTracks(tx *sql.Tx, tracks []*passTrack, plain func() bool, lat, lon float64) error {
	for _, t := range tracks {
		if !t.closed {
			continue
		}
		stored, bad, err := readTrack(tx, t.id)
		if err != nil {
			return err
		}
		if len(stored) > 0 && len(bad) == 0 {
			t.pos = append(stored, t.pos...)
			if _, err := tx.Exec(`DELETE FROM tracks WHERE pass_id = ?`, t.id); err != nil {
				return err
			}
		}
	}
	data, next := make([][]byte, len(tracks)), int64(-1)
	later := make([]bool, len(tracks)) // ended, but the dense form was not wanted
	var wg sync.WaitGroup
	for k := 0; k < runtime.NumCPU() && k < len(tracks); k++ {
		wg.Add(1)
		safe.Go("pack tracks", func() {
			defer wg.Done()
			for i := atomic.AddInt64(&next, 1); i < int64(len(tracks)); i = atomic.AddInt64(&next, 1) {
				if t := tracks[i]; len(t.pos) > 0 {
					t.pos = inOrder(t.pos)
					later[i] = t.closed && plain()
					data[i] = encodeTrack(t.pos, lat, lon, t.closed && !later[i])
				}
			}
		})
	}
	wg.Wait()
	for i, t := range tracks {
		if len(t.pos) == 0 {
			continue
		}
		if data[i] == nil {
			return errors.New("packing a track failed") // panic, see the log
		}
		if err := insertTrack(tx, t.id, t.pos[0].TS, data[i]); err != nil {
			return err
		}
		if !later[i] {
			continue
		}
		// DenseTracks must not take the block for done: it may have the id of one deleted above.
		if _, err := tx.Exec(`UPDATE meta SET value = b.id - 1 FROM (SELECT MIN(id) AS id FROM tracks WHERE pass_id = ?) b
			WHERE key = ? AND CAST(value AS INTEGER) >= b.id`, t.id, metaDense); err != nil {
			return err
		}
	}
	return nil
}

// insertTrack stores a block whose first position is at ts; should the pass have one with that
// time already, it takes the next free one.
func insertTrack(tx *sql.Tx, id, ts int64, data []byte) error {
	for ; ; ts++ {
		if ok, err := affected(tx.Exec(`INSERT OR IGNORE INTO tracks(pass_id, ts, data) VALUES (?,?,?)`, id, ts, data)); ok || err != nil {
			return err
		}
	}
}

// badBlock is a block that cannot be read: row id of tracks and why.
type badBlock struct {
	id  int64
	err error
}

// readTrack returns the positions of all readable blocks of a pass, in the order of the blocks.
func readTrack(tx *sql.Tx, id int64) (p []Position, bad []badBlock, err error) {
	rows, err := tx.Query(`SELECT id, data FROM tracks WHERE pass_id = ? ORDER BY ts`, id)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row int64
		var data []byte
		if err := rows.Scan(&row, &data); err != nil {
			return nil, nil, err
		}
		b, err := decodeTrack(data)
		if err != nil {
			bad = append(bad, badBlock{row, err})
			continue
		}
		p = append(p, b...)
	}
	return p, bad, rows.Err()
}

// PassTrack returns the stored positions of a pass in time order. A damaged block is left out
// and reported once in the log. The tracks of 1.x are read from the table positions until they
// are packed; the transaction makes sure that one is seen in exactly one of the two places.
func (d *DB) PassTrack(id int64) ([]Position, error) {
	tx, err := d.SQL.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, bad, err := readTrack(tx, id)
	if err != nil {
		return nil, err
	}
	for _, b := range bad {
		if _, known := d.badBlocks.LoadOrStore(b.id, true); !known && d.Logf != nil {
			d.Logf("track of overflight %d: block %d left out: %v", id, b.id, b.err)
		}
	}
	if len(p) == 0 && len(bad) == 0 {
		if p, err = oldTrack(tx, id); err != nil {
			return nil, err
		}
	}
	if p = inOrder(p); p == nil {
		p = []Position{} // JSON: a list, not null
	}
	return p, nil
}

// oldTrack reads the track of a pass from the table of 1.x, if there still is one.
func oldTrack(tx *sql.Tx, id int64) ([]Position, error) {
	if has, err := hasTable(tx, "positions"); err != nil || !has {
		return nil, err
	}
	rows, err := tx.Query(`SELECT ts, COALESCE(lat, 0), COALESCE(lon, 0), alt_baro_ft, alt_geom_ft, height_m, COALESCE(height_src,''), dist_m, gs_kt, track,
		vrate_fpm, COALESCE(squawk,''), rssi, COALESCE(src,'') FROM positions WHERE pass_id = ? ORDER BY ts`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Position
	for rows.Next() {
		var p Position
		if err := rows.Scan(&p.TS, &p.Lat, &p.Lon, &p.AltBaroFt, &p.AltGeomFt, &p.HeightM, &p.HeightSrc, &p.DistM, &p.GSKt, &p.Track,
			&p.VRateFpm, &p.Squawk, &p.RSSI, &p.Src); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
