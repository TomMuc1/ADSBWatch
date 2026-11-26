package store

import (
	"strings"
	"time"
)

// DayCount is the number of passes that started on one local calendar day.
type DayCount struct {
	Date  string `json:"date"` // YYYY-MM-DD in the given location
	Count int    `json:"count"`
}

// NameCount is a ranking entry (aircraft type or operator).
type NameCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// Stats is the simple statistics of SPEC 9 for the last Days calendar days (today included).
type Stats struct {
	Days       int         `json:"days"`
	Total      int         `json:"total"`
	WithAlarm  int         `json:"with_alarm"`
	Emergency  int         `json:"emergency"`
	EinsatzMil int         `json:"einsatz_mil"` // military missions incl. uncertain ("mil", "mil?")
	EinsatzGov int         `json:"einsatz_gov"` // government missions incl. uncertain ("gov", "gov?")
	PerDay     []DayCount  `json:"per_day"`     // oldest first, days without passes included
	PerHour    [24]int     `json:"per_hour"`    // by local hour of the first contact
	Lowest     []Pass      `json:"lowest"`      // lowest passes (height above house), up to 10
	TopTypes   []NameCount `json:"top_types"`   // up to 10
	TopOps     []NameCount `json:"top_operators"`
}

func startOfDay(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// Stats computes the statistics; days outside 1..366 are clamped.
func (d *DB) Stats(now time.Time, loc *time.Location, days int) (Stats, error) {
	if days < 1 {
		days = 1
	}
	if days > 366 {
		days = 366
	}
	from := startOfDay(now, loc).AddDate(0, 0, -(days - 1))
	s := Stats{Days: days, PerDay: make([]DayCount, days), Lowest: []Pass{}, TopTypes: []NameCount{}, TopOps: []NameCount{}}
	idx := map[string]int{}
	for i := range s.PerDay {
		ds := from.AddDate(0, 0, i).Format("2006-01-02")
		s.PerDay[i].Date, idx[ds] = ds, i
	}
	rows, err := d.SQL.Query(`SELECT first_ts, COALESCE(emergency,0), EXISTS(SELECT 1 FROM alarms WHERE alarms.pass_id = passes.id),
		COALESCE(einsatz,'')
		FROM passes WHERE first_ts >= ?`, from.UnixMilli())
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var ts int64
		var em, al int
		var ein string
		if err := rows.Scan(&ts, &em, &al, &ein); err != nil {
			rows.Close()
			return s, err
		}
		t := time.UnixMilli(ts).In(loc)
		if i, ok := idx[t.Format("2006-01-02")]; ok {
			s.PerDay[i].Count++
		}
		s.PerHour[t.Hour()]++
		s.Total++
		s.Emergency += em
		s.WithAlarm += al
		switch {
		case strings.HasPrefix(ein, "mil"):
			s.EinsatzMil++
		case strings.HasPrefix(ein, "gov"):
			s.EinsatzGov++
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return s, err
	}
	rows.Close()

	low, _, err := d.ListPasses(PassFilter{From: from}, "min_height_m", false, 0, 10)
	if err != nil {
		return s, err
	}
	for _, p := range low {
		if p.MinHeightM != nil {
			s.Lowest = append(s.Lowest, p)
		}
	}
	if s.TopTypes, err = d.topNames("COALESCE(NULLIF(type_desc,''), type_code)", from); err != nil {
		return s, err
	}
	s.TopOps, err = d.topNames("operator", from)
	return s, err
}

// topNames ranks a text column (expr is a fixed SQL expression, never user input).
func (d *DB) topNames(expr string, from time.Time) ([]NameCount, error) {
	rows, err := d.SQL.Query(`SELECT `+expr+` AS n, COUNT(*) AS c FROM passes WHERE first_ts >= ? AND n IS NOT NULL AND n <> ''
		GROUP BY n ORDER BY c DESC, n LIMIT 10`, from.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NameCount{}
	for rows.Next() {
		var n NameCount
		if err := rows.Scan(&n.Name, &n.Count); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
