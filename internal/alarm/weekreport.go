package alarm

import (
	"sort"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/figures/query"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// ReportSource is what the weekly report reads (*store.Writer).
type ReportSource interface {
	PassCount(from, to time.Time) (int, error)
	WeekItems(from, to time.Time) ([]store.WeekItem, error)
	KeyEvents(keys []string, from, to time.Time) ([]store.Event, *store.Event, error)
	Disk() store.DiskInfo
}

// WeekQuery is the reader of the reception figures and the figures of the passes (*query.Q).
type WeekQuery interface {
	Week(r query.Range) (query.Week, error)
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
	Avail                    Availability

	Pi       PiWeek
	Receiver DeviceWeek // device of the receiver, only if it reported values
	Backup   BackupWeek // now
}

// Reception is the reception of one week.
type Reception struct {
	RangeMax     *float64 // m, largest
	RangeTypical *float64 // m, mean of the median ranges
	Msgs         *float64 // messages per second, mean
}

// Availability is the share of the minutes with messages from the receiver among the minutes
// counted in the week (query.Figures.AvailPct: cut to 0.1, not rounded; 100 only without a
// missing minute) and the time that is missing.
type Availability struct {
	Known   bool // minutes were counted; otherwise the line is left out
	Percent float64
	Missing time.Duration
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

// BackupWeek says whether a backup is due (SPEC 8) and how many days ago the last one was downloaded.
type BackupWeek struct {
	Due  bool
	Days int // -1 = never
}

func backupWeek(f *backup.StateFile, now time.Time) BackupWeek {
	if f == nil {
		return BackupWeek{}
	}
	s, b := f.Load(), BackupWeek{Days: -1}
	b.Due = s.Due(now) && !s.Damage.Any()
	if d, ok := s.Days(now); ok {
		b.Days = d
	}
	return b
}

// BuildWeekReport collects the figures of the week starting at monday (local 00:00) and of the
// week before. The reception, the figures of the passes and the values of the devices come
// from q.
func BuildWeekReport(src ReportSource, q WeekQuery, monday time.Time) (WeekReport, error) {
	loc := monday.Location()
	day := func(i int) time.Time {
		y, m, d := monday.Date()
		return time.Date(y, m, d+i, 0, 0, 0, 0, loc)
	}
	r := WeekReport{From: monday, To: day(7)}
	prev := day(-7)
	week, err := q.Week(query.Range{From: r.From, To: r.To, Loc: loc})
	if err != nil {
		return r, err
	}
	before, err := q.Week(query.Range{From: prev, To: r.From, Loc: loc})
	if err != nil {
		return r, err
	}
	r.Week, r.Prev = week.Stats.Passes, before.Stats.Passes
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

	w := week.Reception.Total
	r.Reception, r.PrevReception = receptionOf(w), receptionOf(before.Reception.Total)
	for i, d := range week.Reception.Days {
		if i < len(r.RangePerDay) && d.RangeMaxM > 0 {
			r.RangePerDay[i] = ptr(d.RangeMaxM)
		}
	}
	if w.Expected > 0 {
		r.Avail = Availability{Known: true, Percent: w.AvailPct(), Missing: time.Duration(w.Missing) * time.Minute}
	}
	r.Pi.DeviceWeek = device(w.Vals[metrics.SysTemp], w.Vals[metrics.SysCPU])
	r.Pi.MemMax = vmax(w.Vals[metrics.SysMem])
	r.Receiver = device(w.Vals[metrics.RcvTemp], w.Vals[metrics.RcvCPU])
	r.Pi.Disk = src.Disk()

	uv, _, err := src.KeyEvents([]string{EventUndervoltage}, r.From, r.To)
	if err != nil {
		return r, err
	}
	r.Pi.Undervoltage = len(uv)
	if len(uv) > 0 {
		r.Pi.LastUndervoltage = time.UnixMilli(uv[len(uv)-1].TS)
	}
	return r, nil
}

func ptr(v float64) *float64 { return &v }

// vmax is the largest value of v, nil without one.
func vmax(v query.Value) *float64 {
	if v.N == 0 {
		return nil
	}
	return ptr(v.Max)
}

// receptionOf takes the reception of a week from its figures; what is not there stays nil
// (the median range is only there for weeks without converted rows of version 1.x).
func receptionOf(f query.Figures) Reception {
	var r Reception
	if f.RangeMaxM > 0 {
		r.RangeMax = ptr(f.RangeMaxM)
	}
	if f.RangeMedM > 0 {
		r.RangeTypical = ptr(f.RangeMedM)
	}
	if f.Minutes > 0 {
		r.Msgs = ptr(f.MsgsPerSec())
	}
	return r
}

// device is the temperature and the CPU load of a device, each only with values.
func device(temp, cpu query.Value) DeviceWeek {
	var d DeviceWeek
	if temp.N > 0 {
		d.TempMax, d.TempAvg = ptr(temp.Max), ptr(temp.Mean)
	}
	if cpu.N > 0 {
		d.CPUMax, d.CPUAvg = ptr(cpu.Max), ptr(cpu.Mean)
	}
	return d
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
