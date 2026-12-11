package metrics

import (
	"encoding/binary"
	"fmt"
	"math"
	"time"
)

// Key identifies one measured value. Its number is its place in a stored
// record: new keys are only ever appended, existing ones never move.
type Key int

const (
	Msgs      Key = iota // messages per second
	Aircraft             // aircraft heard in the last 60 s
	WithPos              // aircraft with a current position
	MsgsPerAc            // messages per second and aircraft
	RangeMax             // m
	RangeMed             // m
	Signal               // dBFS
	Peak                 // dBFS
	Noise                // dBFS
	Positions            // positions per second; not recorded since 1.12.0
	Strong               // % of messages with a strong signal
	Gain                 // dB
	NewAc                // new aircraft per hour
	NewSingle            // new aircraft per hour heard only once
	DecCPU               // decoder CPU, % of one core
	SysCPU               // %
	SysTemp              // °C
	SysMem               // % used
	SysSwap              // bytes
	NetRx                // bytes per second
	NetTx                // bytes per second
	DiskRead             // bytes per second
	DiskWrite            // bytes per second
	RcvTemp              // °C, device of the receiver
	RcvCPU               // %, whole device of the receiver

	// RangeDir is the first of Sectors keys: the largest range of the minute
	// per direction (m), sector 0 centred on north, then clockwise.
	RangeDir
)

// Keys after the range by direction.
const (
	// SysCPU0 is the first of Cores keys: the load of one core of this computer
	// (%), only on computers with more than one core.
	SysCPU0 = RangeDir + Sectors
	WLAN    = SysCPU0 + Cores // dBm, signal of the connected WLAN

	// PosADSB and PosMLAT are the new ADS-B and MLAT positions per second counted by
	// internal/daily, the same positions the day and slot figures count.
	PosADSB = WLAN + 1
	PosMLAT = WLAN + 2

	NumKeys = int(PosMLAT) + 1
)

// Cores is the number of cores with their own key; further cores are left out.
const Cores = 4

const (
	Sectors     = 36                       // directions of the range by direction
	SectorWidth = 360.0 / float64(Sectors) // degrees
)

// Sector returns the direction sector of a bearing of 0..360 degrees.
func Sector(bearing float64) int { return int((bearing+SectorWidth/2)/SectorWidth) % Sectors }

func init() {
	for i := 0; i < Sectors; i++ {
		keyNames[int(RangeDir)+i] = fmt.Sprintf("range_dir_%02d", i)
	}
	for i := 0; i < Cores; i++ {
		keyNames[int(SysCPU0)+i] = fmt.Sprintf("sys_cpu%d", i)
	}
	keyNames[WLAN] = "wlan"
	keyNames[PosADSB] = "pos_adsb"
	keyNames[PosMLAT] = "pos_mlat"
}

var keyNames = [NumKeys]string{
	"msgs", "aircraft", "with_pos", "msgs_per_ac", "range_max", "range_med",
	"signal", "peak", "noise", "positions", "strong", "gain", "new_ac", "new_single",
	"dec_cpu", "sys_cpu", "sys_temp", "sys_mem", "sys_swap", "net_rx", "net_tx",
	"disk_r", "disk_w", "rcv_temp", "rcv_cpu",
}

// String returns the name used by the API.
func (k Key) String() string {
	if k < 0 || int(k) >= NumKeys {
		return ""
	}
	return keyNames[k]
}

// KeyByName returns the key with the given API name.
func KeyByName(name string) (Key, bool) {
	for k, n := range keyNames {
		if n == name {
			return Key(k), true
		}
	}
	return 0, false
}

// Value is mean, minimum and maximum of one key over a period. All three are
// NaN if there is no value.
type Value struct{ Avg, Min, Max float32 }

var nan = float32(math.NaN())

// NoValue is the value of a key without data.
func NoValue() Value { return Value{nan, nan, nan} }

// OK reports whether there is a value.
func (v Value) OK() bool { return !math.IsNaN(float64(v.Avg)) }

// Values holds one Value per key.
type Values [NumKeys]Value

// NoValues returns Values without any data.
func NoValues() Values {
	var v Values
	for i := range v {
		v[i] = NoValue()
	}
	return v
}

// Record is the data of one period.
type Record struct {
	TS     time.Time // start of the period
	Values Values
}

const valueSize = 12 // three float32

// Encode returns the stored form: per key mean, minimum and maximum as little
// endian float32.
func (v *Values) Encode() []byte {
	b := make([]byte, NumKeys*valueSize)
	for i, x := range v {
		for j, f := range [3]float32{x.Avg, x.Min, x.Max} {
			binary.LittleEndian.PutUint32(b[i*valueSize+j*4:], math.Float32bits(f))
		}
	}
	return b
}

// Decode reads the stored form. Keys missing in a shorter record (written by an
// older version) have no value, additional ones of a longer record are ignored.
func Decode(b []byte) Values {
	v := NoValues()
	for i := 0; i < NumKeys && (i+1)*valueSize <= len(b); i++ {
		var f [3]float32
		for j := range f {
			f[j] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*valueSize+j*4:]))
		}
		v[i] = Value{f[0], f[1], f[2]}
	}
	return v
}

// Merger combines the values of several periods into one: the mean of the means,
// the smallest minimum and the largest maximum. Periods without a value for a key
// are left out. The zero value is ready to use.
type Merger struct {
	sum    [NumKeys]float64
	n      [NumKeys]int
	lo, hi [NumKeys]float32
}

// Add takes in the values of one period.
func (m *Merger) Add(v *Values) {
	for i, x := range v {
		if !x.OK() {
			continue
		}
		if m.n[i] == 0 || x.Min < m.lo[i] {
			m.lo[i] = x.Min
		}
		if m.n[i] == 0 || x.Max > m.hi[i] {
			m.hi[i] = x.Max
		}
		m.sum[i] += float64(x.Avg)
		m.n[i]++
	}
}

// Values returns the combined values.
func (m *Merger) Values() Values {
	v := NoValues()
	for i := range v {
		if m.n[i] > 0 {
			v[i] = Value{float32(m.sum[i] / float64(m.n[i])), m.lo[i], m.hi[i]}
		}
	}
	return v
}
