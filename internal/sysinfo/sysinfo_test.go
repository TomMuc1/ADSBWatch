package sysinfo

import (
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

// fake copies the invented files of a computer into a folder the test can change.
func fake(t *testing.T, name string) string {
	t.Helper()
	src, dst := filepath.Join("..", "..", "testdata", "sysinfo", name), t.TempDir()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		write(t, dst, filepath.ToSlash(rel), string(b))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func write(t *testing.T, root, name, text string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// edit replaces old, which must occur, by new.
func edit(t *testing.T, root, name, old, new string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil || !strings.Contains(string(b), old) {
		t.Fatalf("%s: %q not found (%v)", name, old, err)
	}
	write(t, root, name, strings.Replace(string(b), old, new, 1))
}

func check(t *testing.T, what string, got *float64, want float64) {
	t.Helper()
	if got == nil || math.Abs(*got-want) > 0.001 {
		s := "nothing"
		if got != nil {
			s = fmt.Sprint(*got)
		}
		t.Errorf("%s: got %s, want %v", what, s, want)
	}
}

func absent(t *testing.T, what string, got ...*float64) {
	t.Helper()
	for _, v := range got {
		if v != nil {
			t.Errorf("%s: unexpected value %v", what, *v)
		}
	}
}

func TestPi4(t *testing.T) {
	root := fake(t, "pi4")
	r := New(root)
	s := r.Read(t0)
	if s == nil {
		t.Fatal("no values")
	}
	absent(t, "first reading", s.CPU, s.NetRx, s.NetTx, s.DiskRead, s.DiskWrite)
	check(t, "temperature", s.Temp, 51.7)
	check(t, "memory total", s.MemTotal, 1945600*1024)
	check(t, "memory used", s.MemUsed, 716800*1024)
	check(t, "memory %", s.MemPct, 716800.0/1945600*100)
	check(t, "swap", s.Swap, 5120*1024)
	if !s.SDCard {
		t.Error("memory card not recognised")
	}

	// 5 s later: 300 of 2000 ticks busy; the virtual interfaces, the partitions,
	// zram and the USB stick must not count.
	edit(t, root, "proc/stat", "cpu  10000 0 5000 80000 4000", "cpu  10200 0 5100 81600 4100")
	edit(t, root, "proc/net/dev", "eth0: 8000000", "eth0: 8180000")
	edit(t, root, "proc/net/dev", "2000000    3000", "2025000    3000")
	edit(t, root, "proc/net/dev", "wlan0:  100000", "wlan0:  105000")
	edit(t, root, "proc/net/dev", "lo: 5000000", "lo: 9000000")
	edit(t, root, "proc/net/dev", "docker0: 700000", "docker0: 900000")
	edit(t, root, "proc/diskstats", "mmcblk0 500 10 40000 900 800 20 60000", "mmcblk0 501 10 40010 900 801 20 60090")
	edit(t, root, "proc/diskstats", "mmcblk0p2 450 10 38000", "mmcblk0p2 451 10 39000")
	edit(t, root, "proc/diskstats", "sda 100 0 9000", "sda 100 0 19000")
	edit(t, root, "proc/diskstats", "zram0 90 0 720", "zram0 90 0 7200")
	s = r.Read(t0.Add(5 * time.Second))
	check(t, "CPU", s.CPU, 15)
	check(t, "received", s.NetRx, 185000/5.0)
	check(t, "sent", s.NetTx, 25000/5.0)
	check(t, "read", s.DiskRead, 10*512/5.0)
	check(t, "written", s.DiskWrite, 90*512/5.0)
	if r.Last() != s {
		t.Error("Last is not the latest snapshot")
	}
}

func TestPiZero(t *testing.T) {
	r := New(fake(t, "pizero"))
	r.Read(t0)
	s := r.Read(t0.Add(5 * time.Second))
	// nothing happened: rates of zero, but no CPU value without any tick
	absent(t, "CPU without ticks", s.CPU)
	check(t, "temperature", s.Temp, 42.232)
	check(t, "memory %", s.MemPct, 50)
	check(t, "swap", s.Swap, 0)
	check(t, "received", s.NetRx, 0)
	check(t, "written", s.DiskWrite, 0)
	if !s.SDCard || s.Power == nil || s.Power.Now || s.Power.Seen {
		t.Errorf("snapshot: %+v %+v", s, s.Power)
	}
}

func TestCountersBackwards(t *testing.T) {
	root := fake(t, "pi4")
	r := New(root)
	r.Read(t0)
	edit(t, root, "proc/stat", "cpu  10000", "cpu  100")
	edit(t, root, "proc/net/dev", "eth0: 8000000", "eth0:     500")
	edit(t, root, "proc/diskstats", "60000 1500", "100 1500")
	s := r.Read(t0.Add(5 * time.Second))
	absent(t, "backwards", s.CPU, s.NetRx, s.NetTx, s.DiskRead, s.DiskWrite)
	// the next reading starts from the new values
	edit(t, root, "proc/net/dev", "eth0:     500", "eth0:    5500")
	check(t, "afterwards", r.Read(t0.Add(10*time.Second)).NetRx, 1000)
	// a clock that did not move gives no rate
	absent(t, "no time passed", r.Read(t0.Add(10*time.Second)).NetRx)
}

// A new interface, e.g. a tunnel just set up, must not appear as a peak.
func TestNewInterface(t *testing.T) {
	root := fake(t, "pizero")
	r := New(root)
	r.Read(t0)
	edit(t, root, "proc/net/dev", " wlan0:", "  tun0: 900000000 1 0 0 0 0 0 0 900000000 1 0 0 0 0 0 0\n wlan0:")
	check(t, "new interface", r.Read(t0.Add(5*time.Second)).NetRx, 0)
}

func TestOtherDisks(t *testing.T) {
	root := fake(t, "pi4")
	write(t, root, "proc/diskstats", "8 0 sda 1 0 100 0 1 0 200 0\n8 1 sda1 1 0 50 0 1 0 50 0\n259 0 nvme0n1 1 0 10 0 1 0 20 0\n259 1 nvme0n1p1 1 0 5 0 1 0 5 0\n")
	r := New(root)
	r.Read(t0)
	edit(t, root, "proc/diskstats", "sda 1 0 100 0 1 0 200", "sda 1 0 105 0 1 0 210")
	edit(t, root, "proc/diskstats", "nvme0n1 1 0 10 0 1 0 20", "nvme0n1 1 0 15 0 1 0 30")
	s := r.Read(t0.Add(5 * time.Second))
	check(t, "read", s.DiskRead, 10*512/5.0)
	check(t, "written", s.DiskWrite, 20*512/5.0)
	if s.SDCard {
		t.Error("no memory card here")
	}
}

func TestUndervoltage(t *testing.T) {
	root := fake(t, "pi4")
	const alarm = "sys/class/hwmon/hwmon1/in0_lcrit_alarm"
	r := New(root)
	read := func(sec int, value string) *Undervoltage {
		write(t, root, alarm, value+"\n")
		return r.Read(t0.Add(time.Duration(sec) * time.Second)).Power
	}
	if u := read(0, "0"); u == nil || *u != (Undervoltage{}) {
		t.Errorf("fine: %+v", u)
	}
	at := t0.Add(5 * time.Second).UnixMilli()
	if u := read(5, "1"); u == nil || *u != (Undervoltage{Now: true, Seen: true, LastMS: at}) {
		t.Errorf("now: %+v", u)
	}
	if u := read(10, "0"); u == nil || *u != (Undervoltage{Seen: true, LastMS: at}) {
		t.Errorf("before: %+v", u)
	}
	if u := read(15, "x"); u != nil {
		t.Errorf("garbage: %+v", u)
	}
	os.Remove(filepath.Join(root, filepath.FromSlash(alarm)))
	if u := r.Read(t0.Add(20 * time.Second)).Power; u != nil {
		t.Errorf("file gone: %+v", u)
	}
}

func TestMissingAndBrokenFiles(t *testing.T) {
	root := t.TempDir()
	r := New(root)
	if s := r.Read(t0); s != nil || r.Last() != nil {
		t.Errorf("empty: %+v", s)
	}
	write(t, root, "sys/class/thermal/thermal_zone0/temp", "48000\n")
	s := r.Read(t0.Add(5 * time.Second))
	if s == nil {
		t.Fatal("temperature alone")
	}
	check(t, "temperature", s.Temp, 48)
	absent(t, "the rest", s.CPU, s.MemPct, s.MemUsed, s.MemTotal, s.Swap, s.NetRx, s.DiskRead)
	if s.Power != nil {
		t.Errorf("power: %+v", s.Power)
	}
	write(t, root, "sys/class/thermal/thermal_zone0/temp", "hot\n")
	write(t, root, "proc/stat", "cpu  a b c d\n")
	write(t, root, "proc/meminfo", "MemTotal: 100 kB\n") // MemAvailable is missing
	write(t, root, "proc/net/dev", "eth0: 1 2\n")
	write(t, root, "proc/diskstats", "179 0 mmcblk0 x\n")
	if s := r.Read(t0.Add(10 * time.Second)); s != nil {
		t.Errorf("broken: %+v", s)
	}
}

func TestNoRoot(t *testing.T) {
	if s := New("").Read(t0); s != nil {
		t.Errorf("%+v", s)
	}
}
