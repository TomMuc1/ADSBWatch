package store

import "time"

// Figures are the four numbers of the statistics tiles for a time span, with the missions
// split into military and government (uncertain ones included).
type Figures struct {
	Passes, Aircraft, Mil, Gov int
	Alarms                     int // passes with an alarm log entry
}

// Figures counts the passes whose first contact is in [from, to), like the statistics.
func (d *DB) Figures(from, to time.Time) (Figures, error) {
	var f Figures
	err := d.SQL.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT hex),
		COALESCE(SUM(COALESCE(einsatz,'') IN ('mil','mil?')),0),
		COALESCE(SUM(COALESCE(einsatz,'') IN ('gov','gov?')),0),
		COALESCE(SUM(id IN (SELECT pass_id FROM alarms WHERE pass_id IS NOT NULL)),0)
		FROM passes WHERE first_ts >= ? AND first_ts < ?`, from.UnixMilli(), to.UnixMilli()).
		Scan(&f.Passes, &f.Aircraft, &f.Mil, &f.Gov, &f.Alarms)
	return f, err
}

// current writes what is pending and returns the open database; it never opens one itself.
func (w *Writer) current() (*DB, error) {
	w.flushIfPending()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.db == nil {
		return nil, ErrNoDB
	}
	return w.db, nil
}

// Figures is DB.Figures on the open database.
func (w *Writer) Figures(from, to time.Time) (Figures, error) {
	db, err := w.current()
	if err != nil {
		return Figures{}, err
	}
	return db.Figures(from, to)
}

// HasAlarm reports whether the alarm log has an entry of rule at or after since. Entries
// that are still waiting to be written count as well.
func (w *Writer) HasAlarm(rule string, since time.Time) (bool, error) {
	db, err := w.current()
	if err != nil {
		return false, err
	}
	w.mu.Lock()
	for _, a := range w.alarms {
		if a.Rule == rule && !a.TS.Before(since) {
			w.mu.Unlock()
			return true, nil
		}
	}
	w.mu.Unlock()
	var n int
	err = db.SQL.QueryRow(`SELECT EXISTS(SELECT 1 FROM alarms WHERE ts >= ? AND rule_name = ?)`,
		since.UnixMilli(), rule).Scan(&n)
	return n == 1, err
}
