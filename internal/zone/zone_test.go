package zone

import (
	"math"
	"os"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/geo"
	"adsbwatch/internal/record"
	"adsbwatch/internal/tracker"
)

const hLat, hLon = 50.0, 8.0

func params() Params {
	return Params{HouseLat: hLat, HouseLon: hLon,
		RadiusM: 3000, HeightFromM: 0, HeightToM: 1500}
}

// ac builds an aircraft distKm north of the house at flight altitude heightM m (GPS altitude).
func ac(hex string, distKm, heightM float64) adsb.Aircraft {
	lat := hLat + distKm/111.195
	geom := heightM / geo.FeetToM
	return adsb.Aircraft{Hex: hex, Lat: &lat, Lon: &[]float64{hLon}[0], AltGeom: &geom}
}

type rig struct {
	t   *testing.T
	tr  *tracker.Tracker
	m   *Machine
	p   Params
	now time.Time
}

func newRig(t *testing.T) *rig {
	return &rig{t: t, tr: tracker.New(tracker.Config{}), m: New(), p: params(), now: time.Unix(1_700_000_000, 0)}
}

// step advances the clock by d and feeds the aircraft (none = empty snapshot).
func (r *rig) step(d time.Duration, acs ...adsb.Aircraft) []Event {
	r.now = r.now.Add(d)
	r.tr.Update(&adsb.Snapshot{Aircraft: acs}, r.now)
	return r.m.Tick(r.tr.All(), r.now, r.p)
}

// seconds feeds the same aircraft once per second n times and returns all events.
func (r *rig) seconds(n int, acs ...adsb.Aircraft) []Event {
	var ev []Event
	for i := 0; i < n; i++ {
		ev = append(ev, r.step(time.Second, acs...)...)
	}
	return ev
}

func kinds(ev []Event) []Kind {
	var k []Kind
	for _, e := range ev {
		k = append(k, e.Kind)
	}
	return k
}

func samples(ev []Event) int {
	n := 0
	for _, e := range ev {
		n += len(e.Samples)
	}
	return n
}

func TestOutsideIsNotStored(t *testing.T) {
	r := newRig(t)
	if ev := r.seconds(30, ac("a", 10, 500)); len(ev) != 0 { // too far
		t.Fatalf("%v", kinds(ev))
	}
	if ev := r.seconds(30, ac("a", 1, 3000)); len(ev) != 0 { // too high
		t.Fatalf("%v", kinds(ev))
	}
	if ev := r.seconds(30, ac("a", 1, -50)); len(ev) != 0 { // below band
		t.Fatalf("%v", kinds(ev))
	}
	if r.m.Open() != 0 || r.m.Pending() != 1 {
		t.Fatalf("open %d pending %d", r.m.Open(), r.m.Pending())
	}
}

func ascending(t *testing.T, ss []Sample) {
	t.Helper()
	for i := 1; i < len(ss); i++ {
		if !ss[i].TS.After(ss[i-1].TS) {
			t.Fatalf("samples not strictly ascending at %d", i)
		}
	}
}

// An aircraft comes from far away, crosses the zone and flies on: one pass with the whole
// flight, first sample = first reception, last sample = last reception.
func TestWholeFlightIsOnePass(t *testing.T) {
	r := newRig(t)
	firstRx := r.now.Add(time.Second)
	var all []Sample
	var ev []Event
	// 300 km → 4 km in 1 km steps (outside, kept as history)
	for d := 300.0; d >= 4; d-- {
		ev = append(ev, r.step(time.Second, ac("a", d, 1000))...)
	}
	if len(ev) != 0 || r.m.Pending() != 1 {
		t.Fatalf("events before entry: %v", kinds(ev))
	}
	// through the zone (3 km … -3 km south) and out to 50 km south
	for d := 3.0; d >= -50; d -= 0.5 {
		ev = append(ev, r.step(time.Second, ac("a", d, 1000))...)
	}
	lastRx := r.now
	// lost: closed 5 min after the last reception
	ev = append(ev, r.seconds(300)...)
	var key uint64
	var closed *Pass
	for i, e := range ev {
		if key == 0 {
			key = e.Pass.Key
		}
		if e.Pass.Key != key {
			t.Fatalf("more than one pass: %v", kinds(ev))
		}
		if i == 0 && e.Kind != Started {
			t.Fatalf("first event %v", e.Kind)
		}
		all = append(all, e.Samples...)
		if e.Kind == Closed {
			p := e.Pass
			closed = &p
		}
	}
	if closed == nil || r.m.Open() != 0 || r.m.Pending() != 0 {
		t.Fatalf("not closed: %v open %d pending %d", kinds(ev), r.m.Open(), r.m.Pending())
	}
	ascending(t, all)
	if !all[0].TS.Equal(firstRx) || !all[len(all)-1].TS.Equal(lastRx) {
		t.Fatalf("first %v (want %v), last %v (want %v)", all[0].TS, firstRx, all[len(all)-1].TS, lastRx)
	}
	if want := 297 + 107; len(all) != want || closed.PositionCount != want {
		t.Fatalf("samples %d count %d, want %d", len(all), closed.PositionCount, want)
	}
	if all[0].DistM < 299_000 || all[0].InZone {
		t.Fatalf("first sample %v km, in zone %v", all[0].DistM/1000, all[0].InZone)
	}
	// key figures only from the zone; times over the whole flight
	if closed.MinDistM > 1 || *closed.MinHeightM < 999 || *closed.MaxHeightM > 1001 {
		t.Fatalf("key figures %v %v %v", closed.MinDistM, *closed.MinHeightM, *closed.MaxHeightM)
	}
	if !closed.FirstTS.Equal(firstRx) || !closed.LastTS.Equal(lastRx) || !closed.ZoneEnterTS.After(firstRx) ||
		!closed.ZoneLeaveTS.After(closed.ZoneEnterTS) || !closed.ZoneLeaveTS.Before(lastRx) {
		t.Fatalf("times %+v", closed)
	}
}

func TestKeyFiguresOnlyFromZone(t *testing.T) {
	r := newRig(t)
	r.seconds(5, ac("a", 0.1, 3000))    // right above the house, but above the band
	r.seconds(5, ac("a", 2, 1400))      // in the zone
	r.seconds(5, ac("a", 1.5, 200))     // in the zone
	ev := r.seconds(5, ac("a", 20, 50)) // low, but far away
	p := ev[len(ev)-1].Pass
	if math.Abs(p.MinDistM-1500) > 10 || math.Abs(*p.MinHeightM-200) > 1 || math.Abs(*p.MaxHeightM-1400) > 1 {
		t.Fatalf("key figures %v %v %v", p.MinDistM, *p.MinHeightM, *p.MaxHeightM)
	}
	if p.PositionCount != 20 {
		t.Fatalf("count %d", p.PositionCount)
	}
}

func TestEnterNoDuplicates(t *testing.T) {
	r := newRig(t)
	r.seconds(120, ac("a", 10, 500))
	ev := r.step(time.Second, ac("a", 1, 500))
	if len(ev) != 1 || ev[0].Kind != Started || len(ev[0].Samples) != 121 {
		t.Fatalf("%v %d", kinds(ev), samples(ev))
	}
	ascending(t, ev[0].Samples)
	// every following second adds exactly one new sample
	ev = r.step(time.Second, ac("a", 1, 500))
	if len(ev) != 1 || ev[0].Kind != Updated || len(ev[0].Samples) != 1 {
		t.Fatalf("%v %d", kinds(ev), samples(ev))
	}
	// same data again (no new position time): nothing stored twice
	r.tr.Update(&adsb.Snapshot{Aircraft: nil}, r.now)
	if ev := r.m.Tick(r.tr.All(), r.now, r.p); samples(ev) != 0 {
		t.Fatalf("duplicate samples: %d", samples(ev))
	}
}

func TestLeaveKeepsStoringUntilLost(t *testing.T) {
	r := newRig(t)
	r.seconds(10, ac("a", 1, 500))
	leave := r.step(time.Second, ac("a", 10, 500))
	if len(leave) != 1 || leave[0].Kind != Updated || leave[0].Pass.ZoneLeaveTS != r.now || len(leave[0].Samples) != 1 {
		t.Fatalf("%v %+v", kinds(leave), leave)
	}
	// outside for 20 minutes: every position is stored, the pass stays open
	ev := r.seconds(1200, ac("a", 10, 500))
	if samples(ev) != 1200 || r.m.Open() != 1 {
		t.Fatalf("samples %d open %d", samples(ev), r.m.Open())
	}
	for _, e := range ev {
		if e.Kind != Updated || e.Pass.ZoneLeaveTS != leave[0].Pass.ZoneLeaveTS {
			t.Fatalf("%v", e.Kind)
		}
	}
}

func TestReturnToZoneContinuesSamePass(t *testing.T) {
	r := newRig(t)
	st := r.seconds(5, ac("a", 1, 500))
	key := st[0].Pass.Key
	r.seconds(600, ac("a", 10, 500))
	ev := r.step(time.Second, ac("a", 1, 500))
	if len(ev) != 1 || ev[0].Kind != Updated || ev[0].Pass.Key != key || !ev[0].Pass.ZoneLeaveTS.IsZero() {
		t.Fatalf("%v %+v", kinds(ev), ev[0].Pass)
	}
	if r.m.Open() != 1 {
		t.Fatal("pass count")
	}
}

func TestLostInsideZoneClosesAfterFiveMinutes(t *testing.T) {
	r := newRig(t)
	r.seconds(10, ac("a", 1, 500))
	lastPos := r.now
	// aircraft disappears (tracker drops it after 60 s); pass stays open for 5 minutes
	for i := 0; i < 299; i++ {
		for _, e := range r.step(time.Second) {
			t.Fatalf("event too early at %ds: %v", i, e.Kind)
		}
	}
	ev := r.step(time.Second)
	if len(ev) != 1 || ev[0].Kind != Closed || !ev[0].Pass.ZoneLeaveTS.Equal(lastPos) {
		t.Fatalf("%v %+v", kinds(ev), ev)
	}
}

// A gap of 5 minutes or more ends the flight: the return is a new pass with only the
// new positions.
func TestGapOfFiveMinutesIsNewPass(t *testing.T) {
	r := newRig(t)
	st := r.seconds(10, ac("a", 1, 500))
	r.seconds(300)
	ev := r.seconds(3, ac("a", 1, 500))
	if len(ev) == 0 || ev[0].Kind != Started || ev[0].Pass.Key == st[0].Pass.Key || len(ev[0].Samples) != 1 {
		t.Fatalf("%v %d", kinds(ev), samples(ev))
	}
}

func TestReappearWithinFiveMinutesKeepsPass(t *testing.T) {
	r := newRig(t)
	st := r.seconds(10, ac("a", 1, 500))
	r.seconds(120) // gone for 2 minutes
	ev := r.step(time.Second, ac("a", 1, 500))
	if len(ev) != 1 || ev[0].Kind != Updated || ev[0].Pass.Key != st[0].Pass.Key {
		t.Fatalf("%v", kinds(ev))
	}
}

// Never in the zone: nothing stored, the history is dropped 5 minutes after the last reception;
// a later return outside starts a fresh history.
func TestPendingDroppedAfterFiveMinutes(t *testing.T) {
	r := newRig(t)
	r.seconds(60, ac("a", 10, 500))
	r.seconds(299)
	if r.m.Pending() != 1 {
		t.Fatal("history dropped too early")
	}
	r.step(time.Second)
	if r.m.Pending() != 0 {
		t.Fatal("history not dropped")
	}
	r.seconds(10, ac("a", 10, 500))
	ev := r.step(time.Second, ac("a", 1, 500))
	if len(ev) != 1 || ev[0].Kind != Started || len(ev[0].Samples) != 11 {
		t.Fatalf("%v %d", kinds(ev), samples(ev))
	}
}

// Before entering, at most MaxHistory (4 h) of positions is kept.
func TestHistoryLimitedToFourHours(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 5*360; i++ { // 5 h, one position every 10 s
		r.step(10*time.Second, ac("a", 10, 500))
	}
	ev := r.step(10*time.Second, ac("a", 1, 500))
	if len(ev) != 1 || ev[0].Kind != Started {
		t.Fatalf("%v", kinds(ev))
	}
	ss := ev[0].Samples
	if got := r.now.Sub(ss[0].TS); got > MaxHistory || got < MaxHistory-10*time.Second {
		t.Fatalf("history starts %v before entry", got)
	}
	ascending(t, ss)
}

func TestStaleOrUnknownHeightDoesNotEnter(t *testing.T) {
	r := newRig(t)
	noAlt := ac("a", 1, 500)
	noAlt.AltGeom = nil
	if ev := r.seconds(10, noAlt); len(ev) != 0 {
		t.Fatalf("entered without altitude: %v", kinds(ev))
	}
	// position older than 15 s is stale: no entry
	old := ac("b", 1, 500)
	seen := 20.0
	old.SeenPos = &seen
	if ev := r.seconds(5, old); len(ev) != 0 {
		t.Fatalf("entered with stale position: %v", kinds(ev))
	}
}

func TestGroundAircraftCountsAsHeightZero(t *testing.T) {
	r := newRig(t)
	g := ac("a", 1, 0)
	g.AltGeom, g.Ground = nil, true
	ev := r.step(time.Second, g)
	if len(ev) != 1 || ev[0].Kind != Started || *ev[0].Samples[0].HeightM != 0 || ev[0].Samples[0].HeightSrc != geo.SourceGround {
		t.Fatalf("%v", kinds(ev))
	}
}

func TestSummaryFields(t *testing.T) {
	r := newRig(t)
	a := ac("a", 2, 800)
	a.Flight, a.Category, a.Squawk = "DLH123", "A3", "1000"
	r.step(time.Second, a)
	b := ac("a", 0.5, 720)
	b.Flight, b.Category, b.Squawk, b.Emergency = "DLH123", "A3", "7700", "general"
	ev := r.step(time.Second, b)
	c := ac("a", 1, 650)
	c.Flight, c.Squawk = "DLH123", "7700"
	ev = r.step(time.Second, c)
	p := ev[len(ev)-1].Pass
	if p.Callsign != "DLH123" || p.Category != "A3" || !p.Emergency || len(p.Squawks) != 2 || p.PositionCount != 3 {
		t.Fatalf("%+v", p)
	}
	if math.Abs(p.MinDistM-500) > 10 || math.Abs(*p.MinHeightM-650) > 1 || math.Abs(*p.MaxHeightM-800) > 1 {
		t.Fatalf("min/max %v %v %v", p.MinDistM, *p.MinHeightM, *p.MaxHeightM)
	}
}

func TestTwoAircraftIndependent(t *testing.T) {
	r := newRig(t)
	ev := r.step(time.Second, ac("a", 1, 500), ac("b", 2, 500), ac("c", 20, 500))
	if len(ev) != 2 || ev[0].Pass.Hex != "a" || ev[1].Pass.Hex != "b" || ev[0].Pass.Key == ev[1].Pass.Key {
		t.Fatalf("%v", kinds(ev))
	}
}

func TestParamsFrom(t *testing.T) {
	if _, ok := ParamsFrom(defaultConfig()); ok {
		t.Fatal("house not set must not yield params")
	}
}

// Replay of real data with a huge zone: every aircraft with position and altitude gets
// exactly one pass, and each pass has strictly increasing timestamps (no duplicates).
func TestReplayRealData(t *testing.T) {
	f, err := os.Open("../../testdata/sample.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	es, err := record.Read(f)
	if err != nil || len(es) == 0 {
		t.Fatalf("read: %v", err)
	}
	p := params()
	p.RadiusM, p.HeightFromM, p.HeightToM = 400_000, -1000, 20_000
	tr := tracker.New(tracker.Config{})
	m := New()
	clock := time.UnixMilli(es[0].T)
	want := map[string]bool{}
	last := map[uint64]time.Time{}
	count := map[uint64]int{}
	keyHex := map[uint64]string{}
	for _, en := range es {
		snap, err := adsb.Parse(en.Body)
		if err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(time.Second)
		tr.Update(snap, clock)
		all := tr.All()
		for i := range all {
			a := &all[i]
			if a.PosFresh(clock) {
				if _, in := p.current(a); in {
					want[a.Hex] = true
				}
			}
		}
		for _, e := range m.Tick(all, clock, p) {
			keyHex[e.Pass.Key] = e.Pass.Hex
			for _, s := range e.Samples {
				if prev, ok := last[e.Pass.Key]; ok && !s.TS.After(prev) {
					t.Fatalf("pass %d: timestamp %v not after %v", e.Pass.Key, s.TS, prev)
				}
				last[e.Pass.Key] = s.TS
				count[e.Pass.Key]++
			}
		}
	}
	perHex := map[string]int{}
	for _, hex := range keyHex {
		perHex[hex]++
	}
	if len(want) < 20 {
		t.Fatalf("only %d candidates", len(want))
	}
	for hex := range want {
		if perHex[hex] != 1 {
			t.Errorf("%s: %d passes", hex, perHex[hex])
		}
	}
	if len(perHex) != len(want) {
		t.Errorf("passes for %d aircraft, want %d", len(perHex), len(want))
	}
	t.Logf("%d aircraft, %d passes", len(want), len(keyHex))
}

func defaultConfig() config.Config { return config.Default() }

func TestCloseAllEndsOpenPasses(t *testing.T) {
	r := newRig(t)
	r.seconds(5, ac("b", 1, 500), ac("a", 2, 500))
	ev := r.m.CloseAll(r.now)
	if len(ev) != 2 || ev[0].Pass.Hex != "a" || ev[1].Pass.Hex != "b" {
		t.Fatalf("%v", kinds(ev))
	}
	for _, e := range ev {
		if e.Kind != Closed || !e.Pass.Closed || e.Pass.ZoneLeaveTS.IsZero() {
			t.Fatalf("%+v", e.Pass)
		}
	}
	if r.m.Open() != 0 || len(r.m.CloseAll(r.now)) != 0 {
		t.Fatal("passes left open")
	}
	r.seconds(3, ac("c", 20, 500))
	r.m.CloseAll(r.now)
	if r.m.Pending() != 0 {
		t.Fatal("pending history left")
	}
}

func TestAddSource(t *testing.T) {
	s := ""
	for _, src := range []string{"tisb", "adsb", "", "mlat", "adsb"} {
		s = addSource(s, src)
	}
	if s != "ADS-B, MLAT, TIS-B" {
		t.Errorf("sources %q", s)
	}
	if got := addSource("", "mlat"); got != "MLAT" {
		t.Errorf("mlat only: %q", got)
	}
}

func TestInZoneCount(t *testing.T) {
	r := newRig(t)
	want := func(step string, n int) {
		t.Helper()
		if got := r.m.InZone(); got != n {
			t.Errorf("%s: InZone() = %d, want %d", step, got, n)
		}
	}
	r.seconds(3, ac("a", 10, 500)) // pending, never in the zone yet
	want("before entry", 0)
	r.seconds(3, ac("a", 1, 500), ac("b", 2, 500), ac("c", 10, 500))
	want("two inside", 2)
	r.seconds(3, ac("a", 10, 500), ac("b", 2, 500))
	want("one left", 1)
	if r.m.Open() != 2 {
		t.Errorf("the pass of the aircraft that left stays open: %d", r.m.Open())
	}
	r.seconds(3, ac("a", 1, 500), ac("b", 2, 500))
	want("back again", 2)
	r.step(LostAfter + time.Second)
	want("lost", 0)
}

// Radius 0 switches the storage zone off: even an aircraft right above the house starts no pass.
func TestRadiusZeroStoresNothing(t *testing.T) {
	r := newRig(t)
	r.p.RadiusM = 0
	if ev := r.seconds(30, ac("a", 0, 500)); len(ev) != 0 || r.m.Open() != 0 || r.m.InZone() != 0 {
		t.Fatalf("%v open %d", kinds(ev), r.m.Open())
	}
}

// A pass that is running when the radius is set to 0 keeps storing and ends as usual
// after 5 minutes without reception.
func TestRadiusZeroEndsRunningPassNormally(t *testing.T) {
	r := newRig(t)
	st := r.seconds(10, ac("a", 1, 500))
	r.p.RadiusM = 0
	ev := r.seconds(60, ac("a", 1, 500))
	if samples(ev) != 60 || r.m.Open() != 1 {
		t.Fatalf("samples %d open %d", samples(ev), r.m.Open())
	}
	for _, e := range ev {
		if e.Kind != Updated || e.Pass.Key != st[0].Pass.Key {
			t.Fatalf("%v", e.Kind)
		}
	}
	var closed []Event
	for i := 0; i < 300; i++ {
		closed = append(closed, r.step(time.Second)...)
	}
	if len(closed) != 1 || closed[0].Kind != Closed || r.m.Open() != 0 {
		t.Fatalf("%v open %d", kinds(closed), r.m.Open())
	}
	if ev := r.seconds(10, ac("a", 0, 500)); len(ev) != 0 {
		t.Fatalf("new pass: %v", kinds(ev))
	}
}

// In, out, in again: only the stretches inside count (AUDIT 7.6), also when the pass is
// lost inside or ends outside.
func TestZoneInsideSumsStretches(t *testing.T) {
	r := newRig(t)
	st := r.seconds(1, ac("a", 1, 500))
	enter := r.now
	if st[0].Pass.ZoneInside != 0 {
		t.Fatalf("start: %v", st[0].Pass.ZoneInside)
	}
	r.seconds(9, ac("a", 1, 500))               // inside until enter+9 s
	ev := r.step(time.Second, ac("a", 10, 500)) // first position outside at enter+10 s
	if got := ev[0].Pass.ZoneInside; got != 10*time.Second {
		t.Fatalf("after leaving: %v", got)
	}
	ev = r.seconds(100, ac("a", 10, 500)) // outside until enter+110 s
	if got := ev[len(ev)-1].Pass.ZoneInside; got != 10*time.Second {
		t.Fatalf("outside: %v", got)
	}
	r.step(time.Second, ac("a", 1, 500)) // back inside at enter+111 s
	ev = r.seconds(19, ac("a", 1, 500))  // inside until enter+130 s
	if got := ev[len(ev)-1].Pass.ZoneInside; got != 29*time.Second {
		t.Fatalf("second stretch running: %v", got)
	}
	// lost inside: the stretch ends at the last position
	var closed []Event
	for i := 0; i < 400 && len(closed) == 0; i++ {
		closed = r.step(time.Second)
	}
	if len(closed) != 1 || closed[0].Kind != Closed {
		t.Fatalf("%v", kinds(closed))
	}
	p := closed[0].Pass
	if p.ZoneInside != 29*time.Second || p.ZoneLeaveTS.Sub(p.ZoneEnterTS) != 130*time.Second || !p.ZoneEnterTS.Equal(enter) {
		t.Fatalf("closed: inside %v span %v", p.ZoneInside, p.ZoneLeaveTS.Sub(p.ZoneEnterTS))
	}

	// ends outside: CloseAll keeps the finished stretches
	r = newRig(t)
	r.seconds(6, ac("b", 1, 500))
	r.seconds(30, ac("b", 10, 500))
	ev = r.m.CloseAll(r.now)
	if len(ev) != 1 || ev[0].Pass.ZoneInside != 6*time.Second {
		t.Fatalf("close all: %+v", ev)
	}
}

// The steps take all positions into account, also those that thinning leaves out, and a position
// counts in every step that contains it.
func TestPassLevels(t *testing.T) {
	var l LevelHeights
	l.Add(900, 700)
	l.Add(1000, 650)  // on the edge: still the 1 km step
	l.Add(1001, 100)  // only from 2 km on
	l.Add(250000, 50) // beyond 200 km: nowhere
	want := [8]float64{650, 100, 100, 100, 100, 100, 100, 100}
	for i, w := range want {
		if l[i] == nil || *l[i] != w {
			t.Errorf("step %d: %v want %v", i, l[i], w)
		}
	}
	if LevelFor(1000) != 0 || LevelFor(1001) != 1 || LevelFor(200000) != 7 || LevelFor(200001) != -1 {
		t.Error("LevelFor")
	}
	c := l.Clone()
	*c[0] = 1
	if *l[0] != 650 {
		t.Error("Clone shares values")
	}
}

// The pass carries the lowest altitudes of all received positions, whether or not thinning stored them.
func TestPassLevelsFromAllSamples(t *testing.T) {
	r := bigRig(t)
	st, p := run(r, 300, func(i int) adsb.Aircraft {
		alt := 11000.0
		if i >= 100 && i <= 104 {
			alt = 11000 - 10*float64(3-math.Abs(float64(i-102))) // a shallow dip of 30 m
		}
		return withTrack(ac("a", 20, alt), 90)
	})
	if p.Levels[4] == nil {
		t.Fatalf("20 km step empty")
	}
	if math.Abs(*p.Levels[4]-10970) > 3 {
		t.Fatalf("20 km step: %v", *p.Levels[4])
	}
	if p.Levels[3] != nil || p.Levels[0] != nil {
		t.Errorf("steps below 20 km must stay empty: %v %v", p.Levels[0], p.Levels[3])
	}
	if p.Levels[7] == nil || *p.Levels[7] != *p.Levels[4] {
		t.Errorf("200 km step: %v", p.Levels[7])
	}
	for _, x := range st {
		if x.HeightM != nil && *x.HeightM < *p.Levels[4]+1 {
			t.Errorf("the dip was stored, the test proves nothing")
			break
		}
	}
}

// Only aircraft with a current position count, not those still followed for five minutes.
func TestInZoneCountsCurrentPositions(t *testing.T) {
	r := newRig(t)
	r.seconds(3, ac("a", 1, 500), ac("b", 2, 500))
	r.seconds(20, ac("a", 1, 500))
	if r.m.InZone() != 1 || r.m.Open() != 2 {
		t.Errorf("one is not received any more: %d in the zone, %d open", r.m.InZone(), r.m.Open())
	}
	old := ac("a", 1, 500) // still heard, but its position is old
	old.SeenPos = f64(40)
	r.step(time.Second, old)
	if r.m.InZone() != 0 {
		t.Errorf("old position: %d", r.m.InZone())
	}
}

// A callsign that came only at the beginning stays with the overflight, and the source is that of the position.
func TestCallsignStaysAndSourceOfPosition(t *testing.T) {
	r := newRig(t)
	first := ac("a", 10, 500) // before it is in the zone
	first.Flight = "ETD76T"
	r.step(time.Second, first)
	a := ac("a", 1, 500)
	a.MLAT = true // the speed only
	ev := r.seconds(100, a)
	if tr, _ := r.tr.Get("a"); tr.Flight != "ETD76T" {
		t.Errorf("live: %q", tr.Flight)
	}
	ev = append(ev, r.m.CloseAll(r.now)...)
	if p := ev[len(ev)-1].Pass; p.Callsign != "ETD76T" || p.Sources != "ADS-B" {
		t.Errorf("stored: %q, %s", p.Callsign, p.Sources)
	}
	a.Flight = "NEW1"
	r.step(time.Second, a)
	if tr, _ := r.tr.Get("a"); tr.Flight != "NEW1" {
		t.Error("a new callsign does not replace the old one")
	}
}

// With several polls per tick the positions in between keep their source and "on the ground", too.
func TestSourceOfPositionsBetweenTicks(t *testing.T) {
	r := newRig(t)
	var ev []Event
	for i := 0; i < 20; i++ {
		m, g := ac("aaaaaa", 1+float64(i)/50, 500), ac("bbbbbb", 1+float64(i)/50, 0)
		m.MLATPos = true
		g.Ground, g.AltGeom = true, nil
		r.now = r.now.Add(500 * time.Millisecond)
		r.tr.Update(&adsb.Snapshot{Aircraft: []adsb.Aircraft{m, g}}, r.now)
		if i%2 == 1 {
			ev = append(ev, r.m.Tick(r.tr.All(), r.now, r.p)...)
		}
	}
	seen := map[string]bool{}
	for _, e := range ev {
		seen[e.Pass.Hex] = true
		if want := map[string]string{"aaaaaa": "MLAT", "bbbbbb": "ADS-B"}[e.Pass.Hex]; e.Pass.Sources != want {
			t.Fatalf("%s: sources %q, want %q", e.Pass.Hex, e.Pass.Sources, want)
		}
		for _, s := range e.Samples {
			if s.HeightM == nil {
				t.Fatalf("%s: a position without height", e.Pass.Hex)
			}
		}
	}
	if len(seen) != 2 {
		t.Fatalf("passes of %v", seen)
	}
}
