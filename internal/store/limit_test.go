package store

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/units"
	"adsbwatch/internal/zone"
)

const noLimit = int64(1) << 40

func fixed(limit int64) func() (int64, time.Time) {
	return func() (int64, time.Time) { return limit, time.Time{} }
}

// limitDB opens a database with perDay overflights on each of the last days before now, each with a
// track, every fifth with an alarm, and one alarm without an overflight.
func limitDB(t *testing.T, now time.Time, days, perDay int) *Writer {
	t.Helper()
	old := limitPause
	limitPause = 0
	t.Cleanup(func() { limitPause = old })
	w, _ := newW(t)
	if err := w.Flush(now); err != nil {
		t.Fatal(err)
	}
	w.recalcWG.Wait()
	tx, err := w.db.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	id := int64(0)
	for d := days; d > 0; d-- {
		for i := 0; i < perDay; i++ {
			id++
			ts := now.UnixMilli() - int64(d)*dayMS + int64(i)*60_000
			if _, err := tx.Exec(`INSERT INTO passes(id, hex, callsign, type_code, first_ts, last_ts, zone_enter_ts, zone_leave_ts, min_dist_m, min_height_m)
				VALUES (?,?,?,?,?,?,?,?,?,?)`, id, "ab"+string(rune('a'+id%7))+string(rune('a'+d%11)), "CS"+string(rune('A'+id%5)), "T"+string(rune('0'+id%4)),
				ts, ts+50_000, ts, ts+50_000, 100+id%9, 1000+id%13); err != nil {
				t.Fatal(err)
			}
			putTrack(t, tx, id, ts, 100)
			if id%5 == 0 {
				if _, err := tx.Exec(`INSERT INTO alarms(pass_id, rule_name, ts, hex, attempt, trigger_ts) VALUES (?,'r',?,'x',1,?)`, id, ts, ts); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO alarms(rule_name, ts, hex, attempt, trigger_ts) VALUES ('r',1,'y',1,1)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := w.db.PackDays(now); err != nil {
		t.Fatal(err)
	}
	return w
}

func used(t *testing.T, w *Writer) int64 {
	t.Helper()
	n, err := w.db.Used()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// checkDeleted checks that exactly the overflights before the time are gone, with all that belongs to them.
func checkDeleted(t *testing.T, w *Writer, before time.Time, total int) {
	t.Helper()
	w.recalcWG.Wait()
	for what, q := range map[string]string{
		"tracks without overflight": `SELECT COUNT(*) FROM tracks WHERE pass_id NOT IN (SELECT id FROM passes)`,
		"overflights without track": `SELECT COUNT(*) FROM passes WHERE id NOT IN (SELECT pass_id FROM tracks)`,
		"alarms without overflight": `SELECT COUNT(*) FROM alarms WHERE pass_id IS NOT NULL AND pass_id NOT IN (SELECT id FROM passes)`,
		"foreign keys":              `SELECT COUNT(*) FROM pragma_foreign_key_check`,
		"packed days left":          `SELECT COUNT(*) FROM pass_days WHERE day NOT IN (SELECT first_ts/86400000 FROM passes)`,
		"lists left":                `SELECT COUNT(*) FROM pass_lists WHERE day NOT IN (SELECT first_ts/86400000 FROM passes)`,
		"sums left":                 `SELECT COUNT(*) FROM pass_sums WHERE day NOT IN (SELECT first_ts/86400000 FROM passes)`,
		"wrong first contact":       `SELECT COUNT(*) FROM hexes h WHERE first_ts IS NOT (SELECT MIN(first_ts) FROM passes WHERE hex = h.hex)`,
	} {
		if n := count(t, w.db, q); n != 0 {
			t.Errorf("%s: %d", what, n)
		}
	}
	var first int64
	if err := w.db.SQL.QueryRow(`SELECT MIN(first_ts) FROM passes`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if !before.IsZero() && (first < before.UnixMilli() || first >= before.UnixMilli()+dayMS) {
		t.Errorf("first overflight left at %v, deleted before %v", time.UnixMilli(first).UTC(), before)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes`); n != total {
		t.Errorf("%d overflights left, want %d", n, total)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM alarms WHERE pass_id IS NULL`); n != 1 {
		t.Errorf("the alarm without an overflight is gone")
	}
}

func TestDeleteOver(t *testing.T) {
	now := time.Date(2026, 12, 28, 3, 30, 0, 0, time.UTC)
	const days, perDay = 40, 30
	w := limitDB(t, now, days, perDay)
	ctx := context.Background()
	full := used(t, w)
	for _, limit := range []int64{0, noLimit, full} {
		if n, before, err := w.DeleteOver(ctx, now, fixed(limit)); n != 0 || !before.IsZero() || err != nil {
			t.Fatalf("limit %d: %d %v %v", limit, n, before, err)
		}
	}
	checkDeleted(t, w, time.Time{}, days*perDay)
	if evCount(t, w, `%limit_deleted%`) != 0 {
		t.Error("event without a deletion")
	}

	limit := full * 6 / 10
	cut, err := w.db.LimitCut(limit, now)
	if err != nil || cut.IsZero() {
		t.Fatal(cut, err)
	}
	n, before, err := w.DeleteOver(ctx, now, fixed(limit))
	if err != nil || n == 0 {
		t.Fatal(n, err)
	}
	checkDeleted(t, w, before, days*perDay-n)
	if u := used(t, w); u > limit || u < limit*8/10 {
		t.Errorf("%d bytes used of %d allowed", u, limit)
	}
	// The estimate never promises less than what goes, and not much more.
	if d := cut.Sub(before); d < 0 || d > 3*24*time.Hour {
		t.Errorf("estimated %v, deleted before %v", cut, before)
	}
	if evCount(t, w, `%limit_deleted%"n":%`) != 1 {
		t.Error("no event")
	}

	// Search and statistics are those of the overflights left.
	for _, rng := range []string{Range7d, Range30d, RangeMax} {
		got, err := w.db.Stats(bg, now, time.UTC, rng, units.Metric)
		if err != nil {
			t.Fatal(err)
		}
		want := got
		eachByItself(t, w.db, &want, now, time.UTC, rng)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v\nwant %+v", rng, got, want)
		}
	}
	for q, f := range map[string]PassFilter{
		`type_code = 'T1'`:                      {Type: "T1"},
		`type_code = 'T2' AND callsign = 'CSB'`: {Type: "T2", Callsign: "CSB"},
		`id IN (SELECT pass_id FROM alarms)`:    {OnlyAlarm: true},
	} {
		l, err := w.db.ListPasses(bg, f, PassPaging{})
		if err != nil {
			t.Fatal(err)
		}
		if want := count(t, w.db, `SELECT COUNT(*) FROM passes WHERE `+q); l.Total != want || want == 0 {
			t.Errorf("%s: %d, want %d", q, l.Total, want)
		}
	}

	// The last 7 days stay, however small the limit.
	if _, before, err = w.DeleteOver(ctx, now, fixed(1)); err != nil || before.UnixMilli() != limitEnd(now) {
		t.Errorf("deleted before %v (%v)", before, err)
	}
	if first := count(t, w.db, `SELECT MIN(first_ts) FROM passes`); int64(first) > now.Add(-limitKeep).UnixMilli() {
		t.Error("something of the last 7 days is gone")
	}
	if cut, err := w.db.LimitCut(1, now); err != nil || cut.UnixMilli() != limitEnd(now) {
		t.Errorf("estimate for a tiny limit: %v %v", cut, err)
	}
}

// Ended in the middle, the next run goes on; a limit taken back applies at once.
func TestDeleteOverInterrupted(t *testing.T) {
	now := time.Date(2026, 12, 28, 3, 30, 0, 0, time.UTC)
	const days, perDay = 30, 20
	w := limitDB(t, now, days, perDay)
	limit := used(t, w) / 2
	ctx, cancel := context.WithCancel(context.Background())
	asked := 0
	n1, before, err := w.DeleteOver(ctx, now, func() (int64, time.Time) {
		if asked++; asked == 3 {
			cancel()
		}
		return limit, time.Time{}
	})
	if err != nil || n1 != 2*perDay && n1 != 3*perDay {
		t.Fatalf("%d deleted, %v", n1, err)
	}
	checkDeleted(t, w, before, days*perDay-n1)
	asked = 0
	n2, before, err := w.DeleteOver(context.Background(), now, func() (int64, time.Time) {
		if asked++; asked > 1 {
			return 0, time.Time{}
		}
		return limit, time.Time{}
	})
	if err != nil || n2 != perDay {
		t.Fatalf("limit taken back: %d deleted, %v", n2, err)
	}
	n3, before, err := w.DeleteOver(context.Background(), now, fixed(limit))
	if err != nil || used(t, w) > limit {
		t.Fatalf("%d deleted, %d bytes left, %v", n3, used(t, w), err)
	}
	checkDeleted(t, w, before, days*perDay-n1-n2-n3)
}

// With a date that the user has agreed to, exactly what is before it goes: more than the limit needs, or less.
func TestDeleteOverAgreed(t *testing.T) {
	now := time.Date(2026, 12, 28, 3, 30, 0, 0, time.UTC)
	const days, perDay = 30, 20
	for _, limit := range []int64{noLimit, 1} {
		w := limitDB(t, now, days, perDay)
		agreed := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
		want := count(t, w.db, `SELECT COUNT(*) FROM passes WHERE first_ts < `+strconv.FormatInt(agreed.UnixMilli(), 10))
		allowed := func() (int64, time.Time) { return limit, agreed }
		n, before, err := w.DeleteOver(context.Background(), now, allowed)
		if err != nil || n != want || n == 0 || !before.Equal(agreed) {
			t.Errorf("limit %d: %d deleted before %v, %v; want %d", limit, n, before, err, want)
		}
		checkDeleted(t, w, before, days*perDay-n)
		if n, _, err := w.DeleteOver(context.Background(), now, allowed); n != 0 || err != nil {
			t.Errorf("limit %d, again: %d deleted, %v", limit, n, err)
		}
		agreed = now // the last 7 days stay
		if _, before, err := w.DeleteOver(context.Background(), now, allowed); err != nil || before.UnixMilli() != limitEnd(now) {
			t.Errorf("limit %d: deleted before %v, %v", limit, before, err)
		}
	}
}

// An overflight that is still being written stays, even if it began long ago.
func TestDeleteOverKeepsOpen(t *testing.T) {
	now := time.Date(2026, 12, 28, 3, 30, 0, 0, time.UTC)
	w := limitDB(t, now, 20, 20)
	p := pass(900, "openac", 5)
	p.FirstTS, p.ZoneEnterTS, p.LastTS = now.Add(-19*24*time.Hour), now.Add(-19*24*time.Hour), now
	w.Add([]zone.Event{{Kind: zone.Started, Pass: p}})
	if err := w.Flush(now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.DeleteOver(context.Background(), now, fixed(1)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes WHERE hex = 'openac'`); n != 1 {
		t.Error("the open overflight is gone")
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM passes WHERE hex <> 'openac' AND first_ts < `+strconv.FormatInt(limitEnd(now), 10)); n != 0 {
		t.Errorf("%d old overflights left", n)
	}
}

func TestDeleteOverNoDB(t *testing.T) {
	w, _ := newW(t)
	if _, _, err := w.DeleteOver(context.Background(), t0, fixed(1)); err != ErrNoDB {
		t.Error(err)
	}
	if n, _, err := w.DeleteOver(context.Background(), t0, fixed(0)); n != 0 || err != nil {
		t.Error(n, err)
	}
}

func TestGrowth(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	growth := func(days int) (got, used int64) {
		t.Helper()
		w := limitDB(t, now, days, 10)
		got, err := w.db.Growth(now, days*10, now.UnixMilli()-int64(days)*dayMS)
		if err != nil {
			t.Fatal(err)
		}
		used, _ = w.db.Used()
		return got, used
	}
	if g, _ := growth(5); g != 0 {
		t.Errorf("5 days of data: %d", g)
	}
	for _, days := range []int{10, 60} {
		if g, u := growth(days); g < u/int64(days)*9/10 || g > u/int64(days)*11/10 {
			t.Errorf("%d days: %d bytes per day, want about %d", days, g, u/int64(days))
		}
	}
	if g, err := statDB(t).Growth(now, 0, 0); g != 0 || err != nil {
		t.Errorf("empty: %d %v", g, err)
	}
}

// The oldest overflight and the time of the estimate are found through the index.
func TestLimitPlans(t *testing.T) {
	d := statDB(t)
	for _, q := range []string{
		`SELECT first_ts FROM passes WHERE first_ts < 5 AND id NOT IN (1,2) ORDER BY first_ts LIMIT 1`,
		`SELECT first_ts FROM passes WHERE first_ts IS NOT NULL ORDER BY first_ts DESC LIMIT 1 OFFSET 7`,
	} {
		rows, err := d.SQL.Query(`EXPLAIN QUERY PLAN ` + q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var a, b, c int
			var plan string
			if err := rows.Scan(&a, &b, &c, &plan); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(plan, "COVERING INDEX") && !strings.Contains(plan, "LIST SUBQUERY") {
				t.Errorf("%s: %s", q, plan)
			}
		}
		rows.Close()
	}
}

// With the size kept at the moment the space ran short, a night deletes about as much as was added since,
// and with a damaged file nothing.
func TestDeleteOverReplaces(t *testing.T) {
	now := time.Date(2026, 12, 28, 3, 30, 0, 0, time.UTC)
	const days, perDay = 40, 30
	w := limitDB(t, now, days, perDay)
	size := used(t, w)
	keep := fixed(size)
	if n, _, err := w.DeleteOver(context.Background(), now, keep); n != 0 || err != nil {
		t.Fatalf("deleted without anything new: %d %v", n, err)
	}
	tx, _ := w.db.SQL.Begin()
	for i := int64(0); i < 2*perDay; i++ { // two more days
		ts := now.UnixMilli() + i*60_000
		if _, err := tx.Exec(`INSERT INTO passes(id, hex, first_ts, last_ts) VALUES (?, 'new', ?, ?)`, 100000+i, ts, ts+1000); err != nil {
			t.Fatal(err)
		}
		putTrack(t, tx, 100000+i, ts, 100)
	}
	tx.Commit()
	w.Damaged = func() bool { return true }
	if n, _, err := w.DeleteOver(context.Background(), now, keep); n != 0 || err != nil {
		t.Errorf("deleted with a damaged file: %d %v", n, err)
	}
	w.Damaged = nil
	n, before, err := w.DeleteOver(context.Background(), now, keep)
	if err != nil || n < perDay || n > 4*perDay {
		t.Errorf("%d overflights deleted for %d new ones, %v", n, 2*perDay, err)
	}
	if used(t, w) > size {
		t.Error("larger than it was")
	}
	checkDeleted(t, w, before, (days+2)*perDay-n)
	if u, err := w.Used(); err != nil || u != used(t, w) {
		t.Error(u, err)
	}
}

// The old overflights are larger (tracks of an older version) or smaller than the new ones: the date still says
// what goes, to a few days.
func TestLimitCutUnequalDays(t *testing.T) {
	now := time.Date(2026, 12, 28, 3, 30, 0, 0, time.UTC)
	const days, perDay = 120, 20
	for _, oldLarger := range []bool{true, false} {
		w := limitDB(t, now, days, perDay)
		half := now.Add(-days / 2 * 24 * time.Hour).UnixMilli()
		where := `ts < ?`
		if !oldLarger {
			where = `ts >= ?`
		}
		if _, err := w.db.SQL.Exec(`UPDATE tracks SET data = CAST(data || zeroblob(6000) AS BLOB) WHERE `+where, half); err != nil {
			t.Fatal(err)
		}
		for _, share := range []int64{8, 5, 3} { // tenths
			limit := used(t, w) * share / 10
			cut, err := w.db.LimitCut(limit, now)
			if err != nil {
				t.Fatal(err)
			}
			_, before, err := w.DeleteOver(context.Background(), now, fixed(limit))
			if err != nil {
				t.Fatal(err)
			}
			if d := cut.Sub(before); d < 0 || d > 3*24*time.Hour {
				t.Errorf("old larger %v, limit %d/10: said before %v, deleted before %v", oldLarger, share, cut, before)
			}
		}
	}
}
