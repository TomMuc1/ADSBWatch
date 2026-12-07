// Package sysinfo reads load, temperature, memory, traffic, the WLAN signal and the
// undervoltage alarm of the computer ADSBWatch runs on from /proc and /sys.
// Everything is readable without special rights. It is only active on Linux.
//
// The throttling state is left out on purpose: it is only available through
// vcgencmd or /dev/vcio, which the service has no access to.
package sysinfo

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Snapshot holds the values of one reading. A nil field means that the value is
// not available. The rates need two readings.
type Snapshot struct {
	CPU       *float64      `json:"cpu_pct,omitempty"`   // all cores together, 0 to 100
	Cores     []float64     `json:"cpu_cores,omitempty"` // per core, 0 to 100; only with more than one core
	Temp      *float64      `json:"temp_c,omitempty"`
	MemPct    *float64      `json:"mem_pct,omitempty"`
	MemUsed   *float64      `json:"mem_used_bytes,omitempty"`
	MemTotal  *float64      `json:"mem_total_bytes,omitempty"`
	Swap      *float64      `json:"swap_bytes,omitempty"` // used
	NetRx     *float64      `json:"net_rx,omitempty"`     // bytes per second
	NetTx     *float64      `json:"net_tx,omitempty"`
	DiskRead  *float64      `json:"disk_r,omitempty"` // bytes per second
	DiskWrite *float64      `json:"disk_w,omitempty"`
	SDCard    bool          `json:"sd_card"`            // the disk values are those of the memory card
	WLAN      *float64      `json:"wlan_dbm,omitempty"` // signal of the connected WLAN
	Power     *Undervoltage `json:"undervoltage,omitempty"`
	Info      *Info         `json:"info,omitempty"`
}

// Undervoltage is the alarm of the power supply. Seen and LastMS only cover the
// time since the service started.
type Undervoltage struct {
	Now    bool  `json:"now"`
	Seen   bool  `json:"seen"`
	LastMS int64 `json:"last_ms,omitempty"` // when it was last read as active, UTC ms
}

const sectorSize = 512 // the unit of /proc/diskstats, whatever the device uses

var (
	sdCard    = regexp.MustCompile(`^mmcblk[0-9]+$`) // whole devices only
	otherDisk = regexp.MustCompile(`^(sd[a-z]+|nvme[0-9]+n[0-9]+)$`)
)

// counters are the two running totals of a network interface or a disk.
type counters [2]uint64

// cpuTime is the busy and the total time of all cores or of one.
type cpuTime struct{ busy, total uint64 }

type reading struct {
	ts        time.Time
	cpu       *cpuTime            // all cores, nil if not readable
	cores     []cpuTime           // cpu0, cpu1 … in order; nil if not readable
	net, disk map[string]counters // by name, nil if not readable
}

// Reader reads the values. Read is meant to be called from one goroutine at a
// regular interval, Last may be called from any.
type Reader struct {
	root string // "/" outside of tests; empty = nothing to read
	prev reading

	powerSeen bool
	powerLast time.Time

	staticRead bool
	static     static
	ifaces     func() []Iface // nil = no addresses

	mu   sync.Mutex
	last *Snapshot
}

// New creates a Reader for the file system below root. An empty root yields a
// Reader without any values.
func New(root string) *Reader { return &Reader{root: root} }

// NewSystem creates a Reader for this computer. Only on the computer itself
// ("/") are its network addresses listed, never in the demo of the Mac.
func NewSystem() *Reader {
	r := New(defaultRoot())
	if r.root == "/" {
		r.ifaces = systemIfaces
	}
	return r
}

// Last returns the snapshot of the latest Read, nil if it had no value. It must
// not be changed.
func (r *Reader) Last() *Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// Read takes a new snapshot, nil if there is no value at all.
func (r *Reader) Read(now time.Time) *Snapshot {
	if r.root == "" {
		return nil
	}
	s := &Snapshot{}
	cur := reading{ts: now}
	dt := now.Sub(r.prev.ts).Seconds()
	if r.prev.ts.IsZero() {
		dt = 0
	}

	cur.cpu, cur.cores = r.cpuTimes()
	if cur.cpu != nil && r.prev.cpu != nil {
		s.CPU = load(*r.prev.cpu, *cur.cpu)
	}
	if n := len(cur.cores); n > 1 && n == len(r.prev.cores) {
		s.Cores = make([]float64, n)
		for i := range cur.cores {
			v := load(r.prev.cores[i], cur.cores[i])
			if v == nil {
				s.Cores = nil
				break
			}
			s.Cores[i] = *v
		}
	}
	if v, ok := r.integer("sys/class/thermal/thermal_zone0/temp"); ok {
		s.Temp = number(float64(v) / 1000)
	}
	r.memory(s)
	cur.net = r.interfaces()
	s.NetRx, s.NetTx = rates(r.prev.net, cur.net, dt, 1)
	cur.disk, s.SDCard = r.disks()
	s.DiskRead, s.DiskWrite = rates(r.prev.disk, cur.disk, dt, sectorSize)
	s.WLAN = r.wlan()
	s.Power = r.undervoltage(now)
	s.Info = r.info(s.MemTotal)
	r.prev = cur

	if s.empty() {
		s = nil
	}
	r.mu.Lock()
	r.last = s
	r.mu.Unlock()
	return s
}

func number(v float64) *float64 { return &v }

// empty reports whether the snapshot has no value at all.
func (s *Snapshot) empty() bool {
	for _, v := range []*float64{s.CPU, s.Temp, s.MemPct, s.MemUsed, s.MemTotal, s.Swap, s.NetRx, s.NetTx,
		s.DiskRead, s.DiskWrite, s.WLAN} {
		if v != nil {
			return false
		}
	}
	return s.Cores == nil && s.Power == nil && s.Info == nil
}

// load returns the busy share in % between two readings, nil if no time passed
// or a counter ran backwards.
func load(prev, cur cpuTime) *float64 {
	if cur.total <= prev.total || cur.busy < prev.busy {
		return nil
	}
	busy, total := cur.busy-prev.busy, cur.total-prev.total
	if busy > total {
		return nil
	}
	return number(float64(busy) / float64(total) * 100)
}

func (r *Reader) file(name string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(name)))
	return string(b), err == nil
}

func (r *Reader) integer(name string) (int64, bool) {
	s, ok := r.file(name)
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return v, err == nil
}

// numbers parses all fields as unsigned numbers.
func numbers(fields []string) ([]uint64, bool) {
	out := make([]uint64, len(fields))
	for i, f := range fields {
		v, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			return nil, false
		}
		out[i] = v
	}
	return out, true
}

// cpuTimes reads the lines of all cores and of each core in /proc/stat. The cores
// are only returned if they are numbered from 0 without a gap.
func (r *Reader) cpuTimes() (all *cpuTime, cores []cpuTime) {
	s, ok := r.file("proc/stat")
	if !ok {
		return nil, nil
	}
	coresOK := true
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || !strings.HasPrefix(f[0], "cpu") {
			continue
		}
		t, ok := cpuLine(f[1:])
		if f[0] == "cpu" {
			if ok && all == nil {
				all = &t
			}
			continue
		}
		if n, err := strconv.Atoi(f[0][3:]); !ok || err != nil || n != len(cores) {
			coresOK = false
		} else {
			cores = append(cores, t)
		}
	}
	if !coresOK {
		cores = nil
	}
	return all, cores
}

// cpuLine adds up the times of one line of /proc/stat: user, nice, system, idle,
// iowait, irq, softirq, steal. The guest times are already part of user and nice.
func cpuLine(f []string) (cpuTime, bool) {
	if len(f) > 8 {
		f = f[:8]
	}
	v, ok := numbers(f)
	if !ok {
		return cpuTime{}, false
	}
	var t cpuTime
	for i, x := range v {
		t.total += x
		if i != 3 && i != 4 { // idle, iowait
			t.busy += x
		}
	}
	return t, true
}

// wlan reads the signal level of the first WLAN interface in /proc/net/wireless
// (dBm). The kernel writes it with a dot behind the number.
func (r *Reader) wlan() *float64 {
	s, ok := r.file("proc/net/wireless")
	if !ok {
		return nil
	}
	for _, line := range strings.Split(s, "\n") {
		i := strings.IndexByte(line, ':')
		if i < 0 || !strings.HasPrefix(strings.TrimSpace(line[:i]), "wlan") {
			continue
		}
		f := strings.Fields(line[i+1:]) // status, link, level, noise …
		if len(f) < 3 {
			return nil
		}
		v, err := strconv.ParseFloat(strings.TrimSuffix(f[2], "."), 64)
		if err != nil || v < -120 || v > -1 {
			return nil
		}
		return number(v)
	}
	return nil
}

func (r *Reader) memory(s *Snapshot) {
	text, ok := r.file("proc/meminfo")
	if !ok {
		return
	}
	kb := map[string]uint64{}
	for _, line := range strings.Split(text, "\n") {
		if f := strings.Fields(line); len(f) >= 2 {
			if v, err := strconv.ParseUint(f[1], 10, 64); err == nil {
				kb[strings.TrimSuffix(f[0], ":")] = v
			}
		}
	}
	total, hasTotal := kb["MemTotal"]
	free, hasFree := kb["MemAvailable"]
	if hasTotal && hasFree && total > 0 && free <= total {
		s.MemTotal = number(float64(total) * 1024)
		s.MemUsed = number(float64(total-free) * 1024)
		s.MemPct = number(float64(total-free) / float64(total) * 100)
	}
	swapTotal, hasTotal := kb["SwapTotal"]
	swapFree, hasFree := kb["SwapFree"]
	if hasTotal && hasFree && swapFree <= swapTotal {
		s.Swap = number(float64(swapTotal-swapFree) * 1024)
	}
}

// interfaces reads received and sent bytes per network interface. The loopback
// and the virtual interfaces of Docker are left out.
func (r *Reader) interfaces() map[string]counters {
	s, ok := r.file("proc/net/dev")
	if !ok {
		return nil
	}
	var out map[string]counters
	for _, line := range strings.Split(s, "\n") {
		i := strings.IndexByte(line, ':')
		if i < 0 {
			continue // header
		}
		name := strings.TrimSpace(line[:i])
		if name == "lo" || strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "br-") {
			continue
		}
		f := strings.Fields(line[i+1:])
		if len(f) < 9 {
			continue
		}
		v, ok := numbers([]string{f[0], f[8]})
		if !ok {
			continue
		}
		if out == nil {
			out = map[string]counters{}
		}
		out[name] = counters{v[0], v[1]}
	}
	return out
}

// disks reads read and written sectors of the memory cards or, without one, of
// the other disks. sd reports which of the two it is.
func (r *Reader) disks() (out map[string]counters, sd bool) {
	s, ok := r.file("proc/diskstats")
	if !ok {
		return nil, false
	}
	cards, others := map[string]counters{}, map[string]counters{}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		var into map[string]counters
		switch {
		case sdCard.MatchString(f[2]):
			into = cards
		case otherDisk.MatchString(f[2]):
			into = others
		default:
			continue
		}
		if v, ok := numbers([]string{f[5], f[9]}); ok {
			into[f[2]] = counters{v[0], v[1]}
		}
	}
	if len(cards) > 0 {
		return cards, true
	}
	if len(others) > 0 {
		return others, false
	}
	return nil, false
}

// rates turns the counters of two readings dt seconds apart into units per
// second, added up over the devices present in both. A counter running backwards
// (restart, overflow) discards the reading.
func rates(prev, cur map[string]counters, dt, unit float64) (*float64, *float64) {
	if dt <= 0 {
		return nil, nil
	}
	var sum [2]float64
	found := false
	for name, c := range cur {
		p, ok := prev[name]
		if !ok {
			continue
		}
		if c[0] < p[0] || c[1] < p[1] {
			return nil, nil
		}
		found = true
		sum[0] += float64(c[0] - p[0])
		sum[1] += float64(c[1] - p[1])
	}
	if !found {
		return nil, nil
	}
	return number(sum[0] * unit / dt), number(sum[1] * unit / dt)
}

// undervoltage reads the alarm of the Raspberry Pi's firmware sensor. The number
// of its hwmon folder differs from computer to computer.
func (r *Reader) undervoltage(now time.Time) *Undervoltage {
	dirs, err := filepath.Glob(filepath.Join(r.root, "sys", "class", "hwmon", "hwmon*"))
	if err != nil {
		return nil
	}
	for _, d := range dirs {
		name, err := os.ReadFile(filepath.Join(d, "name"))
		if err != nil || strings.TrimSpace(string(name)) != "rpi_volt" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(d, "in0_lcrit_alarm"))
		if err != nil {
			return nil
		}
		v := strings.TrimSpace(string(b))
		if v != "0" && v != "1" {
			return nil
		}
		if v == "1" {
			r.powerSeen, r.powerLast = true, now
		}
		u := &Undervoltage{Now: v == "1", Seen: r.powerSeen}
		if r.powerSeen {
			u.LastMS = r.powerLast.UnixMilli()
		}
		return u
	}
	return nil
}
