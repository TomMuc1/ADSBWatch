package store

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
)

// figHour is the start of an hour near t0, UTC seconds.
var figHour = figures.Start(t0.Unix(), figures.Hour)

// figBlock returns an hour block with every quantity set.
func figBlock(ts int64) *figures.Block {
	b := figures.NewBlock(ts, figures.Hour)
	b.SetMinute(ts)
	b.SetMinute(ts + 59*60)
	b.Messages, b.PosADSB, b.PosMLAT = 1000, 40, 5
	b.Range(123_000, 7, ts+100)
	b.Range(3_000, 0, ts+200)
	b.SingleMsg, b.SinglePos = 2, 3
	b.Vals[metrics.Noise].Take(-30)
	a := b.Aircraft(0x3c6444)
	a.Grp, a.Messages, a.PosADSB, a.PosMLAT, a.MaxDistM = figures.ADSB, 500, 40, 0, 123_000
	a.First, a.Last = ts+10, ts+900
	n := b.Aircraft(1<<24 | 0x000abc) // no position
	n.Messages, n.First, n.Last = 1, ts+5, ts+5
	return b
}

func TestMigrationMetricsV3ToV4AddsCoreTables(t *testing.T) {
	p := filepath.Join(t.TempDir(), "metrics.db")
	saved := metricsMigrations
	metricsMigrations = saved[:3]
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
		`INSERT INTO slots VALUES (1800000000,5,1,1,1,1,1,0,0,0,0,0,0)`,
		`INSERT INTO slot_hex VALUES (1800000000, 4146244, 2)`,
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
	if v, _ := d.Version(); v != MetricsSchemaVersion() || v != 6 {
		t.Fatalf("version %d", v)
	}
	// The old tables stay until their conversion (core part 3).
	for _, tb := range []string{"metrics", "events", "days", "day_hex", "slots", "slot_hex"} {
		if n := count(t, d, `SELECT count(*) FROM `+tb); n != 1 {
			t.Fatalf("%s: %d rows, want 1", tb, n)
		}
	}
	for _, tb := range []string{"q60", "q60_ac", "q1", "meta", "qd", "qd_ac"} {
		if n := count(t, d, `SELECT count(*) FROM `+tb); n != 0 {
			t.Fatalf("%s: %d rows, want 0", tb, n)
		}
	}
}

// Schema 4 to 5 of metrics.db: the table of the extremes per hour comes, everything else stays.
func TestMigrationMetricsV4ToV5(t *testing.T) {
	p := filepath.Join(t.TempDir(), MetricsFileName)
	saved := metricsMigrations
	metricsMigrations = saved[:4]
	d, err := OpenMetrics(p)
	metricsMigrations = saved
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL.Exec(`INSERT INTO q1(ts, span_s, old, messages, pos_adsb, pos_mlat) VALUES (60, 60, 0, 7, 1, 0)`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if d, err = OpenMetrics(p); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != 6 || count(t, d, `SELECT messages FROM q1 WHERE ts = 60`) != 7 || count(t, d, `SELECT COUNT(*) FROM q1_ext`) != 0 {
		t.Fatalf("version %d", v)
	}
}

func openFig(t *testing.T) *DB {
	t.Helper()
	d, err := OpenMetrics(filepath.Join(t.TempDir(), "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func TestBlocksWrittenAndReadBack(t *testing.T) {
	d := openFig(t)
	b := figBlock(figHour)
	m := figures.NewBlock(figHour, figures.Minute)
	m.SetMinute(figHour)
	m.Messages = 17
	m.Vals[metrics.Msgs].Take(0.3)
	if err := d.WriteBlocks([]*figures.Block{b, m}); err != nil {
		t.Fatal(err)
	}
	got, err := d.ReadBlocks(figHour, figHour+figures.Hour, figures.Hour)
	if err != nil || len(got) != 1 {
		t.Fatal(len(got), err)
	}
	g := got[0]
	if g.Old || g.Span != figures.Hour || g.Minutes() != 2 || !g.Mask.Has(59) || g.Messages != 1000 ||
		g.PosADSB != 40 || g.PosMLAT != 5 || g.Hist[24] != 1 || g.Hist[0] != 1 || g.RangeMaxM != 123_000 ||
		g.RangeMaxTS != figHour+100 || g.DirHist[figures.DirBin(7, 12)] != 1 || g.SingleMsg != 2 ||
		g.SinglePos != 3 || g.Vals[metrics.Noise].N != 1 {
		t.Fatalf("hour %+v", g)
	}
	if a := g.Ac[0x3c6444]; a == nil || *a != *b.Ac[0x3c6444] {
		t.Fatalf("aircraft %+v", a)
	}
	n := g.Ac[1<<24|0xabc]
	if n == nil || n.Messages != 1 ||
		!math.IsNaN(n.MaxDistM) || n.First != figHour+5 {
		t.Fatalf("aircraft without values %+v", n)
	}
	mins, err := d.ReadBlocks(figHour, figHour+60, figures.Minute)
	if err != nil || len(mins) != 1 || mins[0].Messages != 17 || mins[0].Minutes() != 1 || len(mins[0].Ac) != 0 ||
		mins[0].Vals[metrics.Msgs].Sum != float64(float32(0.3)) || !math.IsNaN(mins[0].RangeMaxM) {
		t.Fatalf("minute %v %+v", err, mins)
	}
}

func TestBlockRewriteReplacesWholeRow(t *testing.T) {
	d := openFig(t)
	b := figBlock(figHour)
	if err := d.WriteBlocks([]*figures.Block{b}); err != nil {
		t.Fatal(err)
	}
	// After a restart the counter continues with the loaded block and writes it again:
	// counted once, the aircraft that left the block is gone.
	open, err := (&Writer{mdb: d}).LoadOpen(time.Unix(figHour+1800, 0))
	if err != nil || len(open) != 1 {
		t.Fatal(len(open), err)
	}
	c := open[0]
	c.Messages += 10
	delete(c.Ac, 1<<24|0xabc)
	if err := d.WriteBlocks([]*figures.Block{c}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, d, `SELECT messages FROM q60`); n != 1010 {
		t.Fatalf("messages %d", n)
	}
	if got, err := d.ReadBlocks(figHour, figHour+1, figures.Hour); err != nil || len(got[0].Ac) != 1 {
		t.Fatalf("aircraft %+v, %v", got, err)
	}
	c.Ac = nil
	if err := d.WriteBlocks([]*figures.Block{c}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, d, `SELECT count(*) FROM q60_ac`); n != 0 {
		t.Fatalf("an hour without aircraft has %d rows of them", n)
	}
	if open, _ := (&Writer{mdb: d}).LoadOpen(time.Unix(figHour+figures.Hour, 0)); len(open) != 0 {
		t.Fatal("next hour loaded the previous one")
	}
}

func TestOldRowsKeepOnlyWhatTheyHad(t *testing.T) {
	d := openFig(t)
	day := figures.NewBlock(figHour, 86400)
	day.Old = true
	for i := 0; i < 1000; i++ {
		day.Mask.Set(i)
	}
	day.Messages = 99
	day.Hist[16] = 4 // band 80–160 km
	day.SingleMsg = 5
	day.DirHist[figures.DirBin(1, 1)] = 1
	a := day.Aircraft(0x3c6444)
	a.Grp, a.Messages = figures.MLAT, 7
	if err := d.WriteBlocks([]*figures.Block{day}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, d, `SELECT count(*) FROM q60 WHERE dir_hist IS NULL AND single_msg IS NULL AND single_pos IS NULL`); n != 1 {
		t.Fatal("old row stores quantities it never had")
	}
	got, err := d.ReadBlocks(figHour, figHour+1, figures.Hour)
	if err != nil || len(got) != 1 || !got[0].Old || got[0].Span != 86400 || got[0].Minutes() != 1000 ||
		got[0].Hist[16] != 4 || got[0].DirHist != nil || got[0].Ac[0x3c6444].Grp != figures.MLAT {
		t.Fatalf("%v %+v", err, got)
	}
}

func TestCountStartNeverMoves(t *testing.T) {
	d := openFig(t)
	if v, err := d.CountStart(); err != nil || v != 0 {
		t.Fatal(v, err)
	}
	if err := d.SetCountStart(100); err != nil {
		t.Fatal(err)
	}
	if err := d.SetCountStart(50); err != nil {
		t.Fatal(err)
	}
	if v, _ := d.CountStart(); v != 100 {
		t.Fatalf("count start %d", v)
	}
}

func TestWriterBlocksWaitWrittenAndKept31Days(t *testing.T) {
	w, _ := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	b := figBlock(figHour)
	w.AddBlocks([]*figures.Block{b})
	b.Messages = 1 // the counter goes on; the queue holds its own copy
	got, ok, err := w.ReadBlocks(figHour, figHour+1, figures.Hour)
	if err != nil || !ok || len(got) != 1 || got[0].Messages != 1000 {
		t.Fatalf("waiting: %v %v %+v", ok, err, got)
	}
	old := figures.Start(t0.Add(-figures.KeepMinutes-time.Hour).Unix(), figures.Minute)
	for _, ts := range []int64{old, figHour} {
		m := figures.NewBlock(ts, figures.Minute)
		m.Messages = 3
		w.AddBlocks([]*figures.Block{m})
	}
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM q60`) + count(t, w.mdb, `SELECT count(*) FROM q1`); n != 3 {
		t.Fatalf("written %d rows of 3", n)
	}
	// a waiting block replaces the stored one of its period
	b.Messages = 2000
	w.AddBlocks([]*figures.Block{b})
	if got, _, _ := w.ReadBlocks(figHour, figHour+1, figures.Hour); len(got) != 1 || got[0].Messages != 2000 {
		t.Fatalf("overlay %+v", got)
	}
	if open, err := w.LoadOpen(time.Unix(figHour+30, 0)); err != nil || len(open) != 2 {
		t.Fatalf("open %d %v", len(open), err)
	}
	if _, err := w.Maintain(t0); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM q1`); n != 1 {
		t.Fatalf("q1 rows after maintenance %d, want 1", n)
	}
	if n := count(t, w.mdb, `SELECT count(*) FROM q60`); n != 1 {
		t.Fatal("q60 must be kept")
	}
}

func TestWriterBlocksBounded(t *testing.T) {
	w := NewWriter(func() string { return "/dev/null/nope/a.db" })
	for i := 0; i < maxBlocks+10; i++ {
		w.AddBlocks([]*figures.Block{figures.NewBlock(int64(i)*60, figures.Minute)})
	}
	bs, ok, err := w.ReadBlocks(0, 1<<40, figures.Minute)
	if err != nil || ok || len(bs) != maxBlocks || bs[0].TS != 600 {
		t.Fatalf("%v %v %d first %d", ok, err, len(bs), bs[0].TS)
	}
}

func TestWriterCountStart(t *testing.T) {
	w, _ := newW(t)
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	w.StartCounting(time.Unix(figHour+5, 0))
	w.AddBlocks([]*figures.Block{figBlock(figHour)})
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if v, _ := w.mdb.CountStart(); v != figHour+5 {
		t.Fatalf("count start %d", v)
	}
	// A later start does not move it.
	w.StartCounting(time.Unix(figHour+500, 0))
	w.AddBlocks([]*figures.Block{figBlock(figHour)})
	if err := w.Flush(t0); err != nil {
		t.Fatal(err)
	}
	if v, _ := w.mdb.CountStart(); v != figHour+5 {
		t.Fatalf("count start moved to %d", v)
	}
}

func TestReadNeededLeavesOutUnwantedParts(t *testing.T) {
	d := openFig(t)
	if err := d.WriteBlocks([]*figures.Block{figBlock(figHour)}); err != nil {
		t.Fatal(err)
	}
	get := func(need Need) *figures.Block {
		t.Helper()
		bs, err := d.ReadNeeded(figHour, figHour+1, figures.Hour, need)
		if err != nil || len(bs) != 1 {
			t.Fatal(len(bs), err)
		}
		return bs[0]
	}
	all := get(NeedAll)
	if len(all.Hist) == 0 || len(all.DirHist) == 0 || all.Vals[metrics.Noise].N != 1 || len(all.Ac) != 2 || all.SingleMsg != 2 {
		t.Fatalf("all %+v", all)
	}
	for _, c := range []struct {
		need                     Need
		hist, dir, vals, ac, one bool
	}{
		{0, false, false, false, false, false},
		{NeedHist, true, false, false, false, false},
		{NeedDir, false, true, false, false, true},
		{NeedVals, false, false, true, false, false},
		{NeedAc, false, false, false, true, false},
	} {
		g := get(c.need)
		if (len(g.Hist) > 0) != c.hist || (len(g.DirHist) > 0) != c.dir || (g.Vals[metrics.Noise].N > 0) != c.vals ||
			(len(g.Ac) > 0) != c.ac || (g.SingleMsg != 0) != c.one {
			t.Fatalf("need %d: %+v", c.need, g)
		}
		// What is always read.
		if g.Messages != 1000 || g.PosADSB != 40 || g.Minutes() != 2 || g.RangeMaxM != 123_000 {
			t.Fatalf("need %d: base %+v", c.need, g)
		}
	}
}

// A damaged block of aircraft costs only the aircraft of its hour.
func TestDamagedAircraftBlockIsLeftOut(t *testing.T) {
	d := openFig(t)
	if err := d.WriteBlocks([]*figures.Block{figBlock(figHour), figBlock(figHour + 3600)}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL.Exec(`UPDATE q60_ac SET data = x'0102030405060708' WHERE ts = ?`, figHour); err != nil {
		t.Fatal(err)
	}
	got, err := d.ReadBlocks(figHour, figHour+7200, figures.Hour)
	if err != nil || len(got) != 2 || len(got[0].Ac) != 0 || got[0].Messages != 1000 || len(got[1].Ac) != 2 {
		t.Fatalf("%+v, %v", got, err)
	}
}
