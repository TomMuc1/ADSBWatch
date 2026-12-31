package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/adsb"
	"adsbwatch/internal/alarm"
	"adsbwatch/internal/config"
	"adsbwatch/internal/selection"
	"adsbwatch/internal/tracker"
	"adsbwatch/internal/zone"
)

// A rule says whether its alert stores the flight outside the storage zone and the selection, too (SPEC 6). The alert
// comes in any case, and inside both the flight is stored as always.
func TestRuleStoresFlight(t *testing.T) {
	const old = "" // a rule from before the switch
	on, off := `,"store":true`, `,"store":false`
	for _, x := range []struct {
		what   string
		rules  []string
		altFt  float64
		only   string
		stored bool
	}{
		{"on, outside", []string{on}, 1000, "", true},
		{"off, outside", []string{off}, 1000, "", false},
		{"old rule, outside", []string{old}, 1000, "", true},
		{"off, inside", []string{off}, 20000, "", true},
		{"one of two, outside", []string{off, on}, 1000, "", true},
		{"none of two, outside", []string{off, off}, 1000, "", false},
		{"on, not selected", []string{on}, 20000, "D-XXXX", true},
		{"off, not selected", []string{off}, 20000, "D-XXXX", false},
		{"off, selected", []string{off}, 20000, "DLH*", true},
	} {
		rules := ""
		for i, r := range x.rules {
			if i > 0 {
				rules += ","
			}
			rules += fmt.Sprintf(`{"name":"R%d","enabled":true,"radius_km":50,"height_to_m":15000,"lockout_min":30%s}`, i, r)
		}
		dir := t.TempDir()
		cfg := fmt.Sprintf(`{"links_version":2,"house":{"lat":50,"lon":8},"zone":{"radius_km":50,"height_from_m":3000,"height_to_m":15000,"only":[%q]},"alarm":{"rules":[%s]}}`, x.only, rules)
		if x.only == "" {
			cfg = fmt.Sprintf(`{"links_version":2,"house":{"lat":50,"lon":8},"zone":{"radius_km":50,"height_from_m":3000,"height_to_m":15000},"alarm":{"rules":[%s]}}`, rules)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		cs, err := config.Open(dir)
		if err != nil || len(cs.Problems()) > 0 {
			t.Fatal(err, cs.Problems())
		}
		eng, alerts := alarm.NewEngine(cs), 0
		eng.Log = func(alarm.Entry) { alerts++ }
		tr, m := tracker.New(tracker.Config{}), zone.New()
		p, _ := zone.ParamsFrom(cs.Get())
		p.Aircraft = func(t *tracker.Track) selection.Aircraft { return acdb.Info{}.Aircraft(t) }
		lat, lon, now, stored := 50.1, 8.0, time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), false
		for i := 0; i < 5; i++ {
			now = now.Add(time.Second)
			tr.Update(&adsb.Snapshot{Aircraft: []adsb.Aircraft{{Hex: "3c6444", Flight: "DLH1", Lat: &lat, Lon: &lon, AltBaro: &x.altFt}}}, now)
			all := tr.All()
			stored = len(m.Tick(all, now, p, eng.Tick(all, now)...)) > 0 || stored
		}
		if stored != x.stored || alerts != len(x.rules) {
			t.Errorf("%s: stored %v, %d alerts; want %v, %d", x.what, stored, alerts, x.stored, len(x.rules))
		}
	}
}
