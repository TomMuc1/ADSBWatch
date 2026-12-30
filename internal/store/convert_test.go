package store

import (
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
)

// oldMetricsFile writes a metrics.db of version 1.x (schema 3) to path; rows fills it.
func oldMetricsFile(t *testing.T, path string, rows func(d *DB)) {
	t.Helper()
	saved := metricsMigrations
	metricsMigrations = saved[:3]
	d, err := OpenMetrics(path)
	metricsMigrations = saved
	if err != nil {
		t.Fatal(err)
	}
	rows(d)
	d.Close()
}

// oldMetricsDB returns a metrics.db of version 1.x migrated to the current schema, as the
// service finds it after an update: the old tables still full.
func oldMetricsDB(t *testing.T, rows func(d *DB)) *DB {
	t.Helper()
	p := filepath.Join(t.TempDir(), "metrics.db")
	oldMetricsFile(t, p, rows)
	d, err := OpenMetrics(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func exec(t *testing.T, d *DB, q string, args ...any) {
	t.Helper()
	if _, err := d.SQL.Exec(q, args...); err != nil {
		t.Fatal(q, err)
	}
}

func oldValues(set map[metrics.Key]float32) []byte {
	v := metrics.NoValues()
	for k, x := range set {
		v[k] = metrics.Value{Avg: x, Min: x - 1, Max: x + 1}
	}
	return v.Encode()
}

// oldTotals are the sums over all rows of a metrics.db of 1.x that a conversion keeps.
type oldTotals struct {
	msgs, minutes, pa, pm int64
	bands                 [6]int64
}

func (o *oldTotals) add(msgs, minutes, pa, pm int64, bands [6]int64) {
	o.msgs += msgs
	o.minutes += minutes
	o.pa += pa
	o.pm += pm
	for i := range bands {
		o.bands[i] += bands[i]
	}
}

// newTotals sums the converted rows of q60.
func newTotals(t *testing.T, d *DB) (o oldTotals, rows []*figures.Block) {
	t.Helper()
	bs, err := d.ReadBlocks(0, math.MaxInt64, figures.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bs {
		if !b.Old {
			continue
		}
		rows = append(rows, b)
		var bands [6]int64
		for i, bin := range bandBins {
			bands[i] = b.Hist[bin]
		}
		o.add(b.Messages, b.Minutes(), b.PosADSB, b.PosMLAT, bands)
		if len(b.Hist) > 6 {
			t.Fatalf("row %d: hist %v has bins outside the bands", b.TS, b.Hist)
		}
	}
	return o, rows
}

func TestConvertOldFigures(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no time zone data:", err)
	}
	now := time.Date(2026, 12, 17, 10, 20, 0, 0, time.UTC)
	newHour := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC).Unix() // first row of version 2
	slotFrom := time.Date(2026, 11, 16, 8, 35, 0, 0, time.UTC).Unix()
	firstSlotDay := time.Date(2026, 11, 17, 0, 0, 0, 0, loc).Unix() // the first day the slots cover whole
	firstDay := time.Date(2026, 11, 1, 0, 0, 0, 0, loc).Unix()
	var want oldTotals
	wantHex := map[int64]map[uint32]int{} // row start -> hex -> grp

	d := oldMetricsDB(t, func(d *DB) {
		// Days from 1 November to today; those from 17 November on are covered by the slots.
		for day := firstDay; day < now.Unix(); day = nextMidnight(day, loc) {
			date := time.Unix(day, 0).In(loc).Format("2006-01-02")
			n := (day - firstDay) / 86400
			bands := [6]int64{n, 2, 0, 1, 0, n % 3}
			msgs, minutes, pa, pm := 1000+n, 600+n, 50+n, int64(7)
			exec(t, d, `INSERT INTO days VALUES (?,?,?,?,?,1,2,3,?,?,?,?,?,?,?)`, date, msgs, minutes, pa, pm,
				float64(100e3+n), bands[0], bands[1], bands[2], bands[3], bands[4], bands[5])
			exec(t, d, `INSERT INTO day_hex VALUES (?,?,?)`, date, 0x3c0001, 2)
			exec(t, d, `INSERT INTO day_hex VALUES (?,?,?)`, date, 0x3c0002+n, 0)
			if day < firstSlotDay {
				want.add(msgs, minutes, pa, pm, bands)
				wantHex[day] = map[uint32]int{0x3c0001: 2, uint32(0x3c0002 + n): 0}
			}
		}
		// Slots every 5 minutes; one has six minutes (counted twice by the old counter, F3).
		for ts := slotFrom; ts < now.Unix(); ts += 300 {
			k := (ts - slotFrom) / 300
			minutes := int64(5)
			if k%7 == 0 {
				minutes = 3
			}
			if k == 405 { // the sixth minute is the first of the next slot: no minute twice
				minutes = 6
			}
			bands := [6]int64{1, k % 2, 0, 0, 2, 0}
			exec(t, d, `INSERT INTO slots VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, ts, 20+k%5, minutes, 4, 1,
				float64(1000*(k%50)), ts+10, bands[0], bands[1], bands[2], bands[3], bands[4], bands[5])
			if ts >= firstSlotDay && ts < newHour {
				if minutes > 5 {
					minutes = 5
				}
				want.add(20+k%5, minutes, 4, 1, bands)
			}
		}
		// Aircraft in slots: the same hex twice in one hour with different groups.
		h := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).Unix()
		exec(t, d, `INSERT INTO slot_hex VALUES (?,?,?), (?,?,?), (?,?,?)`,
			h, 0x3c0001, 0, h+600, 0x3c0001, 1, h+600, 0x3c0009, 2)
		wantHex[h] = map[uint32]int{0x3c0001: 1, 0x3c0009: 2}
		exec(t, d, `INSERT INTO slot_hex VALUES (?,?,?)`, slotFrom, 0x3c0005, 2)   // day row: dropped
		exec(t, d, `INSERT INTO slot_hex VALUES (?,?,?)`, newHour+60, 0x3c0006, 2) // after cut: dropped

		// Values: an hour long ago, an hour with 5-minute records (and its hourly record,
		// which must be left out), an hour with minutes (and its coarser records).
		ms := func(t time.Time) int64 { return t.UnixMilli() }
		h1 := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
		exec(t, d, `INSERT INTO metrics VALUES (3600, ?, ?)`, ms(h1),
			oldValues(map[metrics.Key]float32{metrics.Aircraft: 10, metrics.Msgs: 99}))
		h2 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		exec(t, d, `INSERT INTO metrics VALUES (3600, ?, ?)`, ms(h2), oldValues(map[metrics.Key]float32{metrics.Aircraft: 50}))
		for i, a := range []float32{4, 6, 8} {
			exec(t, d, `INSERT INTO metrics VALUES (300, ?, ?)`, ms(h2.Add(time.Duration(i)*5*time.Minute)),
				oldValues(map[metrics.Key]float32{metrics.Aircraft: a}))
		}
		h3 := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
		exec(t, d, `INSERT INTO metrics VALUES (3600, ?, ?)`, ms(h3), oldValues(map[metrics.Key]float32{metrics.Aircraft: 50}))
		exec(t, d, `INSERT INTO metrics VALUES (300, ?, ?)`, ms(h3), oldValues(map[metrics.Key]float32{metrics.Aircraft: 50}))
		for i, a := range []float32{1, 2} {
			exec(t, d, `INSERT INTO metrics VALUES (60, ?, ?)`, ms(h3.Add(time.Duration(i)*time.Minute)),
				oldValues(map[metrics.Key]float32{metrics.Aircraft: a, metrics.SysTemp: 40}))
		}
		// A minute after cut: version 2 has it.
		exec(t, d, `INSERT INTO metrics VALUES (60, ?, ?)`, newHour*1000+60000, oldValues(map[metrics.Key]float32{metrics.Aircraft: 1}))
	})
	// The service of version 2 has counted since 09:00 and set its start of counting.
	nb := figures.NewBlock(newHour, figures.Hour)
	nb.Messages = 777
	nb.Aircraft(0x3c0001).Grp = figures.ADSB
	if err := d.WriteBlocks([]*figures.Block{nb}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetCountStart(newHour); err != nil {
		t.Fatal(err)
	}

	res, err := d.ConvertOld(loc, now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Days != 16 || res.Minutes != 2 {
		t.Fatalf("result %+v, want 16 days and 2 minutes", res)
	}

	got, rows := newTotals(t, d)
	if got != want {
		t.Fatalf("sums after conversion\n got  %+v\n want %+v", got, want)
	}
	for _, b := range rows {
		day := b.Span != figures.Hour
		if day && (b.TS < firstDay || b.TS+b.Span > firstSlotDay) || !day && (b.TS < firstSlotDay-3600 || b.TS >= newHour) {
			t.Fatalf("row %v span %d outside its part", time.Unix(b.TS, 0).UTC(), b.Span)
		}
		if day && b.TS != midnight(b.TS, loc) {
			t.Fatalf("day row does not start at midnight: %v", time.Unix(b.TS, 0).In(loc))
		}
		if b.DirHist != nil || b.SingleMsg != 0 {
			t.Fatal("old row with figures it never had")
		}
		if want := wantHex[b.TS]; want != nil {
			if len(b.Ac) != len(want) {
				t.Fatalf("row %v: %d aircraft, want %d", time.Unix(b.TS, 0).UTC(), len(b.Ac), len(want))
			}
			for h, g := range want {
				if a := b.Ac[h]; a == nil || int(a.Grp) != g {
					t.Fatalf("row %v: hex %x %+v, want group %d", time.Unix(b.TS, 0).UTC(), h, a, g)
				}
			}
		}
	}
	if rows[0].Span != 86400 || rows[0].TS != firstDay {
		t.Fatalf("first row %v span %d", time.Unix(rows[0].TS, 0).In(loc), rows[0].Span)
	}

	// Values: the finest resolution of each hour, means kept, derived keys dropped.
	read := func(ts int64) *figures.Block {
		bs, err := d.ReadBlocks(figures.Start(ts, figures.Hour), figures.Start(ts, figures.Hour)+1, figures.Hour)
		if err != nil || len(bs) != 1 {
			// a day row holds the hour
			all, _ := d.ReadBlocks(0, ts+1, figures.Hour)
			return all[len(all)-1]
		}
		return bs[0]
	}
	checkVal := func(name string, v figures.Val, n int64, mean float64) {
		t.Helper()
		if v.N != n || math.Abs(v.Sum/float64(v.N)-mean) > 1e-4 {
			t.Fatalf("%s: %+v, want n %d mean %v", name, v, n, mean)
		}
	}
	day := read(time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC).Unix())
	checkVal("hour record in a day row", day.Vals[metrics.Aircraft], 60, 10)
	if day.Vals[metrics.Msgs].N != 0 {
		t.Fatal("derived value kept")
	}
	checkVal("5-minute records", read(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).Unix()).Vals[metrics.Aircraft], 15, 6)
	h3 := read(time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC).Unix())
	checkVal("minute records", h3.Vals[metrics.Aircraft], 2, 1.5)
	if v := h3.Vals[metrics.Aircraft]; v.Min != 0 || v.Max != 3 {
		t.Fatalf("min/max %+v", v)
	}
	mins, err := d.ReadBlocks(0, math.MaxInt64, figures.Minute)
	if err != nil || len(mins) != 2 || !mins[0].Old || mins[1].Vals[metrics.SysTemp].N != 1 || mins[0].Messages != 0 {
		t.Fatalf("q1 %v %+v", err, mins)
	}

	// The row of version 2 is untouched; the old tables are gone; the start of counting
	// is the older one of the old figures.
	bs, _ := d.ReadBlocks(newHour, newHour+1, figures.Hour)
	if len(bs) != 1 || bs[0].Old || bs[0].Messages != 777 || len(bs[0].Ac) != 1 || bs[0].Ac[0x3c0001].Grp != figures.ADSB {
		t.Fatalf("row of version 2 changed: %+v", bs)
	}
	for _, tb := range oldTables {
		if tableExists(t, d, tb) {
			t.Fatalf("table %s left", tb)
		}
	}
	if cs, _ := d.CountStart(); cs != firstDay || res.CountStart != firstDay {
		t.Fatalf("count start %v (result %d), want %v", time.Unix(cs, 0).In(loc), res.CountStart, time.Unix(firstDay, 0).In(loc))
	}

	// Again: nothing left to do, nothing changes.
	if res, err := d.ConvertOld(loc, now.Add(time.Hour)); err != nil || res.Any() {
		t.Fatalf("second run %+v %v", res, err)
	}
	if again, _ := newTotals(t, d); again != want {
		t.Fatal("second run changed the rows")
	}
}

func TestConvertOldFailureKeepsEverything(t *testing.T) {
	d := oldMetricsDB(t, func(d *DB) {
		exec(t, d, `INSERT INTO days VALUES ('2026-11-01',5,1,1,1,1,1,1,1,0,0,0,0,0,0)`)
		exec(t, d, `INSERT INTO slots VALUES (1800000000,5,1,1,1,1,1,0,0,0,0,0,0)`)
		exec(t, d, `INSERT INTO metrics VALUES (60, 1800000000000, x'01')`)
	})
	exec(t, d, `CREATE TRIGGER fail BEFORE INSERT ON q60_ac BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	exec(t, d, `INSERT INTO day_hex VALUES ('2026-11-01', 1, 2)`)
	if _, err := d.ConvertOld(time.UTC, time.Unix(1800003600, 0)); err == nil {
		t.Fatal("no error")
	}
	for _, tb := range []string{"days", "day_hex", "slots", "metrics"} {
		if n := count(t, d, `SELECT count(*) FROM `+tb); n != 1 {
			t.Fatalf("%s: %d rows, want 1", tb, n)
		}
	}
	for _, tb := range []string{"q60", "q60_ac", "q1", "meta"} {
		if n := count(t, d, `SELECT count(*) FROM `+tb); n != 0 {
			t.Fatalf("%s: %d rows, want 0", tb, n)
		}
	}
}

// In a time zone with half hours the days start at half past: the slots of the first whole
// day all arrive, in an hour row that begins half an hour before that day.
func TestConvertOldHalfHourZone(t *testing.T) {
	loc := time.FixedZone("+0530", 5*3600+1800)
	slotFrom := time.Date(2026, 12, 1, 7, 5, 0, 0, time.UTC).Unix()
	now := time.Date(2026, 12, 3, 12, 10, 0, 0, time.UTC)
	firstWhole := time.Date(2026, 12, 2, 0, 0, 0, 0, loc).Unix() // 1 Dec 18:30 UTC
	var want int64
	d := oldMetricsDB(t, func(d *DB) {
		exec(t, d, `INSERT INTO days VALUES ('2026-12-01',9999,600,1,1,1,1,1,1,0,0,0,0,0,0)`)
		for ts := slotFrom; ts < now.Unix(); ts += 300 {
			exec(t, d, `INSERT INTO slots VALUES (?,3,5,1,0,0,0,1,0,0,0,0,0)`, ts)
			if ts >= firstWhole && ts < figures.Start(now.Unix(), figures.Hour) {
				want += 3
			}
		}
	})
	if _, err := d.ConvertOld(loc, now); err != nil {
		t.Fatal(err)
	}
	got, rows := newTotals(t, d)
	if got.msgs != want+9999 {
		t.Fatalf("messages %d, want %d", got.msgs, want+9999)
	}
	if rows[0].TS != time.Date(2026, 12, 1, 0, 0, 0, 0, loc).Unix() || rows[1].TS != firstWhole-1800 {
		t.Fatalf("rows start %v, %v", time.Unix(rows[0].TS, 0).UTC(), time.Unix(rows[1].TS, 0).UTC())
	}
	if rows[1].Minutes() != 30 {
		t.Fatalf("first hour row %d minutes, want the 30 of the whole day", rows[1].Minutes())
	}
	// The slots begin on the first day: the first slot is the start of counting.
	if cs, _ := d.CountStart(); cs != slotFrom {
		t.Fatalf("count start %v", time.Unix(cs, 0).UTC())
	}
}

// The start of counting set by the service of version 2 gives way to the older one.
func TestConvertOldCountStartFromFirstSlot(t *testing.T) {
	slot := time.Date(2026, 12, 11, 14, 35, 0, 0, time.UTC).Unix()
	d := oldMetricsDB(t, func(d *DB) {
		exec(t, d, `INSERT INTO days VALUES ('2026-12-11',5,1,1,1,1,1,1,1,0,0,0,0,0,0)`)
		exec(t, d, `INSERT INTO slots VALUES (?,5,1,1,1,1,1,0,0,0,0,0,0)`, slot)
	})
	if err := d.SetCountStart(slot + 86400*5); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ConvertOld(time.UTC, time.Unix(slot+86400*5, 0)); err != nil {
		t.Fatal(err)
	}
	if cs, _ := d.CountStart(); cs != slot {
		t.Fatalf("count start %d, want %d", cs, slot)
	}
}

// The service converts the file it finds at the start, and a backup of 1.x put back in its
// place; a failure leaves the file as it was and is reported to the pages.
func TestWriterConvertsOldFigures(t *testing.T) {
	slot := t0.Unix() - t0.Unix()%3600 - 7200
	fill := func(d *DB) {
		exec(t, d, `INSERT INTO slots VALUES (?,5,1,1,1,1,1,0,0,0,0,0,0)`, slot)
		exec(t, d, `INSERT INTO slot_hex VALUES (?,1,2)`, slot)
		// Its day: taken as a whole once the conversion runs on the next day.
		exec(t, d, `INSERT INTO days VALUES (?,5,1,1,1,1,1,1,1,0,0,0,0,0,0)`, time.Unix(slot, 0).UTC().Format("2006-01-02"))
	}
	w, p := newW(t)
	w.Loc = func() *time.Location { return time.UTC }
	mp := MetricsPath(*p)
	oldMetricsFile(t, mp, fill)
	w.OpenMetrics = func(path string) (*DB, error) { // the file is of schema 3: q60_ac comes with the open
		d, err := OpenMetrics(path)
		if err == nil {
			exec(t, d, `CREATE TRIGGER IF NOT EXISTS fail BEFORE INSERT ON q60_ac BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
		}
		return d, err
	}
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if e := w.ConvertError(); e == "" {
		t.Fatal("failure not reported")
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM slots`); n != 1 {
		t.Fatalf("old rows %d", n)
	}
	// Tried again only after an hour.
	exec(t, w.mdb, `DROP TRIGGER fail`)
	w.OpenMetrics = nil
	if err := w.Flush(t0.Add(30 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if w.ConvertError() == "" {
		t.Fatal("tried again too early")
	}
	if err := w.Flush(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if e := w.ConvertError(); e != "" {
		t.Fatal(e)
	}
	if bs, err := w.mdb.ReadBlocks(slot, slot+1, figures.Hour); err != nil || len(bs) != 1 || !bs[0].Old ||
		len(bs[0].Ac) != 1 || bs[0].Ac[1].Grp != figures.ADSB {
		t.Fatalf("converted hour %+v, %v", bs, err)
	}
	if err := w.Flush(t0.Add(time.Hour + time.Minute)); err != nil { // events go with the next write
		t.Fatal(err)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM events WHERE message LIKE '%figures_convert%'`); n != 2 {
		t.Fatalf("%d events", n) // the failure once, then the success
	}
}

// At the start of the service the conversion waits for the first Tick, and the pages answer
// while it runs: neither the state nor a page that wants to write first waits for it.
func TestOpenFilesLeavesConversionToTick(t *testing.T) {
	w, p := newW(t)
	w.Loc = func() *time.Location { return time.UTC }
	slot := t0.Unix() - t0.Unix()%3600 - 7200
	oldMetricsFile(t, MetricsPath(*p), func(d *DB) {
		exec(t, d, `INSERT INTO slots VALUES (?,5,1,1,1,1,1,0,0,0,0,0,0)`, slot)
		exec(t, d, `INSERT INTO slot_hex VALUES (?,1,2)`, slot)
	})
	if err := w.OpenFiles(t0); err != nil {
		t.Fatal(err)
	}
	if ok, err := w.mdb.HasOldTables(); err != nil || !ok {
		t.Fatalf("converted by OpenFiles: %v %v", ok, err)
	}
	if c, _ := w.Work(); !c {
		t.Error("nothing says that the old figures are still to be converted")
	}
	gen := w.Generation()

	// The conversion asks for the time zone first: it hangs there until the test goes on.
	started, goOn := make(chan bool), make(chan bool)
	var once sync.Once
	w.Loc = func() *time.Location {
		once.Do(func() { started <- true; <-goOn })
		return time.UTC
	}
	done := make(chan error, 1)
	go func() { done <- w.Tick(t0.Add(time.Second)) }()
	<-started
	w.FlushOnRead = time.Nanosecond
	w.SystemEvent(t0, "info", "waiting")
	read := make(chan bool)
	go func() {
		w.flushIfPending()
		w.Status()
		if c, _ := w.Work(); !c {
			t.Error("nothing says that the old figures are being converted")
		}
		close(read)
	}()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("a page waits for the conversion")
	}
	close(goOn)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if ok, err := w.mdb.HasOldTables(); err != nil || ok || w.ConvertError() != "" {
		t.Fatalf("not converted by Tick: %v %v %q", ok, err, w.ConvertError())
	}
	if c, _ := w.Work(); c {
		t.Error("still converting")
	}
	if w.Generation() == gen {
		t.Fatal("queries keep what they read before the conversion")
	}
}

// A new metrics.db gets the empty tables of 1.x from its migrations: the first write drops them.
func TestNewMetricsDBHasNoOldTables(t *testing.T) {
	w, _ := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if ok, err := w.mdb.HasOldTables(); err != nil || ok {
		t.Fatalf("old tables left: %v %v", ok, err)
	}
	if w.ConvertError() != "" || evCount(t, w, `{"k":"event.figures_converted"%`) != 0 {
		t.Fatal("empty tables reported as a conversion")
	}
}

// A second conversion (old tables that come back, e.g. from a backup of 1.x) leaves the rows
// that exist alone and adds only what is missing (F8).
func TestConvertOldTwiceKeepsRows(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 20, 0, 0, time.UTC)
	h1 := time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC).Unix()
	d := oldMetricsDB(t, func(d *DB) {
		exec(t, d, `INSERT INTO slots VALUES (?,100,5,1,1,1,1,0,0,0,0,0,0)`, h1)
		exec(t, d, `INSERT INTO slot_hex VALUES (?,1,2)`, h1)
	})
	if _, err := d.ConvertOld(time.UTC, now); err != nil {
		t.Fatal(err)
	}
	// The old tables return with other numbers for the same hour and one more hour.
	if _, err := d.SQL.Exec(oldSchema); err != nil {
		t.Fatal(err)
	}
	exec(t, d, `INSERT INTO slots VALUES (?,999,5,1,1,1,1,0,0,0,0,0,0)`, h1)
	exec(t, d, `INSERT INTO slot_hex VALUES (?,1,0)`, h1)
	exec(t, d, `INSERT INTO slot_hex VALUES (?,2,1)`, h1)
	exec(t, d, `INSERT INTO slots VALUES (?,50,5,1,1,1,1,0,0,0,0,0,0)`, h1+3600)
	res, err := d.ConvertOld(time.UTC, now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Hours != 1 {
		t.Fatalf("converted %d hours, want 1", res.Hours)
	}
	bs, err := d.ReadBlocks(h1, h1+7200, figures.Hour)
	if err != nil || len(bs) != 2 {
		t.Fatalf("%v %d rows", err, len(bs))
	}
	if bs[0].Messages != 100 || bs[1].Messages != 50 {
		t.Fatalf("messages %d and %d, want 100 and 50", bs[0].Messages, bs[1].Messages)
	}
	if a := bs[0].Ac[1]; a == nil || a.Grp != figures.ADSB || bs[0].Ac[2] != nil {
		t.Fatalf("aircraft of the first hour changed: %+v", bs[0].Ac)
	}
}

// A new metrics.db has the tables of 1.x, but nothing in them: nobody is told of a conversion.
func TestNewFileIsNoConversion(t *testing.T) {
	w, _ := newW(t)
	if err := w.OpenFiles(t0); err != nil {
		t.Fatal(err)
	}
	if ok, err := w.mdb.HasOldTables(); err != nil || !ok {
		t.Fatalf("the tables are missing: %v %v", ok, err)
	}
	if c, _ := w.Work(); c {
		t.Error("a conversion is reported for a new file")
	}
}
