package main

import (
	"testing"

	"adsbwatch/internal/metrics"
	"adsbwatch/internal/sysinfo"
)

func TestSystemValues(t *testing.T) {
	if v := systemValues(nil); v != nil {
		t.Errorf("nil: %v", v)
	}
	n := func(v float64) *float64 { return &v }
	s := &sysinfo.Snapshot{CPU: n(1), Temp: n(2), MemPct: n(3), Swap: n(4), NetRx: n(5), NetTx: n(6), DiskRead: n(7),
		DiskWrite: n(8), MemUsed: n(9), MemTotal: n(10)}
	got := systemValues(s)
	for i, k := range []metrics.Key{metrics.SysCPU, metrics.SysTemp, metrics.SysMem, metrics.SysSwap,
		metrics.NetRx, metrics.NetTx, metrics.DiskRead, metrics.DiskWrite} {
		if got[k] != float64(i+1) {
			t.Errorf("%s: %v", k, got[k])
		}
	}
	if len(got) != 8 {
		t.Errorf("%d values: %v", len(got), got)
	}
	if got := systemValues(&sysinfo.Snapshot{Temp: n(40)}); len(got) != 1 {
		t.Errorf("only temperature: %v", got)
	}
}
