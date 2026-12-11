package store

import (
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/daily"
	"adsbwatch/internal/metrics"
)

var dailyHome = daily.Location{Lat: 50, Lon: 8, OK: true}

func dailyAC(hex string, lat, lon float64) adsb.Aircraft {
	z := 0.0
	return adsb.Aircraft{Hex: hex, Lat: &lat, Lon: &lon, Seen: &z, SeenPos: &z}
}

func newDailyCounter() *daily.Counter {
	return daily.New(func() *time.Location { return time.UTC })
}

// dailyW is a writer with a counter whose time is t0 (UTC).
func dailyW(t *testing.T) (*Writer, *daily.Counter) {
	t.Helper()
	w, _ := newW(t)
	c := newDailyCounter()
	w.Daily = c
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	return w, c
}

func countDaily(c *daily.Counter, at time.Time) {
	c.Poll(&adsb.Snapshot{Aircraft: []adsb.Aircraft{dailyAC("3c6444", 50.1, 8.1), dailyAC("3c6445", 50.2, 8.2)}}, at, dailyHome)
	r := &metrics.Record{TS: at.Truncate(time.Minute), Values: metrics.NoValues()}
	r.Values[metrics.Msgs] = metrics.Value{Avg: 10, Min: 10, Max: 10}
	c.Minute(r)
}

func TestMigrationMetricsV1ToV2AddsDays(t *testing.T) {
	p := filepath.Join(t.TempDir(), "metrics.db")
	saved := metricsMigrations
	metricsMigrations = saved[:1]
	d, err := OpenMetrics(p)
	metricsMigrations = saved
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO metrics(res, ts, data) VALUES (60, 1000, x'01')`,
		`INSERT INTO metrics(res, ts, data) VALUES (3600, 3600000, x'02')`,
		`INSERT INTO events(ts, level, message) VALUES (1000, 'info', 'x')`,
	} {
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if v, _ := d.Version(); v != 1 {
		t.Fatalf("setup: version %d", v)
	}
	d.Close()
	saved = metricsMigrations
	metricsMigrations = saved[:2]
	d, err = OpenMetrics(p)
	metricsMigrations = saved
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != 2 {
		t.Fatalf("version %d", v)
	}
	if n, e := count(t, d, `SELECT count(*) FROM metrics`), count(t, d, `SELECT count(*) FROM events`); n != 2 || e != 1 {
		t.Fatalf("kept %d values, %d events", n, e)
	}
	if n := count(t, d, `SELECT count(*) FROM days`) + count(t, d, `SELECT count(*) FROM day_hex`); n != 0 {
		t.Fatalf("new tables not empty: %d", n)
	}
}

func TestDailyWrittenAndRestored(t *testing.T) {
	w, c := dailyW(t)
	countDaily(c, t0)
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	date := t0.UTC().Format(daily.DateFormat)
	var msgs, minutes, posADSB int
	var ac2 int
	if err := w.mdb.SQL.QueryRow(`SELECT messages, minutes, pos_adsb, ac_adsb FROM days WHERE date = ?`, date).
		Scan(&msgs, &minutes, &posADSB, &ac2); err != nil {
		t.Fatal(err)
	}
	if msgs != 600 || minutes != 1 || posADSB != 2 || ac2 != 2 {
		t.Fatalf("row: %d msgs, %d min, %d pos, %d aircraft", msgs, minutes, posADSB, ac2)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM day_hex WHERE date = '`+date+`' AND grp = 2`); n != 2 {
		t.Fatalf("day_hex rows %d", n)
	}
	if err := w.Close(t0.Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}

	// A new run continues the day.
	w2 := NewWriter(w.Path)
	t.Cleanup(w2.recalcWG.Wait)
	c2 := newDailyCounter()
	w2.Daily = c2
	if err := w2.Flush(t0.Add(3 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := w2.RestoreDaily(t0.Add(3 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	cur := c2.Current(t0.Add(3 * time.Minute))
	if cur.Messages != 600 || cur.PosADSB != 2 || cur.Aircraft[daily.ADSB] != 2 || cur.Minutes != 1 {
		t.Fatalf("restored: %+v", cur)
	}
	// An aircraft already counted does not count again; a new one does, and nothing is lowered.
	c2.Poll(&adsb.Snapshot{Aircraft: []adsb.Aircraft{dailyAC("3c6444", 50.3, 8.3), dailyAC("3c6446", 50.4, 8.4)}}, t0.Add(4*time.Minute), dailyHome)
	if err := w2.Flush(t0.Add(5 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w2.mdb, `SELECT count(*) FROM day_hex`); n != 3 {
		t.Fatalf("day_hex rows %d", n)
	}
	if err := w2.mdb.SQL.QueryRow(`SELECT messages, pos_adsb, ac_adsb FROM days WHERE date = ?`, date).Scan(&msgs, &posADSB, &ac2); err != nil {
		t.Fatal(err)
	}
	if msgs != 600 || posADSB != 4 || ac2 != 3 {
		t.Fatalf("row: %d msgs, %d pos, %d aircraft", msgs, posADSB, ac2)
	}
	w2.Close(t0.Add(6 * time.Minute))
}

// A counter that starts from zero (metrics.db was not reachable at the start) never lowers
// what is stored for the day.
func TestDailyNeverLowersStoredDay(t *testing.T) {
	w, c := dailyW(t)
	countDaily(c, t0)
	w.Flush(t0.Add(time.Minute))
	w.Daily = newDailyCounter() // restart without RestoreDaily
	r := &metrics.Record{TS: t0.Truncate(time.Minute).Add(time.Minute), Values: metrics.NoValues()}
	r.Values[metrics.Msgs] = metrics.Value{Avg: 1, Min: 1, Max: 1}
	w.Daily.Minute(r)
	if err := w.Flush(t0.Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	var msgs int
	w.mdb.SQL.QueryRow(`SELECT messages FROM days`).Scan(&msgs)
	if msgs != 600 {
		t.Fatalf("messages %d", msgs)
	}
	w.Close(t0.Add(3 * time.Minute))
}

func TestDailyBuffersWhileMetricsDBFails(t *testing.T) {
	w, c := dailyW(t)
	if _, err := w.mdb.SQL.Exec(`ALTER TABLE days RENAME TO gone`); err != nil {
		t.Fatal(err)
	}
	countDaily(c, t0)
	if err := w.Flush(t0.Add(time.Minute)); err == nil {
		t.Fatal("expected failure")
	}
	if len(w.dayq) != 1 || len(w.hexq) != 2 {
		t.Fatalf("waiting: %d days, %d aircraft", len(w.dayq), len(w.hexq))
	}
	fix, err := OpenMetrics(MetricsPath(w.Path()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fix.SQL.Exec(`ALTER TABLE gone RENAME TO days`); err != nil {
		t.Fatal(err)
	}
	fix.Close()
	if err := w.Flush(t0.Add(time.Minute + RetryEvery)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM days`); n != 1 || len(w.dayq) != 0 || len(w.hexq) != 0 {
		t.Fatalf("rows %d, waiting %d/%d", n, len(w.dayq), len(w.hexq))
	}
	w.Close(t0.Add(time.Hour))
}

func TestDailyHexQueueBounded(t *testing.T) {
	w, _ := newW(t)
	w.Daily = newDailyCounter()
	w.hexq = make([]daily.HexEntry, maxDailyHex)
	w.Daily.Poll(&adsb.Snapshot{Aircraft: []adsb.Aircraft{dailyAC("3c6444", 50.1, 8.1)}}, t0, dailyHome)
	w.takeDaily()
	if len(w.hexq) != maxDailyHex || w.hexq[len(w.hexq)-1].Hex != 0x3c6444 {
		t.Fatalf("queue %d", len(w.hexq))
	}
}

func TestClearMetricsResetsDaily(t *testing.T) {
	w, c := dailyW(t)
	countDaily(c, t0)
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := w.ClearMetrics(t0.Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if cur := c.Current(t0); cur.Messages != 0 || cur.Aircraft != [daily.Groups]int{} {
		t.Fatalf("counter not reset: %+v", cur)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM days`) + count(t, w.mdb, `SELECT count(*) FROM day_hex`); n != 0 {
		t.Fatalf("rows left: %d", n)
	}
	// It counts on from zero and writes again.
	countDaily(c, t0.Add(3*time.Minute))
	if err := w.Flush(t0.Add(4 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM days`); n != 1 {
		t.Fatalf("days %d", n)
	}
	w.Close(t0.Add(time.Hour))
}

func TestReadDaysFileAndQueue(t *testing.T) {
	w, c := dailyW(t)
	countDaily(c, t0) // aircraft 3c6444, 3c6445 (ADS-B)
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// What the counter changes afterwards is read before it is written: a new aircraft and
	// one that only has an MLAT position now (it is ADS-B already, the group stays).
	c.Poll(&adsb.Snapshot{Aircraft: []adsb.Aircraft{dailyAC("3c6446", 50.5, 8.5)}}, t0.Add(2*time.Minute), dailyHome)
	date := t0.UTC().Format(daily.DateFormat)
	res, err := w.ReadDays(date, date)
	if err != nil {
		t.Fatal(err)
	}
	if !res.DBOK || len(res.Days) != 1 || res.Since != date {
		t.Fatalf("%+v", res)
	}
	if res.Days[0].Aircraft[daily.ADSB] != 3 || res.Days[0].PosADSB != 3 || res.Days[0].Messages != 600 {
		t.Fatalf("day %+v", res.Days[0])
	}
	if res.Distinct != [daily.Groups]int{0, 0, 3} {
		t.Fatalf("distinct %v", res.Distinct)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM day_hex`); n != 2 {
		t.Fatalf("reading wrote: %d rows", n)
	}
	// Another day and a range that misses the day.
	if _, err := w.mdb.SQL.Exec(`INSERT INTO days VALUES ('2020-01-01',1,1,1,1,1,1,1,1,0,0,0,0,0,0);
		INSERT INTO day_hex VALUES ('2020-01-01', 4146244, 1), ('2020-01-01', 99, 0)`); err != nil {
		t.Fatal(err)
	}
	res, err = w.ReadDays("2020-01-01", date)
	if err != nil || len(res.Days) != 2 || res.Days[0].Date != "2020-01-01" || res.Since != "2020-01-01" {
		t.Fatalf("%v %+v", err, res)
	}
	// 4146244 = 0x3f4444 is only on the old day; 3c6444.. are ADS-B on the new one.
	if res.Distinct != [daily.Groups]int{1, 1, 3} {
		t.Fatalf("distinct %v", res.Distinct)
	}
	res, _ = w.ReadDays("2021-01-01", "2021-01-02")
	if len(res.Days) != 0 || res.Distinct != [daily.Groups]int{} || res.Since != "2020-01-01" {
		t.Fatalf("empty range: %+v", res)
	}
	w.Close(t0.Add(time.Hour))
}

func TestReadDaysWithoutMetricsDB(t *testing.T) {
	w := NewWriter(func() string { return "/dev/null/nope/a.db" })
	w.Daily = newDailyCounter()
	countDaily(w.Daily, t0)
	date := t0.UTC().Format(daily.DateFormat)
	res, err := w.ReadDays(date, date)
	if err != nil || res.DBOK || len(res.Days) != 1 || res.Distinct[daily.ADSB] != 2 || res.Since != date {
		t.Fatalf("%v %+v", err, res)
	}
}

func TestMigrationMetricsV2ToV3AddsSlots(t *testing.T) {
	p := filepath.Join(t.TempDir(), "metrics.db")
	saved := metricsMigrations
	metricsMigrations = saved[:2]
	d, err := OpenMetrics(p)
	metricsMigrations = saved
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO metrics(res, ts, data) VALUES (60, 1000, x'01')`,
		`INSERT INTO events(ts, level, message) VALUES (1000, 'info', 'x')`,
		`INSERT INTO days VALUES ('2026-12-01',5,1,1,1,1,1,1,1,0,0,0,0,0,0)`,
		`INSERT INTO day_hex VALUES ('2026-12-01', 4146244, 2)`,
	} {
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	d.Close()
	d, err = OpenMetrics(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != MetricsSchemaVersion() || v != 3 {
		t.Fatalf("version %d", v)
	}
	if n := count(t, d, `SELECT count(*) FROM metrics`) + count(t, d, `SELECT count(*) FROM events`) +
		count(t, d, `SELECT count(*) FROM days`) + count(t, d, `SELECT count(*) FROM day_hex`); n != 4 {
		t.Fatalf("kept %d rows of 4", n)
	}
	if n := count(t, d, `SELECT count(*) FROM slots`) + count(t, d, `SELECT count(*) FROM slot_hex`); n != 0 {
		t.Fatalf("new tables not empty: %d", n)
	}
}

func TestSlotsWrittenRestoredAndNeverLowered(t *testing.T) {
	w, c := dailyW(t)
	countDaily(c, t0)
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	ts := daily.CurrentSlot(t0).Unix()
	var msgs, minutes, pos int
	var rng float64
	var rts int64
	if err := w.mdb.SQL.QueryRow(`SELECT messages, minutes, pos_adsb, range_m, range_ts FROM slots WHERE ts = ?`, ts).
		Scan(&msgs, &minutes, &pos, &rng, &rts); err != nil {
		t.Fatal(err)
	}
	_ = rng
	_ = rts
	if msgs != 600 || minutes != 1 || pos != 2 {
		t.Fatalf("row: %d msgs, %d min, %d pos, range %v at %d", msgs, minutes, pos, rng, rts)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM slot_hex WHERE grp = 2`); n != 2 {
		t.Fatalf("slot_hex rows %d", n)
	}
	w.Close(t0.Add(2 * time.Minute))

	w2 := NewWriter(w.Path)
	t.Cleanup(w2.recalcWG.Wait)
	w2.Daily = newDailyCounter()
	if err := w2.Flush(t0.Add(3 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	// t0 is 200 s into its slot: the restore and the poll below stay in it.
	if err := w2.RestoreDaily(t0.Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// The aircraft are known again: only the new one counts, the old row is not lowered.
	w2.Daily.Poll(&adsb.Snapshot{Aircraft: []adsb.Aircraft{dailyAC("3c6444", 50.3, 8.3), dailyAC("3c6446", 50.4, 8.4)}}, t0.Add(40*time.Second), dailyHome)
	if err := w2.Flush(t0.Add(5 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w2.mdb, `SELECT count(*) FROM slot_hex`); n != 3 {
		t.Fatalf("slot_hex rows %d", n)
	}
	if err := w2.mdb.SQL.QueryRow(`SELECT messages, pos_adsb FROM slots WHERE ts = ?`, ts).Scan(&msgs, &pos); err != nil {
		t.Fatal(err)
	}
	if msgs != 600 || pos != 4 {
		t.Fatalf("row: %d msgs, %d pos", msgs, pos)
	}
	w2.Close(t0.Add(6 * time.Minute))
}

func TestSlotsKeptFor31DaysAndClearedWithMetrics(t *testing.T) {
	w, c := dailyW(t)
	countDaily(c, t0)
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	old := t0.Add(-keepSlots - time.Hour).Unix()
	if _, err := w.mdb.SQL.Exec(`INSERT INTO slots VALUES (?,1,1,1,1,1,?,0,0,0,0,0,0); INSERT INTO slot_hex VALUES (?,5,1)`, old, old, old); err != nil {
		t.Fatal(err)
	}
	maintain(t, w, t0.Add(time.Hour))
	if n := count(t, w.mdb, `SELECT count(*) FROM slots`); n != 1 {
		t.Fatalf("slots %d", n)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM slot_hex`); n != 2 {
		t.Fatalf("slot_hex %d", n)
	}
	if err := w.ClearMetrics(t0.Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM slots`) + count(t, w.mdb, `SELECT count(*) FROM slot_hex`); n != 0 {
		t.Fatalf("rows left: %d", n)
	}
	w.Close(t0.Add(3 * time.Hour))
}

// range_ts follows the larger range_m and is never moved by a smaller one.
func TestSlotRangeTimeFollowsLargerRange(t *testing.T) {
	w, _ := dailyW(t)
	ts := time.Unix(1_700_000_100, 0).UTC().Truncate(daily.SlotLen)
	put := func(rng float64, at time.Time) {
		w.slotq = map[int64]daily.Slot{ts.Unix(): {TS: ts, RangeM: rng, RangeTS: at}}
		tx, err := w.mdb.SQL.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := w.writeSlotsTx(tx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	put(100, ts.Add(10*time.Second))
	put(300, ts.Add(20*time.Second))
	put(200, ts.Add(30*time.Second))
	var rng float64
	var rts int64
	if err := w.mdb.SQL.QueryRow(`SELECT range_m, range_ts FROM slots WHERE ts = ?`, ts.Unix()).Scan(&rng, &rts); err != nil {
		t.Fatal(err)
	}
	if rng != 300 || rts != ts.Add(20*time.Second).Unix() {
		t.Fatalf("range %v at %d", rng, rts)
	}
	w.Close(t0.Add(time.Hour))
}

func TestReadWindowFileAndQueue(t *testing.T) {
	w, c := dailyW(t)
	base := daily.CurrentSlot(t0).Unix() - 10*300 // ten slots before the running one
	ins := func(ts int64, msgs, mins, pa, pm int, rng float64, b0 int, hex ...[2]int) {
		if _, err := w.mdb.SQL.Exec(`INSERT INTO slots VALUES (?,?,?,?,?,?,?,?,0,0,0,0,0)`, ts, msgs, mins, pa, pm, rng, ts+7, b0); err != nil {
			t.Fatal(err)
		}
		for _, h := range hex {
			if _, err := w.mdb.SQL.Exec(`INSERT INTO slot_hex VALUES (?,?,?)`, ts, h[0], h[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	ins(base, 100, 5, 10, 1, 50000, 3, [2]int{1, 0}, [2]int{2, 2})     // before the window
	ins(base+300, 200, 5, 20, 2, 80000, 4, [2]int{1, 0}, [2]int{3, 1}) // in
	ins(base+600, 300, 4, 30, 3, 70000, 5, [2]int{1, 2}, [2]int{3, 1}) // in; 1 is ADS-B here
	from := time.Unix(base+300, 0)
	res, err := w.ReadWindow(from, time.Unix(base+600, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.Slots != 2 || res.Messages != 500 || res.Minutes != 9 || res.PosADSB != 50 || res.PosMLAT != 5 ||
		res.Bands[0] != 9 || res.RangeM != 80000 || res.RangeTS.Unix() != base+300+7 {
		t.Fatalf("%+v", res)
	}
	if res.Distinct != [daily.Groups]int{0, 1, 1} { // 3 is MLAT, 1 best ADS-B; 2 is outside
		t.Fatalf("distinct %v", res.Distinct)
	}
	if res.Since.Unix() != base {
		t.Fatalf("since %v", res.Since)
	}
	// The running slot is only in the counter: it is read from there, and nothing is written.
	countDaily(c, t0)
	res, err = w.ReadWindow(from, t0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Slots != 3 || res.Messages != 1100 || res.Distinct != [daily.Groups]int{0, 1, 3} {
		t.Fatalf("with queue: %+v", res)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM slots`); n != 3 {
		t.Fatalf("reading wrote: %d slots", n)
	}
	// Without a file only the queue answers.
	w.mdb = nil
	res, err = w.ReadWindow(from, t0)
	if err != nil || res.DBOK || res.Slots != 1 || res.Messages != 600 {
		t.Fatalf("no file: %v %+v", err, res)
	}
}
