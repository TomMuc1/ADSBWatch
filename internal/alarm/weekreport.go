package alarm

import (
	"sort"
	"strconv"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// ReportSource is what the weekly report reads (*store.Writer).
type ReportSource interface {
	Figures(from, to time.Time) (store.Figures, error)
	PassCount(from, to time.Time) (int, error)
	WeekItems(from, to time.Time) ([]store.WeekItem, error)
	ReadMetrics(res, from, to int64, fn func(ts int64, v *metrics.Values)) (bool, error)
	KeyEvents(keys []string, from, to time.Time) ([]store.Event, *store.Event, error)
	Disk() store.DiskInfo
}

// WeekItemsShown is the number of missions and alarms listed in the weekly summary.
const WeekItemsShown = 5

// WeekReport holds the figures of the weekly summary (SPEC 7). Pointers are nil where there is
// no value: such lines are left out, never shown as 0.
type WeekReport struct {
	From, To time.Time // Monday 00:00 of the week and of the following week, local time

	Week, Prev   store.Figures
	PassesPerDay [7]int // Monday first

	Items     []store.WeekItem // at most WeekItemsShown: missions first, then by time
	MoreItems int              // missions and alarms not listed

	Reception, PrevReception Reception
	RangePerDay              [7]*float64 // largest range per day (m)
	Reach                    Reachability

	Pi       PiWeek
	Receiver DeviceWeek // device of the receiver, only if it reported values
}

// Reception is the reception of one week.
type Reception struct {
	RangeMax     *float64 // m, largest
	RangeTypical *float64 // m, mean of the median ranges
	Msgs         *float64 // messages per second, mean
}

// Reachability are the receiver outages within the week.
type Reachability struct {
	Outages int
	Down    time.Duration
	Percent float64 // share of the week the receiver was reachable
}

// DeviceWeek are temperature (°C) and CPU (%) of a device over the week.
type DeviceWeek struct {
	TempMax, TempAvg, CPUAvg, CPUMax *float64
}

// PiWeek are the values of this computer.
type PiWeek struct {
	DeviceWeek
	MemMax           *float64       // %
	Disk             store.DiskInfo // now; Error set if unknown
	Undervoltage     int            // undervoltage events of the week
	LastUndervoltage time.Time      // zero without one
}

// BuildWeekReport collects the figures of the week starting at monday (local 00:00) and of the
// week before.
func BuildWeekReport(src ReportSource, monday time.Time) (WeekReport, error) {
	loc := monday.Location()
	day := func(i int) time.Time {
		y, m, d := monday.Date()
		return time.Date(y, m, d+i, 0, 0, 0, 0, loc)
	}
	r := WeekReport{From: monday, To: day(7)}
	prev := day(-7)
	var err error
	if r.Week, err = src.Figures(r.From, r.To); err != nil {
		return r, err
	}
	if r.Prev, err = src.Figures(prev, r.From); err != nil {
		return r, err
	}
	for i := range r.PassesPerDay {
		if r.PassesPerDay[i], err = src.PassCount(day(i), day(i+1)); err != nil {
			return r, err
		}
	}

	items, err := src.WeekItems(r.From, r.To)
	if err != nil {
		return r, err
	}
	sort.SliceStable(items, func(i, j int) bool {
		if a, b := items[i].Mission(), items[j].Mission(); a != b {
			return a
		}
		return items[i].Time().Before(items[j].Time())
	})
	if len(items) > WeekItemsShown {
		r.MoreItems = len(items) - WeekItemsShown
		items = items[:WeekItemsShown]
	}
	r.Items = items

	// Reception and devices from the hourly values.
	var week, before metrics.Merger
	var days [7]metrics.Merger
	_, err = src.ReadMetrics(3600, prev.UnixMilli(), r.To.UnixMilli()-1, func(ts int64, v *metrics.Values) {
		t := time.UnixMilli(ts)
		if t.Before(r.From) {
			before.Add(v)
			return
		}
		week.Add(v)
		for i := 6; i >= 0; i-- {
			if !t.Before(day(i)) {
				days[i].Add(v)
				break
			}
		}
	})
	if err != nil {
		return r, err
	}
	w, b := week.Values(), before.Values()
	r.Reception, r.PrevReception = reception(&w), reception(&b)
	for i := range days {
		v := days[i].Values()
		r.RangePerDay[i] = vmax(v[metrics.RangeMax])
	}
	r.Pi.DeviceWeek = device(w[metrics.SysTemp], w[metrics.SysCPU])
	r.Pi.MemMax = vmax(w[metrics.SysMem])
	r.Receiver = device(w[metrics.RcvTemp], w[metrics.RcvCPU])
	r.Pi.Disk = src.Disk()

	uv, _, err := src.KeyEvents([]string{EventUndervoltage}, r.From, r.To)
	if err != nil {
		return r, err
	}
	r.Pi.Undervoltage = len(uv)
	if len(uv) > 0 {
		r.Pi.LastUndervoltage = time.UnixMilli(uv[len(uv)-1].TS)
	}

	ev, last, err := src.KeyEvents([]string{EventReceiverOffline, EventReceiverOnline}, r.From, r.To)
	if err != nil {
		return r, err
	}
	r.Reach = reach(ev, last, r.From, r.To)
	return r, nil
}

func reception(v *metrics.Values) Reception {
	return Reception{vmax(v[metrics.RangeMax]), vavg(v[metrics.RangeMed]), vavg(v[metrics.Msgs])}
}

func device(temp, cpu metrics.Value) DeviceWeek {
	return DeviceWeek{vmax(temp), vavg(temp), vavg(cpu), vmax(cpu)}
}

func vavg(v metrics.Value) *float64 {
	if !v.OK() {
		return nil
	}
	f := float64(v.Avg)
	return &f
}

func vmax(v metrics.Value) *float64 {
	if !v.OK() {
		return nil
	}
	f := float64(v.Max)
	return &f
}

// reach turns the outage events (oldest first, last = newest before from) into the outages
// within [from, to). An outage runs from its "since" to the next "online"; a second "offline"
// before that belongs to the same outage. One still open at the end runs to the end.
func reach(ev []store.Event, last *store.Event, from, to time.Time) Reachability {
	var r Reachability
	down := false
	var start time.Time
	offline := func(e store.Event) {
		if down {
			return
		}
		down = true
		start = time.UnixMilli(e.TS)
		if ms, err := strconv.ParseInt(i18n.PackedArg(e.Message, "since"), 10, 64); err == nil && ms > 0 && ms <= e.TS {
			start = time.UnixMilli(ms)
		}
	}
	end := func(t time.Time) {
		down = false
		s := start
		if s.Before(from) {
			s = from
		}
		if t.After(to) {
			t = to
		}
		if t.After(s) {
			r.Outages++
			r.Down += t.Sub(s)
		}
	}
	if last != nil && i18n.PackedKey(last.Message) == EventReceiverOffline {
		offline(*last)
	}
	for _, e := range ev {
		switch i18n.PackedKey(e.Message) {
		case EventReceiverOffline:
			offline(e)
		case EventReceiverOnline:
			if down {
				end(time.UnixMilli(e.TS))
			}
		}
	}
	if down {
		end(to)
	}
	r.Percent = 100
	if span := to.Sub(from); span > 0 {
		r.Percent = 100 * (1 - float64(r.Down)/float64(span))
	}
	return r
}

// OutageOpen reports whether the newest receiver event before now is "offline": an outage
// whose end this process did not see (restart in between).
func OutageOpen(src interface {
	KeyEvents(keys []string, from, to time.Time) ([]store.Event, *store.Event, error)
}, now time.Time) (bool, error) {
	_, last, err := src.KeyEvents([]string{EventReceiverOffline, EventReceiverOnline}, now, now)
	if err != nil {
		return false, err
	}
	return last != nil && i18n.PackedKey(last.Message) == EventReceiverOffline, nil
}
