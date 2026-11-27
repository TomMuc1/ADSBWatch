package tracker

import (
	"fmt"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
)

func f(v float64) *float64 { return &v }

var t0 = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

func snap(as ...adsb.Aircraft) *adsb.Snapshot { return &adsb.Snapshot{Aircraft: as} }

func ac(hex string, lat float64, seen, seenPos float64) adsb.Aircraft {
	return adsb.Aircraft{Hex: hex, Lat: f(lat), Lon: f(8), AltBaro: f(10000), Seen: f(seen), SeenPos: f(seenPos)}
}

func TestUpdateAndTrail(t *testing.T) {
	tr := New(Config{})
	for i := 0; i < 5; i++ {
		tr.Update(snap(ac("aaaaaa", 50+float64(i)*0.001, 0.2, 0.5)), t0.Add(time.Duration(i)*time.Second))
	}
	got, ok := tr.Get("aaaaaa")
	if !ok || len(got.Trail) != 5 {
		t.Fatalf("ok=%v trail=%d", ok, len(got.Trail))
	}
	if !got.PosFresh(t0.Add(4 * time.Second)) {
		t.Error("position should be fresh")
	}
	if got.PosFresh(t0.Add(30 * time.Second)) {
		t.Error("position should be stale after 15s")
	}
}

func TestDuplicateTimestampsDropped(t *testing.T) {
	tr := New(Config{})
	// same position, seen_pos grows exactly with wall clock -> identical timestamp
	tr.Update(snap(ac("aaaaaa", 50, 0, 0)), t0)
	tr.Update(snap(ac("aaaaaa", 50, 1, 1)), t0.Add(time.Second))
	tr.Update(snap(ac("aaaaaa", 50, 2, 2)), t0.Add(2*time.Second))
	got, _ := tr.Get("aaaaaa")
	if len(got.Trail) != 1 {
		t.Errorf("trail=%d, want 1", len(got.Trail))
	}
}

func TestRingWindow(t *testing.T) {
	tr := New(Config{RingSeconds: 10})
	for i := 0; i < 30; i++ {
		tr.Update(snap(ac("aaaaaa", 50, 0, 0)), t0.Add(time.Duration(i)*time.Second))
	}
	got, _ := tr.Get("aaaaaa")
	if n := len(got.Trail); n < 10 || n > 11 {
		t.Errorf("trail=%d, want ~11", n)
	}
}

func TestExpire(t *testing.T) {
	tr := New(Config{})
	tr.Update(snap(ac("aaaaaa", 50, 0, 0), ac("bbbbbb", 50, 0, 0)), t0)
	// only bbbbbb keeps reporting
	for i := 1; i <= 61; i++ {
		tr.Update(snap(ac("bbbbbb", 50, 0, 0)), t0.Add(time.Duration(i)*time.Second))
	}
	if _, ok := tr.Get("aaaaaa"); ok {
		t.Error("aaaaaa should be expired after 60s")
	}
	if _, ok := tr.Get("bbbbbb"); !ok {
		t.Error("bbbbbb should remain")
	}
}

func TestNoPositionAircraft(t *testing.T) {
	tr := New(Config{})
	tr.Update(snap(adsb.Aircraft{Hex: "cccccc", Seen: f(1)}), t0)
	got, ok := tr.Get("cccccc")
	if !ok || got.HasPos() || got.PosFresh(t0) || len(got.Trail) != 0 {
		t.Errorf("unexpected: %+v", got)
	}
	if !got.LastSeen.Equal(t0.Add(-time.Second)) {
		t.Errorf("LastSeen=%v", got.LastSeen)
	}
}

func TestMaxAircraftCap(t *testing.T) {
	tr := New(Config{MaxAircraft: 10})
	var as []adsb.Aircraft
	for i := 0; i < 25; i++ {
		as = append(as, ac(fmt.Sprintf("%06x", i), 50, float64(i), float64(i)))
	}
	tr.Update(snap(as...), t0)
	if tr.Len() != 10 {
		t.Fatalf("len=%d", tr.Len())
	}
	if _, ok := tr.Get("000000"); !ok { // seen=0 is the freshest
		t.Error("freshest aircraft must survive the cap")
	}
}

func TestCopiesAreIsolated(t *testing.T) {
	tr := New(Config{})
	tr.Update(snap(ac("aaaaaa", 50, 0, 0)), t0)
	a, _ := tr.Get("aaaaaa")
	a.Trail[0].Lat = 99
	b, _ := tr.Get("aaaaaa")
	if b.Trail[0].Lat == 99 {
		t.Error("Get must return a copy")
	}
}

func altSeq(t *testing.T, ft []float64, step time.Duration) []*float64 {
	t.Helper()
	tr := New(Config{})
	var out []*float64
	for i, v := range ft {
		a := ac("bbbbbb", 50+float64(i)*0.001, 0.2, 0.5)
		a.AltBaro = f(v)
		tr.Update(snap(a), t0.Add(time.Duration(i)*step))
		got, _ := tr.Get("bbbbbb")
		out = append(out, got.AltBaro)
	}
	return out
}

func TestAltJumpFilter(t *testing.T) {
	o := altSeq(t, []float64{3000, -1000, 3025}, time.Second)
	if o[0] == nil || o[1] != nil || o[2] == nil || *o[2] != 3025 {
		t.Errorf("outlier not dropped: %v %v %v", o[0], o[1], o[2])
	}
	o = altSeq(t, []float64{7000, 24500, 7000}, time.Second)
	if o[1] != nil || o[2] == nil {
		t.Error("high outlier not dropped")
	}
	// real climb 2000 ft/min = 33 ft/s
	o = altSeq(t, []float64{5000, 5033, 5066, 5100}, time.Second)
	for i, v := range o {
		if v == nil {
			t.Errorf("climb value %d dropped", i)
		}
	}
	// first value is the outlier: base corrected after 3 rejected values
	o = altSeq(t, []float64{-1000, 3000, 3010, 3020}, time.Second)
	if o[1] != nil || o[2] != nil || o[3] == nil || *o[3] != 3020 {
		t.Errorf("base not corrected: %v %v %v", o[1], o[2], o[3])
	}
}

func TestAltGroundUntouched(t *testing.T) {
	tr := New(Config{})
	a := ac("cccccc", 50, 0.2, 0.5)
	a.AltBaro = nil
	tr.Update(snap(a), t0)
	got, _ := tr.Get("cccccc")
	if got.AltBaro != nil {
		t.Error("nil altitude must stay nil")
	}
}

func TestHistoryThinning(t *testing.T) {
	tr := New(Config{})
	for i := 0; i <= 60; i++ {
		tr.Update(snap(ac("aaaaaa", 50+float64(i)*0.001, 0, 0)), t0.Add(time.Duration(i)*time.Second))
	}
	h, ok := tr.History("aaaaaa")
	if !ok || len(h) != 13 { // 0, 5, ..., 60 s
		t.Fatalf("ok=%v len=%d, want 13", ok, len(h))
	}
	for i, p := range h {
		if want := t0.Unix() + int64(i*5); p.TS != want {
			t.Errorf("point %d: ts=%d, want %d", i, p.TS, want)
		}
	}
	if !h[0].HasAlt || h[0].AltM != 3048 || h[0].Lat != 50 || h[0].Lon != 8 {
		t.Errorf("first point: %+v", h[0])
	}
}

func TestHistoryMaxAge(t *testing.T) {
	tr := New(Config{})
	const step = 30 * time.Second // below Expire
	n := int(HistMax/step) + 20
	for i := 0; i <= n; i++ {
		tr.Update(snap(ac("aaaaaa", 50, 0, 0)), t0.Add(time.Duration(i)*step))
	}
	h, _ := tr.History("aaaaaa")
	span := time.Duration(h[len(h)-1].TS-h[0].TS) * time.Second
	if span != HistMax || h[len(h)-1].TS != t0.Add(time.Duration(n)*step).Unix() {
		t.Errorf("span=%v len=%d", span, len(h))
	}
}

func TestHistoryWithoutAltitude(t *testing.T) {
	tr := New(Config{})
	ground := ac("aaaaaa", 50, 0, 0)
	ground.AltBaro, ground.Ground = nil, true
	none := ac("bbbbbb", 50, 0, 0)
	none.AltBaro = nil
	tr.Update(snap(ground, none), t0)
	for _, hex := range []string{"aaaaaa", "bbbbbb"} {
		h, ok := tr.History(hex)
		if !ok || len(h) != 1 || h[0].HasAlt {
			t.Errorf("%s: ok=%v %+v", hex, ok, h)
		}
	}
}

func TestHistoryCopies(t *testing.T) {
	tr := New(Config{})
	tr.Update(snap(ac("aaaaaa", 50, 0, 0)), t0)
	h, _ := tr.History("aaaaaa")
	h[0].Lat = 99
	if again, _ := tr.History("aaaaaa"); again[0].Lat == 99 {
		t.Error("History must return a copy")
	}
	if got, _ := tr.Get("aaaaaa"); got.hist != nil {
		t.Error("Get must not copy the history")
	}
	if all := tr.All(); all[0].hist != nil {
		t.Error("All must not copy the history")
	}
	if _, ok := tr.History("ffffff"); ok {
		t.Error("unknown aircraft must return false")
	}
}
