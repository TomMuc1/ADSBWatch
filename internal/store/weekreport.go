package store

import (
	"database/sql"
	"time"
)

// WeekItem is a pass of the weekly summary with a mission or an alarm.
type WeekItem struct {
	FirstTS                          time.Time
	Callsign, Registration, TypeCode string
	Einsatz                          string    // mission code (mil, mil?, gov, gov?) or ""
	Rule                             string    // rule of the first alarm, "" without one
	AlarmTS                          time.Time // trigger time of the first alarm, zero without one
}

// Mission reports whether the item has a mission.
func (i WeekItem) Mission() bool {
	switch i.Einsatz {
	case "mil", "mil?", "gov", "gov?":
		return true
	}
	return false
}

// Time is the time shown for the item: the first contact for a mission, else the alarm.
func (i WeekItem) Time() time.Time {
	if i.Mission() || i.AlarmTS.IsZero() {
		return i.FirstTS
	}
	return i.AlarmTS
}

// WeekItems returns the passes with first contact in [from, to) that have a mission or an
// alarm log entry, in no particular order. Several attempts of one alarm give one item.
func (d *DB) WeekItems(from, to time.Time) ([]WeekItem, error) {
	rows, err := d.SQL.Query(`SELECT p.first_ts, COALESCE(p.callsign,''), COALESCE(p.registration,''),
		COALESCE(p.type_code,''), COALESCE(p.einsatz,''),
		(SELECT COALESCE(a.rule_name,'') FROM alarms a WHERE a.pass_id = p.id
			ORDER BY COALESCE(a.trigger_ts, a.ts), a.id LIMIT 1),
		(SELECT MIN(COALESCE(a.trigger_ts, a.ts)) FROM alarms a WHERE a.pass_id = p.id)
		FROM passes p WHERE p.first_ts >= ? AND p.first_ts < ?
		AND (COALESCE(p.einsatz,'') IN ('mil','mil?','gov','gov?')
			OR p.id IN (SELECT pass_id FROM alarms WHERE pass_id IS NOT NULL))`,
		from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WeekItem
	for rows.Next() {
		var it WeekItem
		var first int64
		var rule sql.NullString
		var alarm sql.NullInt64
		if err := rows.Scan(&first, &it.Callsign, &it.Registration, &it.TypeCode, &it.Einsatz, &rule, &alarm); err != nil {
			return nil, err
		}
		it.FirstTS = time.UnixMilli(first)
		if alarm.Valid {
			it.Rule = rule.String
			it.AlarmTS = time.UnixMilli(alarm.Int64)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// PassCount counts the passes with first contact in [from, to).
func (d *DB) PassCount(from, to time.Time) (int, error) {
	var n int
	err := d.SQL.QueryRow(`SELECT COUNT(*) FROM passes WHERE first_ts >= ? AND first_ts < ?`,
		from.UnixMilli(), to.UnixMilli()).Scan(&n)
	return n, err
}

// WeekItems is DB.WeekItems on the open database.
func (w *Writer) WeekItems(from, to time.Time) ([]WeekItem, error) {
	db, err := w.current()
	if err != nil {
		return nil, err
	}
	return db.WeekItems(from, to)
}

// PassCount is DB.PassCount on the open database.
func (w *Writer) PassCount(from, to time.Time) (int, error) {
	db, err := w.current()
	if err != nil {
		return 0, err
	}
	return db.PassCount(from, to)
}

// Disk is Disk of the configured database path.
func (w *Writer) Disk() DiskInfo { return Disk(w.Path()) }
