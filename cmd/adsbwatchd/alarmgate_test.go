package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/store"
	"adsbwatch/internal/tracker"
	"adsbwatch/internal/zone"
)

// An alert far outside the zone: its overflight is stored and linked, even if a write comes
// between the alert and the overflight of the same tick.
func TestAlertIsLinkedToItsOverflight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	w := store.NewWriter(func() string { return path })
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	if err := w.Flush(now); err != nil {
		t.Fatal(err)
	}
	defer w.Close(now)
	tr, m := tracker.New(tracker.Config{}), zone.New()
	p := zone.Params{HouseLat: 50, HouseLon: 8, RadiusM: 3000, HeightToM: 2000}
	lat, lon, ft := 50.5, 8.0, 20000.0
	gate := &alarmGate{add: w.AddAlarm}
	poll := func(alerted ...string) {
		now = now.Add(time.Second)
		tr.Update(&adsb.Snapshot{Aircraft: []adsb.Aircraft{{Hex: "3c6444", Lat: &lat, Lon: &lon, AltBaro: &ft}}}, now)
		gate.Hold()
		defer gate.Release()
		for _, hex := range alerted {
			gate.Add(store.AlarmRec{Rule: "R", Hex: hex, TS: now, Trigger: now, Status: "sent"})
			if err := w.Flush(now); err != nil { // the write in between
				t.Fatal(err)
			}
		}
		w.Add(m.Tick(tr.All(), now, p, alerted...))
	}
	poll()
	poll("3c6444")
	poll()
	w.Add(m.CloseAll(now))
	gate.Add(store.AlarmRec{Rule: "later", Hex: "3c6444", TS: now, Trigger: now, Status: "error"}) // not held back
	if err := w.Flush(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	l, n, err := w.ListAlarms(store.AlarmPaging{PerPage: 10})
	if err != nil || n != 2 || l[0].PassID == nil || l[1].PassID == nil || *l[0].PassID != *l[1].PassID {
		t.Fatalf("%v %d %+v", err, n, l)
	}
	if d := l[0].MinDistM; d == nil || *d < 55000 || *d > 56000 {
		t.Errorf("distance %v", d)
	}
	db, err := w.DB()
	if err != nil {
		t.Fatal(err)
	}
	var row string
	if err := db.SQL.QueryRow(`SELECT quote(zone_enter_ts) || quote(zone_leave_ts) || quote(zone_inside_ms) || alarm_sent || position_count FROM passes`).Scan(&row); err != nil || row != "NULLNULLNULL13" {
		t.Errorf("%q %v", row, err)
	}
	// it counts in the statistics, but has no time in the zone
	st, err := db.Stats(context.Background(), now.Add(time.Hour), time.UTC, "24h", "metric")
	if err != nil || st.Total.Passes != 1 || st.Total.Alarms != 2 { // of two rules
		t.Errorf("%v %+v", err, st.Total)
	}
}
