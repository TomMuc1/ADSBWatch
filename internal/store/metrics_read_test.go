package store

import (
	"sort"
	"testing"
	"time"

	"adsbwatch/internal/metrics"
)

type got struct {
	ts int64
	v  metrics.Value
}

func readMsgs(t *testing.T, w *Writer, res int64, from, to time.Time) ([]got, bool) {
	t.Helper()
	var out []got
	ok, err := w.ReadMetrics(res, from.UnixMilli(), to.UnixMilli(), func(ts int64, v *metrics.Values) {
		out = append(out, got{ts, v[metrics.Msgs]})
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ts < out[j].ts })
	return out, ok
}

func addMinute(w *Writer, ts time.Time, v float32) {
	r := rec(0, v)
	r.TS = ts
	w.AddMetrics(r)
}

func TestReadMetricsDatabaseAndBuffer(t *testing.T) {
	w, _ := newW(t)
	if _, ok := readMsgs(t, w, 60, hour0, hour0.Add(time.Hour)); ok {
		t.Error("db ok without a database")
	}
	addMinute(w, hour0, 5)
	if rows, _ := readMsgs(t, w, 60, hour0, hour0.Add(time.Hour)); len(rows) != 1 || rows[0].v.Avg != 5 {
		t.Fatalf("buffer only: %v", rows)
	}
	w.Flush(t0)
	addMinute(w, hour0, 7) // the same minute again, still waiting: it wins
	addMinute(w, hour0.Add(time.Minute), 9)
	addMinute(w, hour0.Add(2*time.Hour), 1) // outside the range
	rows, ok := readMsgs(t, w, 60, hour0, hour0.Add(time.Hour))
	if !ok || len(rows) != 2 || rows[0].v.Avg != 7 || rows[1].v.Avg != 9 {
		t.Fatalf("database and buffer: %v %v", rows, ok)
	}
}

func TestReadMetricsSameBeforeAndAfterCompaction(t *testing.T) {
	w, _ := newW(t)
	w.Flush(t0)
	end := hour0.Add(72*time.Hour + 30*time.Minute)
	fillMinutes(t, w.mdb, hour0, end)
	for _, res := range []int64{res5Min, resHour} {
		before, _ := readMsgs(t, w, res, hour0, end)
		if res == resHour && len(before) != 73 {
			t.Fatalf("hours: %d", len(before))
		}
		maintain(t, w, end.Add(compactGrace))
		after, _ := readMsgs(t, w, res, hour0, end)
		if len(before) != len(after) {
			t.Fatalf("res %d: %d before, %d after", res, len(before), len(after))
		}
		for i := range before {
			if before[i] != after[i] {
				t.Fatalf("res %d: %v before, %v after", res, before[i], after[i])
			}
		}
	}
}

func TestOldestMetric(t *testing.T) {
	w, _ := newW(t)
	if _, found, err := w.OldestMetric(hour0.UnixMilli()); err != nil || found {
		t.Fatal(found, err)
	}
	w.Flush(t0)
	addMinute(w, hour0, 1)
	later := hour0.Add(time.Hour).UnixMilli()
	if ts, found, _ := w.OldestMetric(later); !found || ts != hour0.UnixMilli() {
		t.Fatal("buffer", ts, found)
	}
	old := hour0.Add(-1000 * time.Hour)
	if _, err := w.mdb.SQL.Exec(`INSERT INTO metrics(res, ts, data) VALUES (3600, ?, x'00')`, old.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if ts, _, _ := w.OldestMetric(later); ts != old.UnixMilli() {
		t.Fatal("hours", ts)
	}
	if _, found, _ := w.OldestMetric(old.Add(-time.Hour).UnixMilli()); found {
		t.Fatal("future record counted")
	}
}
