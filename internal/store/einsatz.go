package store

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"adsbwatch/internal/einsatz"

	"adsbwatch/internal/i18n"
)

const (
	metaEinsatzVersion = "einsatz_version"
	recalcBlock        = 1000
)

// errStale stops a re-evaluation whose database is no longer the writer's current one.
var errStale = errors.New("database replaced")

// RecalcEinsatz re-evaluates the mission code of all stored passes when the rule version in
// meta differs from einsatz.Version, then stores the version. peek supplies registration, operator and PiAware flags from the
// aircraft database (optional; stored registration/operator fill gaps). guard runs every
// block (and the final step) under the caller's lock and may refuse with an error, which
// ends the run; nil runs the blocks directly. It returns the number of evaluated passes and
// how many of them changed; the system event about it is the caller's (it lives in metrics.db).
func RecalcEinsatz(d *DB, peek func(hex string) (reg, op, flags string), guard func(func() error) error) (n, changed int, err error) {
	return recalcPasses(d, false, peek, guard)
}

// recalcEvent is the system event about a re-evaluation of n passes.
func recalcEvent(n, changed int) string {
	return i18n.PackKey("event.mission_reevaluated", "n", n, "changed", changed, "version", strconv.Itoa(einsatz.Version))
}

// invalidateEinsatz forgets the stored rule version, so that the passes are re-evaluated even
// if a run is interrupted: the next open of the database starts over.
func invalidateEinsatz(d *DB) error {
	_, err := d.SQL.Exec(`DELETE FROM meta WHERE key = ?`, metaEinsatzVersion)
	return err
}

// recalcPasses is RecalcEinsatz; force re-evaluates without comparing the version (the
// aircraft data changed, not the rules).
func recalcPasses(d *DB, force bool, peek func(hex string) (reg, op, flags string), guard func(func() error) error) (int, int, error) {
	if guard == nil {
		guard = func(fn func() error) error { return fn() }
	}
	want := strconv.Itoa(einsatz.Version)
	var have string
	if err := guard(func() error {
		err := d.SQL.QueryRow(`SELECT value FROM meta WHERE key = ?`, metaEinsatzVersion).Scan(&have)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}); err != nil {
		return 0, 0, err
	}
	if !force && have == want {
		return 0, 0, nil
	}
	all, _, err := d.AllPasses()
	if err != nil {
		return 0, 0, err
	}
	r := d.missionsRun.start(0, int64(all))
	defer d.missionsRun.end(r)
	total, changed := 0, 0
	var after int64
	for {
		n := 0
		err := guard(func() error {
			var err error
			n, after, err = recalcBlockTx(d, after, peek, &changed)
			return err
		})
		if err != nil {
			return total, changed, err
		}
		total += n
		r.done.Add(int64(n))
		if n < recalcBlock {
			break
		}
	}
	err = guard(func() error {
		_, err := d.SQL.Exec(`INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			metaEinsatzVersion, want)
		return err
	})
	return total, changed, err
}

// recalcBlockTx re-evaluates up to recalcBlock passes with id > after in one transaction and
// returns how many it read and the last id. Only rows whose result differs are written.
func recalcBlockTx(d *DB, after int64, peek func(string) (string, string, string), changed *int) (int, int64, error) {
	type row struct {
		id                                         int64
		hex, cs, reg, op, cat, sq, oldCode, oldWhy string
	}
	rows, err := d.SQL.Query(`SELECT id, hex, COALESCE(callsign,''), COALESCE(registration,''), COALESCE(operator,''),
		COALESCE(category,''), COALESCE(squawks,''), COALESCE(einsatz,''), COALESCE(einsatz_grund,'')
		FROM passes WHERE id > ? ORDER BY id LIMIT ?`, after, recalcBlock)
	if err != nil {
		return 0, after, err
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.hex, &r.cs, &r.reg, &r.op, &r.cat, &r.sq, &r.oldCode, &r.oldWhy); err != nil {
			rows.Close()
			return 0, after, err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, after, err
	}
	if len(list) == 0 {
		return 0, after, nil
	}
	tx, err := d.SQL.Begin()
	if err != nil {
		return 0, after, err
	}
	defer tx.Rollback()
	upd, err := tx.Prepare(`UPDATE passes SET einsatz = ?, einsatz_grund = ? WHERE id = ?`)
	if err != nil {
		return 0, after, err
	}
	defer upd.Close()
	n := 0
	for _, r := range list {
		in := einsatz.Input{Hex: r.hex, Callsign: r.cs, Registration: r.reg, Operator: r.op, Category: r.cat}
		if peek != nil {
			reg, op, flags := peek(r.hex)
			if reg != "" {
				in.Registration = reg
			}
			if op != "" {
				in.Operator = op
			}
			in.Flags = flags
		}
		if r.sq != "" {
			in.Squawks = strings.Split(r.sq, ",")
		}
		code, why := einsatz.Classify(in)
		if code != r.oldCode || why != r.oldWhy {
			if _, err := upd.Exec(ns(code), ns(why), r.id); err != nil {
				return 0, after, err
			}
			n++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, after, err
	}
	*changed += n
	return len(list), list[len(list)-1].id, nil
}
