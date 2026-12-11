package alarm

import (
	"os"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/geo"
	"adsbwatch/internal/record"
	"adsbwatch/internal/tracker"
)

// Acceptance (SPEC 12, phase 3): a test rule with a huge radius yields exactly one mail
// per aircraft when real recorded data is replayed.
func TestReplayOneMailPerAircraft(t *testing.T) {
	f, err := os.Open("../../testdata/sample.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	es, err := record.Read(f)
	if err != nil || len(es) == 0 {
		t.Fatalf("read: %v", err)
	}
	tr := tracker.New(tracker.Config{})
	clock := time.UnixMilli(es[0].T)
	r := newRig(t)
	r.now = clock
	big := config.AlarmRule{Name: "Test", Enabled: true, RadiusKm: 400, HeightFromM: -1000, HeightToM: config.MaxHeightM, LockoutMin: 30}
	c := r.store.Get()
	c.Alarm.Rules = []config.AlarmRule{big}
	c.Mail.MaxPerHour = 1000
	if err := r.store.Update(c); err != nil {
		t.Fatal(err)
	}

	expected := map[string]bool{}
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
			if a.PosFresh(clock) && !a.Ground && geo.Haversine(hLat, hLon, *a.Lat, *a.Lon) <= 400_000 {
				if _, _, ok := geo.FlightAltM(a.AltBaro, a.AltGeom, false); ok {
					expected[a.Hex] = true
				}
			}
		}
		r.now = clock
		r.e.Tick(all, clock)
		r.e.wg.Wait()
	}
	if len(expected) < 20 {
		t.Fatalf("only %d candidate aircraft", len(expected))
	}
	seen := map[string]int{}
	for _, l := range r.log {
		if l.Status == StatusSent {
			seen[l.Hex]++
		}
	}
	for hex, n := range seen {
		if n != 1 {
			t.Errorf("aircraft %s mailed %d times", hex, n)
		}
	}
	// Every mailed aircraft must be a candidate and every candidate must be mailed.
	for hex := range seen {
		if !expected[hex] {
			t.Errorf("unexpected mail for %s", hex)
		}
	}
	if len(seen) != len(expected) {
		t.Errorf("mailed %d aircraft, expected %d", len(seen), len(expected))
	}
	t.Logf("%d aircraft, %d mails", len(expected), r.count())
}
