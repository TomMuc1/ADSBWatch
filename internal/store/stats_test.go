package store

import (
	"testing"
	"time"
)

func TestStats(t *testing.T) {
	d := fill(t) // passes at t0, t0+1h, t0+2h (2023-11-14 22:13 UTC = 23:13 Berlin ...)
	d.SQL.Exec(`UPDATE passes SET type_desc='Airbus A320', operator='Lufthansa' WHERE hex IN ('3c6444','abc123')`)
	d.SQL.Exec(`UPDATE passes SET type_code='B738', operator='Lufthansa' WHERE hex='4d21a2'`)
	d.SQL.Exec(`UPDATE passes SET einsatz='mil?' WHERE hex='3c6444'`)
	d.SQL.Exec(`UPDATE passes SET einsatz='gov' WHERE hex='4d21a2'`)
	// A pass 40 days earlier must not count.
	d.SQL.Exec(`INSERT INTO passes(hex, first_ts, last_ts, min_height_m) VALUES ('old', ?, ?, 1)`, t0.Add(-40*24*time.Hour).UnixMilli(), t0.Add(-40*24*time.Hour).UnixMilli())
	loc, _ := time.LoadLocation("Europe/Berlin")
	now := t0.Add(3 * time.Hour) // 2023-11-15 02:13 Berlin
	s, err := d.Stats(now, loc, 30)
	if err != nil {
		t.Fatal(err)
	}
	if s.Total != 3 || s.WithAlarm != 1 || s.Emergency != 1 || len(s.PerDay) != 30 || s.EinsatzMil != 1 || s.EinsatzGov != 1 {
		t.Errorf("totals: %+v", s)
	}
	last := s.PerDay[29]
	prev := s.PerDay[28]
	// passes at 23:13, 00:13, 01:13 Berlin -> 1 on 14th, 2 on 15th
	if last.Date != "2023-11-15" || last.Count != 2 || prev.Date != "2023-11-14" || prev.Count != 1 {
		t.Errorf("per day: %+v %+v", prev, last)
	}
	if s.PerHour[23] != 1 || s.PerHour[0] != 1 || s.PerHour[1] != 1 {
		t.Errorf("per hour: %v", s.PerHour)
	}
	if len(s.Lowest) != 3 || s.Lowest[0].Hex != "4d21a2" {
		t.Errorf("lowest: %+v", s.Lowest)
	}
	if len(s.TopTypes) != 2 || s.TopTypes[0] != (NameCount{"Airbus A320", 2}) || s.TopTypes[1] != (NameCount{"B738", 1}) {
		t.Errorf("types: %+v", s.TopTypes)
	}
	if len(s.TopOps) != 1 || s.TopOps[0] != (NameCount{"Lufthansa", 3}) {
		t.Errorf("operators: %+v", s.TopOps)
	}
	one, _ := d.Stats(now, loc, 1)
	if one.Total != 2 || len(one.PerDay) != 1 {
		t.Errorf("1 day: %+v", one)
	}
	if s, _ := d.Stats(now, loc, 0); s.Days != 1 {
		t.Error("clamp low")
	}
}
