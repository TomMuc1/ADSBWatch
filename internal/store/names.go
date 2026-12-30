package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"adsbwatch/internal/safe"
)

// The different callsigns, registrations, types and aircraft of the overflights each have a small
// table (schema 13). There are far fewer of them than overflights, so a search for a part of a
// name reads that table and then takes the overflights from the index of the column. Triggers on
// passes keep the tables complete whatever writes a row; a name no overflight has any more does
// no harm. hexes also holds a small number for each aircraft, its first contact ever and whether any
// overflight had a registration (known & 1) or an operator (known & 2).
//
// Databases of older versions are filled in steps in the background (fillSteps); meta holds
// how many are done. Until then the search reads all overflights, as before.

const (
	metaFill    = "names_filled"
	metaFillID  = "names_filled_id" // the last overflight taken in by the running step fillTypes
	metaCount   = "pass_count"      // the number of overflights, kept by triggers
	namesSchema = 13                // schema version that brings the tables

	// fillPart in a query stands for the condition of the part to take in: fillTypes reads every
	// overflight, minutes for millions, so it goes on in parts with a transaction and a lock each.
	fillPart = "/*part*/"
)

// partIDs is the number of ids per part (a variable for tests).
var partIDs int64 = 100000

// typeExpr is the value in types: type code and description, divided by char(31), so that a part of
// either is a part of it. Types have no index on passes, which would cost a page or two on the
// disk for every overflight: type_hexes says which aircraft had which type, and the overflights of the
// aircraft are in the index by hex.
const typeExpr = `(COALESCE(type_code,'') || char(31) || COALESCE(type_desc,''))`

const (
	fillHexes = iota + 1
	fillCallsigns
	fillRegistrations
	fillNear
	fillTypes
	fillCount
	fillAnalyze
)

// analyze lets SQLite look at a sample of every index, so that it knows which of them leads to few overflights.
// Without that some searches among millions take minutes. ANALYZE is for the connection only that ran it, until
// the others are opened anew.
func (d *DB) analyze() error {
	c, err := d.SQL.Conn(context.Background())
	if err != nil {
		return err
	}
	for _, q := range []string{`PRAGMA analysis_limit = 1000`, `ANALYZE`, `PRAGMA analysis_limit = 0`} {
		if _, err = c.ExecContext(context.Background(), q); err != nil {
			break
		}
	}
	c.Close()
	d.SQL.SetMaxIdleConns(0)
	d.SQL.SetMaxIdleConns(2) // the default of database/sql
	return err
}

// nearLevels is the number of altitude steps in passes_near; the last one is its largest distance.
const nearLevels = 7

// fillSteps are the steps, fillHexes first. Each can be repeated.
var fillSteps = [][]string{
	{`INSERT INTO hexes(hex, first_ts) SELECT hex, MIN(first_ts) FROM passes WHERE true GROUP BY hex
		ON CONFLICT(hex) DO UPDATE SET first_ts = excluded.first_ts`},
	{`INSERT OR IGNORE INTO callsigns(value) SELECT DISTINCT callsign FROM passes WHERE callsign IS NOT NULL`},
	{`INSERT OR IGNORE INTO registrations SELECT DISTINCT registration FROM passes WHERE registration IS NOT NULL`},
	// The altitude steps next to the distance: "closer and lower" near the house is answered from
	// the index. Only the near overflights are in it: an index just built is full, and every
	// overflight added would split a page.
	{`CREATE INDEX IF NOT EXISTS passes_near ON passes(min_dist_m, ` + strings.Join(levelCols[:nearLevels], ", ") + `) WHERE min_dist_m <= 100000`},
	// One pass over all overflights for the rest, in parts.
	{`CREATE TEMP TABLE crafts AS SELECT hex, ` + typeExpr + ` AS type, MAX(COALESCE(registration,'') <> '') + 2 * MAX(COALESCE(operator,'') <> '') AS known
			FROM passes ` + fillPart + ` GROUP BY 1, 2`,
		`INSERT OR IGNORE INTO types(value) SELECT DISTINCT type FROM temp.crafts`,
		`INSERT OR IGNORE INTO type_hexes SELECT t.id, h.id FROM temp.crafts c JOIN types t ON t.value = c.type JOIN hexes h ON h.hex = c.hex`,
		`UPDATE hexes SET known = known | c.k FROM (SELECT hex AS x, MAX(known & 1) + MAX(known & 2) AS k FROM temp.crafts GROUP BY hex) c WHERE hex = c.x`,
		`DROP TABLE temp.crafts`},
	{`INSERT OR REPLACE INTO meta(key, value) SELECT '` + metaCount + `', COUNT(*) FROM passes`},
	{}, // analyze
}

// fillAtOpen is the number of overflights up to which the steps run while opening.
const fillAtOpen = 20000

// nameState is the part of DB that belongs to the name tables.
type nameState struct {
	mu         sync.Mutex
	done       atomic.Int32 // steps done
	background atomic.Bool  // the writer fills the tables: others wait instead of doing it
	preparing  atomic.Bool  // startPrepare is running
	since      atomic.Int64 // since when, Unix ms

	stopOnce sync.Once
	stop     chan struct{} // closed by stopFill
}

// stopFill ends a running step, which can take minutes for millions of overflights; it starts anew at
// the next open.
func (d *DB) stopFill() { d.names.stopOnce.Do(func() { close(d.names.stop) }) }

// loadNames reads how many steps are done; a small database is filled at once.
func (d *DB) loadNames() error {
	if s, err := d.Version(); err != nil || s < namesSchema {
		return err
	}
	var v string
	err := d.SQL.QueryRow(`SELECT value FROM meta WHERE key = ?`, metaFill).Scan(&v)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	n, _ := strconv.Atoi(v)
	d.names.done.Store(int32(n))
	if n >= len(fillSteps) {
		return nil
	}
	var last sql.NullInt64
	if err := d.SQL.QueryRow(`SELECT MAX(id) FROM passes`).Scan(&last); err != nil {
		return err
	}
	if last.Int64 > fillAtOpen {
		return nil
	}
	return d.fillNames(len(fillSteps))
}

// filled reports whether step (fillHexes …) is done.
func (d *DB) filled(step int) bool { return int(d.names.done.Load()) >= step }

// fillNames runs the steps up to and including step that are not done yet.
func (d *DB) fillNames(step int) error {
	for !d.filled(step) {
		if err := d.fillNext(); err != nil {
			return err
		}
	}
	return nil
}

// fillNext runs the next step that is not done yet, or its next part.
func (d *DB) fillNext() error {
	d.names.mu.Lock()
	defer d.names.mu.Unlock()
	n := int(d.names.done.Load())
	if n >= len(fillSteps) {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-d.names.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	if n+1 == fillAnalyze {
		if err := d.analyze(); err != nil {
			return err
		}
	}
	tx, err := d.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	done, part, key, value := true, "", metaFill, int64(n+1)
	if n+1 == fillTypes {
		var from, last int64
		if err := tx.QueryRow(`SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM meta WHERE key = ?), 0),
			COALESCE((SELECT MAX(id) FROM passes), 0)`, metaFillID).Scan(&from, &last); err != nil {
			return err
		}
		// Overflights added meanwhile are in the tables by the triggers.
		part = fmt.Sprintf("WHERE id > %d", from)
		if to := from + partIDs; to < last {
			done, key, value = false, metaFillID, to
			part += fmt.Sprintf(" AND id <= %d", to)
		} else if _, err := tx.Exec(`DELETE FROM meta WHERE key = ?`, metaFillID); err != nil {
			return err
		}
	}
	for _, q := range fillSteps[n] {
		if _, err := tx.ExecContext(ctx, strings.Replace(q, fillPart, part, 1)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES (?, ?)`, key, strconv.FormatInt(value, 10)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if done {
		d.names.done.Store(int32(n + 1))
	}
	return nil
}

// AllPasses returns the number of overflights and the start of the first one (nil = none).
func (d *DB) AllPasses() (n int, first *int64, err error) {
	err = d.SQL.QueryRow(`SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM meta WHERE key = ?), (SELECT COUNT(*) FROM passes)),
		(SELECT MIN(first_ts) FROM passes)`, metaCount).Scan(&n, &first)
	return n, first, err
}

// needHexes returns once hexes is complete.
func (d *DB) needHexes() error {
	for !d.filled(fillHexes) {
		if !d.names.background.Load() {
			return d.fillNames(fillHexes)
		}
		if err := d.SQL.Ping(); err != nil { // closed meanwhile
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// preparePause is the rest between two steps of startPrepare.
var preparePause = 20 * time.Millisecond

// startPrepare fills the name tables of an older database and packs the ended days for the
// statistics (passdays.go) in the background, one step per lock (w.io). It ends when nothing is
// left and is started when a database is opened and again after every write. Called with w.io held.
func (w *Writer) startPrepare(db *DB) {
	if !db.names.preparing.CompareAndSwap(false, true) {
		return
	}
	db.names.since.Store(time.Now().UnixMilli())
	db.names.background.Store(true)
	w.recalcWG.Add(1)
	safe.Go("prepare the statistics", func() {
		defer w.recalcWG.Done()
		defer db.names.preparing.Store(false)
		defer db.names.background.Store(false)
		began, steps := time.Now(), 0
		for more := true; more; {
			w.io.Lock()
			if w.db != db {
				w.io.Unlock()
				return
			}
			var err error
			if !db.filled(len(fillSteps)) {
				err = db.fillNext()
			} else {
				more, err = db.packNext(w.now())
			}
			w.io.Unlock()
			if err != nil {
				w.logf("preparing the statistics: %v (tried again after the next write)", err)
				return
			}
			if more {
				steps++
			}
			if err := db.checkpoint(); err != nil { // without w.io: a page need not wait for it
				w.logf("checkpoint: %v", err)
			}
			time.Sleep(preparePause)
		}
		if steps > 1 {
			w.logf("statistics prepared: %d steps in %v", steps, time.Since(began).Round(time.Second))
		}
	})
}
