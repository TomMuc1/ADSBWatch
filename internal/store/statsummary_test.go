package store

import "testing"

func TestStatSummary(t *testing.T) {
	d := statDB(t)
	// 7d range ending 2026-11-18 12:00; daily steps 11-12 .. 11-18. Earlier week for the comparison.
	for _, ts := range []string{"2026-11-05 00:00", "2026-11-07 10:00", "2026-11-08 10:00", "2026-11-09 10:00"} {
		statPass(t, d, "p", ts)
	}
	for _, ts := range []string{"2026-11-12 10:00", "2026-11-12 11:00", "2026-11-14 10:00", "2026-11-15 10:00",
		"2026-11-15 11:00", "2026-11-15 12:00", "2026-11-17 10:00", "2026-11-18 09:00"} {
		statPass(t, d, "q", ts)
	}
	s := stats(t, d, "2026-11-18 12:00", Range7d)
	sum := s.Summary.Passes
	if s.Total.Passes != 8 || s.Prev == nil || s.Prev.Passes != 4 {
		t.Fatalf("total %+v prev %+v", s.Total, s.Prev)
	}
	if sum.Change == nil || *sum.Change != 100 {
		t.Errorf("change %v, want 100", sum.Change)
	}
	// Fewest: days with 0 count; the latest of equal ones (11-16 has none, 11-13 neither); the running day does not.
	if sum.Fewest == nil || sum.Fewest.N != 0 || sum.Fewest.I != 4 {
		t.Errorf("fewest %+v, want day index 4 (11-16) with 0", sum.Fewest)
	}
	if sum.Most == nil || sum.Most.N != 3 || sum.Most.I != 3 {
		t.Errorf("most %+v", sum.Most)
	}
	if sum.Avg == nil || *sum.Avg != float64(8)/float64(s.Days) {
		t.Errorf("avg %v days %d", sum.Avg, s.Days)
	}
	// Aircraft: 2 different hex in the range, one of which counted per day; missions and alarms have no change.
	if s.Summary.Missions.Change != nil || s.Summary.Alarms.Change != nil {
		t.Errorf("no change expected for missions/alarms")
	}
	// Nothing without passes.
	if e := stats(t, statDB(t), "2026-11-18 12:00", Range7d); e.Summary.Passes.Fewest != nil || e.Summary.Passes.Avg != nil {
		t.Errorf("empty: %+v", e.Summary)
	}
}
