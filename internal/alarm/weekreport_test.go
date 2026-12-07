package alarm

import (
	"math"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"adsbwatch/internal/einsatz"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

var berlin = func() *time.Location {
	l, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		panic(err)
	}
	return l
}()

func bt(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, berlin)
	if err != nil {
		panic(err)
	}
	return t
}

func eqp(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return math.Abs(*a-*b) < 1e-3
}

// The week of 19 to 25 October 2026 has 169 hours: summer time ends on Sunday the 25th.
func TestBuildWeekReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.db")
	d, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...interface{}) int64 {
		t.Helper()
		r, err := d.SQL.Exec(q, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := r.LastInsertId()
		return id
	}
	// No re-evaluation of the missions when the writer opens the database.
	exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('einsatz_version', ?)`, strconv.Itoa(einsatz.Version))
	pass := func(hex, start, call, reg, typ, mission string) int64 {
		ts := bt(start).UnixMilli()
		return exec(`INSERT INTO passes(hex, first_ts, last_ts, callsign, registration, type_code, einsatz) VALUES (?,?,?,?,?,?,?)`,
			hex, ts, ts+60000, call, reg, typ, mission)
	}
	alarmAt := func(id int64, rule, trigger string, attempts int) {
		for i := 0; i < attempts; i++ {
			tr := bt(trigger).UnixMilli()
			exec(`INSERT INTO alarms(pass_id, rule_name, ts, trigger_ts) VALUES (?,?,?,?)`, id, rule, tr+int64(i)*60000, tr)
		}
	}
	pass("aaaaaa", "2026-10-18 23:59", "", "", "", "") // week before
	a := pass("aaaaaa", "2026-10-19 08:00", "DLH1", "D-AAAA", "A320", "")
	alarmAt(a, "Low", "2026-10-19 08:05", 2) // two attempts, one item
	pass("bbbbbb", "2026-10-20 10:00", "CHX1", "D-HXXX", "H135", "gov")
	pass("cccccc", "2026-10-21 09:00", "", "", "", "")
	alarmAt(pass("eeeeee", "2026-10-22 12:00", "", "D-EEEE", "C172", ""), "Low", "2026-10-22 12:01", 1)
	alarmAt(pass("ffffff", "2026-10-23 13:00", "", "D-HFFF", "EC35", ""), "Heli", "2026-10-23 13:02", 1)
	alarmAt(pass("111111", "2026-10-24 14:00", "EWG1", "", "", ""), "Low", "2026-10-24 14:03", 1)
	alarmAt(pass("222222", "2026-10-24 15:00", "GAF1", "", "", "mil?"), "Low", "2026-10-24 15:01", 1)
	alarmAt(pass("dddddd", "2026-10-25 23:30", "", "", "", ""), "House", "2026-10-25 23:31", 1)
	alarmAt(pass("ffffff", "2026-10-26 00:00", "", "", "", ""), "Low", "2026-10-26 00:01", 1) // next week
	d.Close()

	w := store.NewWriter(func() string { return path })
	now := bt("2026-10-26 09:00")
	if err := w.Flush(now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close(now) })

	rec := func(at string, set map[metrics.Key]metrics.Value) {
		v := metrics.NoValues()
		for k, x := range set {
			v[k] = x
		}
		w.AddMetrics(&metrics.Record{TS: bt(at), Values: v})
	}
	val := func(avg, max float32) metrics.Value { return metrics.Value{Avg: avg, Min: avg, Max: max} }
	rec("2026-10-14 12:00", map[metrics.Key]metrics.Value{metrics.RangeMax: val(150000, 200000),
		metrics.RangeMed: val(100000, 100000), metrics.Msgs: val(500, 500)})
	// Two minutes of one hour: the hour has the mean of the means and the largest maximum.
	rec("2026-10-19 10:00", map[metrics.Key]metrics.Value{metrics.RangeMax: val(150000, 180000),
		metrics.RangeMed: val(120000, 120000), metrics.Msgs: val(800, 800),
		metrics.SysTemp: val(40, 50), metrics.SysCPU: val(10, 60), metrics.SysMem: val(30, 35)})
	rec("2026-10-19 10:01", map[metrics.Key]metrics.Value{metrics.RangeMax: val(150000, 190000),
		metrics.RangeMed: val(140000, 140000), metrics.Msgs: val(1000, 1000),
		metrics.SysTemp: val(44, 52), metrics.SysCPU: val(20, 70), metrics.SysMem: val(30, 38)})
	rec("2026-10-25 23:00", map[metrics.Key]metrics.Value{metrics.RangeMax: val(150000, 250000),
		metrics.RangeMed: val(160000, 160000), metrics.Msgs: val(600, 600),
		metrics.SysTemp: val(30, 31), metrics.SysCPU: val(5, 6)})
	rec("2026-10-26 00:00", map[metrics.Key]metrics.Value{metrics.RangeMax: val(999999, 999999)})

	off := func(at, since string) {
		w.SystemEvent(bt(at), "warn", i18n.PackKey(EventReceiverOffline, "since", bt(since).UnixMilli()))
	}
	on := func(at string) { w.SystemEvent(bt(at), "info", i18n.PackKey(EventReceiverOnline)) }
	uv := func(at string) { w.SystemEvent(bt(at), "warn", i18n.PackKey(EventUndervoltage)) }
	off("2026-10-18 23:00", "2026-10-18 22:50") // began the week before: 30 min in the week
	on("2026-10-19 00:30")
	uv("2026-10-15 10:00") // week before
	uv("2026-10-20 11:00")
	off("2026-10-24 10:00", "2026-10-24 09:40")
	off("2026-10-24 10:20", "2026-10-24 10:15") // after a restart: the same outage, 90 min
	on("2026-10-24 11:10")
	uv("2026-10-23 14:20")
	off("2026-10-25 23:00", "2026-10-25 22:45") // open at the end: 75 min
	w.SystemEvent(bt("2026-10-25 23:10"), "info", i18n.PackKey("event.other"))
	if err := w.Flush(now); err != nil {
		t.Fatal(err)
	}

	r, err := BuildWeekReport(w, bt("2026-10-19 00:00"))
	if err != nil {
		t.Fatal(err)
	}
	if !r.To.Equal(bt("2026-10-26 00:00")) || r.To.Sub(r.From) != 169*time.Hour {
		t.Fatalf("period %v – %v", r.From, r.To)
	}
	if want := (store.Figures{Passes: 8, Aircraft: 8, Mil: 1, Gov: 1, Alarms: 6}); r.Week != want {
		t.Errorf("week %+v", r.Week)
	}
	if want := (store.Figures{Passes: 1, Aircraft: 1}); r.Prev != want {
		t.Errorf("week before %+v", r.Prev)
	}
	if want := [7]int{1, 1, 1, 1, 1, 2, 1}; r.PassesPerDay != want {
		t.Errorf("per day %v", r.PassesPerDay)
	}

	var got []string
	for _, it := range r.Items {
		got = append(got, it.Time().In(berlin).Format("02 15:04")+" "+it.Callsign+"|"+it.Registration+"|"+it.TypeCode+"|"+it.Einsatz+"|"+it.Rule)
	}
	want := []string{
		"20 10:00 CHX1|D-HXXX|H135|gov|",
		"24 15:00 GAF1|||mil?|Low",
		"19 08:05 DLH1|D-AAAA|A320||Low",
		"22 12:01 |D-EEEE|C172||Low",
		"23 13:02 |D-HFFF|EC35||Heli",
	}
	if len(got) != len(want) || r.MoreItems != 2 {
		t.Fatalf("items %q more %d", got, r.MoreItems)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("item %d: %q, want %q", i, got[i], want[i])
		}
	}

	if want := (Reception{fp(250000), fp(145000), fp(750)}); !eqp(r.Reception.RangeMax, want.RangeMax) ||
		!eqp(r.Reception.RangeTypical, want.RangeTypical) || !eqp(r.Reception.Msgs, want.Msgs) {
		t.Errorf("reception %v %v %v", *r.Reception.RangeMax, *r.Reception.RangeTypical, *r.Reception.Msgs)
	}
	if p := r.PrevReception; !eqp(p.RangeMax, fp(200000)) || !eqp(p.RangeTypical, fp(100000)) || !eqp(p.Msgs, fp(500)) {
		t.Errorf("reception before %+v", p)
	}
	for i, x := range r.RangePerDay {
		var want *float64
		switch i {
		case 0:
			want = fp(190000)
		case 6:
			want = fp(250000)
		}
		if !eqp(x, want) {
			t.Errorf("range day %d: %v", i, x)
		}
	}

	if re := r.Reach; re.Outages != 3 || re.Down != 195*time.Minute || math.Abs(re.Percent-100*(1-195.0/(169*60))) > 1e-9 {
		t.Errorf("reachability %+v", re)
	}

	p := r.Pi
	if !eqp(p.TempMax, fp(52)) || !eqp(p.TempAvg, fp(36)) || !eqp(p.CPUAvg, fp(10)) || !eqp(p.CPUMax, fp(70)) || !eqp(p.MemMax, fp(38)) {
		t.Errorf("pi %v %v %v %v %v", *p.TempMax, *p.TempAvg, *p.CPUAvg, *p.CPUMax, *p.MemMax)
	}
	if p.Disk.Error != "" || p.Disk.TotalBytes == 0 || p.Disk.FreeBytes > p.Disk.TotalBytes {
		t.Errorf("disk %+v", p.Disk)
	}
	if p.Undervoltage != 2 || !p.LastUndervoltage.Equal(bt("2026-10-23 14:20")) {
		t.Errorf("undervoltage %d %v", p.Undervoltage, p.LastUndervoltage)
	}
	if rc := r.Receiver; rc.TempMax != nil || rc.TempAvg != nil || rc.CPUAvg != nil || rc.CPUMax != nil {
		t.Errorf("receiver without values: %+v", rc)
	}

	// An empty week: no values instead of zeros, fully reachable.
	r, err = BuildWeekReport(w, bt("2026-06-01 00:00"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Reception.RangeMax != nil || r.Pi.TempMax != nil || r.RangePerDay[0] != nil || len(r.Items) != 0 ||
		r.Reach.Outages != 0 || r.Reach.Percent != 100 {
		t.Errorf("empty week %+v", r)
	}
}

func TestOutageOpenAfterRestart(t *testing.T) {
	r, got := eventRig(t)
	open, calls := false, 0
	var fail error
	r.e.OutageOpen = func() (bool, error) { calls++; return open, fail }
	t0 := r.now

	fail = store.ErrNoDB // database not open yet: asked again
	r.e.EventTick(true, time.Time{}, false, t0)
	fail, open = nil, true
	r.e.EventTick(true, time.Time{}, false, t0.Add(time.Second))
	if calls != 2 || len(*got) != 1 || (*got)[0].key != EventReceiverOnline {
		t.Fatalf("calls %d events %+v", calls, *got)
	}
	r.e.EventTick(true, time.Time{}, false, t0.Add(2*time.Second))
	if calls != 2 || len(*got) != 1 {
		t.Fatalf("asked again: calls %d events %+v", calls, *got)
	}

	// Nothing open: no event; an outage of this process does not ask.
	r, got = eventRig(t)
	calls = 0
	open = false
	r.e.OutageOpen = func() (bool, error) { calls++; return open, nil }
	r.e.EventTick(true, time.Time{}, false, t0)
	if calls != 1 || len(*got) != 0 {
		t.Fatalf("nothing open: calls %d events %+v", calls, *got)
	}
}
