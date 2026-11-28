package acdb

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/reflist"
)

// refMap is a stand-in for reflist.List.Lookup.
type refMap map[string]reflist.Entry

func (m refMap) lookup(hex string) (reflist.Entry, bool) {
	e, ok := m[hex]
	return e, ok
}

func takeHist(l *Lookup) map[string][2]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string][2]string{}
	for _, h := range l.hist {
		out[h.hex+" "+h.field] = [2]string{h.oldV, h.newV}
	}
	l.hist = nil
	return out
}

func wantHist(t *testing.T, got map[string][2]string, want map[string][2]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("history %v, want %v", got, want)
		return
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("history %s: %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

const allRef = "registration,type_code,operator,year,military,interesting,pia,ladd"

func TestListFillsAtOnceAndReceiverWins(t *testing.T) {
	srv := piaware(t, nil) // knows 3c01c3 as E190, nothing else
	defer srv.Close()
	// no worker: the receiver lookup runs only when process is called
	l := New(func() string { return filepath.Join(t.TempDir(), FileName) }, func() string { return srv.URL + "/db/" }, time.Hour)
	l.SetReference(refMap{"3c01c3": {Hex: "3c01c3", Registration: "ZZ-LST", TypeCode: "A320", Operator: "List Air",
		Year: 2010, Military: true}}.lookup)

	in := l.Get("3C01C3")
	if in.Registration != "ZZ-LST" || in.TypeCode != "A320" || in.Operator != "List Air" || in.Year != 2010 ||
		in.Military != FlagYes || in.Interesting != FlagNo || in.Status != "" || in.RefFields != allRef {
		t.Fatalf("list did not fill at once: %+v", in)
	}
	if f := in.MissionFlags(); f != "1" {
		t.Errorf("mission flags %q", f)
	}
	wantHist(t, takeHist(l), nil) // not stored yet: nothing to record

	l.process(<-l.queue) // PiAware: type only
	in = l.Peek("3c01c3")
	if in.Status != "ok" || in.TypeCode != "E190" || in.Registration != "ZZ-LST" || in.Operator != "List Air" ||
		in.RefFields != "registration,operator,year,military,interesting,pia,ladd" {
		t.Fatalf("receiver type must win, empty receiver fields keep the list: %+v", in)
	}

	l.Offer("3c01c3", Info{Registration: "ZZ-RCV", TypeCode: "E190"})
	in = l.Peek("3c01c3")
	if in.Registration != "ZZ-RCV" || in.Operator != "List Air" || hasRef(in.RefFields, "registration") {
		t.Fatalf("offered registration must win: %+v", in)
	}
	wantHist(t, takeHist(l), map[string][2]string{"3c01c3 registration": {"ZZ-LST", "ZZ-RCV"}})

	l.Offer("3c01c3", Info{TypeCode: "E190"}) // empty receiver fields change nothing
	if in = l.Peek("3c01c3"); in.Registration != "ZZ-RCV" || in.Operator != "List Air" {
		t.Errorf("%+v", in)
	}
	wantHist(t, takeHist(l), nil)
}

func TestReceiverDropsValueListFills(t *testing.T) {
	l := New(func() string { return filepath.Join(t.TempDir(), FileName) }, nil, time.Hour)
	l.Offer("3c01c3", Info{Registration: "ZZ-RCV", TypeCode: "E190"}) // no list yet
	l.SetReference(refMap{"3c01c3": {Hex: "3c01c3", Registration: "ZZ-LST"}}.lookup)
	l.ReapplyReference()
	if in := l.Peek("3c01c3"); in.Registration != "ZZ-RCV" || hasRef(in.RefFields, "registration") {
		t.Fatalf("the list must not replace a receiver value: %+v", in)
	}
	takeHist(l)
	l.mu.Lock()
	l.apply(l.cache["3c01c3"], Info{TypeCode: "E190"}, true, l.now()) // PiAware without registration
	l.mu.Unlock()
	if in := l.Peek("3c01c3"); in.Registration != "ZZ-LST" || !hasRef(in.RefFields, "registration") {
		t.Fatalf("the list must fill the dropped value: %+v", in)
	}
	l.mu.Lock()
	hist := append([]histRow(nil), l.hist...)
	l.mu.Unlock()
	if len(hist) != 2 || hist[0].oldV != "ZZ-RCV" || hist[0].newV != "" || hist[1].oldV != "" || hist[1].newV != "ZZ-LST" {
		t.Errorf("history: %+v", hist)
	}
}

func TestReapplyAfterReloadAndRemove(t *testing.T) {
	dir := t.TempDir()
	l := New(func() string { return filepath.Join(dir, FileName) }, nil, time.Hour)
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	first := refMap{
		"3c01c3": {Hex: "3c01c3", Registration: "ZZ-LST", TypeCode: "A320", Operator: "List Air", Year: 2010, Military: true},
		"3c00af": {Hex: "3c00af", Registration: "ZZ-OLD", TypeCode: "A319"},
	}
	l.SetReference(first.lookup)
	l.Offer("3c01c3", Info{TypeCode: "E190", Flags: "01"}) // readsb: type and PiAware flags
	l.Offer("3c00af", Info{TypeCode: "A319"})
	takeHist(l)

	// Reload with a changed and a missing value; 3c00af is no longer in the list.
	second := refMap{"3c01c3": {Hex: "3c01c3", Registration: "ZZ-NEW", TypeCode: "A320", Year: 2010}}
	l.SetReference(second.lookup)
	if n := l.ReapplyReference(); n != 2 {
		t.Errorf("changed %d, want 2", n)
	}
	in := l.Peek("3c01c3")
	if in.Registration != "ZZ-NEW" || in.TypeCode != "E190" || in.Operator != "" || in.Military != FlagNo ||
		in.Flags != "01" || in.RefFields != "registration,year,military,interesting,pia,ladd" {
		t.Fatalf("after reload: %+v", in)
	}
	if f := in.MissionFlags(); f != "01" {
		t.Errorf("mission flags %q", f)
	}
	if in := l.Peek("3c00af"); in.Registration != "" || in.TypeCode != "A319" || in.RefFields != "" || in.PIA != FlagUnknown {
		t.Fatalf("aircraft that left the list: %+v", in)
	}
	wantHist(t, takeHist(l), map[string][2]string{
		"3c01c3 registration": {"ZZ-LST", "ZZ-NEW"}, "3c01c3 operator": {"List Air", ""}, "3c01c3 military": {"1", "0"},
		"3c00af registration": {"ZZ-OLD", ""}, "3c00af military": {"0", ""}, "3c00af interesting": {"0", ""},
		"3c00af pia": {"0", ""}, "3c00af ladd": {"0", ""},
	})
	if n := l.ReapplyReference(); n != 0 {
		t.Errorf("second reapply changed %d", n)
	}

	// Remove: as if there never was a list; receiver values stay.
	l.SetReference(nil)
	l.ReapplyReference()
	in = l.Peek("3c01c3")
	if in.Registration != "" || in.TypeCode != "E190" || in.Flags != "01" || in.Country != "DE" || in.Year != 0 ||
		in.Military != FlagUnknown || in.RefFields != "" || in.Status != "ok" {
		t.Fatalf("after remove: %+v", in)
	}
	if got := takeHist(l); len(got) != 6 || got["3c01c3 registration"] != [2]string{"ZZ-NEW", ""} {
		t.Errorf("remove history: %v", got)
	}

	// Stored and read back.
	l.SetReference(second.lookup)
	l.ReapplyReference()
	if err := l.Close(time.Now()); err != nil {
		t.Fatal(err)
	}
	l2 := New(func() string { return filepath.Join(dir, FileName) }, nil, time.Hour)
	defer l2.Close(time.Now())
	if err := l2.Load(); err != nil {
		t.Fatal(err)
	}
	if in := l2.Peek("3c01c3"); in.Registration != "ZZ-NEW" || in.TypeCode != "E190" || in.Year != 2010 ||
		in.RefFields != "registration,year,military,interesting,pia,ladd" {
		t.Errorf("after restart: %+v", in)
	}
	var n int
	if err := l2.db.QueryRow(`SELECT count(*) FROM aircraft_history WHERE hex = '3c01c3'`).Scan(&n); err != nil || n != 6 { // the earlier rows were taken by takeHist
		t.Errorf("stored history rows %d (%v)", n, err)
	}
}

func TestListAppliedOncePerRun(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	ref := func(hex string) (reflist.Entry, bool) {
		mu.Lock()
		calls++
		mu.Unlock()
		return reflist.Entry{Hex: hex, Registration: "ZZ-LST"}, true
	}
	l := New(func() string { return filepath.Join(t.TempDir(), FileName) }, nil, time.Hour)
	l.SetReference(ref)
	for i := 0; i < 5; i++ {
		l.Get("3c01c3")
		l.Offer("3c01c3", Info{TypeCode: "E190"})
	}
	if calls != 1 {
		t.Errorf("list asked %d times, want once", calls)
	}
	// Peek of an address that was never seen: the list answers, nothing is kept.
	if in := l.Peek("3c0999"); in.Registration != "ZZ-LST" || in.Country != "DE" {
		t.Errorf("peek: %+v", in)
	}
	if _, kept := l.cache["3c0999"]; kept || l.Stats().Total != 1 {
		t.Errorf("peek must not store the address")
	}
}

func TestMissionFlags(t *testing.T) {
	for _, c := range []struct {
		in   Info
		want string
	}{
		{Info{}, ""},
		{Info{Flags: "00"}, "00"},
		{Info{Military: FlagNo, Interesting: FlagNo}, ""},
		{Info{Military: FlagYes}, "1"},
		{Info{Interesting: FlagYes}, "01"},
		{Info{Flags: "1", Interesting: FlagYes}, "11"},
		{Info{Flags: "0100", Military: FlagYes}, "1100"},
	} {
		if got := c.in.MissionFlags(); got != c.want {
			t.Errorf("%+v: %q want %q", c.in, got, c.want)
		}
	}
}
