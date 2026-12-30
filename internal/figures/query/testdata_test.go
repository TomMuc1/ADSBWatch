package query

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/figures/count"
	"adsbwatch/internal/store"
)

// dbSource reads a metrics.db directly (in the service store.Writer does it).
type dbSource struct{ d *store.DB }

func (s dbSource) ReadNeeded(from, to, res int64, need store.Need) ([]*figures.Block, bool, error) {
	bs, err := s.d.ReadNeeded(from, to, res, need)
	return bs, true, err
}

func (s dbSource) CountStart() (int64, error) { return s.d.CountStart() }

// play feeds every fifth line of a recording of one minute times times, each time a minute
// later, to a counter and returns all blocks it closed and the time of the last line.
func play(t *testing.T, name string, times int) ([]*figures.Block, time.Time) {
	t.Helper()
	type line struct {
		t    int64
		now  float64
		body []byte // with %NOW% in place of the value of now
	}
	var lines []line
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for n := 0; sc.Scan(); n++ {
		var l struct {
			T    int64           `json:"t"`
			Body json.RawMessage `json:"body"`
		}
		var b struct {
			Now float64 `json:"now"`
		}
		if n%5 != 0 || json.Unmarshal(sc.Bytes(), &l) != nil || json.Unmarshal(l.Body, &b) != nil || b.Now == 0 {
			continue
		}
		key := []byte(`"now":` + strconv.FormatFloat(b.Now, 'f', -1, 64))
		if bytes.Count(l.Body, key) != 1 {
			t.Fatalf("%s: now not found as %s", name, key)
		}
		lines = append(lines, line{l.T, b.Now, bytes.Replace(l.Body, key, []byte(`"now":%NOW%`), 1)})
	}
	f.Close()
	c := count.New()
	c.House = func() (float64, float64, bool) { return 50.0, 8.0, true }
	c.Interval = func() time.Duration { return 5 * time.Second } // every fifth line
	var out []*figures.Block
	var last time.Time
	for k := 0; k < times; k++ {
		for _, l := range lines {
			now := strconv.FormatFloat(l.now+float64(k*60), 'f', 3, 64)
			body := bytes.Replace(l.body, []byte("%NOW%"), []byte(now), 1)
			last = time.UnixMilli(l.t + int64(k)*60000)
			if err := c.Feed(count.Aircraft, body, last); err != nil {
				t.Fatal(err)
			}
			out = append(out, c.Closed(last)...)
		}
	}
	return append(out, c.End()...), last
}

// The sample recordings, played for over two hours, written to a metrics.db and read
// back through the query: every span adds up to the rows it covers.
func TestTestdata(t *testing.T) {
	for _, name := range []string{"sample.ndjson", "sample_readsb.ndjson"} {
		t.Run(name, func(t *testing.T) {
			blocks, last := play(t, filepath.Join("..", "..", "..", "testdata", name), 130)
			d, err := store.OpenMetrics(filepath.Join(t.TempDir(), "metrics.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if err := d.WriteBlocks(blocks); err != nil {
				t.Fatal(err)
			}
			first := blocks[0].TS
			for _, b := range blocks {
				first = min64(first, b.TS)
			}
			if err := d.SetCountStart(first); err != nil {
				t.Fatal(err)
			}
			now := last.Add(5 * time.Minute)
			q := &Q{Src: dbSource{d}, Now: func() time.Time { return now }}

			hours, _ := d.ReadBlocks(0, 1<<40, figures.Hour)
			mins, _ := d.ReadBlocks(0, 1<<40, figures.Minute)
			var msgs, pos, minutes int64
			hex := map[uint32]bool{}
			for _, b := range hours {
				msgs += b.Messages
				pos += b.PosADSB + b.PosMLAT
				minutes += b.Minutes()
				for h := range b.Ac {
					hex[h] = true
				}
			}
			if msgs == 0 || pos == 0 || len(hours) < 3 {
				t.Fatalf("nothing counted: %d hours, %d messages, %d positions", len(hours), msgs, pos)
			}
			all, err := q.Reception(Range{From: utc(first), To: now})
			if err != nil {
				t.Fatal(err)
			}
			if all.Total.Messages != msgs || all.Total.PosADSB+all.Total.PosMLAT != pos ||
				all.Total.Minutes != minutes || all.Total.Aircraft.Total != len(hex) || !all.DBOK || all.Partial {
				t.Errorf("whole: %+v\nwant %d messages, %d positions, %d minutes, %d aircraft",
					all.Total, msgs, pos, minutes, len(hex))
			}

			// A span with both ends inside hours equals its minute rows.
			from := figures.Start(first, figures.Hour) + figures.Hour - 25*60
			to := from + 90*60
			var mm, mp int64
			for _, m := range mins {
				if m.TS >= from && m.TS < to {
					mm += m.Messages
					mp += m.PosADSB
				}
			}
			part, err := q.Reception(Range{From: utc(from), To: utc(to)})
			if err != nil {
				t.Fatal(err)
			}
			if part.Total.Messages != mm || part.Total.PosADSB != mp || part.Total.Aircraft.Total == 0 ||
				part.Total.Aircraft.Total > len(hex) || part.Total.Expected != 90 {
				t.Errorf("90 min: %+v\nwant %d messages, %d ADS-B positions", part.Total, mm, mp)
			}

			// Curves minute by minute add up to the whole.
			s, err := q.Series(Range{From: utc(first), To: now}, Step(time.Minute), Want{Aircraft: true})
			if err != nil {
				t.Fatal(err)
			}
			var sm int64
			for _, p := range s.Points {
				sm += p.Messages
			}
			if sm != msgs {
				t.Errorf("series: %d messages, want %d", sm, msgs)
			}
		})
	}
}
