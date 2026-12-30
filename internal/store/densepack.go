package store

import (
	"strconv"
	"time"
)

// Blocks in the plain form get the dense one in the background (SPEC 8): all of a file of schema 13
// or older, and those written when the service ended. It works through the ids of tracks; meta holds
// how far it is, so an interrupted run goes on there.

const (
	metaDense     = "tracks_dense"      // meta: all blocks up to this id are done
	metaDenseDone = "tracks_dense_done" // meta: blocks packed since the update to schema 14, until all are
	denseBatch    = 100                 // blocks per transaction
)

// plainBlock is a block to be packed again.
type plainBlock struct {
	id, pass, ts int64
	data, dense  []byte
}

// DenseTracks brings all plain blocks into the dense form and returns the number of those from before
// schema 14 once all of them are done. guard runs each transaction; packing needs no lock, as each
// block is only replaced if it is still the same.
func (d *DB) DenseTracks(guard func(func() error) error) (n int, err error) {
	number := func(key string) (v int64, ok bool, err error) {
		var s string
		if err = d.SQL.QueryRow(`SELECT COALESCE((SELECT value FROM meta WHERE key = ?), '')`, key).Scan(&s); err != nil || s == "" {
			return 0, false, err
		}
		v, err = strconv.ParseInt(s, 10, 64)
		return v, true, err
	}
	from, _, err := number(metaDense)
	if err != nil {
		return 0, err
	}
	_, update, err := number(metaDenseDone)
	if err != nil {
		return 0, err
	}
	var last int64 // what is packed gets a new id after it
	if err := d.SQL.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM tracks`).Scan(&last); err != nil {
		return 0, err
	}
	if from >= last && !update {
		return 0, nil
	}
	var r *run
	if update && from < last {
		if err := packRoom(d); err != nil {
			return 0, err
		}
	}
	if update { // else it is over in a moment
		done, _, err := number(metaDenseDone)
		if err != nil {
			return 0, err
		}
		var total int64 // stays the same: a packed block replaces another
		if err := d.SQL.QueryRow(`SELECT COUNT(*) FROM tracks`).Scan(&total); err != nil {
			return 0, err
		}
		r = d.tracksRun.start(done, total)
		defer d.tracksRun.end(r)
	}
	for from < last {
		blocks, read, to, err := d.plainBlocks(from, last, denseBatch)
		if err != nil {
			return 0, err
		}
		for i := range blocks {
			select {
			case <-d.names.stop:
				return 0, errStale
			default:
			}
			b := &blocks[i]
			if p, lat, lon, err := decodeTrackHouse(b.data); err == nil { // a damaged one stays
				b.dense = encodeTrack(p, lat, lon, true)
			}
		}
		if len(blocks) > 0 {
			if err := guard(func() error { return d.replaceBlocks(blocks, to) }); err != nil {
				return 0, err
			}
			if err := d.checkpoint(); err != nil {
				return 0, err
			}
			time.Sleep(packPause)
		}
		from = to
		if r != nil {
			r.done.Add(int64(read))
		}
	}
	err = guard(func() error {
		tx, err := d.SQL.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		done, _, err := number(metaDenseDone)
		if err != nil {
			return err
		}
		n = int(done)
		// The blocks after last are dense or belong to a pass that is not over.
		if _, err := tx.Exec(`INSERT OR REPLACE INTO meta(key, value) SELECT ?, MAX(id) FROM tracks HAVING MAX(id) IS NOT NULL`, metaDense); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM meta WHERE key = ?`, metaDenseDone); err != nil {
			return err
		}
		return tx.Commit()
	})
	return n, err
}

// plainBlocks reads the next blocks after id from, at most limit and to id last, and returns the plain ones, how many
// it has read and the last id of these.
func (d *DB) plainBlocks(from, last int64, limit int) (blocks []plainBlock, n int, to int64, err error) {
	rows, err := d.SQL.Query(`SELECT id, pass_id, ts, data FROM tracks WHERE id > ? AND id <= ? ORDER BY id LIMIT ?`, from, last, limit)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	to = last // unless there is more
	for rows.Next() {
		var b plainBlock
		if err := rows.Scan(&b.id, &b.pass, &b.ts, &b.data); err != nil {
			return nil, 0, 0, err
		}
		if n++; n == limit {
			to = b.id
		}
		if len(b.data) > 0 && b.data[0] == trackVersion {
			blocks = append(blocks, b)
		}
	}
	return blocks, n, to, rows.Err()
}

// replaceBlocks stores the dense form of blocks and that all up to id to are done. The rows are written
// anew behind the others: replaced in place, each page would stay half empty and the file never shrink.
func (d *DB) replaceBlocks(blocks []plainBlock, to int64) error {
	tx, err := d.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	n := 0
	for _, b := range blocks {
		if len(b.dense) == 0 || b.dense[0] != trackDense {
			continue
		}
		same, err := affected(tx.Exec(`DELETE FROM tracks WHERE id = ? AND data = ?`, b.id, b.data))
		if err != nil {
			return err
		}
		if !same { // its pass has ended or was deleted meanwhile
			continue
		}
		if err := insertTrack(tx, b.pass, b.ts, b.dense); err != nil {
			return err
		}
		n++
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES (?, ?)`, metaDense, strconv.FormatInt(to, 10)); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE meta SET value = value + ? WHERE key = ?`, n, metaDenseDone); err != nil {
		return err
	}
	return tx.Commit()
}
