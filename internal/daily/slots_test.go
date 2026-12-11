package daily

import (
	"math"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/geo"
	"adsbwatch/internal/metrics"
)

// collect merges what Take returns over time: the last figures of each day and slot win,
// the groups of the aircraft only rise.
type collected struct {
	days    map[string]Day
	slots   map[int64]Slot
	dayHex  map[string]map[uint32]Group
	slotHex map[int64]map[uint32]Group
}

func newCollected() *collected {
	return &collected{map[string]Day{}, map[int64]Slot{}, map[string]map[uint32]Group{}, map[int64]map[uint32]Group{}}
}

func (k *collected) take(c *Counter) {
	ch := c.Take()
	for _, d := range ch.Days {
		k.days[d.Date] = d
	}
	for _, s := range ch.Slots {
		k.slots[s.TS.Unix()] = s
	}
	for _, e := range ch.Hex {
		if k.dayHex[e.Date] == nil {
			k.dayHex[e.Date] = map[uint32]Group{}
		}
		if e.Group >= k.dayHex[e.Date][e.Hex] {
			k.dayHex[e.Date][e.Hex] = e.Group
		}
	}
	for _, e := range ch.SlotHex {
		ts := e.TS.Unix()
		if k.slotHex[ts] == nil {
			k.slotHex[ts] = map[uint32]Group{}
		}
		if e.Group >= k.slotHex[ts][e.Hex] {
			k.slotHex[ts][e.Hex] = e.Group
		}
	}
}

// Over midnight in a zone half an hour off: the slots of each day add up to the day, also
// with minute values that arrive after the slot or the day is over, and the aircraft of
// its slots, each in its best group, are the aircraft of the day.
func TestSlotsAddUpToTheDay(t *testing.T) {
	c := newCounter()
	k := newCollected()
	start := at(23, 48, 0)
	for i := 0; i <= 20*3; i++ { // every 20 s for 20 min
		now := start.Add(time.Duration(i) * 20 * time.Second)
		step := float64(i) * 0.01
		c.Poll(snap(
			ac("a00001", 50.5+step, 8), // ADS-B, moving away, about 1.1 km per poll
			mlat(ac("a00002", 49.8-step, 8.1)),
			adsb.Aircraft{Hex: "a00003", Seen: f(0)},
		), now, home)
		if now.Second() == 0 && i > 0 { // the minute before arrives after the first poll of the next
			c.Minute(&metrics.Record{TS: now.Add(-time.Minute), Values: msgs(float32(10 + i))})
		}
		if i%7 == 0 {
			k.take(c)
		}
	}
	c.Minute(&metrics.Record{TS: start.Add(20 * time.Minute), Values: msgs(99)})
	k.take(c)

	if len(k.days) != 2 {
		t.Fatalf("days %v", k.days)
	}
	if len(k.slots) != 5 {
		t.Fatalf("%d slots, want 5 (23:45 to 00:05)", len(k.slots))
	}
	for date, d := range k.days {
		var sum Day
		var rangeM float64
		union := map[uint32]Group{}
		for ts, s := range k.slots {
			if s.TS.In(ist).Format(DateFormat) != date {
				continue
			}
			if !s.TS.Equal(time.Unix(ts, 0)) || s.TS.Location() != time.UTC || s.TS.Unix()%300 != 0 {
				t.Errorf("slot start %v", s.TS)
			}
			sum.Messages += s.Messages
			sum.Minutes += s.Minutes
			sum.PosADSB += s.PosADSB
			sum.PosMLAT += s.PosMLAT
			for i, b := range s.Bands {
				sum.Bands[i] += b
			}
			if s.RangeM > rangeM {
				rangeM = s.RangeM
			}
			if s.RangeM > 0 && (s.RangeTS.Before(s.TS) || !s.RangeTS.Before(s.TS.Add(SlotLen))) {
				t.Errorf("slot %v: range taken at %v", s.TS, s.RangeTS)
			}
			for id, g := range k.slotHex[ts] {
				if g > union[id] || union[id] == NoPos {
					union[id] = g
				}
			}
		}
		if sum.Messages != d.Messages || sum.Minutes != d.Minutes || sum.PosADSB != d.PosADSB ||
			sum.PosMLAT != d.PosMLAT || sum.Bands != d.Bands || rangeM != d.RangeM {
			t.Errorf("%s: slots %+v range %.0f, day %+v", date, sum, rangeM, d)
		}
		var groups [Groups]int
		for _, g := range union {
			groups[g]++
		}
		if groups != d.Aircraft || d.Aircraft != [Groups]int{1, 1, 1} {
			t.Errorf("%s: aircraft of the slots %v, of the day %v", date, groups, d.Aircraft)
		}
		if d.PosADSB == 0 || d.RangeM == 0 || d.Minutes == 0 {
			t.Errorf("%s: nothing counted %+v", date, d)
		}
	}
}

// An aircraft counts in the slot of its last message, in every slot it was heard in.
func TestAircraftInTheSlotOfItsLastMessage(t *testing.T) {
	c := newCounter()
	c.Poll(snap(adsb.Aircraft{Hex: "a00001", Seen: f(0)}), at(12, 4, 50), home)
	c.Poll(snap(adsb.Aircraft{Hex: "a00001", Seen: f(0)}, adsb.Aircraft{Hex: "a00002", Seen: f(30)}), at(12, 5, 10), home)
	ch := c.Take()
	if len(ch.Slots) != 2 || ch.Slots[0].Aircraft != [Groups]int{1, 0, 0} || ch.Slots[1].Aircraft != [Groups]int{1, 0, 0} {
		t.Errorf("slots %+v", ch.Slots)
	}
	if len(ch.SlotHex) != 2 || ch.SlotHex[0].Hex != 0xa00001 || ch.SlotHex[1].Hex != 0xa00001 {
		t.Errorf("aircraft %+v", ch.SlotHex)
	}
}

func TestGroupRisesInTheSlot(t *testing.T) {
	c := newCounter()
	c.Poll(snap(adsb.Aircraft{Hex: "a00001", Seen: f(0)}), at(12, 0, 0), home)
	c.Poll(snap(mlat(ac("a00001", 50.1, 8.1))), at(12, 0, 1), home)
	c.Poll(snap(ac("a00001", 50.11, 8.1)), at(12, 0, 2), home)
	c.Poll(snap(mlat(ac("a00001", 50.12, 8.1))), at(12, 0, 3), home)
	ch := c.Take()
	if len(ch.Slots) != 1 || ch.Slots[0].Aircraft != [Groups]int{0, 0, 1} {
		t.Errorf("slots %+v", ch.Slots)
	}
	if len(ch.SlotHex) != 3 || ch.SlotHex[2].Group != ADSB {
		t.Errorf("aircraft %+v", ch.SlotHex)
	}
}

func TestTakeMinute(t *testing.T) {
	c := newCounter()
	c.Poll(snap(ac("a00001", 50.5, 8), mlat(ac("a00002", 49.9, 8))), at(12, 0, 0), home)
	c.Poll(snap(ac("a00001", 50.51, 8), mlat(ac("a00002", 49.91, 8))), at(12, 0, 20), home)
	m, ok := c.TakeMinute(at(12, 0, 0))
	if !ok || m.PosADSB != 2 || m.PosMLAT != 2 {
		t.Fatalf("minute %+v %v", m, ok)
	}
	// Only the second ADS-B position follows one before; due north of the house.
	if m.RangeM < 56000 || m.RangeM > 58000 || m.Dirs[0] != m.RangeM {
		t.Errorf("range %.0f, north %.0f", m.RangeM, m.Dirs[0])
	}
	for i, d := range m.Dirs[1:] {
		if d != 0 {
			t.Errorf("sector %d: %.0f", i+1, d)
		}
	}
	if s := c.Take().Slots; len(s) != 1 || s[0].RangeM != m.RangeM || !s[0].RangeTS.Equal(at(12, 0, 20)) {
		t.Errorf("slot %+v", s)
	}
	if _, ok := c.TakeMinute(at(12, 0, 30)); ok {
		t.Error("taken twice")
	}
	c.Poll(snap(), at(12, 1, 0), home)
	c.Poll(snap(), at(12, 5, 0), home) // 12:01 is too old by now
	if _, ok := c.TakeMinute(at(12, 1, 0)); ok {
		t.Error("an old minute is kept")
	}
	if m, ok := c.TakeMinute(at(12, 5, 0)); !ok || m != (MinuteFigures{}) {
		t.Errorf("a minute polled without aircraft %+v %v", m, ok)
	}
}

func TestRestoreSlotAndReset(t *testing.T) {
	c := newCounter()
	c.Restore(Day{Date: "2026-12-11"}, nil)
	c.RestoreSlot(Slot{TS: at(12, 0, 0), Messages: 100, Minutes: 1, Aircraft: [Groups]int{9, 9, 9}},
		map[uint32]Group{0xa00001: MLAT, 0xa00002: NoPos, 0xa00003: Groups})
	c.Poll(snap(ac("a00001", 50.1, 8.1), adsb.Aircraft{Hex: "a00002", Seen: f(0)}), at(12, 1, 0), home)
	ch := c.Take()
	if len(ch.Slots) != 1 {
		t.Fatalf("slots %+v", ch.Slots)
	}
	s := ch.Slots[0]
	if !s.TS.Equal(at(12, 0, 0)) || s.TS.Location() != time.UTC || s.Messages != 100 || s.Aircraft != [Groups]int{1, 0, 1} {
		t.Errorf("slot %+v", s)
	}
	if len(ch.SlotHex) != 1 || ch.SlotHex[0].Group != ADSB {
		t.Errorf("aircraft %+v", ch.SlotHex)
	}
	if CurrentSlot(at(12, 4, 59)) != s.TS {
		t.Errorf("current slot %v", CurrentSlot(at(12, 4, 59)))
	}
	c.Reset()
	if ch := c.Take(); len(ch.Slots) != 0 || len(ch.SlotHex) != 0 {
		t.Errorf("after reset %+v", ch)
	}
}

// The minute record carries the positions and ranges of the counter: the maximum of the
// minute values is the range of the slot and the day, and what the collector measured is replaced.
func TestApplyPutsCounterFiguresIntoRecord(t *testing.T) {
	c := newCounter()
	c.Poll(snap(ac("a00001", 50.5, 8), mlat(ac("a00002", 49.9, 8))), at(12, 0, 0), home)
	c.Poll(snap(ac("a00001", 50.51, 8), mlat(ac("a00002", 49.91, 8))), at(12, 0, 20), home)
	r := &metrics.Record{TS: at(12, 0, 0), Values: metrics.NoValues()}
	r.Values[metrics.RangeMax] = metrics.Value{Avg: 1, Min: 1, Max: 1} // the collector's own
	r.Values[metrics.RangeDir+5] = metrics.Value{Avg: 9, Min: 9, Max: 9}
	r.Values[metrics.RangeMed] = metrics.Value{Avg: 7, Min: 7, Max: 7}
	c.Apply(r)
	if v := r.Values[metrics.PosADSB]; v.Avg != 2.0/60 || v.Min != v.Avg || v.Max != v.Avg {
		t.Errorf("ADS-B %+v", v)
	}
	if v := r.Values[metrics.PosMLAT]; v.Avg != 2.0/60 {
		t.Errorf("MLAT %+v", v)
	}
	s := c.Take().Slots
	if len(s) != 1 || float64(r.Values[metrics.RangeMax].Max) != float64(float32(s[0].RangeM)) {
		t.Errorf("range %+v, slot %+v", r.Values[metrics.RangeMax], s)
	}
	if r.Values[metrics.RangeDir].Max != r.Values[metrics.RangeMax].Max || r.Values[metrics.RangeDir+5].OK() {
		t.Errorf("directions: north %+v, sector 5 %+v", r.Values[metrics.RangeDir], r.Values[metrics.RangeDir+5])
	}
	// One counted ADS-B position: its distance is the median too; the collector's value is gone.
	if v := r.Values[metrics.RangeMed]; v.Avg != r.Values[metrics.RangeMax].Avg || v.Min != v.Avg || v.Max != v.Avg {
		t.Errorf("median %+v, range %+v", v, r.Values[metrics.RangeMax])
	}
	// A minute nothing was polled in, and no record, stay as they are.
	r2 := &metrics.Record{TS: at(12, 3, 0), Values: metrics.NoValues()}
	r2.Values[metrics.RangeMax] = metrics.Value{Avg: 5, Min: 5, Max: 5}
	c.Apply(r2)
	c.Apply(nil)
	if r2.Values[metrics.RangeMax].Avg != 5 || r2.Values[metrics.PosADSB].OK() {
		t.Errorf("%+v", r2.Values[metrics.RangeMax])
	}
}

// The median of the minute is the middle distance of the counted ADS-B positions (the mean
// of the two middle ones for an even number); without a counted position there is none.
func TestMedianRangeOfTheMinute(t *testing.T) {
	for _, tc := range []struct {
		name string
		lats []float64 // aircraft due north of the house, each flying on by 0.001°
		want []float64 // latitudes whose distances the median is taken from
	}{
		{"odd", []float64{50.5, 51, 51.5}, []float64{51}},
		{"even", []float64{50.5, 51, 51.5, 52}, []float64{51, 51.5}},
		{"none", nil, nil},
	} {
		c := newCounter()
		var first, second []adsb.Aircraft
		for i, lat := range tc.lats {
			hex := "a0000" + string(rune('1'+i))
			first = append(first, ac(hex, lat, 8))
			second = append(second, ac(hex, lat+0.001, 8))
		}
		c.Poll(snap(first...), at(12, 0, 0), home)
		c.Poll(snap(second...), at(12, 0, 1), home)
		r := &metrics.Record{TS: at(12, 0, 0), Values: metrics.NoValues()}
		r.Values[metrics.RangeMed] = metrics.Value{Avg: 7, Min: 7, Max: 7} // stays no value without a position
		c.Apply(r)
		v := r.Values[metrics.RangeMed]
		if tc.want == nil {
			if v.OK() {
				t.Errorf("%s: median %+v, want none", tc.name, v)
			}
			continue
		}
		sum := 0.0
		for _, lat := range tc.want {
			sum += geo.Haversine(50, 8, lat+0.001, 8)
		}
		want := sum / float64(len(tc.want))
		if !v.OK() || math.Abs(float64(v.Avg)-want) > 1 || v.Min != v.Avg || v.Max != v.Avg {
			t.Errorf("%s: median %+v, want %.0f", tc.name, v, want)
		}
	}
}

// Over a window the minute values add up to what the slots hold: messages and positions
// (minute value per second × 60) are those of the slots, there is one source for each.
func TestMinutesAddUpToTheSlots(t *testing.T) {
	c := newCounter()
	t0 := at(12, 0, 0)
	var msgs, adsbPos, mlatPos float64
	for m := 0; m < 12; m++ { // 12 minutes, three slots
		for i := 0; i < 4; i++ {
			ts := t0.Add(time.Duration(m)*time.Minute + time.Duration(i)*15*time.Second)
			lat := 50.5 + 0.001*float64(m*4+i)
			c.Poll(snap(ac("a00001", lat, 8), mlat(ac("a00002", lat, 8.1))), ts, home)
		}
		r := &metrics.Record{TS: t0.Add(time.Duration(m) * time.Minute), Values: metrics.NoValues()}
		r.Values[metrics.Msgs] = metrics.Value{Avg: float32(3 + m), Min: 1, Max: 9}
		c.Apply(r)
		c.Minute(r)
		msgs += float64(r.Values[metrics.Msgs].Avg) * 60
		adsbPos += float64(r.Values[metrics.PosADSB].Avg) * 60
		mlatPos += float64(r.Values[metrics.PosMLAT].Avg) * 60
	}
	var sm, sa, sl int64
	for _, s := range c.Take().Slots {
		sm += s.Messages
		sa += s.PosADSB
		sl += s.PosMLAT
	}
	near := func(a float64, b int64) bool { return math.Abs(a-float64(b)) < 0.5 }
	if !near(msgs, sm) || !near(adsbPos, sa) || !near(mlatPos, sl) || sa != 48 || sl != 48 {
		t.Errorf("minutes: %.0f msgs, %.0f ADS-B, %.0f MLAT; slots: %d, %d, %d", msgs, adsbPos, mlatPos, sm, sa, sl)
	}
}
