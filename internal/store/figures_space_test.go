package store

import (
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
)

// Storage of the core v2 for a large station (SPEC 8): invented data, the same on every
// run. Only on request, it takes a while:
//
//	ADSBWATCH_SPACE_V2=<days> go test ./internal/store -run SpaceV2 -v -timeout 30m
//
// It counts <days> days of q60/q60_ac and reports MB per year (scaled), then 31 days of q1.

const (
	spaceRadiusM   = 500_000.0
	spacePerDay    = 5000  // aircraft per day
	spaceSpeedMS   = 230.0 // ~830 km/h: about one hour in range on average
	spaceStepS     = 10    // seconds between sampled positions
	spacePosPerSec = 0.5   // new positions per second and aircraft (seen_pos)
	spaceMsgPerSec = 6.0   // messages per second and aircraft
)

type spaceSim struct {
	rnd   *rand.Rand
	hours map[int64]*figures.Block
	mins  map[int64]*figures.Block
}

func (s *spaceSim) block(m map[int64]*figures.Block, t, span int64) *figures.Block {
	ts := figures.Start(t, span)
	b := m[ts]
	if b == nil {
		b = figures.NewBlock(ts, span)
		m[ts] = b
	}
	return b
}

// fly adds one aircraft crossing the circle on a straight line, entering at t0.
func (s *spaceSim) fly(hex uint32, t0 int64, withMinutes bool) {
	r := s.rnd
	d := r.Float64() * spaceRadiusM // closest approach
	half := math.Sqrt(spaceRadiusM*spaceRadiusM - d*d)
	dur := int64(2 * half / spaceSpeedMS)
	head := r.Float64() * 2 * math.Pi
	grp := figures.ADSB
	switch x := r.Intn(100); {
	case x < 5:
		grp = figures.NoPos
	case x < 15:
		grp = figures.MLAT
	}
	for t := int64(0); t < dur; t += spaceStepS {
		at := t0 + t
		along := -half + float64(t)*spaceSpeedMS
		x := d*math.Cos(head) - along*math.Sin(head)
		y := d*math.Sin(head) + along*math.Cos(head)
		dist := math.Hypot(x, y)
		bearing := math.Mod(math.Atan2(x, y)*180/math.Pi+360, 360)

		h := s.block(s.hours, at, figures.Hour)
		a := h.Aircraft(hex)
		msgs := int64(spaceMsgPerSec * spaceStepS)
		pos := int64(spacePosPerSec * spaceStepS)
		a.Messages += msgs
		h.Messages += msgs
		h.SetMinute(at)
		if a.First == 0 {
			a.First = at
		}
		a.Last = at
		if grp > a.Grp {
			a.Grp = grp
		}
		var m *figures.Block
		if withMinutes {
			m = s.block(s.mins, at, figures.Minute)
			m.Messages += msgs
			m.SetMinute(at)
		}
		switch grp {
		case figures.ADSB:
			a.PosADSB += pos
			h.PosADSB += pos
			if math.IsNaN(a.MaxDistM) || dist > a.MaxDistM {
				a.MaxDistM = dist
			}
			for i := int64(0); i < pos; i++ {
				h.Range(dist, metrics.Sector(bearing), at)
				if m != nil {
					m.PosADSB++
					m.Range(dist, -1, at)
				}
			}
		case figures.MLAT:
			a.PosMLAT += pos
			h.PosMLAT += pos
			if m != nil {
				m.PosMLAT += pos
			}
		}
	}
}

// vals fills every measured value with one sample per minute, as the counter will at most.
func (s *spaceSim) vals(b *figures.Block) {
	n := int(b.Span / figures.Minute)
	for k := range b.Vals {
		for i := 0; i < n; i++ {
			b.Vals[k].Take(s.rnd.Float64() * 100)
		}
	}
	if b.Span == figures.Hour {
		b.SingleMsg, b.SinglePos = int64(s.rnd.Intn(20)), int64(s.rnd.Intn(10))
	}
}

// flush writes and forgets the blocks that end by end.
func (s *spaceSim) flush(t *testing.T, d *DB, end int64) {
	var out []*figures.Block
	for _, m := range []map[int64]*figures.Block{s.hours, s.mins} {
		for ts, b := range m {
			if ts+b.Span <= end {
				s.vals(b)
				out = append(out, b)
				delete(m, ts)
			}
		}
	}
	if err := d.WriteBlocks(out); err != nil {
		t.Fatal(err)
	}
}

func spaceMB(t *testing.T, d *DB) float64 {
	t.Helper()
	if _, err := d.SQL.Exec(`VACUUM`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	var pages, size int64
	if err := d.SQL.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if err := d.SQL.QueryRow(`PRAGMA page_size`).Scan(&size); err != nil {
		t.Fatal(err)
	}
	return float64(pages*size) / 1e6
}

// tableMB returns the size of each table (dbstat), or nil if the driver lacks it.
func tableMB(d *DB) map[string]float64 {
	rows, err := d.SQL.Query(`SELECT name, SUM(pgsize) FROM dbstat GROUP BY name`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var n string
		var b int64
		if rows.Scan(&n, &b) == nil {
			out[n] = float64(b) / 1e6
		}
	}
	return out
}

func TestSpaceV2LargeStation(t *testing.T) {
	days, _ := strconv.Atoi(os.Getenv("ADSBWATCH_SPACE_V2"))
	if days <= 0 {
		t.Skip("set ADSBWATCH_SPACE_V2=<days>")
	}
	d, err := OpenMetrics(filepath.Join(t.TempDir(), "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := &spaceSim{rnd: rand.New(rand.NewSource(1)), hours: map[int64]*figures.Block{}, mins: map[int64]*figures.Block{}}
	const start = int64(1_800_000_000) - 1_800_000_000%86400
	run := func(from, n int, minutes bool) {
		for day := from; day < from+n; day++ {
			ds := start + int64(day)*86400
			for i := 0; i < spacePerDay; i++ {
				hex := uint32(s.rnd.Intn(30000)) // regulars come back on other days
				s.fly(hex, ds+s.rnd.Int63n(86400), minutes)
			}
			s.flush(t, d, ds+86400)
		}
	}
	run(0, days, false)
	s.flush(t, d, math.MaxInt64)
	hourMB := spaceMB(t, d)
	tables := tableMB(d)
	perYear := hourMB * 365 / float64(days)
	t.Logf("q60 + q60_ac: %.1f MB for %d days -> %.0f MB per year", hourMB, days, perYear)
	for _, n := range []string{"q60", "q60_ac"} {
		if v, ok := tables[n]; ok {
			t.Logf("  %s: %.0f MB per year", n, v*365/float64(days))
		}
	}
	if days >= 1 {
		var dirB, histB, valsB int64
		if err := d.SQL.QueryRow(`SELECT SUM(length(dir_hist)), SUM(length(hist)), SUM(length(vals)) FROM q60`).
			Scan(&dirB, &histB, &valsB); err != nil {
			t.Fatal(err)
		}
		k := 365 / float64(days) / 1e6
		t.Logf("  of q60: dir_hist %.0f, hist %.0f, vals %.0f MB per year (raw blob bytes)",
			float64(dirB)*k, float64(histB)*k, float64(valsB)*k)
	}

	// 31 days of minutes on top: their size is fixed.
	run(days, 31, true)
	s.flush(t, d, math.MaxInt64)
	if _, err := d.SQL.Exec(`DELETE FROM q60 WHERE ts >= ?`, start+int64(days)*86400); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL.Exec(`DELETE FROM q60_ac WHERE ts >= ?`, start+int64(days)*86400); err != nil {
		t.Fatal(err)
	}
	all := spaceMB(t, d)
	t.Logf("q1, 31 days: %.1f MB (fixed)", all-hourMB)
}
