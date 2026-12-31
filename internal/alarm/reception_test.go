package alarm

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/config"
	"adsbwatch/internal/figures"
	"adsbwatch/internal/figures/query"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

// air is an invented reception: what an hour, counted from the start, has received.
type air func(h int) hourOf

type hourOf struct {
	minutes, aircraft int
	perAc, rangeKm    float64
	old               bool
}

// usualHour follows the day: 20 to 200 aircraft, the two values nearly the same all the time.
func usualHour(h int) hourOf {
	wave := math.Sin(float64(h%24) / 24 * 2 * math.Pi)
	return hourOf{minutes: 60, aircraft: 110 + int(90*wave), perAc: 5 + 0.2*wave, rangeKm: 390 + float64(h*7%23)}
}

func broken(x hourOf) hourOf {
	x.perAc, x.rangeKm, x.aircraft = x.perAc*0.68, x.rangeKm*0.62, x.aircraft*4/10
	return x
}

type airSource struct {
	from int64
	air  air
}

func (a airSource) CountStart() (int64, error) { return a.from, nil }
func (a airSource) ReadNeeded(from, to, res int64, need store.Need) (out []*figures.Block, ok bool, err error) {
	for ts := figures.Start(from, figures.Hour); ts < to; ts += figures.Hour {
		if ts < from || ts < a.from {
			continue
		}
		x := a.air(int((ts - a.from) / figures.Hour))
		if x.minutes == 0 {
			continue
		}
		b := figures.NewBlock(ts, figures.Hour)
		b.Old = x.old
		for m := 0; m < x.minutes; m++ {
			b.SetMinute(ts + int64(m)*60)
			b.Vals[metrics.Aircraft].Take(float64(x.aircraft))
		}
		b.Messages = int64(x.perAc * float64(x.aircraft*x.minutes*60))
		if x.rangeKm > 0 {
			b.RangeMaxM = x.rangeKm * 1000
		}
		out = append(out, b)
	}
	return out, true, nil
}

type markList []store.Mark

func (l markList) Marks(from, to time.Time) (out []store.Mark, err error) {
	for _, m := range l {
		if m.TS >= from.Unix() && m.TS < to.Unix() {
			out = append(out, m)
		}
	}
	return
}

// play runs the service hour by hour; at is called before each.
func (r *warnRig) play(days int, a air, marks markList, at func(h int)) (worse []int) {
	r.t.Helper()
	begin := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var now time.Time
	q := &query.Q{Src: airSource{begin.Unix(), a}, Now: func() time.Time { return now }}
	for h := 1; h <= days*24; h++ {
		if at != nil {
			at(h)
		}
		for _, m := range []int{1, 2, 30} { // asked every minute, it looks once an hour
			now = begin.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
			if err := r.e.ReceptionTick(q, marks, r.st, now); err != nil {
				r.t.Fatal(err)
			}
		}
		if r.st.Load().Worse.Since != 0 {
			worse = append(worse, h)
		}
	}
	return worse
}

func (r *warnRig) reception(on, mail bool) {
	r.t.Helper()
	c := r.store.Get()
	c.Alarm.Reception, c.Alarm.ReceptionMail, c.Alarm.SystemAlarms = on, mail, false // independent of the system alarms
	if err := r.store.Update(c); err != nil {
		r.t.Fatal(err)
	}
}

func TestReceptionStaysQuiet(t *testing.T) {
	const cut = 20 * 24 // days with a normal reception before something happens
	for name, a := range map[string]air{
		"Christmas: half the traffic, the same reception": func(h int) hourOf {
			x := usualHour(h)
			if h >= cut {
				x.aircraft /= 2
			}
			return x
		},
		"only the range is lower": func(h int) hourOf {
			x := usualHour(h)
			if h >= cut {
				x.rangeKm *= 0.6
			}
			return x
		},
		"a little worse": func(h int) hourOf {
			x := usualHour(h)
			if h >= cut {
				x.rangeKm, x.perAc = x.rangeKm*0.88, x.perAc*0.88
			}
			return x
		},
		"the receiver is off": func(h int) hourOf {
			if x := usualHour(h); h < cut {
				return x
			}
			return hourOf{}
		},
		"the receiver is off for two days": func(h int) hourOf {
			if x := usualHour(h); h < cut || h >= cut+48 {
				return x
			}
			return hourOf{}
		},
		"broken for ten hours only": func(h int) hourOf {
			if x := usualHour(h); h < cut || h >= cut+10 {
				return x
			}
			return broken(usualHour(h))
		},
		"little traffic": func(h int) hourOf {
			x := usualHour(h)
			if h >= cut {
				x = broken(x)
			}
			x.aircraft = 3
			return x
		},
		"new installation": func(h int) hourOf {
			if x := usualHour(h); h < 2*24 { // too few good days to know what is usual
				return x
			}
			return broken(usualHour(h))
		},
		"no location, so no range": func(h int) hourOf {
			x := usualHour(h)
			if x.rangeKm = 0; h >= cut {
				x.perAc /= 2
			}
			return x
		},
		"figures of 1.x before the update": func(h int) hourOf {
			x := usualHour(h)
			if x.old = h < cut; !x.old {
				x.perAc, x.rangeKm = x.perAc*0.5, x.rangeKm*0.5
			}
			return x
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newWarnRig(t)
			r.reception(true, true)
			if worse := r.play(28, a, nil, nil); len(worse) > 0 {
				t.Errorf("reported at hour %d", worse[0])
			}
			r.want("quiet", 0)
		})
	}
}

func TestReceptionWorseOnceAndGoodAgain(t *testing.T) {
	const cut, mended = 20 * 24, 25 * 24
	a := func(h int) hourOf {
		if x := usualHour(h); h < cut || h >= mended {
			return x
		}
		return broken(usualHour(h))
	}
	begin := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix()
	marks := markList{{TS: begin + 3600, Kind: store.MarkUser, Text: "long ago"},
		{TS: begin + (cut-30)*3600, Kind: store.MarkGain, Text: i18n.PackKey("mark.gain", "gain", "40.2")},
		{TS: begin + cut*3600, Kind: store.MarkUser, Text: "Antenne getauscht"}, {TS: begin + (cut+60)*3600, Kind: store.MarkUser, Text: "später"}}
	r := newWarnRig(t)
	r.reception(true, true)
	worse := r.play(35, a, marks, func(h int) {
		if h == cut+70 { // in the middle of it, after it was reported
			r.e.wg.Wait() // the mail of before is out
			r.restart()
			r.e.healthAt = time.Time{}
		}
	})
	if len(worse) == 0 || worse[0] < cut+17 || worse[0] > cut+30 || worse[len(worse)-1] < mended+6 || worse[len(worse)-1] > mended+30 {
		t.Fatalf("reported %v, want from 17 to 30 hours after %d until 30 hours after %d", worse, cut, mended)
	}
	r.want("once", 2, "warn "+EventReceptionWorseMark, "info "+EventReceptionGood)
	if b := r.bodies[0]; !strings.Contains(b, "Kurz davor: Antenne getauscht.") || !strings.Contains(b, "21.12.2026") || !strings.Contains(b, "Reichweite 37 %") {
		t.Errorf("mail:\n%s", b)
	}
	if r.st.Load().Worse != (backup.Worse{}) {
		t.Errorf("left over: %+v", r.st.Load().Worse)
	}
}

func TestReceptionWorseWithoutMail(t *testing.T) {
	r := newWarnRig(t)
	r.reception(true, false)
	a := func(h int) hourOf {
		if x := usualHour(h); h < 480 {
			return x
		}
		return broken(usualHour(h))
	}
	// It stays broken: after 14 days that is the usual reception, without "good again" and without a second report.
	worse := r.play(50, a, nil, nil)
	r.want("no mail", 0, "warn "+EventReceptionWorse)
	if n := len(worse); n < 14*24-1 || n > 14*24+1 {
		t.Errorf("shown for %d hours, want 14 days", n)
	}
}

func TestReceptionSwitchedOff(t *testing.T) {
	a := func(h int) hourOf {
		if x := usualHour(h); h < 480 {
			return x
		}
		return broken(usualHour(h))
	}
	r := newWarnRig(t)
	r.reception(false, true)
	if worse := r.play(24, a, nil, nil); len(worse) > 0 {
		t.Error("reported although it is off")
	}
	r.want("off", 0)
	// Switched off while it is worse: the notice goes without a word.
	r = newWarnRig(t)
	r.reception(true, true)
	r.play(24, a, nil, func(h int) {
		if h == 480+40 {
			r.reception(false, true)
		}
	})
	r.want("switched off", 1, "warn "+EventReceptionWorse)
	if r.st.Load().Worse.Since != 0 {
		t.Error("still shown")
	}
}

func TestReceptionDefaults(t *testing.T) {
	if a := config.Default().Alarm; !a.Reception || a.ReceptionMail {
		t.Errorf("%+v, want on and without mail", a)
	}
}

type healthFunc func(n int) ([]query.Health, error)

func (f healthFunc) Health(n int) ([]query.Health, error) { return f(n) }

// badFrom480 is broken from hour 480 to end.
func badFrom480(end int) air {
	return func(h int) hourOf {
		if x := usualHour(h); h < 480 || h >= end {
			return x
		}
		return broken(usualHour(h))
	}
}

func (r *warnRig) mailsOn(on bool) {
	r.t.Helper()
	c := r.store.Get()
	c.Mail.Send = on
	if err := r.store.Update(c); err != nil {
		r.t.Fatal(err)
	}
}

// The mail about a worse reception follows as soon as one can go out, once, and the event is not repeated.
func TestReceptionMailFollows(t *testing.T) {
	const worse = "warn " + EventReceptionWorse
	const good = "info " + EventReceptionGood
	settle := func(r *warnRig) { r.e.wg.Wait() } // the mail of the hour before
	t.Run("mails are off at first", func(t *testing.T) {
		r := newWarnRig(t)
		r.reception(true, true)
		r.mailsOn(false)
		r.play(28, badFrom480(600), nil, func(h int) {
			if settle(r); h == 530 {
				r.want("off", 0, worse)
				r.mailsOn(true)
			}
			if h == 532 {
				r.want("on", 1, worse)
			}
		})
		r.want("good again", 2, worse, good)
		if b := r.bodies[0]; !strings.Contains(b, "Reichweite 37 %") || !strings.Contains(b, "21.12.2026") {
			t.Errorf("mail:\n%s", b)
		}
		off := 0
		for _, e := range r.log {
			if e.Status == StatusMailOff {
				off++
			}
		}
		if off != 1 {
			t.Errorf("listed %d times without a mail, want once", off)
		}
	})
	t.Run("sending fails for an hour", func(t *testing.T) {
		r := newWarnRig(t)
		r.reception(true, true)
		r.failN = 1 + len(DefaultRetry)
		r.play(22, badFrom480(9999), nil, func(int) { settle(r) })
		r.want("an hour later", 1, worse)
	})
	t.Run("the service restarts while it waits", func(t *testing.T) {
		r := newWarnRig(t)
		r.reception(true, true)
		r.failN = 1 << 30
		r.play(22, badFrom480(9999), nil, func(h int) {
			if settle(r); h == 520 {
				r.want("not sent", 0, worse)
				old := r.e
				r.e = NewEngine(r.store)
				r.e.Send, r.e.Log, r.e.Sleep, r.e.Event = old.Send, old.Log, old.Sleep, old.Event
				r.restart()
				r.failN = 0
			}
		})
		r.want("after the restart", 1, worse)
	})
	t.Run("one mail while the attempts go on", func(t *testing.T) {
		r := newWarnRig(t)
		r.reception(true, true)
		r.failN = 1
		wait := make(chan bool)
		r.e.Sleep = func(context.Context, time.Duration) bool { <-wait; return true }
		r.play(22, badFrom480(9999), nil, nil)
		close(wait)
		r.want("once", 1, worse)
	})
	t.Run("the mail goes out while the next hour is looked at", func(t *testing.T) {
		r := newWarnRig(t)
		r.reception(true, true)
		r.failN = 1
		wait := make(chan bool)
		r.e.Sleep = func(context.Context, time.Duration) bool { <-wait; return true }
		begin := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		now := begin.Add(520*time.Hour + 2*time.Minute)
		q := &query.Q{Src: airSource{begin.Unix(), badFrom480(9999)}, Now: func() time.Time { return now }}
		if err := r.e.ReceptionTick(q, nil, r.st, now); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
		if err := r.e.ReceptionTick(healthFunc(func(n int) ([]query.Health, error) { // the state has been read already
			close(wait)
			r.e.wg.Wait()
			return q.Health(n)
		}), nil, r.st, now); err != nil {
			t.Fatal(err)
		}
		r.want("once", 1, worse)
	})
	t.Run("good again", func(t *testing.T) {
		for _, mailed := range []bool{false, true} {
			r := newWarnRig(t)
			r.reception(true, true)
			r.play(21, usualHour, nil, func(h int) {
				if h == 490 {
					at := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC).UnixMilli()
					r.st.Update(func(s *backup.State) {
						s.Worse = backup.Worse{Since: at, At: at, UsualRange: 390, UsualPerAc: 5, Mailed: mailed}
					})
				}
			})
			want := 0 // who has not heard of it need not hear of its end
			if mailed {
				want = 1
			}
			r.want(fmt.Sprint("mailed before: ", mailed), want, good)
		}
	})
	t.Run("without the option", func(t *testing.T) {
		r := newWarnRig(t)
		r.reception(true, false)
		r.play(28, badFrom480(600), nil, func(int) { settle(r) })
		r.want("no mail", 0, worse, good)
	})
}
