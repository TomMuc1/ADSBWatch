package metrics

import (
	"encoding/binary"
	"math"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/geo"
	"adsbwatch/internal/tracker"
)

func fp(f float64) *float64 { return &f }

// plane is heard and has a position of the same moment.
func plane(hex string, now time.Time, lat, lon float64) tracker.Track {
	return tracker.Track{Aircraft: adsb.Aircraft{Hex: hex, Lat: &lat, Lon: &lon}, LastSeen: now, PosTime: now}
}

func online(now time.Time, msgs float64, ac ...tracker.Track) Sample {
	return Sample{Now: now, Online: true, MsgPerSec: msgs, Aircraft: ac, Lat: 50, Lon: 8, HasLoc: true}
}

func want(t *testing.T, r *Record, k Key, avg, min, max float64) {
	t.Helper()
	v := r.Values[k]
	near := func(a float32, b float64) bool { return math.Abs(float64(a)-b) <= 1e-3*math.Max(1, math.Abs(b)) }
	if !v.OK() || !near(v.Avg, avg) || !near(v.Min, min) || !near(v.Max, max) {
		t.Errorf("%v: got %v, want {%v %v %v}", k, v, avg, min, max)
	}
}

func missing(t *testing.T, r *Record, keys ...Key) {
	t.Helper()
	for _, k := range keys {
		if r.Values[k].OK() {
			t.Errorf("%v: unexpected value %v", k, r.Values[k])
		}
	}
}

func TestCollectorMinute(t *testing.T) {
	c := NewCollector()
	for i, msgs := range []float64{10, 30, 20} {
		now := t0.Add(time.Duration(i) * SampleEvery)
		old := plane("old", now.Add(-2*time.Minute), 50, 8) // not heard any more
		silent := plane("nopos", now, 50, 8)
		silent.Lat, silent.Lon = nil, nil
		if r := c.Add(online(now, msgs, plane("a", now, 50.1, 8), silent, old)); r != nil {
			t.Fatalf("record too early: %+v", r)
		}
	}
	r := c.Add(online(t0.Add(time.Minute), 99))
	if r == nil || !r.TS.Equal(t0) {
		t.Fatalf("record: %+v", r)
	}
	want(t, r, Msgs, 20, 10, 30)
	want(t, r, Aircraft, 2, 2, 2)
	want(t, r, WithPos, 1, 1, 1)
	want(t, r, MsgsPerAc, 10, 5, 15)
	missing(t, r, Signal, Peak, Noise, Gain, SysCPU)
	next := c.Flush()
	if next == nil || !next.TS.Equal(t0.Add(time.Minute)) {
		t.Fatalf("flush: %+v", next)
	}
	want(t, next, Msgs, 99, 99, 99)
	want(t, next, Aircraft, 0, 0, 0)
	missing(t, next, MsgsPerAc, RangeMax)
	if c.Flush() != nil {
		t.Error("flushed twice")
	}
}

func TestCollectorGapAndClockJumps(t *testing.T) {
	c := NewCollector()
	var got []time.Duration
	// forward by ten minutes, then back by an hour
	for _, d := range []time.Duration{0, 10 * time.Minute, -50 * time.Minute, -49 * time.Minute} {
		if r := c.Add(online(t0.Add(d), 1)); r != nil {
			got = append(got, r.TS.Sub(t0))
		}
	}
	if len(got) != 3 || got[0] != 0 || got[1] != 10*time.Minute || got[2] != -50*time.Minute {
		t.Errorf("records at %v", got)
	}
}

func TestCollectorOffline(t *testing.T) {
	c := NewCollector()
	off := Sample{Now: t0, MsgPerSec: 5}
	c.Add(off)
	if r := c.Flush(); r != nil {
		t.Fatalf("offline without system values: %+v", r)
	}
	off.System = map[Key]float64{SysCPU: 12, SysTemp: 48}
	c.Add(off)
	r := c.Flush()
	want(t, r, SysCPU, 12, 12, 12)
	want(t, r, SysTemp, 48, 48, 48)
	missing(t, r, Msgs, Aircraft, WithPos)
}

// metersNorth returns the latitude d metres north of 50 degrees.
func metersNorth(d float64) float64 { return 50 + d/geo.EarthRadiusM*180/math.Pi }

func TestCollectorRange(t *testing.T) {
	c := NewCollector()
	at := func(i int) time.Time { return t0.Add(time.Duration(i) * SampleEvery) }
	sample := func(i int, ac ...tracker.Track) { c.Add(online(at(i), 1, ac...)) }
	p := func(i int, hex string, m float64) tracker.Track { return plane(hex, at(i), metersNorth(m), 8) }
	mlat := func(i int) tracker.Track { x := p(i, "mlat", 600_000); x.MLAT = true; return x }
	tisb := func(i int) tracker.Track { x := p(i, "tisb", 600_000); x.TISB = true; return x }
	// first positions alone never count
	sample(0, p(0, "a", 100_000), p(0, "b", 200_000), p(0, "c", 300_000), p(0, "far", 800_000), mlat(0), tisb(0))
	sample(1, p(1, "a", 101_000), p(1, "b", 201_000), p(1, "c", 301_000), p(1, "far", 800_500), mlat(1), tisb(1))
	// c jumps (outlier), the others fly on; a single new aircraft does not count
	sample(2, p(2, "a", 102_000), p(2, "b", 202_000), p(2, "c", 500_000), p(2, "new", 700_000))
	r := c.Flush()
	want(t, r, RangeMax, 301_000, 301_000, 301_000)
	// medians per sample: 201 km (101, 201, 301) and 152 km (102, 202)
	want(t, r, RangeMed, 176_500, 152_000, 201_000)
}

func TestCollectorRangeOldAndRepeatedPositions(t *testing.T) {
	c := NewCollector()
	c.Add(online(t0, 1, plane("a", t0, metersNorth(100_000), 8)))
	later := t0.Add(61 * time.Second) // the position before is too old
	c.Add(online(later, 1, plane("a", later, metersNorth(110_000), 8)))
	// the same position reported again stays unconfirmed
	same := plane("a", later, metersNorth(110_000), 8)
	c.Add(online(later.Add(SampleEvery), 1, same))
	if r := c.Flush(); r.Values[RangeMax].OK() {
		t.Errorf("unconfirmed position counted: %v", r.Values[RangeMax])
	}
}

func TestCollectorWithoutLocation(t *testing.T) {
	c := NewCollector()
	for i := 0; i < 3; i++ {
		now := t0.Add(time.Duration(i) * SampleEvery)
		s := online(now, 1, plane("a", now, 50.1, 8))
		s.HasLoc = false
		c.Add(s)
	}
	missing(t, c.Flush(), RangeMax, RangeMed)
}

func fullStats(end, window float64) *adsb.Stats {
	return &adsb.Stats{Start: fp(end - window), End: fp(end), Signal: fp(-12), PeakSignal: fp(-2), Noise: fp(-31),
		StrongSignals: fp(540), Accepted: fp(54000), PositionsOK: fp(4800), CPUMillis: fp(12000),
		Tracks: fp(40), SingleTracks: fp(10), GainDB: fp(43.9)}
}

func TestCollectorStatistics(t *testing.T) {
	c := NewCollector()
	s := online(t0, 1)
	s.Stats = fullStats(1000, 60)
	c.Add(s)
	r := c.Flush()
	for k, v := range map[Key]float64{Signal: -12, Peak: -2, Noise: -31, Positions: 80, Strong: 1,
		Gain: 43.9, NewAc: 2400, NewSingle: 600, DecCPU: 20} {
		want(t, r, k, v, v, v)
	}
	s.Now, s.Stats = t0.Add(time.Minute), fullStats(1060, 29)
	c.Add(s)
	missing(t, c.Flush(), Peak, Noise, Positions, Strong, Gain, NewAc, NewSingle, DecCPU)
	s.Now, s.Stats = t0.Add(2*time.Minute), &adsb.Stats{Start: fp(0), End: fp(60), StrongSignals: fp(3), Accepted: fp(0)}
	c.Add(s)
	missing(t, c.Flush(), Peak, Positions, Strong, Gain, NewAc, DecCPU)
}

// A window during which the decoder started is dropped as a whole.
func TestCollectorDecoderRestart(t *testing.T) {
	c := NewCollector()
	for i, x := range []struct {
		start float64
		used  bool
	}{
		{999, true}, {1000, false}, {1030, false}, {1060, false}, {1061, true},
	} {
		s := online(t0.Add(time.Duration(i)*time.Minute), 1)
		s.Stats = fullStats(1060, 60)
		s.Stats.DecoderStart = fp(x.start)
		c.Add(s)
		r := c.Flush()
		if x.used {
			want(t, r, Peak, -2, -2, -2)
			want(t, r, Positions, 80, 80, 80)
		} else {
			missing(t, r, Signal, Peak, Noise, Positions, Strong, Gain, NewAc, NewSingle, DecCPU)
		}
	}
}

func TestCollectorSignalSource(t *testing.T) {
	c := NewCollector()
	a := plane("a", t0, 50.1, 8)
	a.RSSI = fp(-20)
	at := func(d time.Duration, st *adsb.Stats) {
		x := a
		x.LastSeen, x.PosTime = t0.Add(d), t0.Add(d)
		s := online(t0.Add(d), 1, x)
		s.Stats = st
		c.Add(s)
	}
	signal := func(v float64) {
		t.Helper()
		want(t, c.Flush(), Signal, v, v, v)
	}
	at(0, nil)
	signal(-20) // no statistics yet
	at(time.Minute, nil)
	at(time.Minute+SampleEvery, fullStats(1000, 60))
	at(time.Minute+2*SampleEvery, nil)
	signal(-12) // never mixed
	at(2*time.Minute, nil)
	missing(t, c.Flush(), Signal) // statistics recently: no switching in a missed minute
	at(5*time.Minute, nil)
	signal(-20) // statistics gone
}

func TestEncodeDecode(t *testing.T) {
	v := NoValues()
	v[Msgs] = Value{1, 0.5, 2}
	end := Key(NumKeys - 1)
	v[end] = Value{100, 90, 110}
	b := v.Encode()
	if len(b) != NumKeys*12 || math.Float32frombits(binary.LittleEndian.Uint32(b)) != 1 {
		t.Fatalf("encoding: %d bytes", len(b))
	}
	check := func(got Values, last bool) {
		t.Helper()
		if got[Msgs] != v[Msgs] || got[Aircraft].OK() || got[end].OK() != last {
			t.Errorf("decoded: %v %v %v", got[Msgs], got[Aircraft], got[end])
		}
	}
	check(Decode(b), true)
	check(Decode(b[:len(b)-12]), false) // older version
	check(Decode(b[:len(b)-1]), false)  // cut off
	check(Decode(append(b, make([]byte, 24)...)), true)
	if got := Decode(nil); got[Msgs].OK() {
		t.Error("empty record has values")
	}
}

func TestKeyNames(t *testing.T) {
	// The order is part of the stored format.
	if NumKeys != 66 || RangeDir != 25 || (RangeDir+35).String() != "range_dir_35" || Msgs.String() != "msgs" || Signal.String() != "signal" || DiskWrite.String() != "disk_w" ||
		RcvTemp != 23 || RcvTemp.String() != "rcv_temp" || RcvCPU.String() != "rcv_cpu" ||
		SysCPU0 != 61 || SysCPU0.String() != "sys_cpu0" || (SysCPU0+3).String() != "sys_cpu3" || WLAN != 65 || WLAN.String() != "wlan" {
		t.Errorf("keys changed: %d", NumKeys)
	}
	for k := 0; k < NumKeys; k++ {
		if got, ok := KeyByName(Key(k).String()); !ok || got != Key(k) {
			t.Errorf("key %d: %q", k, Key(k).String())
		}
	}
	if _, ok := KeyByName("tracks"); ok {
		t.Error("unknown name accepted")
	}
}

// The receiver counts as offline after a single slow answer; the statistics stay valid.
func TestCollectorStatisticsWhileOffline(t *testing.T) {
	c := NewCollector()
	st := &adsb.Stats{Start: fp(0), End: fp(60), Noise: fp(-30), PositionsOK: fp(600)}
	c.Add(Sample{Now: t0, Stats: st})
	r := c.Flush()
	if r == nil {
		t.Fatal("no record")
	}
	want(t, r, Noise, -30, -30, -30)
	want(t, r, Positions, 10, 10, 10)
	missing(t, r, Msgs, Aircraft, WithPos)
}

// A rate not known yet is no 0.
func TestCollectorUnknownRate(t *testing.T) {
	c := NewCollector()
	c.Add(online(t0, math.NaN(), plane("a", t0, 50.1, 8)))
	now := t0.Add(SampleEvery)
	c.Add(online(now, 20, plane("a", now, 50.1, 8)))
	r := c.Flush()
	want(t, r, Msgs, 20, 20, 20)
	want(t, r, MsgsPerAc, 20, 20, 20)
	want(t, r, Aircraft, 1, 1, 1)
}

// Records of 1.3.x and the earlier betas have 23 keys: they stay readable and have no
// values of the receiver's device.
func TestDecodeRecordWithoutReceiverDevice(t *testing.T) {
	v := NoValues()
	for i := range v {
		v[i] = Value{float32(i), float32(i), float32(i)}
	}
	got := Decode(v.Encode()[:23*valueSize])
	if got[DiskWrite] != v[DiskWrite] || got[RcvTemp].OK() || got[RcvCPU].OK() {
		t.Errorf("decoded: %v %v %v", got[DiskWrite], got[RcvTemp], got[RcvCPU])
	}
}

// The values of the receiver's device are kept while it counts as offline.
func TestCollectorReceiverDeviceWhileOffline(t *testing.T) {
	c := NewCollector()
	c.Add(Sample{Now: t0, System: map[Key]float64{RcvTemp: 50, RcvCPU: 10}})
	c.Add(Sample{Now: t0.Add(SampleEvery), System: map[Key]float64{RcvTemp: 52, RcvCPU: 20}})
	r := c.Flush()
	if r == nil {
		t.Fatal("no record")
	}
	want(t, r, RcvTemp, 51, 50, 52)
	want(t, r, RcvCPU, 15, 10, 20)
}

func TestSector(t *testing.T) {
	for bearing, want := range map[float64]int{0: 0, 4.9: 0, 5: 1, 14.9: 1, 90: 9, 180: 18, 270: 27, 354.9: 35, 355: 0, 359.9: 0} {
		if got := Sector(bearing); got != want {
			t.Errorf("Sector(%v) = %d, want %d", bearing, got, want)
		}
	}
}

// The value of a minute is the largest range per direction; a direction without
// a position has none.
func TestCollectorRangeByDirection(t *testing.T) {
	c := NewCollector()
	for i, north := range []float64{50.5, 50.52, 50.51} {
		now := t0.Add(time.Duration(i) * SampleEvery)
		c.Add(online(now, 1, plane("n", now, north, 8), plane("e", now, 50, 8.5), plane("s", now, 49.8, 8)))
	}
	r := c.Flush()
	// The first position of an aircraft is not confirmed yet.
	n := geo.Haversine(50, 8, 50.52, 8)
	want(t, r, RangeDir+0, n, n, n)
	e := geo.Haversine(50, 8, 50, 8.5)
	want(t, r, RangeDir+9, e, e, e)
	so := geo.Haversine(50, 8, 49.8, 8)
	want(t, r, RangeDir+18, so, so, so)
	missing(t, r, RangeDir+1, RangeDir+27, RangeDir+35)
}

// A record of an older version has no values per direction.
func TestDecodeShortRecordHasNoDirections(t *testing.T) {
	v := NoValues()
	v[RangeMax] = Value{1, 1, 1}
	got := Decode(v.Encode()[:int(RangeDir)*valueSize])
	if !got[RangeMax].OK() {
		t.Error("old value lost")
	}
	for i := 0; i < Sectors; i++ {
		if got[int(RangeDir)+i].OK() {
			t.Errorf("sector %d has a value", i)
		}
	}
}

// Records up to 1.9 end with the range by direction: they stay readable and have no
// values per core or of the WLAN.
func TestDecodeRecordWithoutCores(t *testing.T) {
	v := NoValues()
	for i := range v {
		v[i] = Value{float32(i), float32(i), float32(i)}
	}
	got := Decode(v.Encode()[:int(SysCPU0)*valueSize])
	if got[RangeDir+35] != v[RangeDir+35] || got[SysCPU0].OK() || got[SysCPU0+3].OK() || got[WLAN].OK() {
		t.Errorf("decoded: %v %v %v", got[RangeDir+35], got[SysCPU0], got[WLAN])
	}
}

// The cores and the WLAN are means over the minute, not maxima like the range by direction.
func TestCollectorCoresAndWLAN(t *testing.T) {
	c := NewCollector()
	c.Add(Sample{Now: t0, System: map[Key]float64{SysCPU0: 10, SysCPU0 + 3: 50, WLAN: -60}})
	c.Add(Sample{Now: t0.Add(SampleEvery), System: map[Key]float64{SysCPU0: 30, SysCPU0 + 3: 70, WLAN: -56}})
	r := c.Flush()
	want(t, r, SysCPU0, 20, 10, 30)
	want(t, r, SysCPU0+3, 60, 50, 70)
	want(t, r, WLAN, -58, -60, -56)
	missing(t, r, SysCPU0+1, SysCPU0+2)
}
