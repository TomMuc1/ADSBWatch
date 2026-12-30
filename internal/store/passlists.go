package store

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"adsbwatch/internal/safe"
)

// Which type and callsign each overflight of a day (UTC) has is packed into one block per day
// (pass_lists, schema 15), in the frame of the blocks of pass_days: time, id and the numbers of the
// names in types and callsigns, in the order of time and id. A search for names that many overflights
// have reads these few bytes instead of the overflights. A block counts under the same rule as the one of
// pass_days: not while its day is in pass_dirty.

const listBlockVer = 1

// dayList is an opened block; its columns point into the data read.
type dayList struct {
	n                 int
	minID             int64
	ts, id, typ, call numCol // time since the start of the day, id from minID on, types.id, callsigns.id (0 = none)
}

// packList writes the list of a day from its overflights.
func packList(tx *sql.Tx, day int64) error {
	// One text for all: few values cross from SQLite to Go. A name missing in its table makes the
	// row NULL, which group_concat leaves out.
	var n int
	var text string
	if err := tx.QueryRow(`SELECT COUNT(*), COALESCE(group_concat((first_ts - ?1) || ' ' || id || ' ' || (SELECT t.id FROM types t WHERE t.value = `+typeExpr+`) || ' ' ||
			CASE WHEN callsign IS NULL THEN 0 ELSE (SELECT c.id FROM callsigns c WHERE c.value = callsign) END, ' '), '')
		FROM (SELECT id, first_ts, callsign, type_code, type_desc FROM passes WHERE first_ts >= ?1 AND first_ts < ?2 ORDER BY first_ts, id)`,
		day*dayMS, (day+1)*dayMS).Scan(&n, &text); err != nil {
		return err
	}
	f := strings.Fields(text)
	if len(f) != 4*n {
		return fmt.Errorf("list of day %d: %d numbers for %d overflights", day, len(f), n)
	}
	var cols [4][]int64
	for i, s := range f {
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		cols[i%4] = append(cols[i%4], v)
	}
	ts, ids := cols[0], cols[1]
	minID := int64(0)
	for i, id := range ids {
		if i == 0 {
			minID = id
		} else if ts[i] < ts[i-1] || ts[i] == ts[i-1] && id <= ids[i-1] {
			return fmt.Errorf("overflights out of order at id %d", id)
		}
		minID = min64(minID, id)
	}
	for i := range ids {
		ids[i] -= minID
	}
	b := binary.AppendVarint(make([]byte, dayBlockFrame, dayBlockFrame+32+12*n), minID)
	for _, c := range cols {
		b = appendColumn(b, c)
	}
	_, err := tx.Exec(`INSERT OR REPLACE INTO pass_lists(day, data) VALUES (?, ?)`, day, sealFrame(b, listBlockVer))
	return err
}

// openDayList takes a block apart; ok is false if it is damaged.
func openDayList(b []byte) (l *dayList, ok bool) {
	if !frameOK(b, listBlockVer) {
		return nil, false
	}
	r := blockReader{b: b[dayBlockFrame:]}
	id, k := binary.Varint(r.b)
	if k <= 0 {
		return nil, false
	}
	l, r.b = &dayList{minID: id}, r.b[k:]
	for i, c := range []*numCol{&l.ts, &l.id, &l.typ, &l.call} {
		n := r.uint()
		if i == 0 {
			l.n = n
		}
		r.bad = r.bad || n != l.n
		c.w = r.width()
		c.b = r.take(n * c.w)
	}
	return l, !r.bad && len(r.b) == 0
}

// packNextList forms the list of the newest packed day that has none: the days packed by a version
// before schema 15. more says whether another one may follow.
func (d *DB) packNextList() (more bool, err error) {
	tx, err := d.SQL.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var day int64
	err = tx.QueryRow(`SELECT day FROM pass_days WHERE day NOT IN (SELECT day FROM pass_lists)
		AND day NOT IN (SELECT day FROM pass_dirty) ORDER BY day DESC LIMIT 1`).Scan(&day)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := packList(tx, day); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// maxUnlisted is the number of days without a valid list (today, days just changed, damaged ones) a
// search reads from passes. With more of them, as while the lists are still formed, it does not use the lists.
const maxUnlisted = 10

// listed reports whether the lists can answer f: a type or a callsign, a time or none, nothing else.
func (f PassFilter) listed() bool {
	named := f.Type != "" || f.Callsign != ""
	f.Type, f.Callsign, f.From, f.To = "", "", time.Time{}, time.Time{}
	return named && f == PassFilter{}
}

// listSearch is a search over the lists: names, lists and overflights are read in one snapshot.
type listSearch struct {
	tx           *sql.Tx
	f            PassFilter
	from, to     int64 // the time asked for, ms
	days         []listDay
	types, calls nameSet
}

func (s *listSearch) close() {
	if s != nil {
		s.tx.Rollback()
	}
}

// openLists prepares the search for f, nil if f or the state of the lists does not allow it.
func (d search) openLists(f PassFilter) (*listSearch, error) {
	if !f.listed() || !d.filled(fillTypes) {
		return nil, nil
	}
	tx, err := d.SQL.BeginTx(d.ctx, nil)
	if err != nil {
		return nil, err
	}
	s := &listSearch{tx: tx, f: f, from: math.MinInt64, to: math.MaxInt64}
	if !f.From.IsZero() {
		s.from = f.From.UnixMilli()
	}
	if !f.To.IsZero() {
		s.to = f.To.UnixMilli()
	}
	var ok bool
	if s.days, ok, err = listDays(tx, s.from, s.to); err == nil && ok {
		if s.types, err = namesWith(tx, "types", f.Type); err == nil {
			s.calls, err = namesWith(tx, "callsigns", f.Callsign)
		}
	}
	if err != nil || !ok {
		s.close()
		return nil, err
	}
	return s, nil
}

// listHits is hits of a search of its own.
func (d search) listHits(f PassFilter, after *PassKey, desc bool, limit int) ([]PassKey, bool, error) {
	s, err := d.openLists(f)
	if err != nil || s == nil {
		return nil, false, err
	}
	defer s.close()
	return s.hits(after, desc, limit)
}

// hits returns the first matches in the order of time after a key (nil = from the start), at most
// limit, never nil then. ok is false if too many lists are damaged.
func (s *listSearch) hits(after *PassKey, desc bool, limit int) (hits []PassKey, ok bool, err error) {
	hits = []PassKey{} // not nil: none is an answer, too
	// add takes an overflight with the right names if its time and key fit, too.
	add := func(k PassKey) {
		if k.TS < s.from || k.TS >= s.to {
			return
		}
		if after != nil {
			if desc && (k.TS > after.TS || k.TS == after.TS && k.ID >= after.ID) || !desc && (k.TS < after.TS || k.TS == after.TS && k.ID <= after.ID) {
				return
			}
		}
		hits = append(hits, k)
	}
	todo := make([]listDay, 0, len(s.days)) // in the order asked for, from the day of the key on
	for i := range s.days {
		x := s.days[i]
		if desc {
			x = s.days[len(s.days)-1-i]
		}
		if after == nil || desc && x.day <= floorDay(after.TS) || !desc && x.day >= floorDay(after.TS) {
			todo = append(todo, x)
		}
	}
	blocks, stop := readLists(s.tx, todo)
	defer stop() // the reading ends before the transaction does
	unlisted, fits := 0, []bool(nil)
	for x := range blocks {
		if x.err != nil {
			return nil, false, x.err
		}
		if x.list == nil {
			if unlisted++; unlisted > maxUnlisted {
				return nil, false, nil // many are damaged
			}
			if err := storedHits(s.tx, s.f, x.day, desc, add); err != nil {
				return nil, false, err
			}
		} else {
			l := x.list
			fits = fits[:0]
			for i := 0; i < l.n; i++ {
				fits = append(fits, true)
			}
			l.typ.keep(s.types, fits)
			l.call.keep(s.calls, fits)
			for i := range fits {
				if desc {
					i = l.n - 1 - i
				}
				if fits[i] {
					add(PassKey{x.day*dayMS + l.ts.at(i), l.minID + l.id.at(i)})
				}
			}
		}
		if len(hits) >= limit {
			break
		}
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, true, nil
}

// listRead is the list of a day on its way from the database, nil if it is not valid.
type listRead struct {
	day  int64
	list *dayList
	err  error
}

// readLists reads the lists of days ahead while one is being searched: both take about as long. stop
// ends it and returns once nothing is read any more.
func readLists(tx *sql.Tx, days []listDay) (blocks chan listRead, stop func()) {
	blocks = make(chan listRead, 4)
	quit := make(chan struct{})
	safe.Go("read the lists", func() {
		defer close(blocks)
		for _, x := range days {
			r := listRead{day: x.day}
			if x.listed {
				var data []byte
				if r.err = tx.QueryRow(`SELECT data FROM pass_lists WHERE day = ?`, x.day).Scan(&data); r.err == nil {
					if l, ok := openDayList(data); ok {
						r.list = l
					}
				}
			}
			select {
			case blocks <- r:
			case <-quit:
				return
			}
			if r.err != nil {
				return
			}
		}
	})
	return blocks, func() {
		close(quit)
		for range blocks {
		}
	}
}

// keep clears fits[i] where the number i of the column is not in the set. A loop for each of the usual
// widths: this is most of the work of a search.
func (c numCol) keep(set nameSet, fits []bool) {
	if set == nil {
		return
	}
	switch b := c.b; c.w {
	case 1:
		for i := range fits {
			if v := int(b[i]); v >= len(set) || !set[v] {
				fits[i] = false
			}
		}
	case 2:
		for i := range fits {
			if v := int(b[2*i]) | int(b[2*i+1])<<8; v >= len(set) || !set[v] {
				fits[i] = false
			}
		}
	case 3:
		for i := range fits {
			if v := int(b[3*i]) | int(b[3*i+1])<<8 | int(b[3*i+2])<<16; v >= len(set) || !set[v] {
				fits[i] = false
			}
		}
	default:
		for i := range fits {
			if v := c.at(i); v >= int64(len(set)) || !set[v] {
				fits[i] = false
			}
		}
	}
}

// storedHits calls add for the overflights of a day with the names of f, read from passes.
func storedHits(tx *sql.Tx, f PassFilter, day int64, desc bool, add func(PassKey)) error {
	f.From, f.To = time.UnixMilli(day*dayMS), time.UnixMilli((day+1)*dayMS)
	where, args := f.where(nil)
	rows, err := tx.Query(`SELECT first_ts, id FROM passes`+byTime(where)+` ORDER BY first_ts `+dirSQL(desc)+`, id `+dirSQL(desc), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k PassKey
		if err := rows.Scan(&k.TS, &k.ID); err != nil {
			return err
		}
		add(k)
	}
	return rows.Err()
}

// listDay is a day with overflights; listed says that its list is valid.
type listDay struct {
	day    int64
	listed bool
}

// listDays returns the days with overflights in [from, to) (ms) in the order of time, or false if more
// than maxUnlisted of them have no valid list.
func listDays(tx *sql.Tx, from, to int64) (days []listDay, ok bool, err error) {
	var first, last sql.NullInt64
	for _, q := range []struct {
		fn string
		v  *sql.NullInt64
	}{{"MIN", &first}, {"MAX", &last}} {
		if err := tx.QueryRow(`SELECT `+q.fn+`(first_ts) FROM passes WHERE first_ts >= ? AND first_ts < ?`, from, to).Scan(q.v); err != nil {
			return nil, false, err
		}
	}
	if !first.Valid {
		return nil, true, nil
	}
	var text string
	if err := tx.QueryRow(`SELECT COALESCE(group_concat(day, ' '), '') FROM (SELECT day FROM pass_lists WHERE day >= ? AND day <= ?
		AND day NOT IN (SELECT day FROM pass_dirty) ORDER BY day)`, floorDay(first.Int64), floorDay(last.Int64)).Scan(&text); err != nil {
		return nil, false, err
	}
	// The gaps between the lists are looked up in the index of the time.
	next, unlisted := floorDay(first.Int64), 0 // everything before next is done
	fill := func(end int64) error {
		for next < end {
			var ts sql.NullInt64
			if err := tx.QueryRow(`SELECT MIN(first_ts) FROM passes WHERE first_ts >= ? AND first_ts < ?`, next*dayMS, end*dayMS).Scan(&ts); err != nil {
				return err
			}
			if !ts.Valid {
				break
			}
			if unlisted++; unlisted > maxUnlisted {
				return nil
			}
			days, next = append(days, listDay{floorDay(ts.Int64), false}), floorDay(ts.Int64)+1
		}
		next = end
		return nil
	}
	for _, s := range strings.Fields(text) {
		day, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, false, err
		}
		if err := fill(day); err != nil || unlisted > maxUnlisted {
			return nil, false, err
		}
		days, next = append(days, listDay{day, true}), day+1
	}
	if err := fill(floorDay(last.Int64) + 1); err != nil || unlisted > maxUnlisted {
		return nil, false, err
	}
	return days, true, nil
}

// nameSet says which numbers of a table of names are searched for; nil = all, also none at all (0).
type nameSet []bool

// namesWith returns the names of a table that have the part.
func namesWith(tx *sql.Tx, table, part string) (nameSet, error) {
	if part == "" {
		return nil, nil
	}
	var max int64
	var text string
	if err := tx.QueryRow(`SELECT COALESCE(MAX(id), 0), COALESCE(group_concat(id, ' '), '') FROM `+table+` WHERE lower(value) LIKE ? ESCAPE '\'`,
		like(part)).Scan(&max, &text); err != nil {
		return nil, err
	}
	set := make(nameSet, max+1)
	for _, s := range strings.Fields(text) {
		id, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, err
		}
		set[id] = true
	}
	return set, nil
}

// joinIDs returns the ids of hits, divided by commas.
func joinIDs(hits []PassKey) string {
	b := make([]byte, 0, 8*len(hits))
	for i, k := range hits {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, k.ID, 10)
	}
	return string(b)
}
