package store

import (
	"database/sql"
	"math/rand"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/zone"
)

// positions counts the stored positions of all passes.
func positions(t *testing.T, d *DB) int {
	t.Helper()
	rows, err := d.SQL.Query(`SELECT id FROM passes`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		n += positionsOf(t, d, id)
	}
	return n
}

func positionsOf(t *testing.T, d *DB, id int64) int {
	t.Helper()
	p, err := d.PassTrack(id)
	if err != nil {
		t.Fatal(err)
	}
	return len(p)
}

// putTrack stores a block of n positions, 1 ms apart, that hardly shrinks (about 20 bytes each).
func putTrack(t *testing.T, x interface {
	Exec(string, ...any) (sql.Result, error)
}, id, ts int64, n int) {
	t.Helper()
	rnd := rand.New(rand.NewSource(id))
	p := make([]Position, n)
	for i := range p {
		p[i] = Position{TS: ts + int64(i), Lat: 50 + rnd.Float64(), Lon: 8 + rnd.Float64(), Squawk: "1234", Src: "adsb"}
	}
	if _, err := x.Exec(`INSERT INTO tracks(pass_id, ts, data) VALUES (?,?,?)`, id, ts, encodeTrack(p, tbLat, tbLon, false)); err != nil {
		t.Fatal(err)
	}
}

func blocks(t *testing.T, d *DB) int { return count(t, d, `SELECT count(*) FROM tracks`) }

// One block per write and overflight, joined to one when the overflight ends; a resumed one is
// joined again.
func TestTrackBlocksPerWrite(t *testing.T) {
	w, _ := newW(t)
	w.House = func() (float64, float64, bool) { return tbLat, tbLon, true }
	step := 0
	write := func(kind zone.Kind, want int, ss ...zone.Sample) {
		t.Helper()
		step++
		w.Add([]zone.Event{{Kind: kind, Pass: pass(1, "abc123", step), Samples: ss}})
		if err := w.Flush(t0.Add(time.Duration(step) * time.Second)); err != nil {
			t.Fatal(err)
		}
		if n := blocks(t, w.db); n != want {
			t.Errorf("write %d: %d blocks, want %d", step, n, want)
		}
	}
	write(zone.Started, 1, sample(0, 900), sample(1, 800))
	write(zone.Updated, 2, sample(2, 700))
	write(zone.Updated, 2) // only the summary changed
	write(zone.Updated, 3, sample(2, 1), sample(3, 600))
	write(zone.Closed, 1)
	write(zone.Updated, 2, sample(9, 500)) // resumed
	write(zone.Closed, 1, sample(10, 400))
	p, err := w.db.PassTrack(1)
	if err != nil || len(p) != 6 {
		t.Fatalf("%d positions, %v", len(p), err)
	}
	for i, want := range []zone.Sample{sample(0, 900), sample(1, 800), sample(2, 700), sample(3, 600), sample(9, 500), sample(10, 400)} {
		if !samePosition(p[i], sampleRow(want)) {
			t.Errorf("position %d: %+v", i, p[i])
		}
	}
	// Several events of a pass in one write give one block.
	w.Add([]zone.Event{{Kind: zone.Started, Pass: pass(2, "def456", 1), Samples: []zone.Sample{sample(0, 1)}},
		{Kind: zone.Updated, Pass: pass(2, "def456", 2), Samples: []zone.Sample{sample(1, 1)}}})
	if err := w.Flush(t0.Add(time.Minute)); err != nil || blocks(t, w.db) != 2 || positionsOf(t, w.db, 2) != 2 {
		t.Errorf("one write: %v, %d blocks", err, blocks(t, w.db))
	}
}

// A damaged block is left out and named once in the log; at the end of the pass nothing of it
// is thrown away.
func TestTrackDamagedBlock(t *testing.T) {
	w, _ := newW(t)
	var log []string
	w.Logf = func(f string, a ...any) {
		if strings.HasPrefix(f, "track of") {
			log = append(log, f)
		}
	}
	for i := 0; i < 3; i++ {
		w.Add([]zone.Event{{Kind: zone.Updated, Pass: pass(1, "abc123", 1), Samples: []zone.Sample{sample(2*i, 1), sample(2*i+1, 1)}}})
		if err := w.Flush(t0.Add(time.Duration(i) * time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	w.db.SQL.Exec(`UPDATE tracks SET data = substr(data, 1, 20) WHERE id = 2`)
	for i := 0; i < 2; i++ {
		if n := positionsOf(t, w.db, 1); n != 4 {
			t.Errorf("%d positions, want those of the two good blocks", n)
		}
	}
	if len(log) != 1 {
		t.Errorf("log: %q", log)
	}
	w.Add([]zone.Event{{Kind: zone.Closed, Pass: pass(1, "abc123", 1), Samples: []zone.Sample{sample(2, 1)}}}) // time of the damaged block
	if err := w.Flush(t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if blocks(t, w.db) != 4 || positionsOf(t, w.db, 1) != 5 {
		t.Errorf("after the end: %d blocks, %d positions", blocks(t, w.db), positionsOf(t, w.db, 1))
	}
}

// Schema 8 (release 1.14) to 11: the tracks are still readable from the old table, and
// deleting an overflight takes its track along in both tables.
func TestMigrationV8ToV11Tracks(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v8.db")
	d := openAt(t, p, 8)
	for _, q := range []string{
		`INSERT INTO passes(id, hex, first_ts) VALUES (1, 'abc123', 1000), (2, 'def456', 2000)`,
		`INSERT INTO positions(pass_id, ts, lat, lon, alt_baro_ft, height_m, height_src, dist_m, gs_kt, squawk, src)
			VALUES (1, 1500, 50.1, 8.1, 1000, 304.8, 'baro', 700, 120.5, '1000', 'adsb'), (1, 1000, 50, 8, NULL, NULL, NULL, 500, NULL, NULL, NULL)`,
		`INSERT INTO alarms(pass_id, rule_name, ts) VALUES (1, 'r', 1500)`,
	} {
		if _, err := d.SQL.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	d.Close()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := d.Version(); v != SchemaVersion() || v < 11 {
		t.Fatalf("version %d", v)
	}
	got, err := d.PassTrack(1)
	f := func(v float64) *float64 { return &v }
	ft := int64(1000)
	want := []Position{{TS: 1000, Lat: 50, Lon: 8, DistM: f(500)},
		{TS: 1500, Lat: 50.1, Lon: 8.1, AltBaroFt: &ft, HeightM: f(304.8), HeightSrc: "baro", DistM: f(700), GSKt: f(120.5), Squawk: "1000", Src: "adsb"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("track: %+v %v", got, err)
	}
	if count(t, d, `SELECT count(*) FROM passes`) != 2 || count(t, d, `SELECT count(*) FROM alarms`) != 1 {
		t.Error("rows lost")
	}
	putTrack(t, d.SQL, 2, 2000, 3)
	d.SQL.Exec(`DELETE FROM passes`)
	if n := blocks(t, d) + count(t, d, `SELECT count(*) FROM positions`); n != 0 {
		t.Errorf("%d rows of tracks left", n)
	}
}
