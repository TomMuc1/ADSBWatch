package store

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"adsbwatch/internal/safe"
)

// What the statistics need of the overflights that began on a day (UTC) is packed into one block
// per day (pass_days, schema 13): columns of the width their largest number needs, not deflated
// (inflating would take longer than reading). Triggers on passes note in pass_dirty every day in which a row was
// written; its block does not count until packNextDay has formed it again. A day without a valid
// block is read from passes, so the result never depends on what is packed.

const (
	dayMS = int64(24 * time.Hour / time.Millisecond)
	// packDayAfter is how long after its end a day is packed: overflights still running then
	// would only have it packed again.
	packDayAfter  = 3 * time.Hour
	dayBlockVer   = 1
	dayBlockFrame = 5 // version and CRC-32
)

// Flags of statRow.
const (
	flagMil = 1 << iota
	flagGov
	flagEmergency
)

// statRow is one overflight as the statistics read it.
type statRow struct {
	id, ts       int64
	hex          int32   // hexes.id
	typ, op      int32   // statTexts.id, -1 = none
	dist, height float64 // NaN = none
	dur          int64   // time in the zone in ms, -1 = none
	flags        uint8
}

// statTexts numbers the types and operators of a query.
type statTexts struct {
	ids  map[string]int32
	list []string
}

func (t *statTexts) id(s string) int32 {
	if s == "" {
		return -1
	}
	n, ok := t.ids[s]
	if !ok {
		if t.ids == nil {
			t.ids = map[string]int32{}
		}
		n, s = int32(len(t.list)), strings.Clone(s) // s may be part of a large text
		t.ids[s], t.list = n, append(t.list, s)
	}
	return n
}

// statBlock is the number of overflights read from passes with one query.
const statBlock = 2000

// statPacked is the columns the statistics need as one text per overflight, the fields divided
// by char(31): few values cross from SQLite to Go (that is what makes the C SQLite slow here).
// Numbers with decimals are printed with 17 digits, which read back exactly. Free text loses
// the two separator characters.
var statPacked = `id || char(31) || COALESCE((SELECT h.id FROM hexes h WHERE h.hex = passes.hex), '') || char(31) || first_ts || char(31) ||
	COALESCE(zone_inside_ms, zone_leave_ts - zone_enter_ts, '') || char(31) ||
	CASE WHEN min_dist_m IS NULL THEN '' ELSE printf('%!.17g', min_dist_m) END || char(31) ||
	CASE WHEN min_height_m IS NULL THEN '' ELSE printf('%!.17g', min_height_m) END || char(31) ||
	COALESCE(emergency,0) || char(31) || ` + statText("COALESCE(einsatz,'')") + ` || char(31) ||
	` + statText(statType) + ` || char(31) || ` + statText("COALESCE(operator,'')")

// statType is what the statistics call a type: its code, like A320, else its name; never the ICAO description of
// the kind of aircraft, like L2J, which stands in for the name where that is not known.
const statType = `CASE WHEN COALESCE(type_code,'') <> '' THEN type_code
	WHEN type_desc GLOB '[A-Z][0-9C][A-Z-]' THEN '' ELSE COALESCE(type_desc,'') END`

func statText(col string) string { return "replace(replace(" + col + ", char(30), ''), char(31), '')" }

// parsePacked takes a row of statPacked apart.
func parsePacked(row string, types, ops *statTexts, r *statRow) error {
	var f [10]string
	n := 0
	for ; n < len(f)-1; n++ {
		i := strings.IndexByte(row, 31)
		if i < 0 {
			break
		}
		f[n], row = row[:i], row[i+1:]
	}
	if f[n] = row; n != len(f)-1 || strings.IndexByte(row, 31) >= 0 {
		return fmt.Errorf("packed row has the wrong number of fields: %q", row)
	}
	var err error
	num := func(s string) int64 {
		v, e := strconv.ParseInt(s, 10, 64)
		if e != nil && err == nil {
			err = e
		}
		return v
	}
	float := func(s string) float64 {
		if s == "" {
			return math.NaN()
		}
		v, e := strconv.ParseFloat(s, 64)
		if e != nil && err == nil {
			err = e
		}
		return v
	}
	*r = statRow{id: num(f[0]), hex: int32(num(f[1])), ts: num(f[2]), dur: -1, dist: float(f[4]), height: float(f[5])}
	if f[3] != "" {
		if r.dur = num(f[3]); r.dur < 0 {
			r.dur = -1
		}
	}
	if IsMil(f[7]) {
		r.flags |= flagMil
	}
	if IsGov(f[7]) {
		r.flags |= flagGov
	}
	if num(f[6]) != 0 {
		r.flags |= flagEmergency
	}
	r.typ, r.op = types.id(f[8]), ops.id(f[9])
	return err
}

// statReader hands the overflights of a span to a function, by time and id.
type statReader struct {
	tx         *sql.Tx // one snapshot for all reads
	types, ops statTexts
	// sum, if set, takes a whole day by its sums (daysums.go) if wantSum says so for its start (ms).
	wantSum func(start int64) bool
	sum     func(start int64, s *daySum)
}

// each calls fn for the overflights that started in [from, to) (ms): packed days from their
// blocks (or handed to sum), everything else from passes.
func (s *statReader) each(from, to int64, fn func(*statRow)) error {
	if from >= to {
		return nil
	}
	rows, err := s.tx.Query(`SELECT day, day IN (SELECT day FROM pass_sums) FROM pass_days
		WHERE day >= ? AND day <= ? AND day NOT IN (SELECT day FROM pass_dirty) ORDER BY day`, floorDay(from), floorDay(to-1))
	if err != nil {
		return err
	}
	var days []dayRead
	for rows.Next() {
		var r dayRead
		if err := rows.Scan(&r.day, &r.sums); err != nil {
			rows.Close()
			return err
		}
		r.sums = r.sums && s.sum != nil && s.wantSum(r.day*dayMS)
		days = append(days, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// The next blocks are read while one is being worked on: the card is slow, not the processor.
	blocks, stop := make(chan dayRead, 4), make(chan struct{})
	defer func() { // the reading ends before the transaction does
		close(stop)
		for range blocks {
		}
	}()
	safe.Go("read packed days", func() {
		defer close(blocks)
		for _, r := range days {
			if r.sums {
				r.err = s.tx.QueryRow(`SELECT data FROM pass_sums WHERE day = ?`, r.day).Scan(&r.data)
				r.sums = frameOK(r.data, daySumsVer)
			}
			if r.err == nil && !r.sums {
				r.err = s.tx.QueryRow(`SELECT data FROM pass_days WHERE day = ?`, r.day).Scan(&r.data)
				if r.err == nil && !frameOK(r.data, dayBlockVer) {
					r.data = nil // damaged: read from passes
				}
			}
			select {
			case blocks <- r:
			case <-stop:
				return
			}
			if r.err != nil {
				return
			}
		}
	})
	at := from // everything before is done
	for r := range blocks {
		if r.err != nil {
			return r.err
		}
		if r.data == nil {
			continue
		}
		start := r.day * dayMS
		var use func()
		if r.sums {
			if x, ok := openDaySum(r.data, &s.types, &s.ops); ok {
				use = func() { s.sum(start, x) }
			}
		} else if b, ok := openDayBlock(r.data, &s.types, &s.ops); ok {
			use = func() { b.each(start, at, to, fn) }
		}
		if use == nil {
			continue
		}
		if err := s.eachStored(at, start, fn); err != nil {
			return err
		}
		use()
		at = start + dayMS
	}
	return s.eachStored(at, to, fn)
}

// dayRead is a block on its way from the database.
type dayRead struct {
	day  int64
	sums bool // data is from pass_sums
	data []byte
	err  error
}

func floorDay(ms int64) int64 {
	d := ms / dayMS
	if ms%dayMS < 0 {
		d--
	}
	return d
}

// eachStored reads the overflights that started in [from, to) from passes, statBlock per query,
// continued after the key of the last one.
func (s *statReader) eachStored(from, to int64, fn func(*statRow)) error {
	if from >= to {
		return nil
	}
	stmt, err := s.tx.Prepare(`SELECT COALESCE(group_concat(r, char(30)), '') FROM (SELECT ` + statPacked + ` AS r FROM passes
		WHERE (first_ts, id) > (?, ?) AND first_ts < ? ORDER BY first_ts, id LIMIT ` + strconv.Itoa(statBlock) + `)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	ts, id := from-1, int64(math.MaxInt64) // the first key that can follow is (from, 0)
	var r statRow
	for {
		var block string
		if err := stmt.QueryRow(ts, id, to).Scan(&block); err != nil {
			return err
		}
		if block == "" {
			return nil
		}
		for block != "" {
			text := block
			if i := strings.IndexByte(block, 30); i >= 0 {
				text, block = block[:i], block[i+1:]
			} else {
				block = ""
			}
			if err := parsePacked(text, &s.types, &s.ops, &r); err != nil {
				return err
			}
			if r.ts < ts || (r.ts == ts && r.id <= id) {
				return fmt.Errorf("overflights out of order at id %d", r.id)
			}
			ts, id = r.ts, r.id
			fn(&r)
		}
	}
}

// packFirst is the number of the newest days packed before all others: the ranges asked for most.
const packFirst = 62

// packNextDay packs a day that has no valid block and ended long enough ago: the newest packFirst
// ones, then the rest, each in the order of time, in which they are read. more says whether another
// one may follow.
func (d *DB) packNextDay(now time.Time) (more bool, err error) {
	tx, err := d.SQL.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var day int64
	err = tx.QueryRow(`SELECT day FROM pass_dirty WHERE day < ?1 ORDER BY day < ?1 - ?2, day LIMIT 1`,
		floorDay(now.Add(-packDayAfter).UnixMilli()), packFirst).Scan(&day)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s := statReader{tx: tx}
	var rows []statRow
	if err := s.eachStored(day*dayMS, (day+1)*dayMS, func(r *statRow) { rows = append(rows, *r) }); err != nil {
		return false, err
	}
	if len(rows) == 0 {
		if _, err = tx.Exec(`DELETE FROM pass_days WHERE day = ?`, day); err == nil {
			_, err = tx.Exec(`DELETE FROM pass_lists WHERE day = ?`, day)
		}
	} else {
		if _, err = tx.Exec(`INSERT OR REPLACE INTO pass_days(day, data) VALUES (?, ?)`, day, sealDayBlock(rows, day*dayMS, s.types.list, s.ops.list)); err == nil {
			err = packList(tx, day)
		}
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM pass_sums WHERE day = ?`, day); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM pass_dirty WHERE day = ?`, day); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// PackDays packs all days that have ended (for tools and tests; the service does it in the
// background).
func (d *DB) PackDays(now time.Time) error {
	if err := d.fillNames(len(fillSteps)); err != nil {
		return err
	}
	for {
		if more, err := d.packNext(now); err != nil || !more {
			return err
		}
	}
}

// packNext does the next step: first the days, then their sums, which so lie together in the file
// after an update; the statistics read all of them in one go. Last come the lists of days packed before
// there were any.
func (d *DB) packNext(now time.Time) (more bool, err error) {
	if more, err = d.packNextDay(now); err != nil || more {
		return more, err
	}
	if more, err = d.sumNextDays(); err != nil || more {
		return more, err
	}
	return d.packNextList()
}

// sealDayBlock packs the rows of the day that starts at start (ms): version, CRC-32 of the rest,
// number of rows, smallest id, the texts, the different altitudes, then the columns.
func sealDayBlock(rows []statRow, start int64, types, ops []string) []byte {
	le := binary.LittleEndian
	b := make([]byte, dayBlockFrame, dayBlockFrame+64+len(rows)*36)
	minID := rows[0].id
	seen := map[float64]bool{}
	for i := range rows {
		minID = min64(minID, rows[i].id)
		if h := rows[i].height; h == h {
			seen[h] = true
		}
	}
	heights := make([]float64, 0, len(seen))
	for h := range seen {
		heights = append(heights, h)
	}
	sort.Float64s(heights)
	b = binary.AppendUvarint(b, uint64(len(rows)))
	b = binary.AppendVarint(b, minID)
	b = appendTexts(appendTexts(b, types), ops)
	b = binary.AppendUvarint(b, uint64(len(heights)))
	for _, h := range heights {
		b = le.AppendUint64(b, math.Float64bits(h))
	}
	v := make([]int64, len(rows))
	column := func(get func(i int) int64) {
		for i := range v {
			v[i] = get(i)
		}
		b = appendColumn(b, v)
	}
	column(func(i int) int64 { // the time since the overflight before
		if i == 0 {
			return rows[0].ts - start
		}
		return rows[i].ts - rows[i-1].ts
	})
	column(func(i int) int64 { return int64(rows[i].hex) })
	column(func(i int) int64 { return int64(rows[i].flags) })
	// Texts, altitudes and times in the zone plus one, 0 = none.
	column(func(i int) int64 { return int64(rows[i].typ) + 1 })
	column(func(i int) int64 { return int64(rows[i].op) + 1 })
	column(func(i int) int64 {
		if rows[i].height != rows[i].height {
			return 0
		}
		return int64(sort.SearchFloat64s(heights, rows[i].height)) + 1
	})
	column(func(i int) int64 { return rows[i].dur + 1 })
	column(func(i int) int64 { return rows[i].id - minID })
	for i := range rows {
		b = le.AppendUint64(b, math.Float64bits(rows[i].dist))
	}
	return sealFrame(b, dayBlockVer)
}

// sealFrame fills in the first dayBlockFrame bytes of b.
func sealFrame(b []byte, version byte) []byte {
	b[0] = version
	binary.LittleEndian.PutUint32(b[1:], crc32.ChecksumIEEE(b[dayBlockFrame:]))
	return b
}

// frameOK checks version and checksum.
func frameOK(b []byte, version byte) bool {
	return len(b) >= dayBlockFrame && b[0] == version &&
		crc32.ChecksumIEEE(b[dayBlockFrame:]) == binary.LittleEndian.Uint32(b[1:])
}

func appendTexts(b []byte, l []string) []byte {
	b = binary.AppendUvarint(b, uint64(len(l)))
	for _, t := range l {
		b = binary.AppendUvarint(b, uint64(len(t)))
		b = append(b, t...)
	}
	return b
}

// dayBlock is an opened block; its columns point into the data read.
type dayBlock struct {
	n                                        int
	minID                                    int64
	types, ops                               []int32   // number of the text in the query, [0] = none
	heights                                  []float64 // [0] = none
	ts, hex, flags, typ, op, height, dur, id numCol
	dist                                     []byte
}

// numCol is a column of numbers of w bytes each.
type numCol struct {
	b []byte
	w int
}

func (c numCol) at(i int) int64 {
	i *= c.w
	switch c.w {
	case 1:
		return int64(c.b[i])
	case 2:
		return int64(uint32(c.b[i]) | uint32(c.b[i+1])<<8)
	case 3:
		return int64(uint32(c.b[i]) | uint32(c.b[i+1])<<8 | uint32(c.b[i+2])<<16)
	}
	var v int64
	for k := c.w - 1; k >= 0; k-- {
		v = v<<8 | int64(c.b[i+k])
	}
	return v
}

// blockReader takes a block apart; bad is set by the first thing that does not fit.
type blockReader struct {
	b   []byte
	bad bool
}

func (r *blockReader) uint() int {
	v, n := binary.Uvarint(r.b)
	if n <= 0 || v > uint64(len(r.b)) { // no count is larger than the bytes it stands for
		r.bad = true
		return 0
	}
	r.b = r.b[n:]
	return int(v)
}

func (r *blockReader) take(n int) []byte {
	if r.bad || n > len(r.b) {
		r.bad = true
		return nil
	}
	c := r.b[:n]
	r.b = r.b[n:]
	return c
}

// width reads the bytes per number of a column.
func (r *blockReader) width() int {
	if w := r.take(1); !r.bad && w[0] >= 1 && w[0] <= 8 {
		return int(w[0])
	}
	r.bad = true
	return 1
}

// texts reads a list of texts as their numbers in the query, [0] = none.
func (r *blockReader) texts(texts *statTexts) []int32 {
	n := r.uint()
	out := append(make([]int32, 0, n+1), -1)
	for i := 0; i < n && !r.bad; i++ {
		out = append(out, texts.id(string(r.take(r.uint()))))
	}
	return out
}

func (r *blockReader) floats(n int) []float64 {
	b := r.take(8 * n)
	if r.bad {
		return nil
	}
	out := make([]float64, n)
	for i := range out {
		out[i] = math.Float64frombits(binary.LittleEndian.Uint64(b[8*i:]))
	}
	return out
}

// openDayBlock takes a block apart whose frame has been checked; ok is false if it is damaged.
func openDayBlock(b []byte, types, ops *statTexts) (*dayBlock, bool) {
	r := blockReader{b: b[dayBlockFrame:]}
	d := &dayBlock{n: r.uint()}
	id, k := binary.Varint(r.b)
	if r.bad || k <= 0 {
		return nil, false
	}
	d.minID, r.b = id, r.b[k:]
	d.types, d.ops = r.texts(types), r.texts(ops)
	d.heights = append([]float64{math.NaN()}, r.floats(r.uint())...)
	for _, c := range []*numCol{&d.ts, &d.hex, &d.flags, &d.typ, &d.op, &d.height, &d.dur, &d.id} {
		r.bad = r.uint() != d.n || r.bad
		c.w = r.width()
		c.b = r.take(d.n * c.w)
	}
	d.dist = r.take(8 * d.n)
	return d, !r.bad && len(r.b) == 0
}

// each calls fn for the rows of the block that start in [from, to); start is that of its day.
func (d *dayBlock) each(start, from, to int64, fn func(*statRow)) {
	r := statRow{ts: start}
	for i := 0; i < d.n; i++ {
		if r.ts += d.ts.at(i); r.ts < from {
			continue
		}
		if r.ts >= to {
			return
		}
		r.hex, r.flags = int32(d.hex.at(i)), uint8(d.flags.at(i))
		r.typ, r.op, r.height = d.types[d.typ.at(i)], d.ops[d.op.at(i)], d.heights[d.height.at(i)]
		r.dur, r.id = d.dur.at(i)-1, d.minID+d.id.at(i)
		r.dist = math.Float64frombits(binary.LittleEndian.Uint64(d.dist[8*i:]))
		fn(&r)
	}
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
