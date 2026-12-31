package count

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
)

// t0 is a whole hour (UTC); the tests count from there.
const t0 = 1_767_268_800 // 2026-01-01 12:00:00 UTC

const houseLat, houseLon = 50.0, 8.0

// ac is one aircraft of an invented aircraft.json; nil fields are left out.
type ac struct {
	Hex      string   `json:"hex"`
	Lat      *float64 `json:"lat,omitempty"`
	Lon      *float64 `json:"lon,omitempty"`
	Seen     float64  `json:"seen"`
	SeenPos  *float64 `json:"seen_pos,omitempty"`
	Messages int64    `json:"messages"`
	RSSI     *float64 `json:"rssi,omitempty"`
	AltBaro  any      `json:"alt_baro,omitempty"`
	MLAT     []string `json:"mlat,omitempty"`
	TISB     []string `json:"tisb,omitempty"`
}

func f(v float64) *float64 { return &v }

// at returns the local time of second s after t0, received 0.3 s after "now".
func at(s float64) time.Time { return time.Unix(0, int64((t0+s+0.3)*1e9)) }

func doc(now float64, msgs int64, list ...ac) []byte {
	b, _ := json.Marshal(map[string]any{"now": t0 + now, "messages": msgs, "aircraft": list})
	return b
}

func newCounter() *Counter {
	c := New()
	c.House = func() (float64, float64, bool) { return houseLat, houseLon, true }
	return c
}

func feed(t *testing.T, c *Counter, now float64, msgs int64, list ...ac) {
	t.Helper()
	if err := c.Feed(Aircraft, doc(now, msgs, list...), at(now)); err != nil {
		t.Fatal(err)
	}
}

// blocks returns the closed and open blocks by span and start.
func blocks(c *Counter, local time.Time) map[[2]int64]*figures.Block {
	out := map[[2]int64]*figures.Block{}
	for _, b := range append(c.Closed(local), c.Open()...) {
		out[[2]int64{b.Span, b.TS}] = b
	}
	return out
}

func hourOf(t *testing.T, c *Counter) *figures.Block {
	t.Helper()
	for _, b := range c.Open() {
		if b.Span == figures.Hour {
			return b
		}
	}
	t.Fatal("no open hour")
	return nil
}

func TestMessages(t *testing.T) {
	c := newCounter()
	feed(t, c, 10, 1000) // starting value only
	feed(t, c, 11, 1100) // +100, minute 0
	feed(t, c, 70, 1100) // gap of 59 s: starting value only
	feed(t, c, 71, 1150) // +50, minute 1
	feed(t, c, 72, 30)   // decoder restarted: +30
	feed(t, c, 72, 99)   // same now: dropped
	feed(t, c, 71.5, 40) // a little backwards: counts, +10
	feed(t, c, 73, 40)   // nothing new: no minute bit from this poll alone
	h := hourOf(t, c)
	if h.Messages != 190 || h.Minutes() != 2 || !h.Mask.Has(0) || !h.Mask.Has(1) {
		t.Fatalf("messages %d minutes %d mask %x", h.Messages, h.Minutes(), h.Mask)
	}
	bs := blocks(c, at(73))
	if m := bs[[2]int64{figures.Minute, t0}]; m == nil || m.Messages != 100 || m.Minutes() != 1 {
		t.Fatalf("minute 0: %+v", m)
	}
	if m := bs[[2]int64{figures.Minute, t0 + 60}]; m == nil || m.Messages != 90 {
		t.Fatalf("minute 1: %+v", m)
	}
}

func TestPositionsBySeenPos(t *testing.T) {
	c := newCounter()
	lat, lon := f(50.1), f(8.1)
	// First poll: positions are starting values.
	feed(t, c, 0, 0, ac{Hex: "3c6444", Lat: lat, Lon: lon, SeenPos: f(0.2), Messages: 10})
	// Same position, time wobbles by rounding: not new.
	feed(t, c, 1, 0, ac{Hex: "3c6444", Lat: lat, Lon: lon, SeenPos: f(1.1), Messages: 12})
	// Standing aircraft, same coordinates, but a new position (seen_pos reset): new.
	feed(t, c, 2, 0, ac{Hex: "3c6444", Lat: lat, Lon: lon, SeenPos: f(0.4), Messages: 14})
	// Moved: new. MLAT aircraft appears with a position taken after the poll before: new.
	feed(t, c, 3, 0, ac{Hex: "3c6444", Lat: f(50.101), Lon: lon, SeenPos: f(0.9), Messages: 15},
		ac{Hex: "3c6445", Lat: lat, Lon: lon, SeenPos: f(0.5), Messages: 3, MLAT: []string{"lat", "lon"}})
	// TIS-B position: never counted. Appearing with an old position: not new.
	feed(t, c, 4, 0, ac{Hex: "3c6444", Lat: f(50.101), Lon: lon, SeenPos: f(1.9), Messages: 15},
		ac{Hex: "3c6446", Lat: f(50.2), Lon: lon, SeenPos: f(0.1), TISB: []string{"lat", "lon"}},
		ac{Hex: "3c6447", Lat: f(50.3), Lon: lon, SeenPos: f(5), Seen: 0.5, Messages: 50})
	h := hourOf(t, c)
	if h.PosADSB != 2 || h.PosMLAT != 1 {
		t.Fatalf("adsb %d mlat %d", h.PosADSB, h.PosMLAT)
	}
	a := h.Ac[0x3c6444]
	if a == nil || a.Grp != figures.ADSB || a.PosADSB != 2 || a.Messages != 5 {
		t.Fatalf("3c6444 %+v", a)
	}
	if m := h.Ac[0x3c6445]; m == nil || m.Grp != figures.MLAT || m.Messages != 3 {
		t.Fatalf("3c6445 %+v", m)
	}
	if n := h.Ac[0x3c6446]; n == nil || n.Grp != figures.NoPos {
		t.Fatalf("TIS-B %+v", n)
	}
	if n := h.Ac[0x3c6447]; n == nil || n.Grp != figures.NoPos || n.Messages != 50 {
		t.Fatalf("old position %+v", n)
	}
}

func TestRangeAndPlausibility(t *testing.T) {
	c := newCounter()
	// North of the house, 100 km and then 0.2 km further. The first new position has none
	// before it to fit to: no range.
	lat := houseLat + 100/111.195
	feed(t, c, 0, 0)
	feed(t, c, 1, 0, ac{Hex: "aaaaaa", Lat: f(lat), Lon: f(houseLon), SeenPos: f(0.1)})
	feed(t, c, 2, 0, ac{Hex: "aaaaaa", Lat: f(lat + 0.0018), Lon: f(houseLon), SeenPos: f(0.1)})
	// A jump of 50 km in a second does not fit.
	feed(t, c, 3, 0, ac{Hex: "aaaaaa", Lat: f(lat + 0.5), Lon: f(houseLon), SeenPos: f(0.1)})
	h := hourOf(t, c)
	if h.PosADSB != 3 || len(h.Hist) != 1 || h.Hist[20] != 1 {
		t.Fatalf("adsb %d hist %v", h.PosADSB, h.Hist)
	}
	if h.DirHist[figures.DirBin(0, 10)] != 1 || math.Abs(h.RangeMaxM-100_200) > 300 || h.RangeMaxTS != t0+1 {
		t.Fatalf("dir %v max %v at %d", h.DirHist, h.RangeMaxM, h.RangeMaxTS)
	}
	if a := h.Ac[0xaaaaaa]; math.Abs(a.MaxDistM-h.RangeMaxM) > 1e-6 {
		t.Fatalf("aircraft %v", a.MaxDistM)
	}
	// Without a place nothing has a range; receiver.json takes precedence over the house.
	c2 := New()
	feed(t, c2, 0, 0)
	feed(t, c2, 1, 0, ac{Hex: "aaaaaa", Lat: f(lat), Lon: f(houseLon), SeenPos: f(0.1)})
	feed(t, c2, 2, 0, ac{Hex: "aaaaaa", Lat: f(lat + 0.0018), Lon: f(houseLon), SeenPos: f(0.1)})
	if h := hourOf(t, c2); h.PosADSB != 2 || len(h.Hist) != 0 {
		t.Fatalf("no place: %v", h.Hist)
	}
	if err := c2.Feed(Receiver, []byte(fmt.Sprintf(`{"lat":%v,"lon":%v}`, lat-1, houseLon)), at(3)); err != nil {
		t.Fatal(err)
	}
	feed(t, c2, 3, 0, ac{Hex: "aaaaaa", Lat: f(lat + 0.0036), Lon: f(houseLon), SeenPos: f(0.1)})
	if h := hourOf(t, c2); h.Hist[22] != 1 {
		t.Fatalf("receiver.json: %v", h.Hist)
	}
}

func TestAircraftInHour(t *testing.T) {
	c := newCounter()
	feed(t, c, 3598, 0)
	feed(t, c, 3599, 0, ac{Hex: "bbbbbb", Seen: 1, Messages: 4, RSSI: f(-20), AltBaro: 3000})
	// Next hour: still in aircraft.json, last message in the hour before: not in this hour.
	feed(t, c, 3601, 0, ac{Hex: "bbbbbb", Seen: 3, Messages: 4, RSSI: f(-20), AltBaro: 3000},
		ac{Hex: "cccccc", Seen: 0, Messages: 2, RSSI: f(-30), AltBaro: 5000})
	feed(t, c, 3602, 0, ac{Hex: "bbbbbb", Seen: 0, Messages: 9, RSSI: f(-5), AltBaro: "ground"},
		ac{Hex: "cccccc", Seen: 0, Messages: 2, RSSI: f(-1), AltBaro: 4000})
	bs := blocks(c, at(3602))
	prev, cur := bs[[2]int64{figures.Hour, t0}], bs[[2]int64{figures.Hour, t0 + 3600}]
	if prev == nil || cur == nil {
		t.Fatalf("hours %v", bs)
	}
	b := prev.Ac[0xbbbbbb]
	if b == nil || b.Messages != 4 || b.First != t0+3598 || b.Last != t0+3598 {
		t.Fatalf("hour 1: %+v", b)
	}
	if _, ok := prev.Ac[0xcccccc]; ok {
		t.Fatal("cccccc in hour 1")
	}
	b = cur.Ac[0xbbbbbb]
	if b == nil || b.Messages != 5 || b.First != t0+3602 {
		t.Fatalf("hour 2: %+v", b)
	}
	cc := cur.Ac[0xcccccc]
	if cc == nil || cc.Messages != 2 || cc.First != t0+3601 || cc.Last != t0+3602 {
		t.Fatalf("hour 2 cccccc: %+v", cc)
	}
}

func TestSightings(t *testing.T) {
	c := newCounter()
	p := ac{Hex: "eeeeee", Lat: f(50.1), Lon: f(8.1), SeenPos: f(0.1), Messages: 1}
	feed(t, c, 0, 0, p) // present at the start: its end does not count
	feed(t, c, 1, 0, ac{Hex: "111111", Messages: 1},
		ac{Hex: "222222", Lat: f(50.2), Lon: f(8.1), SeenPos: f(0.1), Messages: 5})
	feed(t, c, 2, 0, ac{Hex: "222222", Lat: f(50.2), Lon: f(8.1), SeenPos: f(1.1), Messages: 6},
		ac{Hex: "333333", Lat: f(50.3), Lon: f(8.1), SeenPos: f(0.1), Messages: 2})
	feed(t, c, 3, 0, ac{Hex: "333333", Lat: f(50.31), Lon: f(8.1), SeenPos: f(0.1), Messages: 3})
	feed(t, c, 4, 0)
	h := hourOf(t, c)
	// eeeeee: started before counting. 111111: one message. 222222: one position.
	// 333333: two positions.
	if h.SingleMsg != 1 || h.SinglePos != 1 {
		t.Fatalf("single msg %d pos %d", h.SingleMsg, h.SinglePos)
	}
	// A pause leaves the positions of the sightings uncertain.
	c = newCounter()
	feed(t, c, 0, 0)
	feed(t, c, 1, 0, ac{Hex: "444444", Lat: f(50.4), Lon: f(8.1), SeenPos: f(0.1), Messages: 3})
	feed(t, c, 20, 0, ac{Hex: "444444", Lat: f(50.4), Lon: f(8.1), SeenPos: f(19.1), Messages: 9})
	feed(t, c, 21, 0)
	if h := hourOf(t, c); h.SinglePos != 0 {
		t.Fatalf("after a pause: single pos %d", h.SinglePos)
	}
	// End ends the sightings.
	c = newCounter()
	feed(t, c, 0, 0)
	feed(t, c, 1, 0, ac{Hex: "555555", Messages: 1})
	var got int64
	for _, b := range c.End() {
		if b.Span == figures.Hour {
			got = b.SingleMsg
		}
	}
	if got != 1 {
		t.Fatalf("end: %d", got)
	}
}

func TestGridAndClock(t *testing.T) {
	c := newCounter()
	feed(t, c, 3599, 0)
	feed(t, c, 3600.2, 100)
	// Values of this computer get the last "now" while aircraft.json comes.
	c.FeedSystem(map[metrics.Key]float64{metrics.SysTemp: 40}, at(3601))
	cl := c.Closed(at(3601)) // the hour before and its last minute: one sample of aircraft (0)
	if len(cl) != 2 || cl[0].TS != t0+3540 || cl[1].TS != t0 || cl[1].Vals[metrics.Aircraft].N != 1 {
		t.Fatalf("closed %+v", cl)
	}
	// aircraft.json stays away: the grid follows the clock of this computer.
	if n := len(c.Closed(at(3605))); n != 0 {
		t.Fatalf("still within %v: %d", silentAfter, n)
	}
	cl = c.Closed(at(3700))
	if len(cl) != 1 || cl[0].Span != figures.Minute || cl[0].TS != t0+3600 || cl[0].Vals[metrics.SysTemp].N != 1 {
		t.Fatalf("after silence: %+v", cl)
	}
	c.FeedSystem(map[metrics.Key]float64{metrics.SysTemp: 42}, at(3700))
	cl = c.Closed(at(7300))
	var hour *figures.Block
	for _, b := range cl {
		if b.Span == figures.Hour {
			hour = b
		}
	}
	if hour == nil || hour.TS != t0+3600 || hour.Vals[metrics.SysTemp].N != 2 || hour.Vals[metrics.SysTemp].Max != 42 {
		t.Fatalf("hour %+v", hour)
	}
	// A late aircraft.json of an hour that is over counts in the current one.
	feed(t, c, 7100, 200)
	feed(t, c, 7101, 300)
	if h := hourOf(t, c); h.TS != t0+7200 || h.Messages != 100 {
		t.Fatalf("late: %d %d", h.TS, h.Messages)
	}
}

func TestValues(t *testing.T) {
	c := newCounter()
	stats := func(end float64, signal float64) []byte {
		return []byte(fmt.Sprintf(`{"total":{"start":%.1f},"last1min":{"start":%.1f,"end":%.1f,
"local":{"signal":%v,"peak_signal":-3,"noise":-30,"strong_signals":5,"accepted":[90,10]},
"tracks":{"all":6,"single_message":1},"cpu":{"demod":3000,"reader":600}}}`, float64(t0-1000), end-60, end, signal))
	}
	rssi := ac{Hex: "abcdef", RSSI: f(-12), Messages: 1}
	feed(t, c, 0, 0, rssi)
	feed(t, c, 100, 0, rssi) // stats.json missing for less than 3 min: no signal from the aircraft
	feed(t, c, 200, 0, rssi) // more than 3 min: the mean of the aircraft
	feed(t, c, 210, 0, rssi)
	if err := c.Feed(Stats, stats(t0+215, -20), at(215)); err != nil {
		t.Fatal(err)
	}
	c.Feed(Stats, stats(t0+215, -99), at(216)) // the same window again: dropped
	bs := blocks(c, at(216))
	m := bs[[2]int64{figures.Minute, t0 + 180}]
	if v := m.Vals[metrics.Signal]; v.N != 1 || v.Sum != -20 {
		t.Fatalf("signal of the minute %+v", v)
	}
	if v := m.Vals[metrics.Strong]; v.N != 1 || v.Sum != 5 {
		t.Fatalf("strong %+v", v)
	}
	if v := m.Vals[metrics.NewAc]; v.N != 1 || v.Sum != 360 {
		t.Fatalf("new aircraft per hour %+v", v)
	}
	if v := m.Vals[metrics.DecCPU]; v.N != 1 || math.Abs(v.Sum-6) > 1e-9 {
		t.Fatalf("decoder cpu %+v", v)
	}
	if v := m.Vals[metrics.Aircraft]; v.N != 2 || v.Sum != 2 {
		t.Fatalf("aircraft %+v", v)
	}
	h := bs[[2]int64{figures.Hour, t0}]
	if v := h.Vals[metrics.Signal]; v.N != 1 || v.Sum != -20 {
		t.Fatalf("signal of the hour %+v", v)
	}
	if v := h.Vals[metrics.Aircraft]; v.N != 4 {
		t.Fatalf("aircraft of the hour %+v", v)
	}
	// status.json: only a renewed file counts.
	st := func(tm float64, temp float64) []byte {
		return []byte(fmt.Sprintf(`{"time":%v,"cpu_temp_celcius":%v,"cpu_load_percent":20}`, tm, temp))
	}
	c.Feed(Status, st(1, 50), at(220))
	c.Feed(Status, st(1, 51), at(225))
	c.Feed(Status, st(2, 52), at(230))
	h = hourOf(t, c)
	if v := h.Vals[metrics.RcvTemp]; v.N != 1 || v.Sum != 52 || h.Vals[metrics.RcvCPU].N != 1 {
		t.Fatalf("status %+v", v)
	}
}

func TestResume(t *testing.T) {
	// Count, stop in the middle of a minute, start again with what was written: the
	// minute counts once and the hour goes on.
	c := newCounter()
	feed(t, c, 60, 0)
	feed(t, c, 61, 100, ac{Hex: "abcdef", Messages: 1})
	feed(t, c, 62, 200, ac{Hex: "abcdef", Messages: 2})
	c.FeedSystem(map[metrics.Key]float64{metrics.SysTemp: 40}, at(62))
	written := append(c.Closed(at(62)), c.End()...)

	c = newCounter()
	c.Resume(written)
	feed(t, c, 70, 1000, ac{Hex: "abcdef", Messages: 3})
	feed(t, c, 71, 1050, ac{Hex: "abcdef", Messages: 4})
	c.FeedSystem(map[metrics.Key]float64{metrics.SysTemp: 41}, at(71))
	bs := blocks(c, at(71))
	h, m := bs[[2]int64{figures.Hour, t0}], bs[[2]int64{figures.Minute, t0 + 60}]
	if h.Messages != 250 || h.Minutes() != 1 || m.Messages != 250 || m.Minutes() != 1 {
		t.Fatalf("hour %d/%d minute %d/%d", h.Messages, h.Minutes(), m.Messages, m.Minutes())
	}
	if a := h.Ac[0xabcdef]; a.Messages != 3 { // 2 before, 1 after (the first poll after the start is a starting value)
		t.Fatalf("aircraft %+v", a)
	}
	if h.Vals[metrics.SysTemp].N != 2 || m.Vals[metrics.SysTemp].N != 2 {
		t.Fatalf("values hour %+v minute %+v", h.Vals[metrics.SysTemp], m.Vals[metrics.SysTemp])
	}
	// While counting: metrics.db cleared, the periods start empty.
	c.Resume(nil)
	feed(t, c, 72, 1060)
	if h := hourOf(t, c); h.Messages != 10 || h.Vals[metrics.SysTemp].N != 0 {
		t.Fatalf("after clearing %d %+v", h.Messages, h.Vals[metrics.SysTemp])
	}
}

// TestInventedHour counts an invented hour with many aircraft and a pause of four failed
// polls. It checks that the minutes add up to the hour, and positions and messages against
// a plain count of the invented data: a position counts if it came after the poll before
// (or after the last one counted of that aircraft), messages are differences between polls
// without a pause.
func TestInventedHour(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	c := newCounter()
	type plane struct {
		hex              string
		lat, lon         float64
		dLat, dLon       float64
		from, to         int // seconds of presence
		msgs             int64
		mlat, standing   bool
		posEvery, posOff int
		inView           bool    // in the poll before
		lastCame         float64 // time of the last position counted
	}
	var planes []*plane
	for i := 0; i < 120; i++ {
		from := 1 + rnd.Intn(3500)
		planes = append(planes, &plane{hex: fmt.Sprintf("%06x", 0x400000+i),
			lat: houseLat + rnd.Float64()*4 - 2, lon: houseLon + rnd.Float64()*6 - 3,
			dLat: (rnd.Float64() - 0.5) * 0.004, dLon: (rnd.Float64() - 0.5) * 0.006,
			from: from, to: from + 60 + rnd.Intn(1800), mlat: i%7 == 0, standing: i%11 == 0,
			posEvery: 1 + rnd.Intn(3), posOff: rnd.Intn(3)})
	}
	pause := func(s int) bool { return s >= 1500 && s <= 1503 }
	wantPos := map[string]int64{}
	var total, wantMsgs, prevTotal int64
	prevPoll := -1
	for s := 0; s < 3600; s++ {
		var list []ac
		for _, p := range planes {
			if s < p.from || s > p.to {
				continue
			}
			p.msgs += 3
			total += 3
			k := (s + p.posOff) % p.posEvery
			if k == 0 && !p.standing { // a new position, 0.5 s before this second
				p.lat += p.dLat * float64(p.posEvery)
				p.lon += p.dLon * float64(p.posEvery)
			}
			if pause(s) {
				continue
			}
			came := float64(s) - float64(k) - 0.5
			if (p.inView && came > p.lastCame) || (!p.inView && prevPoll >= 0 && came > float64(prevPoll)) {
				wantPos[p.hex]++
				p.lastCame = came
			} else if !p.inView {
				p.lastCame = came
			}
			a := ac{Hex: p.hex, Messages: p.msgs, Seen: 0.2, RSSI: f(-20 + float64(s%10)),
				Lat: f(p.lat), Lon: f(p.lon), SeenPos: f(float64(k) + 0.5)}
			if p.mlat {
				a.MLAT = []string{"lat", "lon"}
			}
			list = append(list, a)
		}
		if pause(s) {
			continue
		}
		for _, p := range planes {
			p.inView = s >= p.from && s <= p.to
		}
		if prevPoll >= 0 && s-prevPoll <= gapPolls {
			wantMsgs += total - prevTotal
		}
		prevPoll, prevTotal = s, total
		feed(t, c, float64(s), total, list...)
	}
	all := append(c.Closed(at(3600)), c.End()...)
	var hour *figures.Block
	sum := figures.NewBlock(t0, figures.Hour)
	minutes := 0
	for _, b := range all {
		if b.Span == figures.Hour {
			hour = b
			continue
		}
		minutes++
		sum.Messages += b.Messages
		sum.PosADSB += b.PosADSB
		sum.PosMLAT += b.PosMLAT
		sum.ExtraMin += b.Minutes()
		for k, n := range b.Hist {
			sum.Hist[k] += n
		}
		for i := range b.Vals {
			sum.Vals[i].Add(b.Vals[i])
		}
	}
	if hour == nil || minutes != 60 {
		t.Fatalf("hour %v, %d minutes", hour != nil, minutes)
	}
	if sum.Messages != hour.Messages || sum.PosADSB != hour.PosADSB || sum.PosMLAT != hour.PosMLAT ||
		sum.ExtraMin != hour.Minutes() {
		t.Fatalf("minutes %d/%d/%d/%d, hour %d/%d/%d/%d", sum.Messages, sum.PosADSB, sum.PosMLAT, sum.ExtraMin,
			hour.Messages, hour.PosADSB, hour.PosMLAT, hour.Minutes())
	}
	if hour.Messages != wantMsgs || hour.Minutes() != 60 {
		t.Fatalf("messages %d, want %d (of %d); minutes %d", hour.Messages, wantMsgs, total, hour.Minutes())
	}
	for k, n := range sum.Hist {
		if hour.Hist[k] != n {
			t.Fatalf("hist %d: %d / %d", k, n, hour.Hist[k])
		}
	}
	var dirSum, histSum int64
	for _, n := range hour.DirHist {
		dirSum += n
	}
	for _, n := range hour.Hist {
		histSum += n
	}
	if dirSum != histSum || histSum == 0 || histSum > hour.PosADSB {
		t.Fatalf("dir %d hist %d adsb %d", dirSum, histSum, hour.PosADSB)
	}
	for i := range sum.Vals {
		if sum.Vals[i].N != hour.Vals[i].N || math.Abs(sum.Vals[i].Sum-hour.Vals[i].Sum) > 1e-6 ||
			sum.Vals[i].Min != hour.Vals[i].Min || sum.Vals[i].Max != hour.Vals[i].Max {
			t.Fatalf("value %v: %+v / %+v", metrics.Key(i), sum.Vals[i], hour.Vals[i])
		}
	}
	var adsb, mlat int64
	for _, p := range planes {
		id, _ := figures.HexID(p.hex)
		a := hour.Ac[id]
		if a == nil {
			t.Fatalf("%s missing", p.hex)
		}
		got := a.PosADSB + a.PosMLAT
		if got != wantPos[p.hex] {
			t.Errorf("%s (standing %v, every %d): %d positions, want %d", p.hex, p.standing, p.posEvery, got, wantPos[p.hex])
		}
		if p.mlat {
			mlat += got
		} else {
			adsb += got
		}
	}
	if adsb != hour.PosADSB || mlat != hour.PosMLAT {
		t.Fatalf("adsb %d/%d mlat %d/%d", adsb, hour.PosADSB, mlat, hour.PosMLAT)
	}
}

// play feeds the polls of seconds from..to-1 (local time 0.3 s after each second) of 40
// moving aircraft, each with 5 messages and a new position every second; rcv gives the "now"
// the receiver sends for second s (its positions and "seen" are relative to it).
func play(t *testing.T, c *Counter, from, to int, rcv func(s int) float64) map[[2]int64]*figures.Block {
	t.Helper()
	for s := from; s < to; s++ {
		var list []ac
		for i := 0; i < 40; i++ {
			lat := houseLat + 0.5 + float64(i)*0.02 + float64(s)*0.002
			list = append(list, ac{Hex: fmt.Sprintf("%06x", 0x500000+i), Lat: f(lat), Lon: f(houseLon),
				SeenPos: f(0.5), Seen: 0.1, Messages: int64(5 * (s - from + 1))})
		}
		if err := c.Feed(Aircraft, doc(rcv(s), int64(200*(s-from+1)), list...), at(float64(s))); err != nil {
			t.Fatal(err)
		}
	}
	return blocks(c, at(float64(to)))
}

type tally struct{ msgs, adsb, minutes, hist, ac int64 }

func (a tally) add(b *figures.Block) tally {
	a.msgs += b.Messages
	a.adsb += b.PosADSB
	a.minutes += int64(b.Minutes())
	for _, n := range b.Hist {
		a.hist += n
	}
	a.ac += int64(len(b.Ac))
	return a
}

// sums returns the totals of the hours and of the minutes.
func sums(bs map[[2]int64]*figures.Block) (hours, minutes tally) {
	for k, b := range bs {
		if k[0] == figures.Hour {
			hours = hours.add(b)
		} else {
			minutes = minutes.add(b)
		}
	}
	return
}

// TestReceiverClock: a wrong clock of the receiver loses nothing (SPEC 3 "Zeit"). From 3000 to
// 4800 s, across a full hour, against the same polls with a right clock.
func TestReceiverClock(t *testing.T) {
	const from, to = 3000, 4800
	right := play(t, newCounter(), from, to, func(s int) float64 { return float64(s) })
	wantH, wantM := sums(right)
	if wantH.msgs == 0 || wantH.adsb == 0 || wantH.hist == 0 || wantM.minutes != 30 {
		t.Fatalf("reference %+v %+v", wantH, wantM)
	}
	cases := []struct {
		name  string
		rcv   func(s int) float64
		exact bool // the same periods; else only the same totals
	}{
		{"1 h behind for 10 min", func(s int) float64 {
			if s >= 3300 && s < 3900 {
				return float64(s - 3600)
			}
			return float64(s)
		}, true},
		{"1 day ahead in one poll", func(s int) float64 {
			if s == 3500 {
				return float64(s + 86400)
			}
			return float64(s)
		}, true},
		{"2 min behind all along", func(s int) float64 { return float64(s - 120) }, true},
		{"set back 2 s just after the hour", func(s int) float64 {
			if s > 3600 {
				return float64(s - 2)
			}
			return float64(s)
		}, false},
	}
	for _, tc := range cases {
		got := play(t, newCounter(), from, to, tc.rcv)
		h, m := sums(got)
		if h.msgs != wantH.msgs || h.adsb != wantH.adsb || h.hist != wantH.hist || m.msgs != h.msgs || m.adsb != h.adsb ||
			m.minutes != h.minutes || h.minutes < wantH.minutes {
			t.Errorf("%s: hours %+v minutes %+v, want %+v %+v", tc.name, h, m, wantH, wantM)
			continue
		}
		if !tc.exact {
			continue
		}
		for k, w := range right {
			g := got[k]
			if g == nil || (tally{}).add(g) != (tally{}).add(w) {
				t.Errorf("%s: period %v: %+v, want %+v", tc.name, k, g, w)
			}
		}
		if len(got) != len(right) {
			t.Errorf("%s: %d periods, want %d", tc.name, len(got), len(right))
		}
	}
}

// TestNewSourceClock: a new receiver starts with a new offset; one that is 2 min behind
// counts on the clock of this computer, and the first one's offset is not used for it.
func TestNewSourceClock(t *testing.T) {
	c := newCounter()
	play(t, c, 100, 160, func(s int) float64 { return float64(s) - 30 }) // 30 s behind: plausible
	c.NewSource()
	bs := play(t, c, 160, 220, func(s int) float64 { return float64(s) - 120 })
	m := bs[[2]int64{figures.Minute, t0 + 180}]
	if m == nil || m.Messages != 200*40 || m.Minutes() != 1 {
		t.Fatalf("minute after the switch: %+v", m)
	}
	if c.offset != 0 || c.shift < 120 || c.shift > 120.5 {
		t.Fatalf("offset %v shift %v", c.offset, c.shift)
	}
}

// stored is a fake metrics.db for Counter.Stored: periods by span and start; down makes it fail.
type stored struct {
	rows map[[2]int64]*figures.Block
	down bool
}

func (s *stored) put(bs []*figures.Block) {
	for _, b := range bs {
		s.rows[[2]int64{b.Span, b.TS}] = b.Clone()
	}
}

func (s *stored) get(ts, span int64) (*figures.Block, error) {
	if s.down {
		return nil, fmt.Errorf("unreachable")
	}
	if b := s.rows[[2]int64{span, ts}]; b != nil {
		return b.Clone(), nil
	}
	return nil, nil
}

// A restart 20 s after the full hour with a receiver clock 40 s behind opens the hour that
// has been written: it is completed, not replaced (E3).
func TestRestartCompletesHour(t *testing.T) {
	c := newCounter()
	for s := 3500; s < 3600; s++ {
		feed(t, c, float64(s), int64(s*10), ac{Hex: "abcdef", Messages: int64(s)})
	}
	db := &stored{rows: map[[2]int64]*figures.Block{}}
	db.put(append(c.Closed(at(3599)), c.End()...))
	h0 := db.rows[[2]int64{figures.Hour, t0}]
	if h0 == nil || h0.Messages == 0 {
		t.Fatal("nothing written")
	}

	c = newCounter()
	c.Stored = db.get
	c.Resume(nil) // what is stored for the hour of this computer's clock: nothing yet
	for s := 3620; s < 3640; s++ {
		if err := c.Feed(Aircraft, doc(float64(s-40), int64(s*10), ac{Hex: "abcdef", Messages: int64(s)}), at(float64(s))); err != nil {
			t.Fatal(err)
		}
	}
	h := blocks(c, at(3640))[[2]int64{figures.Hour, t0}]
	if want := h0.Messages + 19*10; h.Messages != want {
		t.Fatalf("hour %d messages, want %d", h.Messages, want)
	}
	if h.Minutes() != h0.Minutes()+1 && h.Minutes() != h0.Minutes() {
		t.Fatalf("minutes %d, stored %d", h.Minutes(), h0.Minutes())
	}
	if a := h.Ac[0xabcdef]; a == nil || a.Messages <= h0.Ac[0xabcdef].Messages {
		t.Fatalf("aircraft %+v", a)
	}
}

// With metrics.db not reachable the stored periods are merged when it is back, once; an ended
// period is held back until then.
func TestStoredAfterReturn(t *testing.T) {
	db := &stored{rows: map[[2]int64]*figures.Block{}}
	old := figures.NewBlock(t0, figures.Hour)
	old.Messages = 5000
	old.SetMinute(t0 + 10)
	db.put([]*figures.Block{old})
	db.down = true

	c := newCounter()
	c.Stored = db.get
	feed(t, c, 100, 0)
	feed(t, c, 101, 100)
	feed(t, c, 3700, 200) // the hour ends while it is down
	if got := c.Closed(at(3700)); len(got) != 0 {
		t.Fatalf("%d periods handed out before their stored block is known", len(got))
	}
	db.down = false
	var hour *figures.Block
	for _, b := range c.Closed(at(3700)) {
		if b.Span == figures.Hour && b.TS == t0 {
			hour = b
		}
	}
	if hour == nil || hour.Messages != 5000+100 || !hour.Mask.Has(0) || !hour.Mask.Has(1) {
		t.Fatalf("hour %+v", hour)
	}
	if again := c.Closed(at(3700)); len(again) != 0 {
		t.Fatalf("handed out twice: %d", len(again))
	}
}

// After a receiver switch the first poll is only a starting value: aircraft in view with
// their messages and positions are not new, and one last heard before the hour does not
// count in it (E4: the hour after a switch had too many aircraft).
func TestNewSourceFirstPollIsBaseline(t *testing.T) {
	c := newCounter()
	feed(t, c, 3590, 1000, ac{Hex: "abcdef", Lat: f(50.1), Lon: f(8.1), Seen: 1, SeenPos: f(1), Messages: 100})
	feed(t, c, 3599, 2000, ac{Hex: "abcdef", Lat: f(50.1), Lon: f(8.1), Seen: 1, SeenPos: f(1), Messages: 200})
	c.NewSource()
	feed(t, c, 3601, 5000,
		ac{Hex: "abcdef", Lat: f(50.2), Lon: f(8.2), Seen: 30, SeenPos: f(0.1), Messages: 900},
		ac{Hex: "123456", Lat: f(50.3), Lon: f(8.3), Seen: 0.2, SeenPos: f(0.1), Messages: 50})
	h := blocks(c, at(3601))[[2]int64{figures.Hour, t0 + 3600}]
	if h == nil {
		t.Fatal("no hour")
	}
	if h.Messages != 0 || h.PosADSB != 0 {
		t.Fatalf("starting poll counted: %d messages, %d positions", h.Messages, h.PosADSB)
	}
	if len(h.Ac) != 1 || h.Ac[0x123456] == nil || h.Ac[0x123456].Messages != 0 {
		t.Fatalf("aircraft %+v", h.Ac)
	}
}

// A file that changes every second and is read five times a second: only a pause of more than 3 s is a gap.
func TestFastPolling(t *testing.T) {
	c := newCounter()
	c.Interval = func() time.Duration { return 200 * time.Millisecond }
	for i := 0; i <= 50; i++ {
		s := math.Floor(float64(i) / 5)
		if err := c.Feed(Aircraft, doc(s, int64(s*100)), at(float64(i)/5)); err != nil {
			t.Fatal(err)
		}
	}
	if h := hourOf(t, c); h.Messages != 1000 {
		t.Errorf("%d messages, want 1000", h.Messages)
	}
	feed(t, c, 13, 1300) // 3 s
	feed(t, c, 16.5, 1650)
	if h := hourOf(t, c); h.Messages != 1300 {
		t.Errorf("with pauses: %d messages, want 1300", h.Messages)
	}
}

func TestUnfinished(t *testing.T) {
	c := newCounter()
	want := func(when string, ts int64) {
		t.Helper()
		if got := c.Unfinished(); got != ts {
			t.Errorf("%s: %d, want %d", when, got, ts)
		}
	}
	want("nothing counted", 0)
	feed(t, c, 58, 1000)
	feed(t, c, 59, 1100)
	want("first minute", t0)
	feed(t, c, 61, 1200)
	want("over, not given out", t0)
	c.Closed(at(61))
	want("given out", t0+60)
}

// While the stored part of a period cannot be read, the period is not handed out: written as it is, it would
// replace the stored part.
func TestOpenWaitsForStored(t *testing.T) {
	for _, end := range []bool{false, true} {
		db := &stored{rows: map[[2]int64]*figures.Block{}}
		old := figures.NewBlock(t0, figures.Hour)
		old.Messages = 5000
		db.put([]*figures.Block{old})
		db.down = true
		c := newCounter()
		c.Stored = db.get
		feed(t, c, 100, 0)
		feed(t, c, 101, 100)
		if got := c.Open(); len(got) != 0 {
			t.Fatalf("%d periods handed out without their stored part", len(got))
		}
		if end {
			if got := c.End(); len(got) != 0 {
				t.Fatalf("%d periods handed out at the end without their stored part", len(got))
			}
		}
		db.down = false
		take := c.Open
		if end {
			take = c.End
		}
		db.put(take())
		db.put(take())
		if h := db.rows[[2]int64{figures.Hour, t0}]; h.Messages != 5100 {
			t.Errorf("end %v: %d messages stored, want 5100", end, h.Messages)
		}
	}
}
