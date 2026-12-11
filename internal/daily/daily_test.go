package daily

import (
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/metrics"
)

// India: half an hour off a whole hour, midnight is 18:30 UTC.
var ist = time.FixedZone("IST", 5*3600+1800)

var home = Location{Lat: 50, Lon: 8, OK: true}

func f(v float64) *float64 { return &v }

// ac is an aircraft with a position; seen and seen_pos 0.
func ac(hex string, lat, lon float64) adsb.Aircraft {
	return adsb.Aircraft{Hex: hex, Lat: f(lat), Lon: f(lon), Seen: f(0), SeenPos: f(0)}
}

func mlat(a adsb.Aircraft) adsb.Aircraft { a.MLAT, a.MLATPos = true, true; return a }
func tisb(a adsb.Aircraft) adsb.Aircraft { a.TISB, a.TISBPos = true, true; return a }

func snap(a ...adsb.Aircraft) *adsb.Snapshot { return &adsb.Snapshot{Aircraft: a} }

func newCounter() *Counter { return New(func() *time.Location { return ist }) }

// at returns a time of 11 Dec 2026 in IST.
func at(h, m, s int) time.Time { return time.Date(2026, 12, 11, h, m, s, 0, ist) }

func TestPositionsCountOnlyWhenChanged(t *testing.T) {
	c := newCounter()
	t0 := at(12, 0, 0)
	c.Poll(snap(ac("a00001", 50.1, 8.1), mlat(ac("a00002", 50.2, 8.2)), tisb(ac("a00003", 50.3, 8.3))), t0, home)
	c.Poll(snap(ac("a00001", 50.1, 8.1), mlat(ac("a00002", 50.2, 8.2)), tisb(ac("a00003", 50.3, 8.3))), t0.Add(time.Second), home)
	c.Poll(snap(ac("a00001", 50.11, 8.1), mlat(ac("a00002", 50.2, 8.2)), tisb(ac("a00003", 50.31, 8.3))), t0.Add(2*time.Second), home)
	d := c.Current(t0)
	if d.PosADSB != 2 || d.PosMLAT != 1 {
		t.Errorf("positions ADS-B %d, MLAT %d; want 2, 1", d.PosADSB, d.PosMLAT)
	}
	if d.Aircraft != [Groups]int{NoPos: 1, MLAT: 1, ADSB: 1} {
		t.Errorf("aircraft %v", d.Aircraft)
	}
}

func TestLastPositionKeptAcrossGap(t *testing.T) {
	c := newCounter()
	t0 := at(12, 0, 0)
	c.Poll(snap(ac("a00001", 50.1, 8.1)), t0, home)
	c.Poll(snap(), t0.Add(time.Minute), home) // missing in one request
	c.Poll(snap(ac("a00001", 50.1, 8.1)), t0.Add(2*time.Minute), home)
	if d := c.Current(t0); d.PosADSB != 1 {
		t.Errorf("after a gap of 2 min: %d positions, want 1", d.PosADSB)
	}
	c.Poll(snap(ac("a00001", 50.1, 8.1)), t0.Add(8*time.Minute), home) // forgotten after 5 min
	if d := c.Current(t0); d.PosADSB != 2 {
		t.Errorf("after 6 min: %d positions, want 2", d.PosADSB)
	}
}

func TestGroupRisesNeverFalls(t *testing.T) {
	c := newCounter()
	t0 := at(12, 0, 0)
	steps := []struct {
		a    adsb.Aircraft
		want [Groups]int
	}{
		{adsb.Aircraft{Hex: "a00001", Seen: f(1)}, [Groups]int{1, 0, 0}},
		{mlat(ac("a00001", 50.1, 8.1)), [Groups]int{0, 1, 0}},
		{ac("a00001", 50.2, 8.2), [Groups]int{0, 0, 1}},
		{mlat(ac("a00001", 50.3, 8.3)), [Groups]int{0, 0, 1}},
		{adsb.Aircraft{Hex: "a00001", Seen: f(1)}, [Groups]int{0, 0, 1}},
	}
	for i, s := range steps {
		c.Poll(snap(s.a), t0.Add(time.Duration(i)*time.Second), home)
		if got := c.Current(t0).Aircraft; got != s.want {
			t.Errorf("step %d: %v, want %v", i, got, s.want)
		}
	}
	ch := c.Take()
	want := []Group{NoPos, MLAT, ADSB}
	if len(ch.Hex) != len(want) {
		t.Fatalf("entries %+v", ch.Hex)
	}
	for i, e := range ch.Hex {
		if e.Hex != 0xa00001 || e.Group != want[i] || e.Date != "2026-12-11" {
			t.Errorf("entry %d: %+v", i, e)
		}
	}
	if ch = c.Take(); len(ch.Hex) != 0 || len(ch.Days) != 0 {
		t.Errorf("second Take: %+v", ch)
	}
}

func TestDayChangeHalfHourZone(t *testing.T) {
	c := newCounter()
	before := time.Date(2026, 12, 11, 18, 29, 50, 0, time.UTC) // 23:59:50 IST
	after := before.Add(20 * time.Second)                      // 00:00:10 IST on the 12th
	c.Poll(snap(ac("a00001", 50.1, 8.1)), before, home)
	c.Minute(&metrics.Record{TS: before.Truncate(time.Minute), Values: msgs(100)})
	// Last message 15 s ago, before midnight: not counted on the new day. The
	// position is unchanged: no new position either.
	old := ac("a00001", 50.1, 8.1)
	old.Seen = f(15)
	c.Poll(snap(old, adsb.Aircraft{Hex: "a00002", Seen: f(5)}), after, home)
	// The minute 23:59 arrives after midnight and still belongs to the 11th.
	c.Minute(&metrics.Record{TS: before.Truncate(time.Minute), Values: msgs(50)})
	d := c.Current(after)
	if d.Date != "2026-12-12" || d.Aircraft != [Groups]int{1, 0, 0} || d.PosADSB != 0 || d.Messages != 0 {
		t.Errorf("new day %+v", d)
	}
	ch := c.Take()
	if len(ch.Days) != 2 {
		t.Fatalf("days %+v", ch.Days)
	}
	y := ch.Days[0]
	if y.Date != "2026-12-11" || y.Messages != 9000 || y.Minutes != 2 || y.PosADSB != 1 || y.Aircraft != [Groups]int{0, 0, 1} {
		t.Errorf("day before %+v", y)
	}
	// A request dated on the day before (clock set back) counts on the current day.
	c.Poll(snap(ac("a00003", 50.4, 8.4)), before.Add(5*time.Second), home)
	if ch = c.Take(); len(ch.Hex) != 1 || ch.Hex[0].Date != "2026-12-12" {
		t.Errorf("late aircraft %+v", ch.Hex)
	}
}

func TestDaysNotLostWithoutTake(t *testing.T) {
	c := newCounter()
	for i := 0; i < 3; i++ {
		c.Minute(&metrics.Record{TS: at(12, 0, 0).AddDate(0, 0, i), Values: msgs(1)})
	}
	ch := c.Take()
	if len(ch.Days) != 3 || ch.Days[0].Date != "2026-12-11" || ch.Days[2].Date != "2026-12-13" {
		t.Errorf("days %+v", ch.Days)
	}
}

func TestEarlierDateGoesToCurrentDay(t *testing.T) {
	c := newCounter()
	c.Minute(&metrics.Record{TS: at(12, 0, 0), Values: msgs(1)})
	c.Minute(&metrics.Record{TS: at(12, 0, 0).AddDate(0, 0, -3), Values: msgs(1)}) // clock set back
	if d := c.Current(at(12, 0, 0)); d.Minutes != 2 {
		t.Errorf("minutes %d, want 2", d.Minutes)
	}
}

func msgs(perSec float32) metrics.Values {
	v := metrics.NoValues()
	v[metrics.Msgs] = metrics.Value{Avg: perSec, Min: perSec, Max: perSec}
	return v
}

func TestMinutes(t *testing.T) {
	c := newCounter()
	c.Minute(nil)
	c.Minute(&metrics.Record{TS: at(12, 0, 0), Values: msgs(12.34)})
	c.Minute(&metrics.Record{TS: at(12, 1, 0), Values: msgs(0)})            // receiver up, nothing heard
	c.Minute(&metrics.Record{TS: at(12, 2, 0), Values: metrics.NoValues()}) // no value
	if d := c.Current(at(12, 3, 0)); d.Messages != 740 || d.Minutes != 1 {
		t.Errorf("messages %d, minutes %d; want 740, 1", d.Messages, d.Minutes)
	}
}

func TestRangeAndBands(t *testing.T) {
	c := newCounter()
	t0 := at(12, 0, 0)
	// a00001 flies north from 0.5° (55.6 km) at 0.002° per second (222 m/s).
	for i := 0; i < 3; i++ {
		c.Poll(snap(ac("a00001", 50.5+0.002*float64(i), 8)), t0.Add(time.Duration(i)*time.Second), home)
	}
	// a00002: first at 1° (111 km), then a jump of 100 km in a second: dropped.
	c.Poll(snap(ac("a00002", 51, 8)), t0, home)
	c.Poll(snap(ac("a00002", 51.9, 8)), t0.Add(time.Second), home)
	// a00003: MLAT, never ranged.
	c.Poll(snap(mlat(ac("a00003", 53, 8))), t0, home)
	c.Poll(snap(mlat(ac("a00003", 53.001, 8))), t0.Add(time.Second), home)
	// a00004: 4.5° (500 km), plausible.
	c.Poll(snap(ac("a00004", 54.5, 8)), t0, home)
	c.Poll(snap(ac("a00004", 54.501, 8)), t0.Add(time.Second), home)
	d := c.Current(t0)
	if d.Bands != [NumBands]int64{2, 0, 0, 0, 0, 1} {
		t.Errorf("bands %v", d.Bands)
	}
	if d.RangeM < 500e3 || d.RangeM > 501e3 {
		t.Errorf("range %.0f m", d.RangeM)
	}
	if d.PosADSB != 7 || d.PosMLAT != 2 {
		t.Errorf("positions %d, %d", d.PosADSB, d.PosMLAT)
	}
}

func TestNoRangeWithoutLocation(t *testing.T) {
	c := newCounter()
	t0 := at(12, 0, 0)
	c.Poll(snap(ac("a00001", 50.5, 8)), t0, Location{})
	c.Poll(snap(ac("a00001", 50.501, 8)), t0.Add(time.Second), Location{})
	if d := c.Current(t0); d.RangeM != 0 || d.Bands != [NumBands]int64{} || d.PosADSB != 2 {
		t.Errorf("%+v", d)
	}
}

func TestBand(t *testing.T) {
	for _, c := range []struct {
		m    float64
		want int
	}{{0, 0}, {79_999, 0}, {80_000, 1}, {239_999, 2}, {399_999, 4}, {400_000, 5}, {740_000, 5}} {
		if got := Band(c.m); got != c.want {
			t.Errorf("Band(%.0f) = %d, want %d", c.m, got, c.want)
		}
	}
}

func TestHexID(t *testing.T) {
	for _, c := range []struct {
		in   string
		want uint32
		ok   bool
	}{{"3c6444", 0x3c6444, true}, {"~2b1a0f", 0x12b1a0f, true}, {"3c644", 0, false}, {"zzzzzz", 0, false}, {"", 0, false}, {"~", 0, false}} {
		got, ok := HexID(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("HexID(%q) = %x, %v", c.in, got, ok)
		}
	}
	c := newCounter()
	c.Poll(snap(adsb.Aircraft{Hex: "bad", Seen: f(0)}), at(12, 0, 0), home)
	if d := c.Current(at(12, 0, 0)); d.Aircraft != [Groups]int{} {
		t.Errorf("invalid hex counted: %v", d.Aircraft)
	}
}

func TestRestoreAndReset(t *testing.T) {
	c := newCounter()
	c.Restore(Day{Date: "2026-12-11", Messages: 500, Minutes: 3, PosADSB: 10, Aircraft: [Groups]int{9, 9, 9}},
		map[uint32]Group{0xa00001: MLAT, 0xa00002: NoPos})
	if d := c.Current(at(12, 0, 0)); d.Aircraft != [Groups]int{1, 1, 0} || d.Messages != 500 {
		t.Errorf("restored %+v", d)
	}
	// a00001 rises to ADS-B, a00002 stays: only one new entry.
	c.Poll(snap(ac("a00001", 50.1, 8.1), adsb.Aircraft{Hex: "a00002", Seen: f(0)}), at(12, 0, 0), home)
	d := c.Current(at(12, 0, 0))
	if d.Aircraft != [Groups]int{1, 0, 1} || d.PosADSB != 11 {
		t.Errorf("after poll %+v", d)
	}
	if ch := c.Take(); len(ch.Hex) != 1 || ch.Hex[0].Group != ADSB || len(ch.Days) != 1 {
		t.Errorf("changes %+v", ch)
	}
	c.Reset()
	if d := c.Current(at(12, 0, 0)); d != (Day{Date: "2026-12-11"}) {
		t.Errorf("after reset %+v", d)
	}
	// The position is not new after the reset.
	c.Poll(snap(ac("a00001", 50.1, 8.1)), at(12, 0, 1), home)
	if d := c.Current(at(12, 0, 0)); d.PosADSB != 0 || d.Aircraft != [Groups]int{1, 0, 0} {
		t.Errorf("after reset and poll %+v", d)
	}
	if d := c.Current(at(12, 0, 0).AddDate(0, 0, 1)); d != (Day{Date: "2026-12-12"}) {
		t.Errorf("other day %+v", d)
	}
}
