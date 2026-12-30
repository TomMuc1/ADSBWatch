package store

import "time"

// Figures are the four numbers of the statistics tiles for a time span, with the missions
// split into military and government (uncertain ones included).
type Figures struct {
	Passes, Aircraft, Mil, Gov int
	Alarms                     int // alarms that fired (alarm log, with or without a pass)
}

// IsMil and IsGov tell whether a mission code (einsatz.Classify) counts as military or
// government; uncertain ones ("mil?", "gov?") count. sqlMil and sqlGov are the same rule
// for SQL. This is the only place that says it.
func IsMil(einsatz string) bool { return einsatz == "mil" || einsatz == "mil?" }
func IsGov(einsatz string) bool { return einsatz == "gov" || einsatz == "gov?" }

const (
	sqlMil = `COALESCE(einsatz,'') IN ('mil','mil?')`
	sqlGov = `COALESCE(einsatz,'') IN ('gov','gov?')`
)

// alarmTriggers returns the trigger times (ms, ascending) of the alarms that fired in
// [from, to) (ms): one per rule, aircraft and trigger time, however many delivery attempts or
// whatever their outcome. Entries without a trigger (summary mails) do not count; rows from
// before the trigger time was stored count by their own time. A pass is not needed.
func (d *DB) alarmTriggers(from, to int64) ([]int64, error) {
	rows, err := d.SQL.Query(`SELECT COALESCE(trigger_ts, ts) AS t FROM alarms
		WHERE COALESCE(trigger_ts, ts) >= ? AND COALESCE(trigger_ts, ts) < ? AND (trigger_ts IS NOT NULL OR attempt IS NULL)
		GROUP BY COALESCE(rule_name,''), COALESCE(hex,''), COALESCE(trigger_ts, ts) ORDER BY t`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var t int64
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Figures counts the passes whose first contact is in [from, to) and the alarms triggered in
// it. Statistics and weekly mail both take their four numbers from here.
func (d *DB) Figures(from, to time.Time) (Figures, error) {
	f, err := d.passFigures(from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return f, err
	}
	al, err := d.alarmTriggers(from.UnixMilli(), to.UnixMilli())
	f.Alarms = len(al)
	return f, err
}

// passFigures is Figures without the alarms, for [from, to) in ms.
func (d *DB) passFigures(from, to int64) (Figures, error) {
	var f Figures
	err := d.SQL.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT hex),
		COALESCE(SUM(`+sqlMil+`),0), COALESCE(SUM(`+sqlGov+`),0)
		FROM passes WHERE first_ts >= ? AND first_ts < ?`, from, to).
		Scan(&f.Passes, &f.Aircraft, &f.Mil, &f.Gov)
	return f, err
}

// Current writes what is pending and returns the open database; it never opens one itself.
func (w *Writer) Current() (*DB, error) {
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
	db, err := w.Current()
	if err != nil {
		return Figures{}, err
	}
	return db.Figures(from, to)
}

// HasAlarm reports whether the alarm log has an entry of rule at or after since. Entries
// that are still waiting to be written count as well.
func (w *Writer) HasAlarm(rule string, since time.Time) (bool, error) {
	db, err := w.Current()
	if err != nil {
		return false, err
	}
	w.mu.Lock()
	for _, a := range append(append([]AlarmRec(nil), w.wAlarms...), w.alarms...) { // a running write's too
		if a.Rule == rule && a.Hex == "" && a.Status != "error" && a.Status != "gave_up" && !a.TS.Before(since) {
			w.mu.Unlock()
			return true, nil
		}
	}
	w.mu.Unlock()
	var n int
	err = db.SQL.QueryRow(`SELECT EXISTS(SELECT 1 FROM alarms WHERE ts >= ? AND rule_name = ? AND COALESCE(hex,'') = '' AND status NOT IN ('error','gave_up'))`,
		since.UnixMilli(), rule).Scan(&n)
	return n == 1, err
}
