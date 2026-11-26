package acdb

import (
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
)

func TestInfoFromAircraft(t *testing.T) {
	if _, ok := InfoFromAircraft(adsb.Aircraft{Hex: "f00001", Operator: "Example Air"}); ok {
		t.Error("without registration and type there is nothing to offer")
	}
	in, ok := InfoFromAircraft(adsb.Aircraft{TypeCode: "A320"})
	if !ok || in.TypeCode != "A320" || in.Flags != "" {
		t.Errorf("type only: %v %+v", ok, in)
	}
	for bits, want := range map[int]string{0: "00", 1: "10", 2: "01", 3: "11"} {
		bits := bits
		in, ok := InfoFromAircraft(adsb.Aircraft{Registration: "ZZ-ABC", TypeDesc: "AIRBUS A-320", Operator: "Example Air", DBFlags: &bits})
		if !ok || in.Flags != want || in.Registration != "ZZ-ABC" || in.TypeDesc != "AIRBUS A-320" || in.Operator != "Example Air" {
			t.Errorf("dbFlags %d: %+v", bits, in)
		}
	}
}

func TestOfferFillsKeepsAndNeverAsksReceiver(t *testing.T) {
	var hits sync.Map
	srv := piaware(t, &hits)
	defer srv.Close()
	dir := t.TempDir()
	l := newLookup(t, srv.URL+"/db/", dir)
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	l.Offer("3C01C3", Info{Registration: "ZZ-ABC", TypeCode: "A320", Operator: "Example Air", Flags: "10"})
	l.Offer("3c01c3", Info{TypeCode: "A20N"}) // empty fields keep the known values
	in := l.Get("3c01c3")
	if in.Status != "ok" || in.Registration != "ZZ-ABC" || in.TypeCode != "A20N" || in.Operator != "Example Air" ||
		in.Flags != "10" || in.Country != "DE" {
		t.Fatalf("%+v", in)
	}
	l.mu.Lock()
	hist := append([]histRow(nil), l.hist...)
	l.mu.Unlock()
	if len(hist) != 1 || hist[0].field != "type_code" || hist[0].oldV != "A320" || hist[0].newV != "A20N" {
		t.Errorf("history: %+v", hist)
	}
	l.Offer("~123456", Info{TypeCode: "A320"}) // non-ICAO address: ignored
	time.Sleep(50 * time.Millisecond)
	n := 0
	hits.Range(func(_, _ interface{}) bool { n++; return true })
	if n != 0 || l.Stats().Total != 1 {
		t.Errorf("requests=%d stats=%+v", n, l.Stats())
	}
	if err := l.Close(time.Now()); err != nil {
		t.Fatal(err)
	}
	l2 := newLookup(t, "", dir)
	defer l2.Close(time.Now())
	if err := l2.Load(); err != nil {
		t.Fatal(err)
	}
	if in := l2.Peek("3c01c3"); in.Registration != "ZZ-ABC" || in.TypeCode != "A20N" {
		t.Errorf("after restart: %+v", in)
	}
}

func TestOfferWinsOverQueuedLookup(t *testing.T) {
	var hits sync.Map
	srv := piaware(t, &hits)
	defer srv.Close()
	// no worker: the queued lookup runs only when process is called
	l := New(func() string { return t.TempDir() + "/" + FileName }, func() string { return srv.URL + "/db/" }, time.Hour)
	l.Get("3c01c3")
	l.Offer("3c01c3", Info{Registration: "ZZ-ABC", TypeCode: "A320"})
	l.process(<-l.queue)
	if in := l.Peek("3c01c3"); in.TypeCode != "A320" || in.Registration != "ZZ-ABC" {
		t.Errorf("overwritten: %+v", in)
	}
}
