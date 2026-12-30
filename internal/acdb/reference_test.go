package acdb

import (
	"context"
	"fmt"
	"os"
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
	if f := in.MissionFlags(); f != "2" {
		t.Errorf("mission flags %q", f)
	}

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

	l.Offer("3c01c3", Info{TypeCode: "E190"}) // empty receiver fields change nothing
	if in = l.Peek("3c01c3"); in.Registration != "ZZ-RCV" || in.Operator != "List Air" {
		t.Errorf("%+v", in)
	}
}

func TestReceiverDropsValueListFills(t *testing.T) {
	l := New(func() string { return filepath.Join(t.TempDir(), FileName) }, nil, time.Hour)
	l.Offer("3c01c3", Info{Registration: "ZZ-RCV", TypeCode: "E190"}) // no list yet
	l.SetReference(refMap{"3c01c3": {Hex: "3c01c3", Registration: "ZZ-LST"}}.lookup)
	l.ReapplyReference(context.Background())
	if in := l.Peek("3c01c3"); in.Registration != "ZZ-RCV" || hasRef(in.RefFields, "registration") {
		t.Fatalf("the list must not replace a receiver value: %+v", in)
	}
	l.mu.Lock()
	l.apply(l.cache["3c01c3"], Info{TypeCode: "E190"}, true, l.now()) // PiAware without registration
	l.mu.Unlock()
	if in := l.Peek("3c01c3"); in.Registration != "ZZ-LST" || !hasRef(in.RefFields, "registration") {
		t.Fatalf("the list must fill the dropped value: %+v", in)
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

	// Reload with a changed and a missing value; 3c00af is no longer in the list.
	second := refMap{"3c01c3": {Hex: "3c01c3", Registration: "ZZ-NEW", TypeCode: "A320", Year: 2010}}
	l.SetReference(second.lookup)
	if n := l.ReapplyReference(context.Background()); n != 2 {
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
	if n := l.ReapplyReference(context.Background()); n != 0 {
		t.Errorf("second reapply changed %d", n)
	}

	// Remove: as if there never was a list; receiver values stay.
	l.SetReference(nil)
	l.ReapplyReference(context.Background())
	in = l.Peek("3c01c3")
	if in.Registration != "" || in.TypeCode != "E190" || in.Flags != "01" || in.Country != "DE" || in.Year != 0 ||
		in.Military != FlagUnknown || in.RefFields != "" || in.Status != "ok" {
		t.Fatalf("after remove: %+v", in)
	}

	// Stored and read back.
	l.SetReference(second.lookup)
	l.ReapplyReference(context.Background())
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
		{Info{Military: FlagYes}, "2"},
		{Info{Interesting: FlagYes}, "02"},
		{Info{Flags: "1", Interesting: FlagYes}, "12"},
		{Info{Flags: "0100", Military: FlagYes}, "2100"},
		{Info{Flags: "11", Military: FlagYes, Interesting: FlagYes}, "11"},
	} {
		if got := c.in.MissionFlags(); got != c.want {
			t.Errorf("%+v: %q want %q", c.in, got, c.want)
		}
	}
}

// Loading and removing a list again and again does not make the file grow.
func TestListDoesNotGrowTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	l := New(func() string { return path }, nil, time.Hour)
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	const many = 10000
	for i := 0; i < many; i++ {
		l.Offer(fmt.Sprintf("%06x", i), Info{TypeCode: "A320"})
	}
	var first int64
	for round := 1; round <= 5; round++ {
		for _, list := range []RefFunc{func(hex string) (reflist.Entry, bool) {
			return reflist.Entry{Hex: hex, Registration: "ZZ-" + hex, Operator: "List Air", Year: 2010}, true
		}, nil} {
			l.SetReference(list)
			if n := l.ReapplyReference(context.Background()); n != many {
				t.Errorf("round %d: %d aircraft changed", round, n)
			}
			if err := l.Flush(time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if first == 0 {
			first = st.Size()
		} else if st.Size() > first*11/10 {
			t.Errorf("round %d: %d bytes, after the first %d", round, st.Size(), first)
		}
	}
	if err := l.Close(time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := dump(t, path, `SELECT count(*), sum(ref_fields IS NOT NULL), sum(type_code = 'A320') FROM aircraft`); got[0] != "10000|0|10000" {
		t.Errorf("stored: %v", got)
	}
}

// The live page and the alarms ask every second: they must not wait for the file.
func TestAnswersWhileWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	l := New(func() string { return path }, nil, time.Hour)
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	defer l.Close(time.Now())
	l.Offer("3c01c3", Info{TypeCode: "A320"})
	other, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM aircraft`); err != nil { // now nobody else can write
		t.Fatal(err)
	}
	flushed := make(chan error, 1)
	go func() { flushed <- l.Flush(time.Now()) }()
	for l.io.TryLock() { // until the flush has begun
		l.io.Unlock()
		time.Sleep(time.Millisecond)
	}
	for i := 0; i < 50; i++ {
		if in := l.Get("3c01c3"); in.TypeCode != "A320" {
			t.Fatalf("%+v", in)
		}
		l.Stats()
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-flushed:
		t.Fatalf("the answers waited for the file (%v)", err)
	default:
	}
	tx.Rollback()
	if err := <-flushed; err != nil {
		t.Fatal(err)
	}
}

// Whatever cannot be written stays waiting.
func TestFailedWriteIsRepeated(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	l := New(func() string { return path }, nil, time.Hour)
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2500; i++ {
		l.Offer(fmt.Sprintf("%06x", i), Info{TypeCode: "A320"})
	}
	if _, err := l.db.Exec(`CREATE TRIGGER full BEFORE INSERT ON aircraft WHEN (SELECT count(*) FROM aircraft) >= 1500 BEGIN SELECT RAISE(ABORT, 'full'); END`); err != nil {
		t.Fatal(err)
	}
	if err := l.Flush(time.Now()); err == nil {
		t.Fatal("no error")
	}
	if _, err := l.db.Exec(`DROP TRIGGER full`); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := dump(t, path, `SELECT count(*) FROM aircraft`); got[0] != "2500" {
		t.Errorf("%s rows", got[0])
	}
}

func TestReapplyStopsWithTheService(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	l := New(func() string { return path }, nil, time.Hour)
	if id, ok := l.Applied(); ok || id != "" {
		t.Errorf("not open: %q %v", id, ok)
	}
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3*refBlock; i++ {
		l.Offer(fmt.Sprintf("%06x", i), Info{TypeCode: "A320"})
	}
	ctx, cancel := context.WithCancel(context.Background())
	l.SetReference(func(hex string) (reflist.Entry, bool) {
		cancel()
		return reflist.Entry{Hex: hex, Registration: "ZZ-LST"}, true
	})
	if n := l.ReapplyReference(ctx); n != refBlock {
		t.Errorf("%d aircraft after the end", n)
	}
	if id, ok := l.Applied(); !ok || id != "" {
		t.Errorf("nothing noted yet: %q %v", id, ok)
	}
	if err := l.SetApplied("1/2"); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(time.Now()); err != nil {
		t.Fatal(err)
	}
	l = New(func() string { return path }, nil, time.Hour)
	defer l.Close(time.Now())
	if err := l.Load(); err != nil {
		t.Fatal(err)
	}
	if id, ok := l.Applied(); !ok || id != "1/2" {
		t.Errorf("after a restart: %q %v", id, ok)
	}
}
