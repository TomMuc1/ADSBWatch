package alarm

import (
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/einsatz"
	"adsbwatch/internal/figures"
	"adsbwatch/internal/figures/query"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// memFigures is a query.Source over blocks in memory.
type memFigures struct {
	hours []*figures.Block
	cs    int64
}

func (m *memFigures) ReadNeeded(from, to, res int64, need store.Need) ([]*figures.Block, bool, error) {
	var out []*figures.Block
	if res == figures.Hour {
		for _, b := range m.hours {
			if b.TS >= from && b.TS < to {
				out = append(out, b.Clone())
			}
		}
	}
	return out, true, nil
}

func (m *memFigures) CountStart() (int64, error) { return m.cs, nil }

// weekFigures holds the hours from Monday 12 October to the end of Sunday 25 October 2026
// (Berlin): 100 messages a second, the range 200 km plus 10 km per day of the week (the week
// before 10 km less), 60 \u00b0C at most and 50 on average, CPU 20 on average and 30 at most, memory
// 35 at most; all of Tuesday 20 October 10:00 but 46 minutes lacks messages.
func weekFigures(t *testing.T) *memFigures {
	t.Helper()
	m := &memFigures{cs: bt("2026-10-12 00:00").Unix()}
	for h := bt("2026-10-12 00:00"); h.Before(bt("2026-10-26 00:00")); h = h.Add(time.Hour) {
		b := figures.NewBlock(h.Unix(), figures.Hour)
		for i := int64(0); i < 60; i++ {
			if h.Equal(bt("2026-10-20 10:00")) && i >= 46 {
				break
			}
			b.SetMinute(h.Unix() + i*60)
		}
		b.Messages = b.Minutes() * 6000
		b.Hist[150000/figures.BinM] = 10
		day := h.In(berlin).Weekday()
		b.RangeMaxM, b.RangeMaxTS = 200000+10000*float64((int(day)+6)%7), h.Unix()
		if h.Before(bt("2026-10-19 00:00")) {
			b.RangeMaxM -= 1000
		}
		for _, x := range []struct {
			k      metrics.Key
			lo, hi float64
		}{{metrics.SysTemp, 40, 60}, {metrics.SysCPU, 10, 30}, {metrics.SysMem, 30, 35}} {
			b.Vals[x.k].Take(x.lo)
			b.Vals[x.k].Take(x.hi)
		}
		m.hours = append(m.hours, b)
	}
	return m
}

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

	q := &query.Q{Src: weekFigures(t), Passes: w, Now: func() time.Time { return now }}
	r, err := BuildWeekReport(w, q, bt("2026-10-19 00:00"))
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

	// 14 minutes of Tuesday 20 October 10:00 have no messages; the week is counted from its
	// Monday (the week before from its Monday, too). Largest range per day: 200 km + 10 km a day.
	if want := (Reception{ptr(260000), ptr(150000), ptr(100)}); !eqp(r.Reception.RangeMax, want.RangeMax) ||
		r.Reception.RangeTypical == nil || math.Abs(*r.Reception.RangeTypical-150000) > 5000 || !eqp(r.Reception.Msgs, want.Msgs) {
		t.Errorf("reception %+v", r.Reception)
	}
	if !eqp(r.PrevReception.RangeMax, ptr(259000)) || !eqp(r.PrevReception.Msgs, ptr(100)) {
		t.Errorf("reception of the week before %+v", r.PrevReception)
	}
	for i, x := range r.RangePerDay {
		if !eqp(x, ptr(200000+10000*float64(i))) {
			t.Errorf("range of day %d: %v", i, x)
		}
	}
	if a := r.Avail; !a.Known || a.Missing != 14*time.Minute || a.Percent != math.Floor(100*(1-14.0/(169*60))*10)/10 {
		t.Errorf("availability %+v", a)
	}
	if d := r.Pi.DeviceWeek; !eqp(d.TempMax, ptr(60)) || !eqp(d.TempAvg, ptr(50)) || !eqp(d.CPUMax, ptr(30)) || !eqp(d.CPUAvg, ptr(20)) ||
		!eqp(r.Pi.MemMax, ptr(35)) {
		t.Errorf("pi %+v mem %v", d, r.Pi.MemMax)
	}
	if d := r.Receiver; d.TempMax != nil || d.CPUAvg != nil {
		t.Errorf("receiver without values: %+v", d)
	}

	p := r.Pi
	if p.Disk.Error != "" || p.Disk.TotalBytes == 0 || p.Disk.FreeBytes > p.Disk.TotalBytes {
		t.Errorf("disk %+v", p.Disk)
	}
	if p.Undervoltage != 2 || !p.LastUndervoltage.Equal(bt("2026-10-23 14:20")) {
		t.Errorf("undervoltage %d %v", p.Undervoltage, p.LastUndervoltage)
	}

	// An empty week: no values instead of zeros, fully reachable.
	r, err = BuildWeekReport(w, q, bt("2026-06-01 00:00"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Reception.RangeMax != nil || r.Pi.TempMax != nil || r.RangePerDay[0] != nil || len(r.Items) != 0 ||
		r.Avail.Known {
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

// An outage that was reported before a restart of the service is not reported again, only its end.
func TestOutageGoesOnAfterRestart(t *testing.T) {
	r := newRig(t)
	r.e.OutageOpen = func() (bool, error) { return true, nil }
	var events []string
	r.e.Event = func(_ time.Time, _, msg string) { events = append(events, i18n.PackedKey(msg)) }
	since := r.now
	tick := func(online bool) {
		r.now = r.now.Add(time.Hour)
		r.e.SystemTick(online, since, "", r.now)
		r.e.EventTick(online, since, false, r.now)
		r.e.wg.Wait()
	}
	tick(false)
	tick(false)
	if r.count() != 0 || len(events) != 0 {
		t.Errorf("reported again: %v, %v", r.mails, events)
	}
	tick(true)
	tick(true)
	if r.count() != 1 || strings.Join(events, ",") != EventReceiverOnline {
		t.Errorf("the end: %v, %v", r.mails, events)
	}
	since = r.now
	tick(false)
	if r.count() != 2 || len(events) != 2 {
		t.Errorf("a new outage: %v, %v", r.mails, events)
	}
}

// The receiver is back before the first look after a restart: the mail about the end still goes out.
func TestOutageOverAfterRestart(t *testing.T) {
	r := newRig(t)
	r.e.OutageOpen = func() (bool, error) { return true, nil }
	r.e.Event = func(time.Time, string, string) {}
	for i := 0; i < 2; i++ {
		r.e.SystemTick(true, time.Time{}, "", r.now)
		r.e.EventTick(true, time.Time{}, false, r.now)
		r.e.wg.Wait()
	}
	if r.count() != 1 {
		t.Errorf("mails %v", r.mails)
	}
}
