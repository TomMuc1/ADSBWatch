package clock

import (
	"testing"
	"time"
)

func TestWatch(t *testing.T) {
	old := Even
	defer func() { Even = old }()
	even := time.Duration(0)
	Even = func(time.Time) (time.Duration, bool) { return even, true }
	base := time.Date(2026, 12, 29, 5, 0, 0, 0, time.UTC)
	var w Watch
	for _, c := range []struct {
		what       string
		wall, even time.Duration
		step       time.Duration
	}{
		{"first", 0, 0, 0},
		{"runs", time.Second, time.Second, 0},
		{"a long pause", time.Hour, time.Hour, 0},
		{"small correction", time.Hour + 59*time.Second, time.Hour + time.Second, 0},
		{"set forward", 25 * time.Hour, time.Hour + 2*time.Second, 25*time.Hour - time.Hour - 59*time.Second - time.Second},
		{"goes on", 25*time.Hour + time.Second, time.Hour + 3*time.Second, 0},
		{"set back", time.Hour, time.Hour + 4*time.Second, -24*time.Hour - 2*time.Second},
	} {
		even = c.even
		if now, step := w.Look(base.Add(c.wall)); step != c.step || !now.Equal(base.Add(c.wall)) {
			t.Errorf("%s: step %v, want %v (now %v)", c.what, step, c.step, now)
		}
	}
	even -= time.Second // read before the last one, by another goroutine
	if now, step := w.Look(base.Add(30 * time.Hour)); step != 0 || !now.Equal(base.Add(time.Hour)) {
		t.Errorf("overtaken: %v %v", now, step)
	}
}

func TestEven(t *testing.T) {
	a := time.Now()
	b := time.Now()
	x, ok1 := Even(a)
	y, ok2 := Even(b)
	if !ok1 || !ok2 || y < x {
		t.Error(x, ok1, y, ok2)
	}
	if _, ok := Even(time.Unix(1, 0)); ok {
		t.Error("a made-up time was read from the clock")
	}
	if _, ok := Even(a.Round(0)); ok {
		t.Error("without its reading")
	}
}
