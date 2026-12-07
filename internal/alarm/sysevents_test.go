package alarm

import (
	"testing"
	"time"

	"adsbwatch/internal/i18n"
)

type recEvent struct {
	ts         time.Time
	level, key string
	since      string
}

func eventRig(t *testing.T) (*rig, *[]recEvent) {
	r := newRig(t) // OfflineMinutes 5
	var got []recEvent
	r.e.Event = func(now time.Time, level, msg string) {
		got = append(got, recEvent{now, level, i18n.PackedKey(msg), msg})
	}
	return r, &got
}

func TestUndervoltageEventAtMostHourly(t *testing.T) {
	r, got := eventRig(t)
	t0 := r.now
	r.e.EventTick(true, time.Time{}, true, t0)
	r.e.EventTick(true, time.Time{}, true, t0.Add(10*time.Minute))
	r.e.EventTick(true, time.Time{}, false, t0.Add(20*time.Minute))
	r.e.EventTick(true, time.Time{}, true, t0.Add(30*time.Minute)) // second within the hour
	if len(*got) != 1 || (*got)[0].level != "warn" || (*got)[0].key != EventUndervoltage {
		t.Fatalf("after 30 min: %+v", *got)
	}
	r.e.EventTick(true, time.Time{}, true, t0.Add(61*time.Minute))
	if len(*got) != 2 || !(*got)[1].ts.Equal(t0.Add(61*time.Minute)) {
		t.Fatalf("after 61 min: %+v", *got)
	}
}

func TestReceiverOutageEventsWithoutSystemAlarms(t *testing.T) {
	r, got := eventRig(t)
	c := r.store.Get()
	c.Alarm.SystemAlarms = false
	if err := r.store.Update(c); err != nil {
		t.Fatal(err)
	}
	since := r.now
	r.e.EventTick(false, since, false, since.Add(4*time.Minute)) // below the limit
	if len(*got) != 0 {
		t.Fatalf("too early: %+v", *got)
	}
	for m := 5; m <= 9; m++ {
		r.e.EventTick(false, since, false, since.Add(time.Duration(m)*time.Minute))
	}
	r.e.EventTick(true, time.Time{}, false, since.Add(10*time.Minute))
	r.e.EventTick(true, time.Time{}, false, since.Add(11*time.Minute))
	if len(*got) != 2 {
		t.Fatalf("want one pair: %+v", *got)
	}
	off, on := (*got)[0], (*got)[1]
	if off.level != "warn" || off.key != EventReceiverOffline || on.level != "info" || on.key != EventReceiverOnline {
		t.Errorf("pair: %+v", *got)
	}
	if want := i18n.PackKey(EventReceiverOffline, "since", since.UnixMilli()); off.since != want {
		t.Errorf("since: %q want %q", off.since, want)
	}
	r.e.wg.Wait()
	if r.count() != 0 {
		t.Errorf("mails sent: %v", r.mails)
	}
	// A short outage below the limit leaves no events.
	r.e.EventTick(false, since.Add(20*time.Minute), false, since.Add(22*time.Minute))
	r.e.EventTick(true, time.Time{}, false, since.Add(23*time.Minute))
	if len(*got) != 2 {
		t.Errorf("short outage: %+v", *got)
	}
}

func TestEventTickWithoutEventFunc(t *testing.T) {
	r := newRig(t)
	r.e.EventTick(false, r.now, true, r.now.Add(time.Hour)) // must not panic
}
