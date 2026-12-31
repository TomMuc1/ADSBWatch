package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/safe"
	"adsbwatch/internal/zone"
)

// DB returns the open database (never opens one); ErrNoDB while it is unreachable. Data still
// waiting is written in the background; Current waits for it.
func (w *Writer) DB() (*DB, error) {
	w.flushSoon()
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
	Alarm         bool     `json:"alarm"` // it has set off an alert, whether a mail went out or not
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
	MaxHeightM    *float64 // lower than (min_height_m <=, with MaxDistM the altitude step of that distance)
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

// like makes a pattern for the lower-case form of a column. SQLite only knows the case of A to Z: any other letter
// matches every character, so that "é" finds "É".
func like(s string) string {
	b := []byte("%")
	for _, c := range s {
		switch {
		case c >= utf8.RuneSelf && unicode.IsLetter(c):
			b = append(b, '_')
		case c == '\\' || c == '%' || c == '_':
			b = append(b, '\\', byte(c))
		case c >= 'A' && c <= 'Z':
			b = append(b, byte(c)+'a'-'A')
		default:
			b = utf8.AppendRune(b, c)
		}
	}
	return string(append(b, '%'))
}

// likeReg is the expression and the pattern for a part of a registration in col: with a hyphen it has to match
// as it is, without one hyphens do not count, as in the selection.
func likeReg(col, s string) (expr, pattern string) {
	if strings.Contains(s, "-") {
		return "lower(" + col + ")", like(s)
	}
	return "replace(lower(" + col + "),'-','')", like(s)
}

// quickFilter is a part of a filter that an index answers without reading the overflights.
type quickFilter struct {
	step  int    // usable once this step of fillSteps is done
	ids   string // selects the ids
	args  []any
	clear func(f *PassFilter) // takes the part out of the filter
}

// alarmIDs selects the overflights with an alarm.
const alarmIDs = "SELECT DISTINCT pass_id AS id FROM alarms WHERE pass_id IS NOT NULL"

// quick returns the parts of f that an index answers: the altitude near the house, distance or altitude
// alone, the alarms, the missions, the time and the names, whose small tables give the names with
// the part (names.go).
func (f PassFilter) quick() []quickFilter {
	var out []quickFilter
	add := func(step int, clear func(f *PassFilter), ids string, args ...any) {
		out = append(out, quickFilter{step, "SELECT id FROM passes " + ids, args, clear})
	}
	near := func(f *PassFilter) { f.MaxDistM, f.MaxHeightM = nil, nil }
	switch {
	case f.MaxDistM != nil && f.MaxHeightM != nil:
		if lv := zone.LevelFor(*f.MaxDistM); lv >= 0 && lv < nearLevels {
			// SQLite uses the index only with its own condition in the query, and searches it by the first.
			add(fillNear, near, "INDEXED BY passes_near WHERE min_dist_m <= ? AND min_dist_m <= 100000 AND "+levelCols[lv]+" <= ?", *f.MaxDistM, *f.MaxHeightM)
		}
	case f.MaxDistM != nil:
		add(0, near, "INDEXED BY passes_min_dist_m WHERE min_dist_m <= ?", *f.MaxDistM)
	case f.MaxHeightM != nil:
		add(0, near, "INDEXED BY passes_min_height_m WHERE min_height_m <= ?", *f.MaxHeightM)
	}
	if f.OnlyAlarm {
		// Overflights are deleted together with their alarms: every pass_id is one.
		out = append(out, quickFilter{0, alarmIDs, nil, func(f *PassFilter) { f.OnlyAlarm = false }})
	}
	if f.Einsatz != "" {
		where, _ := PassFilter{Einsatz: f.Einsatz}.where(nil)
		add(0, func(f *PassFilter) { f.Einsatz = "" }, "INDEXED BY passes_einsatz"+where)
	}
	part := func(value, table, as string) string {
		return " IN (SELECT " + value + " FROM " + table + " WHERE " + as + " LIKE ? ESCAPE '\\')"
	}
	if f.Hex != "" {
		add(fillHexes, func(f *PassFilter) { f.Hex = "" }, "INDEXED BY passes_hex_ts WHERE hex"+part("hex", "hexes", "lower(hex)"), like(f.Hex))
	}
	if f.Callsign != "" {
		add(fillCallsigns, func(f *PassFilter) { f.Callsign = "" }, "INDEXED BY passes_callsign WHERE callsign"+part("value", "callsigns", "lower(value)"), like(f.Callsign))
	}
	if f.Registration != "" {
		expr, pattern := likeReg("value", f.Registration)
		add(fillRegistrations, func(f *PassFilter) { f.Registration = "" }, "INDEXED BY passes_registration WHERE registration"+part("value", "registrations", expr), pattern)
	}
	if f.Type != "" {
		// The overflights of the aircraft that only ever had such a type; those of aircraft that
		// also had another one (or none yet) are checked one by one.
		rows, args := PassFilter{Type: f.Type}.where(nil)
		out = append(out, quickFilter{fillTypes, `SELECT id FROM (WITH
			m AS MATERIALIZED (SELECT id FROM types WHERE lower(value) LIKE ? ESCAPE '\'),
			a AS MATERIALIZED (SELECT DISTINCT hex FROM type_hexes WHERE type IN (SELECT id FROM m)),
			b AS MATERIALIZED (SELECT hex FROM type_hexes WHERE type NOT IN (SELECT id FROM m) AND hex IN (SELECT hex FROM a))
			SELECT id FROM passes INDEXED BY passes_hex_ts WHERE hex IN
				(SELECT hex FROM hexes WHERE id IN (SELECT hex FROM a) AND id NOT IN (SELECT hex FROM b))
			UNION ALL SELECT id FROM passes INDEXED BY passes_hex_ts` + rows + ` AND hex IN
				(SELECT hex FROM hexes WHERE id IN (SELECT hex FROM b)))`, append([]any{like(f.Type)}, args...),
			func(f *PassFilter) { f.Type = "" }})
	}
	if where, args := (PassFilter{From: f.From, To: f.To}).where(nil); where != "" {
		add(0, func(f *PassFilter) { f.From, f.To = time.Time{}, time.Time{} }, "INDEXED BY passes_first_ts"+where, args...)
	}
	return out
}

// where returns what follows "FROM passes" for the filter, empty without one. Every condition is
// one of the row itself. ids, if not nil, are the only overflights that can match (divided by commas).
func (f PassFilter) where(ids *string) (string, []any) {
	var c []string
	var a []any
	if ids != nil {
		c = append(c, "id IN ("+*ids+")")
	}
	if !f.From.IsZero() {
		c, a = append(c, "first_ts >= ?"), append(a, f.From.UnixMilli())
	}
	if !f.To.IsZero() {
		c, a = append(c, "first_ts < ?"), append(a, f.To.UnixMilli())
	}
	for _, t := range []struct{ col, v string }{{"callsign", f.Callsign}, {"hex", f.Hex}} {
		if t.v != "" {
			c, a = append(c, "lower(COALESCE("+t.col+",'')) LIKE ? ESCAPE '\\'"), append(a, like(t.v))
		}
	}
	if f.Registration != "" {
		expr, pattern := likeReg("COALESCE(registration,'')", f.Registration)
		c, a = append(c, expr+" LIKE ? ESCAPE '\\'"), append(a, pattern)
	}
	if f.Type != "" {
		c = append(c, "(lower(COALESCE(type_code,'')) LIKE ? ESCAPE '\\' OR lower(COALESCE(type_desc,'')) LIKE ? ESCAPE '\\')")
		a = append(a, like(f.Type), like(f.Type))
	}
	if f.MaxDistM != nil {
		c, a = append(c, "min_dist_m <= ?"), append(a, *f.MaxDistM)
	}
	// Both limits given: they must hold at the same position, not just somewhere in the pass. The
	// lowest altitude within the next larger distance step answers that (no track is read); beyond
	// the largest step the whole pass counts.
	if lv := -1; f.MaxHeightM != nil {
		if f.MaxDistM != nil {
			lv = zone.LevelFor(*f.MaxDistM)
		}
		if lv >= 0 {
			c, a = append(c, levelCols[lv]+" <= ?"), append(a, *f.MaxHeightM)
		} else {
			c, a = append(c, "min_height_m <= ?"), append(a, *f.MaxHeightM)
		}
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
		c = append(c, "einsatz IN ('mil','mil?')")
	case "gov":
		c = append(c, "einsatz IN ('gov','gov?')")
	}
	if len(c) == 0 {
		return "", nil
	}
	where := " WHERE " + strings.Join(c, " AND ")
	if f.OnlyEmergency && ids == nil {
		// Next to a distance or altitude limit SQLite would take the index of that column, although
		// the emergencies are far fewer.
		where = " INDEXED BY passes_emergency" + where
	}
	return where, a
}

const passCols = `id, hex, COALESCE(callsign,''), COALESCE(registration,''), COALESCE(type_code,''), COALESCE(type_desc,''),
	COALESCE(operator,''), COALESCE(category,''), COALESCE(first_ts,0), COALESCE(last_ts,0), COALESCE(zone_enter_ts,0),
	COALESCE(zone_leave_ts,0), min_dist_m, min_height_m, max_height_m, COALESCE(emergency,0), COALESCE(squawks,''),
	EXISTS (SELECT 1 FROM alarms WHERE alarms.pass_id = passes.id), COALESCE(position_count,0), COALESCE(sources,''),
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
	p.Emergency, p.Alarm = em != 0, al != 0
	p.Squawks = []string{}
	if sq != "" {
		p.Squawks = strings.Split(sq, ",")
	}
	return p, nil
}

// MaxExactMatches is the largest match count the search reports exactly; above it the list says
// "more than" (SPEC 9). Sorting by a column without index is only allowed up to this count.
const MaxExactMatches = 10000

// maxIDPage is the largest match count whose overflights are all read to sort them by a column other than
// the time. Above it the page is found in the index of the column, if there is one: walking over it takes
// less time than thousands of single lookups.
const maxIDPage = 2000

// ExportBlock is the number of rows the CSV export reads at a time.
const ExportBlock = 1000

// ErrSortTooMany is returned for a sort by a column without index when there are more than
// MaxExactMatches matches.
var ErrSortTooMany = i18n.E("err.search.sort_many", "n", MaxExactMatches)

// sortIndexed lists the sort columns that have an index; the others sort only small result sets.
var sortIndexed = map[string]bool{"first_ts": true, "callsign": true, "hex": true, "registration": true,
	"min_dist_m": true, "min_height_m": true, "einsatz": true}

// PassKey is the position of a pass in the time order: first_ts, then id.
type PassKey struct{ TS, ID int64 }

// String is the form used in the API ("<first_ts>:<id>").
func (k PassKey) String() string {
	return strconv.FormatInt(k.TS, 10) + ":" + strconv.FormatInt(k.ID, 10)
}

// ParsePassKey is the reverse of PassKey.String.
func ParsePassKey(s string) (PassKey, error) {
	a, b, ok := strings.Cut(s, ":")
	var k PassKey
	var e1, e2 error
	k.TS, e1 = strconv.ParseInt(a, 10, 64)
	k.ID, e2 = strconv.ParseInt(b, 10, 64)
	if !ok || e1 != nil || e2 != nil {
		return PassKey{}, fmt.Errorf("invalid page key %q", s)
	}
	return k, nil
}

// PassPaging selects one page of the list. Sorting by time (Sort "" or "first_ts") pages by key:
// After = the page following that key in the sort order, Before = the page preceding it, neither =
// the first page. Every other sort pages by Page (0-based) with OFFSET.
type PassPaging struct {
	Sort          string // must satisfy ValidSort; empty = by time
	Desc          bool
	PerPage       int
	Page          int
	After, Before *PassKey
}

// PassList is one page of the list. Total is exact up to MaxExactMatches; More says there are more
// matches (Total is then MaxExactMatches). Prev and Next are the keys of the neighbouring pages when
// paging by time (nil = none).
type PassList struct {
	Passes     []Pass
	Total      int
	More       bool
	Prev, Next *PassKey
}

func timeSort(sort string) bool { return sort == "" || sort == "first_ts" }

// search is the database for one request: what it asks for ends when ctx does, because the browser has gone.
type search struct {
	*DB
	ctx context.Context
}

func (d search) queryRow(q string, args ...any) *sql.Row {
	return d.SQL.QueryRowContext(d.ctx, q, args...)
}
func (d search) query(q string, args ...any) (*sql.Rows, error) {
	return d.SQL.QueryContext(d.ctx, q, args...)
}

// ListPasses returns one page of the matches (SPEC 9).
func (d *DB) ListPasses(ctx context.Context, f PassFilter, pg PassPaging) (PassList, error) {
	return search{d, ctx}.list(f, pg)
}

func (d search) list(f PassFilter, pg PassPaging) (PassList, error) {
	var out PassList
	col := "first_ts"
	if pg.Sort != "" {
		c, ok := passSorts[pg.Sort]
		if !ok {
			return out, fmt.Errorf("unknown sort order %q", pg.Sort)
		}
		col = c
	}
	where, args := f.where(nil)
	var ids string
	var hits, all []PassKey // the first matches in the order of time; all in any order
	if where == "" {
		if err := d.queryRow(`SELECT COUNT(*) FROM (SELECT 1 FROM passes LIMIT ?)`, MaxExactMatches+1).Scan(&out.Total); err != nil {
			return out, err
		}
	} else {
		var err error
		if pg.Sort == "min_dist_m" && f == (PassFilter{Type: f.Type}) {
			if all, err = d.allOfType(f); err != nil {
				return out, err
			}
		}
		if out.Total = len(all); out.Total <= MaxExactMatches {
			all = nil // not so many after all, or no lists
			if ids, out.Total, err = d.matches(f, pg.Desc, &hits); err != nil {
				return out, err
			}
		}
		if out.Total == 0 {
			out.Passes = []Pass{}
			return out, nil
		}
	}
	if out.Total > MaxExactMatches {
		out.Total, out.More = MaxExactMatches, true
	}
	var err error
	if timeSort(pg.Sort) {
		if where != "" && !out.More {
			out.Passes, out.Prev, out.Next, err = d.idPage(ids, out.Total, f, pg)
			return out, err
		}
		if hits != nil {
			if pg.After != nil || pg.Before != nil {
				k, desc := pg.After, pg.Desc
				if k == nil { // read backwards from the key
					k, desc = pg.Before, !desc
				}
				var ok bool
				if hits, ok, err = d.listHits(f, k, desc, pg.PerPage+1); err != nil {
					return out, err
				} else if !ok {
					hits = nil // days changed meanwhile
				}
			} else if len(hits) > pg.PerPage+1 {
				hits = hits[:pg.PerPage+1]
			}
		}
		if hits != nil {
			out.Passes, out.Prev, out.Next, err = d.keyPage(" WHERE id IN ("+joinIDs(hits)+")", nil, "+first_ts", false, pg)
			return out, err
		}
		if where != "" && !f.OnlyEmergency { // many matches: walking back in time meets them soon
			where = byTime(where)
		}
		out.Passes, out.Prev, out.Next, err = d.keyPage(where, args, "first_ts", false, pg)
		return out, err
	}
	if out.More && !sortIndexed[pg.Sort] {
		return out, ErrSortTooMany
	}
	dir := dirSQL(pg.Desc)
	// NULLs last in both directions; id as tie-breaker keeps pages stable.
	order, limit := ` `+dir+` NULLS LAST, id `+dir, ` LIMIT ? OFFSET ?`
	q := `SELECT ` + passCols + ` FROM passes` + where + ` ORDER BY ` + col + order + limit
	if where != "" && !out.More {
		// The matches are known: no second search. A "+" keeps SQLite from using an index.
		args, q = nil, `SELECT `+passCols+` FROM passes WHERE id IN (`+ids+`) ORDER BY +`+col+order+limit
		if out.Total > maxIDPage && sortIndexed[pg.Sort] {
			q = `SELECT ` + passCols + ` FROM passes WHERE id IN (SELECT id FROM passes WHERE +id IN (` + ids + `) ORDER BY ` + col + order + limit +
				`) ORDER BY +` + col + order
		}
	}
	if out.More && all != nil {
		// Only the overflights of the page are read, the way there is in the index alone.
		args, q = []any{"[" + joinIDs(all) + "]"}, `SELECT `+passCols+` FROM passes WHERE id IN (SELECT id FROM passes WHERE +id IN (SELECT value FROM json_each(?)) ORDER BY `+
			col+order+limit+`) ORDER BY +`+col+order
	}
	rows, err := d.query(q, append(args[:len(args):len(args)], pg.PerPage, pg.Page*pg.PerPage)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.Passes, err = scanPasses(rows)
	return out, err
}

// allOfType returns all matches of a filter for nothing but a type, in any order, from the lists of the days. It is
// nil if they cannot be used, or if as many aircraft have the type as let expect few matches or more than manyIDs:
// matches has the few sooner, and among very many a sorted page is soon full. In between, every overflight on the way
// to that page would be read, each at another place of the memory card, to see whether it matches.
func (d search) allOfType(f PassFilter) ([]PassKey, error) {
	if !d.filled(fillTypes) {
		return nil, nil
	}
	var having, aircraft, passes, first, last int64
	if err := d.queryRow(`SELECT (SELECT COUNT(DISTINCT hex) FROM type_hexes WHERE type IN (SELECT id FROM types WHERE lower(value) LIKE ? ESCAPE '\')),
		(SELECT COALESCE(MAX(id), 0) FROM hexes), (SELECT COALESCE(MAX(id), 0) FROM passes), (SELECT COALESCE(MIN(first_ts), 0) FROM passes),
		(SELECT COALESCE(MAX(first_ts), 0) FROM passes)`, like(f.Type)).Scan(&having, &aircraft, &passes, &first, &last); err != nil {
		return nil, err
	}
	if n := passes * having / max(aircraft, 1); n <= MaxExactMatches || n > manyIDs {
		return nil, nil
	}
	// Several parts of the time at once: a memory card gives more then.
	var parts [3]struct {
		hits []PassKey
		ok   bool
		err  error
	}
	at := func(i int) time.Time { return time.UnixMilli(first + (last-first)*int64(i)/int64(len(parts))) }
	var wg sync.WaitGroup
	for i := range parts {
		p, f := &parts[i], f
		if i > 0 {
			f.From = at(i)
		}
		if i < len(parts)-1 {
			f.To = at(i + 1)
		}
		p.err = errors.New("search broken off") // stays if listHits panics
		wg.Add(1)
		safe.Go("search", func() { defer wg.Done(); p.hits, p.ok, p.err = d.listHits(f, nil, false, manyIDs+1) })
	}
	wg.Wait()
	var all []PassKey
	for _, p := range parts {
		if p.err != nil || !p.ok {
			return nil, p.err
		}
		all = append(all, p.hits...)
	}
	if len(all) > manyIDs {
		return nil, nil
	}
	return all, nil
}

const (
	// fewInTime is the number of overflights in the time asked for up to which they are simply read.
	fewInTime = 15000
	// typeInTime is the same next to a type that many overflights have: they are spread over the
	// index by aircraft, so that finding those of the time in it takes longer.
	typeInTime = 60000
	// fewIDs is the number of possible matches up to which no better index is looked for.
	fewIDs = 500
	// manyRows is the number of single overflights from which looking them up takes longer than
	// going through the index of the time.
	manyRows = 3000
	// manyIDs is the largest number of overflights kept as a list of ids.
	manyIDs = 200000
	// lookupCost is how many entries of an index are read in about the time one overflight takes, on a memory card.
	lookupCost = 50
)

// matches returns the ids of the matches of a filter, divided by commas and in no particular order,
// and their number, at most MaxExactMatches+1 (the ids are then not all or missing).
//
// If one of the parts an index answers (quick) gives few overflights, only these are checked for the
// rest of the filter. Otherwise the overflights all these parts have in common are, or, with a type,
// those of the time asked for if they are not too many (typeInTime).
//
// A type or callsign that many have is searched in the lists of the days (passlists.go). With more than
// MaxExactMatches matches hits then gets the first ones in the order of time, from the newest on with desc.
func (d search) matches(f PassFilter, desc bool, hits *[]PassKey) (string, int, error) {
	where, args := f.where(nil)
	if f.OnlyEmergency {
		return d.matchIDs(where, args)
	}
	// check goes through the overflights one by one: those with an alarm, if asked for, else all.
	// "NOT INDEXED" keeps SQLite from another index than the id.
	check := func() (string, int, error) {
		if !f.OnlyAlarm {
			return d.matchIDs(where, args)
		}
		ids, others := alarmIDs, f
		others.OnlyAlarm = false
		where, args := others.where(&ids)
		return d.matchIDs(" NOT INDEXED"+where, args)
	}
	inTime := math.MaxInt // overflights in the time asked for, counted up to typeInTime+1
	if span, args1 := (PassFilter{From: f.From, To: f.To}).where(nil); span != "" {
		if err := d.queryRow(`SELECT COUNT(*) FROM (SELECT 1 FROM passes`+byTime(span)+` LIMIT ?)`,
			append(args1, typeInTime+1)...).Scan(&inTime); err != nil {
			return "", 0, err
		}
		if inTime <= fewInTime {
			return d.matchIDs(byTime(where), args)
		}
	}
	var parts []quickFilter
	rest := f // without all parts
	for _, q := range f.quick() {
		if d.filled(q.step) {
			parts = append(parts, q)
			q.clear(&rest)
		}
	}
	type collected struct {
		ids string
		n   int
		err error
	}
	each := make([]collected, len(parts))
	collect := func(i int) { each[i].ids, each[i].n, each[i].err = d.collectIDs(parts[i].ids, parts[i].args) }
	var lists *listSearch
	defer func() { lists.close() }()
	// Two names are seldom both rare: they are looked at side by side with what the lists need, which
	// takes half a second each on a Pi 2.
	atOnce := f.listed() && f.Type != "" && f.Callsign != ""
	if atOnce {
		var wg sync.WaitGroup
		for i := range parts {
			i := i
			wg.Add(1)
			each[i].err = errors.New("search broken off") // stays if collect panics
			safe.Go("search", func() { defer wg.Done(); collect(i) })
		}
		var err error
		lists, err = d.openLists(f)
		wg.Wait()
		if err != nil {
			return "", 0, err
		}
	}
	best, ids, n := -1, "", MaxExactMatches+1
	for i := range parts {
		if !atOnce {
			collect(i)
		}
		if x := each[i]; x.err != nil || x.n == 0 {
			return "", 0, x.err
		} else if x.n < n {
			best, ids, n = i, x.ids, x.n
		}
		if n <= fewIDs {
			break
		}
	}
	if best < 0 && !atOnce {
		var err error
		if lists, err = d.openLists(f); err != nil {
			return "", 0, err
		}
	}
	if best < 0 && lists != nil {
		l, ok, err := lists.hits(nil, desc, MaxExactMatches+1)
		if err != nil {
			return "", 0, err
		}
		if ok && len(l) <= MaxExactMatches {
			return joinIDs(l), len(l), nil
		}
		if ok {
			*hits = l
			return "", len(l), nil
		}
	}
	switch {
	case best >= 0:
		// All overflights with one of the parts are known: they are checked for the others.
		if rest = f; n > manyRows && !(f.From.IsZero() && f.To.IsZero()) {
			// The time is in an index that holds the ids, too: no overflight is read.
			span, args1 := PassFilter{From: f.From, To: f.To}.where(&ids)
			var err error
			if ids, n, err = d.matchIDs(byTime(span), args1); err != nil || n == 0 {
				return "", 0, err
			}
			rest.From, rest.To = time.Time{}, time.Time{}
		}
		parts[best].clear(&rest)
	case f.Type != "" && inTime <= typeInTime:
		return d.matchIDs(byTime(where), args)
	case len(parts) > 1:
		// Many have each part: the smallest one, and of its overflights those that have the others.
		small, least := 0, manyIDs+1
		for i, q := range parts {
			var k int
			if err := d.queryRow(`SELECT COUNT(*) FROM (`+q.ids+` LIMIT ?)`, append(q.args[:len(q.args):len(q.args)], least)...).Scan(&k); err != nil {
				return "", 0, err
			}
			if k < least {
				small, least = i, k
			}
		}
		if least > manyIDs {
			return check() // so many that the first overflights will do
		}
		return d.narrow(f, parts, small)
	case len(parts) == 0:
		return d.matchIDs(where, args)
	}
	if rest == (PassFilter{}) {
		return ids, n, nil
	}
	if n > MaxExactMatches {
		return check()
	}
	return d.matchIDs(rest.where(&ids))
}

// narrow returns the matches of f, starting with the overflights of the part small, at most manyIDs. A part that is
// not much larger is compared by its index, the smaller one first; the rest of the filter is checked with the
// overflights that are left. SQLite, asked for all of it at once, starts with a list of millions.
func (d search) narrow(f PassFilter, parts []quickFilter, small int) (string, int, error) {
	rest := f
	ids, n, err := d.idList(parts[small].ids, parts[small].args)
	if err != nil || n == 0 {
		return "", 0, err
	}
	parts[small].clear(&rest)
	left := append(append([]quickFilter{}, parts[:small]...), parts[small+1:]...)
	for _, reach := range []int{4, lookupCost} {
		for i := 0; i < len(left) && n > fewIDs; {
			var k int
			q := left[i]
			// The "+" keeps SQLite from looking up every pair of name and id.
			both, args := `SELECT id FROM (`+q.ids+`) WHERE +id IN (SELECT value FROM json_each(?))`, append(q.args[:len(q.args):len(q.args)], ids)
			if last := rest; len(left) == 1 && n > MaxExactMatches {
				if q.clear(&last); last == (PassFilter{}) {
					return d.collectIDs(both, args) // read once, and only until there are too many matches
				}
			}
			if err := d.queryRow(`SELECT COUNT(*) FROM (`+q.ids+` LIMIT ?)`, append(q.args[:len(q.args):len(q.args)], reach*n+1)...).Scan(&k); err != nil {
				return "", 0, err
			}
			if k > reach*n {
				i++
				continue
			}
			if ids, n, err = d.idList(both, args); err != nil || n == 0 {
				return "", 0, err
			}
			q.clear(&rest)
			left, i = append(left[:i], left[i+1:]...), 0 // fewer now: others may be too large
		}
	}
	const listed = "SELECT value AS id FROM json_each(?)"
	if rest == (PassFilter{}) {
		return d.collectIDs(listed, []any{ids})
	}
	known := listed
	where, args := rest.where(&known)
	return d.matchIDs(" NOT INDEXED"+where, append([]any{ids}, args...))
}

// idList returns the ids a query selects as a JSON list, and their number.
func (d search) idList(query string, args []any) (ids string, n int, err error) {
	err = d.queryRow(`SELECT '[' || COALESCE(group_concat(id), '') || ']', COUNT(*) FROM (`+query+`)`, args...).Scan(&ids, &n)
	return ids, n, err
}

// matchIDs returns the ids of the matches of a query, divided by commas, and their number, at most
// MaxExactMatches+1 and in no particular order. One text instead of a row per id: with many
// matches handing over the rows would take longer than finding them.
func (d search) matchIDs(where string, args []any) (ids string, n int, err error) {
	return d.collectIDs("SELECT id FROM passes"+where, args)
}

// collectIDs is matchIDs for a whole query of ids.
func (d search) collectIDs(query string, args []any) (ids string, n int, err error) {
	err = d.queryRow(`SELECT COUNT(*), COALESCE(group_concat(id), '') FROM (`+query+` LIMIT ?)`,
		append(args[:len(args):len(args)], MaxExactMatches+1)...).Scan(&n, &ids)
	return ids, n, err
}

// idPage is keyPage for the n matches ids. Few are read and sorted; for more the index of the
// time, which also holds the ids, is walked until the page is full, and only its overflights are read.
func (d search) idPage(ids string, n int, f PassFilter, pg PassPaging) ([]Pass, *PassKey, *PassKey, error) {
	// The time asked for says where in the index to look.
	where, args := PassFilter{From: f.From, To: f.To}.where(&ids)
	var last sql.NullInt64
	if err := d.queryRow(`SELECT MAX(id) FROM passes`).Scan(&last); err != nil {
		return nil, nil, nil, err
	}
	// Reading a row takes about as long as walking over some hundred entries, and the walk to a
	// full page is the shorter the more matches there are.
	walk := n > pg.PerPage && int64(n)*int64(n)*3 > last.Int64
	return d.keyPage(where, args, "+first_ts", walk, pg)
}

func dirSQL(desc bool) string {
	if desc {
		return "DESC"
	}
	return "ASC"
}

func scanPasses(rows *sql.Rows) ([]Pass, error) {
	out := []Pass{}
	for rows.Next() {
		p, err := scanPass(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// keyPage reads one page of the matches in time order after or before a key (neither = from the start)
// and returns the keys of the neighbouring pages. ts is first_ts as the query names it. With walk
// the page is found in the index of the time alone (where must need nothing but the id) and only
// its overflights are read.
func (d search) keyPage(where string, args []any, ts string, walk bool, pg PassPaging) ([]Pass, *PassKey, *PassKey, error) {
	n := pg.PerPage
	k, isAfter := pg.After, true
	if k == nil {
		k, isAfter = pg.Before, false
	}
	if walk {
		ts = "first_ts"
	}
	qdesc := pg.Desc // direction of the query itself; reading backwards flips it
	if k != nil {
		if !isAfter {
			qdesc = !pg.Desc
		}
		// The first_ts bound lets the index limit the range; the id decides among equal times.
		op, eq := ">", ">="
		if qdesc {
			op, eq = "<", "<="
		}
		cond := ts + " " + eq + " ? AND (" + ts + " " + op + " ? OR id " + op + " ?)"
		if where == "" {
			where = " WHERE " + cond
		} else {
			where += " AND " + cond
		}
		args = append(args[:len(args):len(args)], k.TS, k.TS, k.ID)
	}
	dir := dirSQL(qdesc)
	order := ` ORDER BY ` + ts + ` ` + dir + `, id ` + dir
	q := `SELECT ` + passCols + ` FROM passes` + where + order + ` LIMIT ?`
	if walk {
		q = `SELECT ` + passCols + ` FROM passes WHERE id IN (SELECT id FROM passes INDEXED BY passes_first_ts` + where + order + ` LIMIT ?)
			ORDER BY +first_ts ` + dir + `, id ` + dir
	}
	rows, err := d.query(q, append(args[:len(args):len(args)], n+1)...)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	list, err := scanPasses(rows)
	if err != nil {
		return nil, nil, nil, err
	}
	more := len(list) > n
	if more {
		list = list[:n]
	}
	if k != nil && !isAfter { // read backwards: restore the sort order
		for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
			list[i], list[j] = list[j], list[i]
		}
	}
	if len(list) == 0 {
		return list, nil, nil, nil
	}
	first, last := &PassKey{list[0].FirstTS, list[0].ID}, &PassKey{list[len(list)-1].FirstTS, list[len(list)-1].ID}
	var prev, next *PassKey
	switch {
	case k == nil:
		if more {
			next = last
		}
	case isAfter:
		prev = first
		if more {
			next = last
		}
	default:
		next = last
		if more {
			prev = first
		}
	}
	return list, prev, next, nil
}

// ExportPasses calls fn with all matches in time order, ExportBlock rows at a time.
func (d *DB) ExportPasses(ctx context.Context, f PassFilter, desc bool, fn func([]Pass) error) error {
	return search{d, ctx}.export(f, desc, fn)
}

func (d search) export(f PassFilter, desc bool, fn func([]Pass) error) error {
	where, args := f.where(nil)
	page := func(pg PassPaging) ([]Pass, *PassKey, *PassKey, error) {
		return d.keyPage(where, args, "first_ts", false, pg)
	}
	pg := PassPaging{Desc: desc, PerPage: ExportBlock}
	if where != "" {
		var hits []PassKey
		ids, n, err := d.matches(f, desc, &hits)
		if err != nil || n == 0 {
			return err
		}
		if n <= MaxExactMatches {
			page = func(pg PassPaging) ([]Pass, *PassKey, *PassKey, error) { return d.idPage(ids, n, f, pg) }
		} else if !f.OnlyEmergency {
			where = byTime(where)
		}
		if hits != nil {
			var done bool
			if pg.After, done, err = d.exportHits(f, hits, desc, fn); err != nil || done {
				return err
			}
		}
	}
	for {
		list, _, next, err := page(pg)
		if err != nil {
			return err
		}
		if len(list) > 0 {
			if err := fn(list); err != nil {
				return err
			}
		}
		if next == nil {
			return nil
		}
		pg.After = next
	}
}

// exportHits is ExportPasses from the lists of the days, hits being the first matches. If the lists
// cannot be used any more, done is false and last the key after which to go on.
func (d search) exportHits(f PassFilter, hits []PassKey, desc bool, fn func([]Pass) error) (last *PassKey, done bool, err error) {
	for {
		all := len(hits) <= MaxExactMatches
		for len(hits) > 0 {
			block := hits
			if len(block) > ExportBlock {
				block = block[:ExportBlock]
			}
			hits, last = hits[len(block):], &block[len(block)-1]
			rows, err := d.query(`SELECT ` + passCols + ` FROM passes WHERE id IN (` + joinIDs(block) + `) ORDER BY +first_ts ` + dirSQL(desc) + `, id ` + dirSQL(desc))
			if err != nil {
				return nil, false, err
			}
			list, err := scanPasses(rows)
			rows.Close()
			if err != nil {
				return nil, false, err
			}
			if err := fn(list); err != nil {
				return nil, false, err
			}
		}
		if all {
			return nil, true, nil
		}
		var ok bool
		if hits, ok, err = d.listHits(f, last, desc, MaxExactMatches+1); err != nil || !ok {
			return last, false, err
		}
	}
}

// byTime makes a query with the conditions where read the overflights in the order of time.
func byTime(where string) string { return " INDEXED BY passes_first_ts" + where }

// GetPass returns one pass; sql.ErrNoRows when it does not exist.
func (d *DB) GetPass(id int64) (Pass, error) {
	return scanPass(d.SQL.QueryRow(`SELECT `+passCols+` FROM passes WHERE id = ?`, id))
}

// FindPass resolves the mail link (hex + trigger time) to the pass that was active then,
// the same rule the alarm log uses; sql.ErrNoRows when there is none.
func (d *DB) FindPass(hex string, ts time.Time) (Pass, error) {
	t := ts.UnixMilli()
	return scanPass(d.SQL.QueryRow(`SELECT `+passCols+` FROM passes WHERE hex=? AND first_ts<=? AND COALESCE(last_ts,?)>=?
		ORDER BY first_ts DESC LIMIT 1`, strings.ToLower(hex), t, t, t-60000))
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
