package store

import (
	"database/sql"
	"errors"
)

// moveOut copies the reception values and system events of this overflight database (schema 7)
// to m, or to its metrics.db when m is nil, in one transaction there. It does not change this
// database: the migration step after it drops the tables. Running it again after an abort
// copies nothing twice: values are kept by their period (one already in metrics.db is newer
// and wins), events by their content; an event keeps its id unless that id is taken.
func (d *DB) moveOut(m *DB) error {
	d.Moved = 0
	var has bool
	if err := d.SQL.QueryRow(`SELECT EXISTS(SELECT 1 FROM metrics) OR EXISTS(SELECT 1 FROM events)`).Scan(&has); err != nil {
		return err
	}
	if !has {
		return nil // new or empty database: metrics.db is not needed
	}
	mp := MetricsPath(d.Path)
	if mp == d.Path {
		return errors.New("metrics.db: same file as the overflight database")
	}
	if m == nil {
		var err error
		if m, err = OpenMetrics(mp); err != nil {
			return err
		}
		defer m.Close()
	}
	tx, err := m.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The table of 1.x is dropped after the conversion; the values moved here are converted
	// at the next write (Writer.moved).
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS metrics(res INTEGER, ts INTEGER, data BLOB, PRIMARY KEY(res, ts)) WITHOUT ROWID`); err != nil {
		return err
	}
	n, err := copyRows(d.SQL, `SELECT res, ts, data FROM metrics`, func(r *sql.Rows) (bool, error) {
		var res, ts int64
		var data []byte
		if err := r.Scan(&res, &ts, &data); err != nil {
			return false, err
		}
		x, err := tx.Exec(`INSERT OR IGNORE INTO metrics(res, ts, data) VALUES (?,?,?)`, res, ts, data)
		return affected(x, err)
	})
	if err != nil {
		return err
	}
	e, err := copyRows(d.SQL, `SELECT id, ts, level, message FROM events ORDER BY id`, func(r *sql.Rows) (bool, error) {
		var id int64
		var ts sql.NullInt64
		var level, msg sql.NullString
		if err := r.Scan(&id, &ts, &level, &msg); err != nil {
			return false, err
		}
		var dup bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM events WHERE ts IS ? AND level IS ? AND message IS ?)`,
			ts, level, msg).Scan(&dup); err != nil || dup {
			return false, err
		}
		x, err := tx.Exec(`INSERT OR IGNORE INTO events(id, ts, level, message) VALUES (?,?,?,?)`, id, ts, level, msg)
		if ok, err := affected(x, err); ok || err != nil {
			return ok, err
		}
		// The id belongs to an event written to metrics.db while the move was pending.
		x, err = tx.Exec(`INSERT INTO events(ts, level, message) VALUES (?,?,?)`, ts, level, msg)
		return affected(x, err)
	})
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.Moved = n + e
	return nil
}

// copyRows runs query on src and hands each row to put; it returns how many put reported as
// written.
func copyRows(src *sql.DB, query string, put func(*sql.Rows) (bool, error)) (int, error) {
	rows, err := src.Query(query)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		ok, err := put(rows)
		if err != nil {
			return n, err
		}
		if ok {
			n++
		}
	}
	return n, rows.Err()
}

func affected(r sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}
