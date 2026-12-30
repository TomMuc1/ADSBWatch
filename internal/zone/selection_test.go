package zone

import (
	"crypto/sha256"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/einsatz"
	"adsbwatch/internal/record"
	"adsbwatch/internal/selection"
	"adsbwatch/internal/tracker"
)

// eventsOf runs sample.ndjson, one poll per second and then until every flight has ended.
func eventsOf(t *testing.T, p Params) []Event {
	t.Helper()
	f, err := os.Open("../../testdata/sample.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	es, err := record.Read(f)
	if err != nil || len(es) == 0 {
		t.Fatalf("read: %v", err)
	}
	tr, m := tracker.New(tracker.Config{}), New()
	clock := time.UnixMilli(es[0].T).UTC()
	var ev []Event
	for i := 0; i < len(es)+400; i++ {
		clock = clock.Add(time.Second)
		snap := &adsb.Snapshot{}
		if i < len(es) {
			if snap, err = adsb.Parse(es[i].Body); err != nil {
				t.Fatal(err)
			}
		}
		tr.Update(snap, clock)
		ev = append(ev, m.Tick(tr.All(), clock, p)...)
	}
	return ev
}

// digest covers everything the writer gets. Distances and heights are rounded: processors
// differ in the last digits.
func digest(ev []Event) string {
	num := func(v *float64) string {
		if v == nil {
			return "-"
		}
		return fmt.Sprintf("%.2f", *v)
	}
	h := sha256.New()
	for _, e := range ev {
		p := e.Pass
		fmt.Fprintln(h, e.Kind, p.Key, p.Hex, p.Callsign, p.Category, p.FirstTS.UnixNano(), p.LastTS.UnixNano(), p.ZoneEnterTS.UnixNano(),
			p.ZoneLeaveTS.UnixNano(), p.ZoneInside, num(&p.MinDistM), num(p.MinHeightM), num(p.MaxHeightM), p.Emergency, p.Squawks,
			p.Sources, p.PositionCount, p.Closed)
		for _, l := range p.Levels {
			fmt.Fprint(h, num(l), " ")
		}
		for _, s := range e.Samples {
			fmt.Fprintln(h, s.TS.UnixNano(), num(&s.Lat), num(&s.Lon), num(s.AltBaroFt), num(s.AltGeomFt), num(s.HeightM), s.HeightSrc,
				num(&s.DistM), num(s.GSKt), num(s.Track), num(s.VRateFpm), s.Squawk, num(s.RSSI), s.Src, s.Emergency, s.InZone)
		}
	}
	return fmt.Sprintf("%d %x", len(ev), h.Sum(nil)[:8])
}

// Without a selection the events are exactly those of the version before it (recorded there).
func TestNoSelectionSameEvents(t *testing.T) {
	for _, c := range []struct {
		radiusKm, to float64
		want         string
	}{{400, 20000, "3538 5323456524806eb5"}, {60, 9000, "219 254c7edcceb602f1"}, {150, 9000, "650 884df1b7d3d76b32"}} {
		p := params()
		p.RadiusM, p.HeightFromM, p.HeightToM = c.radiusKm*1000, -1000, c.to
		if got := digest(eventsOf(t, p)); got != c.want {
			t.Errorf("%v km: %s, want %s", c.radiusKm, got, c.want)
		}
	}
}

// named gives the aircraft a callsign.
func named(a adsb.Aircraft, callsign string) adsb.Aircraft {
	a.Flight = callsign
	return a
}

// selecting sets the selection; types are what the aircraft database knows, by hex.
func (r *rig) selecting(s selection.Selection, types map[string]string) {
	r.p.Selection = s
	r.p.Aircraft = func(t *tracker.Track) selection.Aircraft {
		return selection.Aircraft{Input: einsatz.Input{Hex: t.Hex, Callsign: t.Flight, Category: t.Category}, Type: types[t.Hex], Emergency: t.IsEmergency()}
	}
}

// flight is a way through the zone: 20 s before it, 20 s inside, 20 s after it. at changes the
// aircraft of a second (0–59).
func (r *rig) flight(at func(i int, a adsb.Aircraft) adsb.Aircraft) []Event {
	var ev []Event
	for i := 0; i < 60; i++ {
		d := 10.0 - float64(i)/10
		if i >= 20 && i < 40 {
			d = 2.5 - float64(i-20)/20
		}
		ev = append(ev, r.step(time.Second, at(i, ac("a", d, 500+float64(i))))...)
	}
	return append(ev, r.seconds(300)...)
}

// Whenever an aircraft becomes known as a selected one, the pass is the same as without a selection.
func TestSelectedFlightIsStoredWhole(t *testing.T) {
	plain := func(i int, a adsb.Aircraft) adsb.Aircraft { return a }
	callFrom := func(from int) func(int, adsb.Aircraft) adsb.Aircraft {
		return func(i int, a adsb.Aircraft) adsb.Aircraft {
			if i >= from {
				a.Flight = "DLH4AB"
			}
			return a
		}
	}
	dlh := selection.Selection{Only: []string{"DLH*"}}
	types := map[string]string{}
	for name, c := range map[string]struct {
		sel     selection.Selection
		at      func(int, adsb.Aircraft) adsb.Aircraft
		started int // second of the first event
	}{
		"callsign before the zone": {dlh, callFrom(5), 20},
		"callsign in the zone":     {dlh, callFrom(30), 30},
		"callsign after the zone":  {dlh, callFrom(50), 50},
		"callsign for a moment": {dlh, func(i int, a adsb.Aircraft) adsb.Aircraft {
			if i == 7 {
				a.Flight = "DLH4AB"
			}
			return a
		}, 20},
		"type known later": {selection.Selection{Only: []string{"EC35"}}, func(i int, a adsb.Aircraft) adsb.Aircraft {
			if i == 45 {
				types["a"] = "EC35"
			}
			return a
		}, 45},
		"emergency after the zone": {selection.Selection{Emergency: true}, func(i int, a adsb.Aircraft) adsb.Aircraft {
			if i >= 42 && i < 47 {
				a.Emergency = "general"
			}
			return a
		}, 42},
		"no selection": {selection.Selection{}, plain, 20},
	} {
		types = map[string]string{}
		all := newRig(t)
		want := all.flight(c.at)
		r := newRig(t)
		begin := r.now
		r.selecting(c.sel, nil)
		if strings.HasPrefix(name, "type") {
			r.p.Aircraft = func(t *tracker.Track) selection.Aircraft { return selection.Aircraft{Type: types[t.Hex]} }
		}
		types = map[string]string{}
		got := r.flight(c.at)
		if len(got) == 0 || got[0].Kind != Started || got[len(got)-1].Kind != Closed {
			t.Errorf("%s: %v", name, kinds(got))
			continue
		}
		if s := got[0].Pass.LastTS.Sub(begin); s != time.Duration(c.started+1)*time.Second {
			t.Errorf("%s: started after %v", name, s)
		}
		if a, b := got[len(got)-1].Pass, want[len(want)-1].Pass; !reflect.DeepEqual(a, b) {
			t.Errorf("%s:\n%+v\nwant\n%+v", name, a, b)
		}
		if !reflect.DeepEqual(allSamples(got), allSamples(want)) {
			t.Errorf("%s: %d positions, want the same %d", name, samples(got), samples(want))
		}
	}
}

func allSamples(ev []Event) (out []Sample) {
	for _, e := range ev {
		out = append(out, e.Samples...)
	}
	return out
}

func TestNotSelectedOrNotInZoneIsNotStored(t *testing.T) {
	r := newRig(t)
	r.selecting(selection.Selection{Only: []string{"DLH*"}}, nil)
	ev := r.seconds(30, named(ac("a", 1, 500), "BAW1"), named(ac("b", 10, 500), "DLH2"), ac("c", 2, 500))
	if len(ev) != 0 || r.m.Open() != 0 || r.m.Pending() != 3 {
		t.Fatalf("%v open %d pending %d", kinds(ev), r.m.Open(), r.m.Pending())
	}
	if r.m.InZone() != 2 {
		t.Errorf("InZone %d: those that are not selected count too", r.m.InZone())
	}
	// the next flight of the same aircraft starts from the beginning
	r.seconds(300)
	if ev := r.seconds(5, named(ac("b", 1, 500), "BAW1")); len(ev) != 0 {
		t.Errorf("selected in the flight before: %v", kinds(ev))
	}
}

// A change of the settings judges the waiting flights again; a pass that has started goes on.
func TestSelectionAndZoneChanged(t *testing.T) {
	dlh := selection.Selection{Only: []string{"DLH*"}}
	r := newRig(t)
	r.selecting(dlh, nil)
	r.seconds(10, named(ac("a", 1, 500), "BAW1"), named(ac("b", 1, 500), "DLH1"))
	r.p.Selection = selection.Selection{Only: []string{"BAW*"}}
	ev := r.seconds(10, named(ac("a", 10, 500), "BAW1"), named(ac("b", 1, 500), "DLH1"))
	if len(ev) != 20 || ev[0].Kind != Started || ev[0].Pass.Hex != "a" || len(ev[0].Samples) != 11 || r.m.Open() != 2 {
		t.Fatalf("%v", kinds(ev))
	}
	if p := ev[0].Pass; p.ZoneInside != 10*time.Second || p.ZoneLeaveTS.IsZero() || p.MinDistM > 1010 {
		t.Errorf("%+v", p)
	}

	// selected before, no longer selected, then in the zone
	r = newRig(t)
	r.selecting(dlh, nil)
	r.seconds(5, named(ac("a", 10, 500), "DLH1"))
	r.p.Selection.Only = []string{"BAW*"}
	if ev := r.seconds(5, named(ac("a", 1, 500), "DLH1")); len(ev) != 0 {
		t.Errorf("still selected: %v", kinds(ev))
	}

	// smaller zone: was in the old one only
	r = newRig(t)
	r.selecting(dlh, nil)
	r.seconds(5, named(ac("a", 2, 500), "X"))
	r.p.RadiusM = 1000
	if ev := r.seconds(5, named(ac("a", 2, 500), "DLH1")); len(ev) != 0 || r.m.InZone() != 0 {
		t.Errorf("in the old zone only: %v", kinds(ev))
	}
	// larger zone: the positions so far count with their times
	r.p.RadiusM = 5000
	ev = r.step(time.Second, named(ac("a", 8, 500), "DLH1"))
	if len(ev) != 1 || ev[0].Kind != Started {
		t.Fatalf("%v", kinds(ev))
	}
	p := ev[0].Pass
	if !p.ZoneEnterTS.Equal(p.FirstTS) || !p.ZoneLeaveTS.Equal(r.now) || p.ZoneInside != 10*time.Second || math.Abs(p.MinDistM-2000) > 10 {
		t.Errorf("%+v", p)
	}
	// radius 0: nothing new
	r = newRig(t)
	r.selecting(dlh, nil)
	r.seconds(5, ac("a", 1, 500))
	r.p.RadiusM = 0
	if ev := r.seconds(5, named(ac("a", 1, 500), "DLH1")); len(ev) != 0 {
		t.Errorf("radius 0: %v", kinds(ev))
	}
}

// stepAlert is step with an alert for the aircraft hex.
func (r *rig) stepAlert(hex string, acs ...adsb.Aircraft) []Event {
	r.now = r.now.Add(time.Second)
	r.tr.Update(&adsb.Snapshot{Aircraft: acs}, r.now)
	return r.m.Tick(r.tr.All(), r.now, r.p, hex)
}

// An alert is stored wherever the aircraft is: the flight so far at once, figures of the whole
// flight, no times in the zone.
func TestAlertIsStoredOutsideTheZone(t *testing.T) {
	r := newRig(t)
	r.selecting(selection.Selection{Only: []string{"DLH*"}}, nil)
	first := r.now.Add(time.Second)
	r.seconds(10, ac("a", 40, 900), ac("b", 40, 900))
	ev := r.stepAlert("a", ac("a", 30, 800), ac("b", 30, 800))
	if len(ev) != 1 || ev[0].Kind != Started || ev[0].Pass.Hex != "a" || len(ev[0].Samples) != 11 {
		t.Fatalf("%v", kinds(ev))
	}
	r.seconds(10, ac("a", 50, 1000))
	ev = r.seconds(300)
	if len(ev) != 1 || ev[0].Kind != Closed || r.m.Open() != 0 {
		t.Fatalf("%v", kinds(ev))
	}
	p := ev[0].Pass
	if !p.ZoneEnterTS.IsZero() || !p.ZoneLeaveTS.IsZero() || p.ZoneInside != 0 || !p.FirstTS.Equal(first) || p.PositionCount != 21 {
		t.Errorf("%+v", p)
	}
	if math.Abs(p.MinDistM-30000) > 30 || math.Abs(*p.MinHeightM-800) > 1 || math.Abs(*p.MaxHeightM-1000) > 1 {
		t.Errorf("figures %v %v %v", p.MinDistM, *p.MinHeightM, *p.MaxHeightM)
	}
}

// Once it enters the zone, only the positions inside count, as for every other overflight.
func TestAlertThenInTheZone(t *testing.T) {
	r := newRig(t)
	r.stepAlert("a", ac("a", 30, 100))
	r.seconds(5, ac("a", 20, 120))
	r.seconds(5, ac("a", 2, 200))
	ev := r.seconds(5, ac("a", 10, 250))
	p := ev[len(ev)-1].Pass
	if math.Abs(p.MinDistM-2000) > 10 || math.Abs(*p.MinHeightM-200) > 1 || math.Abs(*p.MaxHeightM-200) > 1 {
		t.Errorf("figures %v %v %v", p.MinDistM, *p.MinHeightM, *p.MaxHeightM)
	}
	if p.ZoneEnterTS.IsZero() || p.ZoneInside != 5*time.Second || p.ZoneLeaveTS.Sub(p.ZoneEnterTS) != 5*time.Second {
		t.Errorf("%+v", p)
	}
}

// An alert of an open pass changes nothing, and with radius 0 nothing is stored.
func TestAlertWithOpenPassAndRadiusZero(t *testing.T) {
	r := newRig(t)
	r.seconds(3, ac("a", 1, 500))
	if ev := r.stepAlert("a", ac("a", 1, 500)); len(ev) != 1 || ev[0].Kind != Updated {
		t.Errorf("%v", kinds(ev))
	}
	r = newRig(t)
	r.p.RadiusM = 0
	if ev := r.stepAlert("a", ac("a", 1, 500)); len(ev) != 0 || r.m.Open() != 0 {
		t.Errorf("radius 0: %v", kinds(ev))
	}
}
