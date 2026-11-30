package main

import (
	"testing"

	"adsbwatch/internal/metrics"
)

func TestAddHostValues(t *testing.T) {
	temp, load := 52.5, 17.0
	if got := addHostValues(nil, nil, nil); got != nil {
		t.Errorf("without values: %v", got)
	}
	got := addHostValues(nil, &temp, &load) // not Linux: no values of this computer
	if len(got) != 2 || got[metrics.RcvTemp] != temp || got[metrics.RcvCPU] != load {
		t.Errorf("alone: %v", got)
	}
	got = addHostValues(map[metrics.Key]float64{metrics.SysCPU: 5}, nil, &load)
	if len(got) != 2 || got[metrics.SysCPU] != 5 || got[metrics.RcvCPU] != load {
		t.Errorf("added: %v", got)
	}
}
