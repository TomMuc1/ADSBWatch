package store

import (
	"database/sql"
	"encoding/hex"
	"fmt"
	"log"
	"math"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
)

// The tables of the core of version 2 in metrics.db (q60, q60_ac, q1, meta; SPEC 8).
// A block of span figures.Minute goes to q1, every other one to q60 with its aircraft in
// q60_ac (one block, figures.EncodeAc). A row is always replaced as a whole, never added to: so a period written again
// after a restart (figures.Block holds everything counted in it) counts nothing twice.

// maxBlocks bounds the blocks waiting while metrics.db is unreachable: 48 hours of minutes
// and hours. Beyond it the oldest are dropped.
const maxBlocks = 48*60 + 48

type blockKey struct{ span, ts int64 }

// metaCountStart is the key of the start of counting in meta (UTC seconds, set once).
const metaCountStart = "count_start"

// WriteBlocks stores bs in one transaction, replacing rows of the same periods.
func (d *DB) WriteBlocks(bs []*figures.Block) error {
	tx, err := d.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeBlocksTx(tx, bs); err != nil {
		return err
	}
	return tx.Commit()
}

func nullF(f float64) any {
	if math.IsNaN(f) {
		return nil
	}
	return f
}

func nullBlob(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func writeBlocksTx(tx *sql.Tx, bs []*figures.Block) error {
	if len(bs) == 0 {
		return nil
	}
	ins1, err := tx.Prepare(`INSERT OR REPLACE INTO q1(ts, span_s, old, min_mask, messages, pos_adsb, pos_mlat,
hist, range_max_m, range_max_ts, vals) VALUES (?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer ins1.Close()
	ins60, err := tx.Prepare(`INSERT OR REPLACE INTO q60(ts, span_s, old, min_mask, messages, pos_adsb, pos_mlat,
hist, range_max_m, range_max_ts, dir_hist, single_msg, single_pos, vals) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer ins60.Close()

	hours := map[int64]bool{}         // their extremes are formed again (hourext.go)
	firstHour := int64(math.MaxInt64) // the days from the one containing it are formed again (days.go)
	for _, b := range bs {
		hours[figures.Start(b.TS, figures.Hour)] = true
		var rts any
		if !math.IsNaN(b.RangeMaxM) {
			rts = b.RangeMaxTS
		}
		mask := nullBlob(figures.EncodeMask(b.Mask))
		hist := nullBlob(figures.EncodeHist(b.Hist))
		vals := nullBlob(figures.EncodeVals(&b.Vals))
		if b.Span == figures.Minute {
			if _, err := ins1.Exec(b.TS, b.Span, boolInt(b.Old), mask, b.Messages, b.PosADSB, b.PosMLAT,
				hist, nullF(b.RangeMaxM), rts, vals); err != nil {
				return err
			}
			continue
		}
		if b.TS < firstHour {
			firstHour = b.TS
		}
		var dir, smsg, spos any
		if !b.Old {
			dir, smsg, spos = nullBlob(figures.EncodeDirHist(b.DirHist)), b.SingleMsg, b.SinglePos
		}
		if _, err := ins60.Exec(b.TS, b.Span, boolInt(b.Old), mask, b.Messages, b.PosADSB, b.PosMLAT,
			hist, nullF(b.RangeMaxM), rts, dir, smsg, spos, vals); err != nil {
			return err
		}
		if err := writeAcTx(tx, "q60_ac", "ts", b.TS, figures.EncodeAc(b.Ac, b.TS, b.Old)); err != nil {
			return err
		}
	}
	if err := dropHourExt(tx, hours); err != nil {
		return err
	}
	if firstHour != math.MaxInt64 {
		return markDays(tx, firstHour)
	}
	return nil
}

// writeAcTx stores the block of the aircraft of a period in place of the one there; without
// aircraft (nil) there is no row.
func writeAcTx(tx *sql.Tx, table, key string, ts int64, data []byte) error {
	if data == nil {
		_, err := tx.Exec(`DELETE FROM `+table+` WHERE `+key+` = ?`, ts)
		return err
	}
	_, err := tx.Exec(`INSERT OR REPLACE INTO `+table+`(`+key+`, data) VALUES (?,?)`, ts, data)
	return err
}

// LoadOpen returns the stored blocks of the hour and of the minute that contain t: the open
// periods a restart continues counting (figures/count Resume). Missing ones are left out.
func (d *DB) LoadOpen(t time.Time) ([]*figures.Block, error) {
	s := t.Unix()
	var out []*figures.Block
	for _, span := range []int64{figures.Hour, figures.Minute} {
		ts := figures.Start(s, span)
		bs, err := d.ReadBlocks(ts, ts+1, span)
		if err != nil {
			return nil, err
		}
		out = append(out, bs...)
	}
	return out, nil
}

// Need says which of the large parts of a block a reader wants; the columns and rows of the
// others are not read or decoded. Counts, minutes, the largest range and the span are always read.
type Need uint8

const (
	NeedHist   Need = 1 << iota // hist
	NeedDir                     // dir_hist, single_msg, single_pos (q60 only)
	NeedVals                    // vals
	NeedAc                      // the aircraft of q60_ac (q60 only)
	NeedDirRaw                  // ReadDays only: dir_hist as it is stored (DayRow.DirRaw), instead of NeedDir

	NeedAll = NeedHist | NeedDir | NeedVals | NeedAc
)

// ReadBlocks returns the blocks of resolution res (figures.Hour: q60 with the aircraft of
// q60_ac, also the converted old days; figures.Minute: q1) that start in [from, to), UTC
// seconds, ordered by start.
func (d *DB) ReadBlocks(from, to, res int64) ([]*figures.Block, error) {
	return readBlocks(d.SQL, from, to, res, NeedAll)
}

// ReadHours is ReadBlocks of q60 without reading q60_ac when ac is false: the rows of every
// aircraft are by far the largest part, and many figures do not need them.
func (d *DB) ReadHours(from, to int64, ac bool) ([]*figures.Block, error) {
	return readBlocks(d.SQL, from, to, figures.Hour, needAc(ac))
}

// ReadNeeded is ReadBlocks that reads only the parts named by need.
func (d *DB) ReadNeeded(from, to, res int64, need Need) ([]*figures.Block, error) {
	return readBlocks(d.SQL, from, to, res, need)
}

func needAc(ac bool) Need {
	if ac {
		return NeedAll
	}
	return NeedAll &^ NeedAc
}

// damagedBlob makes the log mention a damaged blob once per run.
var damagedBlob sync.Once

func logDamaged(table string, ts int64, err error) {
	damagedBlob.Do(func() {
		log.Printf("figures: damaged data in %s at %d ignored (not logged again until restart): %v", table, ts, err)
	})
}

// eachAc hands the blocks of aircraft of the periods in [from, to) to fn, in order of time. One
// that fn cannot read is left out.
func eachAc(db querier, table, key string, from, to int64, fn func(ts int64, data []byte) error) error {
	rows, err := db.Query(`SELECT `+key+`, data FROM `+table+` WHERE `+key+` >= ? AND `+key+` < ? ORDER BY `+key, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ts int64
		var data sql.RawBytes
		if err := rows.Scan(&ts, &data); err != nil {
			return err
		}
		if err := fn(ts, data); err != nil {
			logDamaged(table, ts, err)
		}
	}
	return rows.Err()
}

type querier interface {
	Query(q string, args ...any) (*sql.Rows, error)
}

// readBlocks reads the parts of need; a part not wanted is selected as NULL, so that its blob
// is never fetched from the row.
func readBlocks(db querier, from, to, res int64, need Need) ([]*figures.Block, error) {
	col := func(n Need, name string) string {
		if need&n != 0 {
			return name
		}
		return "NULL"
	}
	table, extra := "q60", ", "+col(NeedDir, "dir_hist")+", "+col(NeedDir, "single_msg")+", "+col(NeedDir, "single_pos")
	if res == figures.Minute {
		table, extra = "q1", ""
	}
	rows, err := db.Query(`SELECT ts, span_s, old, min_mask, messages, pos_adsb, pos_mlat, `+col(NeedHist, "hist")+
		`, range_max_m, range_max_ts, `+col(NeedVals, "vals")+extra+` FROM `+table+
		` WHERE ts >= ? AND ts < ? ORDER BY ts`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*figures.Block
	byTS := map[int64]*figures.Block{}
	for rows.Next() {
		var ts, span int64
		var old int
		var mask, hist, vals, dir []byte
		var msgs, pa, pm int64
		var rmax sql.NullFloat64
		var rts, smsg, spos sql.NullInt64
		dest := []any{&ts, &span, &old, &mask, &msgs, &pa, &pm, &hist, &rmax, &rts, &vals}
		if res != figures.Minute {
			dest = append(dest, &dir, &smsg, &spos)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		b := &figures.Block{TS: ts, Span: span, Old: old != 0, RangeMaxM: math.NaN(), Hist: map[int]int64{}}
		if need&NeedAc != 0 {
			b.Ac = map[uint32]*figures.Ac{}
		}
		b.Mask = figures.DecodeMask(mask, span)
		b.Messages, b.PosADSB, b.PosMLAT = msgs, pa, pm
		// A damaged blob loses only its own quantity; what could be read is kept.
		var herr, verr, derr error
		if need&NeedHist != 0 {
			b.Hist, herr = figures.DecodeHist(hist)
		}
		if rmax.Valid {
			b.RangeMaxM, b.RangeMaxTS = rmax.Float64, rts.Int64
		}
		if need&NeedVals != 0 {
			b.Vals, verr = figures.DecodeVals(vals)
		}
		if res == figures.Minute || b.Old || need&NeedDir == 0 {
			b.DirHist = nil
		} else {
			b.DirHist, derr = figures.DecodeDirHist(dir)
		}
		for _, e := range []error{herr, verr, derr} {
			if e != nil {
				logDamaged(table, ts, e)
			}
		}
		b.SingleMsg, b.SinglePos = smsg.Int64, spos.Int64
		out = append(out, b)
		byTS[ts] = b
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if res == figures.Minute || need&NeedAc == 0 || len(out) == 0 {
		return out, nil
	}

	return out, eachAc(db, "q60_ac", "ts", from, to, func(ts int64, data []byte) (err error) {
		if b := byTS[ts]; b != nil { // aircraft without their row are left out like the row
			b.Ac, err = figures.DecodeAc(data, ts)
		}
		return err
	})
}

// deleteMinutes removes the rows of q1 that start before before (UTC seconds), in chunks, and the
// extremes of their hours.
func deleteMinutes(db *sql.DB, before int64) error {
	if _, err := db.Exec(`DELETE FROM q1_ext WHERE ts < ?`, before); err != nil {
		return err
	}
	for {
		r, err := db.Exec(`DELETE FROM q1 WHERE ts IN (SELECT ts FROM q1 WHERE ts < ? ORDER BY ts LIMIT ?)`,
			before, deleteChunk)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n < deleteChunk {
			return err
		}
	}
}

// CountStart returns the start of counting (UTC seconds; 0 = not set yet).
func (d *DB) CountStart() (int64, error) {
	var v string
	err := d.SQL.QueryRow(`SELECT value FROM meta WHERE key = ?`, metaCountStart).Scan(&v)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}

// SetCountStart sets the start of counting unless it is set already: it never moves (F13).
func (d *DB) SetCountStart(ts int64) error {
	_, err := d.SQL.Exec(`INSERT OR IGNORE INTO meta(key, value) VALUES (?, ?)`, metaCountStart,
		strconv.FormatInt(ts, 10))
	return err
}

// AddBlocks queues copies of bs for the next write of metrics.db; a waiting block of the same
// period is replaced. The caller may go on changing bs.
func (w *Writer) AddBlocks(bs []*figures.Block) {
	if len(bs) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.blocks == nil {
		w.blocks = map[blockKey]*figures.Block{}
	}
	for _, b := range bs {
		w.blocks[blockKey{b.Span, b.TS}] = b.Clone()
	}
	w.trimBlocks()
}

// trimBlocks drops the oldest waiting blocks beyond maxBlocks. Called with w.mu held.
func (w *Writer) trimBlocks() {
	if n := len(w.blocks) - maxBlocks; n > 0 {
		keys := make([]blockKey, 0, len(w.blocks))
		for k := range w.blocks {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i].ts < keys[j].ts })
		for _, k := range keys[:n] {
			delete(w.blocks, k)
		}
	}
}

// StartCounting gives the start of counting (t, this computer's clock) for a metrics.db that
// has none yet: it is stored with the next blocks and never moves afterwards (F13).
func (w *Writer) StartCounting(t time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.countFrom = t.Unix()
}

// writeWaitingBlocksTx stores the waiting blocks and, with them, the start of counting
// (countFrom, 0 = none) in tx.
func writeWaitingBlocksTx(tx *sql.Tx, blocks map[blockKey]*figures.Block, countFrom int64) error {
	if len(blocks) == 0 {
		return nil
	}
	if countFrom != 0 {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO meta(key, value) VALUES (?, ?)`, metaCountStart,
			strconv.FormatInt(countFrom, 10)); err != nil {
			return err
		}
	}
	bs := make([]*figures.Block, 0, len(blocks))
	for _, b := range blocks {
		bs = append(bs, b)
	}
	return writeBlocksTx(tx, bs)
}

// waitingBlocks returns the open metrics.db (nil while unreachable) and copies of the waiting
// blocks of resolution res that start in [from, to), those of a running write included.
func (w *Writer) waitingBlocks(from, to, res int64) (*DB, map[int64]*figures.Block) {
	w.mu.Lock()
	defer w.mu.Unlock()
	buf := map[int64]*figures.Block{}
	for _, m := range []map[blockKey]*figures.Block{w.wBlocks, w.blocks} { // the newer one last
		for k, b := range m {
			if (k.span == figures.Minute) == (res == figures.Minute) && k.ts >= from && k.ts < to {
				buf[k.ts] = b.Clone()
			}
		}
	}
	return w.mdb, buf
}

// ReadBlocks is DB.ReadBlocks with the blocks not written yet: a waiting block replaces the
// stored one of its period. Without metrics.db only the waiting blocks are read and dbOK is false.
func (w *Writer) ReadBlocks(from, to, res int64) (bs []*figures.Block, dbOK bool, err error) {
	return w.ReadNeeded(from, to, res, NeedAll)
}

// ReadNeeded is ReadBlocks that reads only the parts named by need (see DB.ReadNeeded); the
// query of internal/figures/query reads through it.
func (w *Writer) ReadNeeded(from, to, res int64, need Need) (bs []*figures.Block, dbOK bool, err error) {
	db, buf := w.waitingBlocks(from, to, res)
	for _, b := range buf {
		if need&NeedAc == 0 {
			b.Ac = nil
		}
		if need&NeedHist == 0 {
			b.Hist = map[int]int64{}
		}
		if need&NeedDir == 0 {
			b.DirHist, b.SingleMsg, b.SinglePos = nil, 0, 0
		}
		if need&NeedVals == 0 {
			b.Vals = [metrics.NumKeys]figures.Val{}
		}
	}
	if db != nil {
		dbOK = true
		stored, err := readBlocks(db.SQL, from, to, res, need)
		if err != nil {
			return nil, true, err
		}
		for _, b := range stored {
			if buf[b.TS] == nil {
				buf[b.TS] = b
			}
		}
	}
	for _, b := range buf {
		bs = append(bs, b)
	}
	sort.Slice(bs, func(i, j int) bool { return bs[i].TS < bs[j].TS })
	return bs, dbOK, nil
}

// LoadOpen is DB.LoadOpen with the blocks not written yet (see ReadBlocks).
func (w *Writer) LoadOpen(t time.Time) ([]*figures.Block, error) {
	s := t.Unix()
	var out []*figures.Block
	for _, span := range []int64{figures.Hour, figures.Minute} {
		ts := figures.Start(s, span)
		bs, _, err := w.ReadBlocks(ts, ts+1, span)
		if err != nil {
			return nil, err
		}
		out = append(out, bs...)
	}
	return out, nil
}

// CountStart returns the start of counting (UTC seconds; 0 = not known): the one stored in
// metrics.db, else the one waiting for the next write.
func (w *Writer) CountStart() (int64, error) {
	w.mu.Lock()
	db, from := w.mdb, w.countFrom
	w.mu.Unlock()
	if db != nil {
		ts, err := db.CountStart()
		if err != nil || ts != 0 {
			return ts, err
		}
	}
	return from, nil
}

// MinuteSum is one sum of a row of q1 (MinuteSums).
type MinuteSum struct{ TS, Sum, Minutes int64 }

// sumCols are the sums of q1 MinuteSums can read.
var sumCols = map[metrics.Key]string{metrics.Msgs: "messages", metrics.PosADSB: "pos_adsb", metrics.PosMLAT: "pos_mlat"}

// MinuteSums reads one sum (messages or positions) of the minute rows that start in [from, to),
// by time, without the rest of the rows and as one text per hour: for a week of minutes that takes
// a fraction of the time of ReadNeeded. Only minutes whose hour has its row count. ok is false if
// there are rows converted from 1.x or another key is asked for: they need the full rows.
func (d *DB) MinuteSums(from, to int64, key metrics.Key) (out []MinuteSum, ok bool, err error) {
	col := sumCols[key]
	if col == "" {
		return nil, false, nil
	}
	hourFrom := figures.Start(from, figures.Hour)
	var old bool
	if err := d.SQL.QueryRow(`SELECT EXISTS(SELECT 1 FROM q60 WHERE ts >= ?1 AND ts < ?2 AND (old <> 0 OR span_s <> 3600))
		OR EXISTS(SELECT 1 FROM q1 WHERE ts >= ?1 AND ts < ?2 AND (old <> 0 OR span_s <> 60))`, hourFrom, to).Scan(&old); err != nil || old {
		return nil, false, err
	}
	rows, err := d.SQL.Query(`SELECT h.ts, (SELECT group_concat((m.ts - h.ts) || ' ' || m.`+col+` || ' ' || COALESCE(hex(m.min_mask), ''))
		FROM q1 m WHERE m.ts >= h.ts AND m.ts < h.ts + 3600) FROM q60 h WHERE h.ts >= ? AND h.ts < ? ORDER BY h.ts`, hourFrom, to)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out = make([]MinuteSum, 0, (to-hourFrom)/figures.Minute+1)
	for rows.Next() {
		var hour int64
		var text sql.NullString
		if err := rows.Scan(&hour, &text); err != nil {
			return nil, false, err
		}
		for rest := text.String; rest != ""; {
			var row string
			row, rest, _ = strings.Cut(rest, ",")
			a, row, _ := strings.Cut(row, " ")
			b, mask, _ := strings.Cut(row, " ")
			ts, err1 := strconv.ParseInt(a, 10, 64)
			sum, err2 := strconv.ParseInt(b, 10, 64)
			raw, err3 := hex.DecodeString(mask)
			if err1 != nil || err2 != nil || err3 != nil {
				return nil, false, fmt.Errorf("minute rows of %d: %q", hour, row)
			}
			if ts += hour; ts < from || ts >= to {
				continue
			}
			m := MinuteSum{TS: ts, Sum: sum}
			for _, c := range raw {
				m.Minutes += int64(bits.OnesCount8(c))
			}
			out = append(out, m)
		}
	}
	return out, true, rows.Err()
}

// MinuteSums is DB.MinuteSums of the metrics.db in use; ok is also false while rows of the span
// wait for the next write.
func (w *Writer) MinuteSums(from, to int64, key metrics.Key) ([]MinuteSum, bool, error) {
	db, hours := w.waitingBlocks(figures.Start(from, figures.Hour), to, figures.Hour)
	_, mins := w.waitingBlocks(figures.Start(from, figures.Hour), to, figures.Minute)
	if db == nil || len(hours)+len(mins) > 0 {
		return nil, false, nil
	}
	return db.MinuteSums(from, to, key)
}
