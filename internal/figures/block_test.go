package figures

import (
	"math"
	"testing"

	"adsbwatch/internal/metrics"
)

func TestStart(t *testing.T) {
	for _, c := range []struct{ t, span, want int64 }{
		{7199, Hour, 3600}, {7200, Hour, 7200}, {59, Minute, 0}, {-1, Hour, -3600},
	} {
		if got := Start(c.t, c.span); got != c.want {
			t.Errorf("Start(%d,%d) = %d, want %d", c.t, c.span, got, c.want)
		}
	}
}

func TestMinuteBitsSameMinuteTwice(t *testing.T) {
	b := NewBlock(3600, Hour)
	b.SetMinute(3600 + 10)
	b.SetMinute(3600 + 50) // restart within the minute: the same bit again (F3)
	b.SetMinute(3600 + 59*60)
	b.SetMinute(7200) // next hour: ignored
	if b.Minutes() != 2 || !b.Mask.Has(0) || !b.Mask.Has(59) {
		t.Fatalf("minutes %d mask %x", b.Minutes(), b.Mask)
	}
}

func sample(ts int64) *Block {
	b := NewBlock(ts, Hour)
	b.SetMinute(ts)
	b.Messages, b.PosADSB, b.PosMLAT = 100, 10, 2
	b.Range(12_000, 3, ts+5)
	b.Range(4_000, 3, ts+6)
	b.SingleMsg, b.SinglePos = 1, 2
	b.Vals[metrics.Signal].Take(-20)
	b.Vals[metrics.Signal].Take(-10)
	a := b.Aircraft(0x3c6444)
	a.Grp, a.Messages, a.PosADSB, a.MaxDistM = ADSB, 50, 10, 12_000
	a.First, a.Last = ts+1, ts+600
	n := b.Aircraft(1<<24 | 0xabc)
	n.Messages, n.First, n.Last = 3, ts+2, ts+3
	return b
}

func TestAddSamePeriodAndOther(t *testing.T) {
	a := sample(3600)
	b := sample(3600)
	b.Mask.Set(5)
	a.Add(b)
	if a.Minutes() != 2 || a.Messages != 200 || a.Hist[2] != 2 || a.Hist[0] != 2 || a.DirHist[DirBin(3, 1)] != 2 {
		t.Fatalf("same period: %+v", a)
	}
	ac := a.Ac[0x3c6444]
	if ac.Messages != 100 || ac.First != 3601 || ac.Last != 4200 || len(a.Ac) != 2 {
		t.Fatalf("aircraft %+v", ac)
	}
	if v := a.Vals[metrics.Signal]; v.N != 4 || v.Sum != -60 || v.Min != -20 || v.Max != -10 {
		t.Fatalf("val %+v", v)
	}

	c := sample(7200)
	c.Old = true
	a.Add(c)
	if a.TS != 3600 || a.Span != 7200 || a.Minutes() != 3 || !a.Old || a.Messages != 300 {
		t.Fatalf("other period: ts %d span %d min %d old %v", a.TS, a.Span, a.Minutes(), a.Old)
	}
	if ac := a.Ac[0x3c6444]; ac.Last != 7800 || ac.First != 3601 {
		t.Fatalf("first/last %+v", ac)
	}
	// c must stay unchanged by later changes of a
	a.Ac[1<<24|0xabc].Messages = 99
	if c.Ac[1<<24|0xabc].Messages != 3 {
		t.Fatal("Add shares aircraft with its argument")
	}
}

func TestEmptyAircraftValuesStayEmpty(t *testing.T) {
	a := NewAc()
	b := NewAc()
	b.Messages = 1
	a.Add(b)
	if !math.IsNaN(a.MaxDistM) {
		t.Fatalf("%+v", a)
	}
}

func TestBlobsRoundTrip(t *testing.T) {
	b := sample(3600)
	h, err := DecodeHist(EncodeHist(b.Hist))
	if err != nil || len(h) != 2 || h[2] != 1 || h[0] != 1 {
		t.Fatal(h, err)
	}
	d, err := DecodeDirHist(EncodeDirHist(b.DirHist))
	if err != nil || len(d) != 2 || d[DirBin(3, 1)] != 1 {
		t.Fatal(d, err)
	}
	v, err := DecodeVals(EncodeVals(&b.Vals))
	if err != nil || v[metrics.Signal] != b.Vals[metrics.Signal] || v[metrics.Msgs].N != 0 {
		t.Fatal(v[metrics.Signal], err)
	}
	if EncodeVals(&[metrics.NumKeys]Val{}) != nil {
		t.Fatal("no values should be no blob")
	}
	// an old day of 1440 minutes keeps all its bits
	m := NewMask(86400)
	for i := 0; i < 1440; i += 7 {
		m.Set(i)
	}
	if got := DecodeMask(EncodeMask(m), 86400); got.Count() != m.Count() || !got.Has(1435) {
		t.Fatalf("mask %d of %d", got.Count(), m.Count())
	}
	if _, err := DecodeHist([]byte{0x80}); err == nil {
		t.Fatal("truncated blob accepted")
	}
}
