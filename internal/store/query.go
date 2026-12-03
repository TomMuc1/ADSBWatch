package store

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// DB returns the open database (never opens one); ErrNoDB while it is unreachable.
func (w *Writer) DB() (*DB, error) {
	w.flushIfPending()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.db == nil {
		return nil, ErrNoDB
	}
	return w.db, nil
}

// PerPage is the page size of the pass search (SPEC 9).
const PerPage = 100

// Pass is one stored zone pass. Times are UTC Unix milliseconds (0 = unknown).
type Pass struct {
	ID            int64    `json:"id"`
	Hex           string   `json:"hex"`
	Callsign      string   `json:"callsign"`
	Registration  string   `json:"registration"`
	TypeCode      string   `json:"type_code"`
	TypeDesc      string   `json:"type_desc"`
	Operator      string   `json:"operator"`
	Category      string   `json:"category"`
	FirstTS       int64    `json:"first_ts"`
	LastTS        int64    `json:"last_ts"`
	ZoneEnterTS   int64    `json:"zone_enter_ts"`
	ZoneLeaveTS   int64    `json:"zone_leave_ts"`
	MinDistM      *float64 `json:"min_dist_m"`
	MinHeightM    *float64 `json:"min_height_m"` // flight altitude in m
	MaxHeightM    *float64 `json:"max_height_m"`
	Emergency     bool     `json:"emergency"`
	Squawks       []string `json:"squawks"`
	AlarmSent     bool     `json:"alarm_sent"`
	PositionCount int      `json:"position_count"`
	Sources       string   `json:"sources"` // e.g. "ADS-B, MLAT"
	Einsatz       string   `json:"einsatz"` // "", "mil", "mil?", "gov", "gov?"
	EinsatzGrund  string   `json:"einsatz_grund"`
}

// Position is one stored track point.
type Position struct {
	TS        int64    `json:"ts"`
	Lat       float64  `json:"lat"`
	Lon       float64  `json:"lon"`
	AltBaroFt *int64   `json:"alt_baro_ft"`
	AltGeomFt *int64   `json:"alt_geom_ft"`
	HeightM   *float64 `json:"height_m"`
	HeightSrc string   `json:"height_src"`
	DistM     *float64 `json:"dist_m"`
	GSKt      *float64 `json:"gs_kt"`
	Track     *float64 `json:"track"`
	VRateFpm  *int64   `json:"vrate_fpm"`
	Squawk    string   `json:"squawk"`
	RSSI      *float64 `json:"rssi"`
	Src       string   `json:"src"`
}

// PassFilter is the search of SPEC 9. Zero values mean "no restriction".
type PassFilter struct {
	From, To      time.Time // first_ts in [From, To)
	Callsign      string    // substring, case-insensitive
	Hex           string    // substring, case-insensitive
	Registration  string
	Type          string   // matches type code or description
	MaxDistM      *float64 // closer than (min_dist_m <=)
	MaxHeightM    *float64 // lower than (min_height_m <=)
	OnlyAlarm     bool     // at least one alarm log entry
	OnlyEmergency bool
	Einsatz       string // "any" = any mission, "mil" / "gov" incl. uncertain; "" = no restriction
}

// passSorts maps the API sort names to SQL columns (whitelist, never user text).
var passSorts = map[string]string{
	"first_ts": "first_ts", "last_ts": "last_ts", "callsign": "callsign", "hex": "hex", "registration": "registration",
	"type_code": "type_code", "min_dist_m": "min_dist_m", "min_height_m": "min_height_m", "max_height_m": "max_height_m",
	"position_count": "position_count", "sources": "sources", "einsatz": "einsatz",
}

// ValidSort reports whether name is a sortable column.
func ValidSort(name string) bool { _, ok := passSorts[name]; return ok }

func like(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(strings.ToLower(s)) + "%"
}

func (f PassFilter) where() (string, []any) {
	var c []string
	var a []any
	if !f.From.IsZero() {
		c, a = append(c, "first_ts >= ?"), append(a, f.From.UnixMilli())
	}
	if !f.To.IsZero() {
		c, a = append(c, "first_ts < ?"), append(a, f.To.UnixMilli())
	}
	for _, t := range []struct{ col, v string }{{"callsign", f.Callsign}, {"hex", f.Hex}, {"registration", f.Registration}} {
		if t.v != "" {
			c, a = append(c, "lower(COALESCE("+t.col+",'')) LIKE ? ESCAPE '\\'"), append(a, like(t.v))
		}
	}
	if f.Type != "" {
		c = append(c, "(lower(COALESCE(type_code,'')) LIKE ? ESCAPE '\\' OR lower(COALESCE(type_desc,'')) LIKE ? ESCAPE '\\')")
		a = append(a, like(f.Type), like(f.Type))
	}
	if f.MaxDistM != nil {
		c, a = append(c, "min_dist_m <= ?"), append(a, *f.MaxDistM)
	}
	if f.MaxHeightM != nil {
		c, a = append(c, "min_height_m <= ?"), append(a, *f.MaxHeightM)
	}
	// Both limits given: they must hold at the same recorded position, not just somewhere in the pass.
	if f.MaxDistM != nil && f.MaxHeightM != nil {
		c = append(c, "EXISTS (SELECT 1 FROM positions WHERE positions.pass_id = passes.id AND positions.dist_m <= ? AND positions.height_m <= ?)")
		a = append(a, *f.MaxDistM, *f.MaxHeightM)
	}
	if f.OnlyAlarm {
		c = append(c, "EXISTS (SELECT 1 FROM alarms WHERE alarms.pass_id = passes.id)")
	}
	if f.OnlyEmergency {
		c = append(c, "emergency = 1")
	}
	switch f.Einsatz {
	case "any":
		c = append(c, "einsatz IS NOT NULL")
	case "mil":
		c = append(c, "einsatz LIKE 'mil%'")
	case "gov":
		c = append(c, "einsatz LIKE 'gov%'")
	}
	if len(c) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(c, " AND "), a
}

const passCols = `id, hex, COALESCE(callsign,''), COALESCE(registration,''), COALESCE(type_code,''), COALESCE(type_desc,''),
	COALESCE(operator,''), COALESCE(category,''), COALESCE(first_ts,0), COALESCE(last_ts,0), COALESCE(zone_enter_ts,0),
	COALESCE(zone_leave_ts,0), min_dist_m, min_height_m, max_height_m, COALESCE(emergency,0), COALESCE(squawks,''),
	COALESCE(alarm_sent,0), COALESCE(position_count,0), COALESCE(sources,''),
	COALESCE(einsatz,''), COALESCE(einsatz_grund,'')`

type scanner interface{ Scan(dest ...any) error }

func scanPass(r scanner) (Pass, error) {
	var p Pass
	var d, lo, hi sql.NullFloat64
	var em, al int
	var sq string
	if err := r.Scan(&p.ID, &p.Hex, &p.Callsign, &p.Registration, &p.TypeCode, &p.TypeDesc, &p.Operator, &p.Category,
		&p.FirstTS, &p.LastTS, &p.ZoneEnterTS, &p.ZoneLeaveTS, &d, &lo, &hi, &em, &sq, &al, &p.PositionCount, &p.Sources,
		&p.Einsatz, &p.EinsatzGrund); err != nil {
		return p, err
	}
	for _, x := range []struct {
		n  sql.NullFloat64
		to **float64
	}{{d, &p.MinDistM}, {lo, &p.MinHeightM}, {hi, &p.MaxHeightM}} {
		if x.n.Valid {
			v := x.n.Float64
			*x.to = &v
		}
	}
	p.Emergency, p.AlarmSent = em != 0, al != 0
	p.Squawks = []string{}
	if sq != "" {
		p.Squawks = strings.Split(sq, ",")
	}
	return p, nil
}

// ListPasses returns one page (0-based, PerPage rows; perPage<=0 = all rows) and the total
// number of matches. sort must satisfy ValidSort (empty = newest first).
func (d *DB) ListPasses(f PassFilter, sort string, desc bool, page, perPage int) ([]Pass, int, error) {
	where, args := f.where()
	var total int
	if err := d.SQL.QueryRow(`SELECT COUNT(*) FROM passes`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	col := "first_ts"
	if sort != "" {
		c, ok := passSorts[sort]
		if !ok {
			return nil, 0, fmt.Errorf("unknown sort order %q", sort)
		}
		col = c
	}
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	// NULLs last in both directions; id as tie-breaker keeps pages stable.
	q := `SELECT ` + passCols + ` FROM passes` + where + ` ORDER BY ` + col + ` IS NULL, ` + col + ` ` + dir + `, id ` + dir
	if perPage > 0 {
		q += ` LIMIT ? OFFSET ?`
		args = append(args, perPage, page*perPage)
	}
	rows, err := d.SQL.Query(q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Pass{}
	for rows.Next() {
		p, err := scanPass(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, p)
	}
	return out, total, rows.Err()
}

// GetPass returns one pass; sql.ErrNoRows when it does not exist.
func (d *DB) GetPass(id int64) (Pass, error) {
	return scanPass(d.SQL.QueryRow(`SELECT `+passCols+` FROM passes WHERE id = ?`, id))
}

// FindPass resolves the mail link (hex + trigger time) to the pass that was active then,
// the same rule the alarm log uses; sql.ErrNoRows when there is none.
func (d *DB) FindPass(hex string, ts time.Time) (Pass, error) {
	t := ts.UnixMilli()
	return scanPass(d.SQL.QueryRow(`SELECT `+passCols+` FROM passes WHERE lower(hex)=? AND first_ts<=? AND COALESCE(last_ts,?)>=?
		ORDER BY first_ts DESC LIMIT 1`, strings.ToLower(hex), t, t, t-60000))
}

// PassTrack returns the stored positions of a pass in time order.
func (d *DB) PassTrack(id int64) ([]Position, error) {
	rows, err := d.SQL.Query(`SELECT ts, lat, lon, alt_baro_ft, alt_geom_ft, height_m, COALESCE(height_src,''), dist_m, gs_kt, track,
		vrate_fpm, COALESCE(squawk,''), rssi, COALESCE(src,'') FROM positions WHERE pass_id = ? ORDER BY ts`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Position{}
	for rows.Next() {
		var p Position
		var lat, lon sql.NullFloat64
		var ab, ag, vr sql.NullInt64
		var h, dist, gs, tr, rs sql.NullFloat64
		if err := rows.Scan(&p.TS, &lat, &lon, &ab, &ag, &h, &p.HeightSrc, &dist, &gs, &tr, &vr, &p.Squawk, &rs, &p.Src); err != nil {
			return nil, err
		}
		p.Lat, p.Lon = lat.Float64, lon.Float64
		for _, x := range []struct {
			n  sql.NullInt64
			to **int64
		}{{ab, &p.AltBaroFt}, {ag, &p.AltGeomFt}, {vr, &p.VRateFpm}} {
			if x.n.Valid {
				v := x.n.Int64
				*x.to = &v
			}
		}
		for _, x := range []struct {
			n  sql.NullFloat64
			to **float64
		}{{h, &p.HeightM}, {dist, &p.DistM}, {gs, &p.GSKt}, {tr, &p.Track}, {rs, &p.RSSI}} {
			if x.n.Valid {
				v := x.n.Float64
				*x.to = &v
			}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PassAlarms returns the alarm log entries of a pass, oldest first.
func (d *DB) PassAlarms(id int64) ([]AlarmRec, error) {
	rows, err := d.SQL.Query(`SELECT id, pass_id, COALESCE(rule_name,''), COALESCE(aircraft,''), COALESCE(hex,''), ts, trigger_ts,
		COALESCE(recipients,''), COALESCE(status,''), COALESCE(attempt,0), COALESCE(error,''),
		COALESCE(callsign,''), COALESCE(registration,''), COALESCE(einsatz,''), COALESCE(einsatz_grund,''),
		NULL, NULL -- the pass itself carries these
		FROM alarms WHERE pass_id = ? ORDER BY ts, id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAlarms(rows)
}
