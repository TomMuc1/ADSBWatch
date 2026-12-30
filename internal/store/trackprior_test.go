package store

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/adsb"
	"adsbwatch/internal/tracker"
	"adsbwatch/internal/zone"
)

// The programs behind tools/trackprior (see there). They need a long recording or a database, so
// they run only with their variables set.

// TestTrackPriorDB makes a database of the overflights of a recording with the code of the service:
// ADSB_PRIOR_IN=<recording.ndjson.gz> ADSB_PRIOR_DB=<new file>. The house is an invented place: no
// value of a track but the distances depends on it.
func TestTrackPriorDB(t *testing.T) {
	in, out := os.Getenv("ADSB_PRIOR_IN"), os.Getenv("ADSB_PRIOR_DB")
	if in == "" || out == "" {
		t.Skip("ADSB_PRIOR_IN and ADSB_PRIOR_DB not set")
	}
	startNeutral()
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	type poll struct {
		at   time.Time
		snap *adsb.Snapshot
	}
	polls := make(chan chan poll, 64) // in the order of the file
	go func() {
		defer close(polls)
		sc := bufio.NewScanner(z)
		sc.Buffer(make([]byte, 1<<20), 32<<20)
		for sc.Scan() {
			line, to := append([]byte(nil), sc.Bytes()...), make(chan poll, 1)
			polls <- to
			go func() {
				var e struct {
					T    int64
					Src  string
					Body json.RawMessage
				}
				var p poll
				if json.Unmarshal(line, &e) == nil && (e.Src == "aircraft" || e.Src == "") {
					if snap, err := adsb.Parse(e.Body); err == nil {
						p = poll{time.UnixMilli(e.T), snap}
					}
				}
				to <- p
			}()
		}
	}()
	par := zone.Params{HouseLat: tbLat, HouseLon: tbLon, RadiusM: 5e6, HeightToM: 30000}
	tr, m := tracker.New(tracker.Config{}), zone.New()
	w := NewWriter(func() string { return out })
	w.House = oldHouse
	w.plain.Store(true) // readable with every table
	var clock time.Time
	w.Now = func() time.Time { return clock }
	n := 0
	for to := range polls {
		p := <-to
		if p.snap == nil {
			continue
		}
		clock = p.at
		tr.Update(p.snap, clock)
		w.Add(m.Tick(tr.All(), clock, par))
		if n++; n%60 == 0 {
			if err := w.Flush(clock); err != nil {
				t.Fatal(err)
			}
		}
	}
	w.Add(m.CloseAll(clock))
	dropped := w.Status().Dropped
	if err := w.Close(clock); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d polls, %d positions dropped", n, dropped)
	if dropped > 0 {
		t.Error("tracks are incomplete")
	}
}

// allTracks reads the tracks of a database, every step-th.
func allTracks(t *testing.T, path string, step int) (tracks [][]Position) {
	t.Helper()
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	rows, err := d.SQL.Query(`SELECT data FROM tracks WHERE id % ? = 0 ORDER BY pass_id, ts`, step)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		p, err := decodeTrack(b)
		if err != nil {
			t.Fatal(err)
		}
		tracks = append(tracks, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return tracks
}

// inParallel calls fn for 0 to n-1 on all processors.
func inParallel(n int, fn func(i int)) {
	var wg sync.WaitGroup
	next := make(chan int)
	for k := 0; k < runtime.NumCPU(); k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				fn(i)
			}
		}()
	}
	for i := 0; i < n; i++ {
		next <- i
	}
	close(next)
	wg.Wait()
}

// TestTrackPriorLearn learns the chances of trackprior.go from every second track of
// ADSB_PRIOR_DB and writes them to ADSB_PRIOR_OUT.
func TestTrackPriorLearn(t *testing.T) {
	out := os.Getenv("ADSB_PRIOR_OUT")
	if out == "" {
		t.Skip("ADSB_PRIOR_OUT not set")
	}
	startNeutral()
	tracks := allTracks(t, os.Getenv("ADSB_PRIOR_DB"), 1)
	seen := make([][2]uint32, denseCtx)
	for i := 0; i < len(tracks); i += 2 {
		if r, track, ok := toRows(tracks[i], tbLat, tbLon); ok {
			c := newEncoder(neutralPrior())
			c.seen = seen
			codeTrack(c, r, track, tbLat, tbLon)
		}
	}
	// Two bytes per context: the chance and whether it is well known (priorKnown).
	b := make([]byte, 2*denseCtx)
	known := 0
	for i := range seen {
		p, n := uint16(neutral), float64(seen[i][0])+float64(seen[i][1])
		if n > 0 && i < cAbs {
			v := (float64(seen[i][0]) + 0.4) / (n + 0.8) * 65536
			p = uint16(math.Max(probMin, math.Min(65536-probMin, v)))
			p &^= 1
			if n > 50 {
				p |= 1
				known++
			}
		}
		binary.LittleEndian.PutUint16(b[2*i:], p)
	}
	if err := os.WriteFile(out, priorSource(b), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d tracks learnt, %d of %d contexts well known", (len(tracks)+1)/2, known, denseCtx)
}

// TestTrackPriorSize compares both forms on the tracks of ADSB_PRIOR_DB that were not learnt
// (ADSB_PRIOR_STEP=n: every n-th block of a database made otherwise).
func TestTrackPriorSize(t *testing.T) {
	path := os.Getenv("ADSB_PRIOR_DB")
	if path == "" {
		t.Skip("ADSB_PRIOR_DB not set")
	}
	step, first, by := 1, 1, 2
	if n, err := strconv.Atoi(os.Getenv("ADSB_PRIOR_STEP")); err == nil {
		step, first, by = n, 0, 1
	}
	tracks := allTracks(t, path, step)
	n := (len(tracks) - first + by - 1) / by
	plain, dense, positions := make([]int, n), make([]int, n), 0
	kept := make([]bool, n)
	for i := 0; i < n; i++ {
		positions += len(tracks[first+i*by])
	}
	began := time.Now()
	inParallel(n, func(i int) {
		b := encodeTrack(tracks[first+i*by], tbLat, tbLon, true) // compares what it packed
		dense[i], kept[i] = len(b), b[0] != trackDense
	})
	took := time.Since(began)
	inParallel(n, func(i int) { plain[i] = len(encodeTrack(tracks[first+i*by], tbLat, tbLon, false)) })
	a, b, k := 0, 0, 0
	for i := range plain {
		a, b, k = a+plain[i], b+dense[i], k+b2i(kept[i])
	}
	t.Logf("%d tracks, %.0f positions each: %.0f bytes plain, %.0f dense = %.1f %%, %.2f bytes per position; %d do not fit; %v per track and processor",
		n, float64(positions)/float64(n), float64(a)/float64(n), float64(b)/float64(n), 100*float64(b)/float64(a), float64(b)/float64(positions), k,
		took*time.Duration(runtime.NumCPU())/time.Duration(n))
}

// TestDenseFile brings all tracks of ADSB_DENSE_DB (a copy) into the dense form on all processors and shrinks
// the file.
func TestDenseFile(t *testing.T) {
	path := os.Getenv("ADSB_DENSE_DB")
	if path == "" {
		t.Skip("ADSB_DENSE_DB not set")
	}
	packPause = 0
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	last := int64(count(t, d, `SELECT COALESCE(MAX(id), 0) FROM tracks`))
	for from := int64(count(t, d, `SELECT CAST(value AS INTEGER) FROM meta WHERE key = 'tracks_dense'`)); from < last; {
		blocks, _, to, err := d.plainBlocks(from, last, 5000)
		if err != nil {
			t.Fatal(err)
		}
		inParallel(len(blocks), func(i int) {
			if p, lat, lon, err := decodeTrackHouse(blocks[i].data); err == nil {
				blocks[i].dense = encodeTrack(p, lat, lon, true)
			}
		})
		if err := d.replaceBlocks(blocks, to); err != nil {
			t.Fatal(err)
		}
		if err := d.checkpoint(); err != nil {
			t.Fatal(err)
		}
		from = to
	}
	n, err := d.DenseTracks(func(fn func() error) error { return fn() })
	if err != nil {
		t.Fatal(err)
	}
	pages, free, size, err := filePages(d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL.Exec(`VACUUM`); err != nil {
		t.Fatal(err)
	}
	after, _, _, _ := filePages(d)
	t.Logf("%d blocks packed, file %d MB, %d of them free, after VACUUM %d MB", n, pages*size>>20, free*size>>20, after*size>>20)
}

// TestTrackCross prints checksums over all values of the tracks of ADSB_CROSS_DB and over the blocks
// this processor packs from them: they must be the same on every computer. The distances are left out: they
// are computed when reading and may differ in the last bits.
func TestTrackCross(t *testing.T) {
	path := os.Getenv("ADSB_CROSS_DB")
	if path == "" {
		t.Skip("ADSB_CROSS_DB not set")
	}
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var data [][]byte
	rows, err := d.SQL.Query(`SELECT data FROM tracks ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		data = append(data, b)
	}
	values, blocks := make([][32]byte, len(data)), make([][32]byte, len(data))
	var mu sync.Mutex
	differ, dense := 0, 0
	inParallel(len(data), func(i int) {
		p, err := decodeTrack(data[i])
		if err != nil {
			t.Error(err)
			return
		}
		values[i] = sha256.Sum256([]byte(valueSum(p)))
		b := encodeTrack(p, tbLat, tbLon, true)
		blocks[i] = sha256.Sum256(b)
		mu.Lock()
		defer mu.Unlock()
		dense += b2i(data[i][0] == trackDense)
		differ += b2i(string(b) != string(data[i]))
	})
	all := func(l [][32]byte) string {
		h := sha256.New()
		for i := range l {
			h.Write(l[i][:])
		}
		return fmt.Sprintf("%x", h.Sum(nil))
	}
	t.Logf("%s: %d blocks, %d of them dense, %d packed differently here\nvalues %s\nblocks %s", runtime.GOARCH, len(data), dense, differ, all(values), all(blocks))
}

// startNeutral does without trackprior.go, which may not fit the contexts any more.
func startNeutral() { priorOnce.Do(func() { prior = neutralPrior() }) }

func neutralPrior() []prob {
	p := make([]prob, denseCtx)
	for i := range p {
		p[i].p = neutral
	}
	return p
}

// priorSource is the Go file with the chances b.
func priorSource(b []byte) []byte {
	var z bytes.Buffer
	d, _ := flate.NewWriter(&z, flate.BestCompression)
	d.Write(b)
	d.Close()
	text := base64.StdEncoding.EncodeToString(z.Bytes())
	var s strings.Builder
	s.WriteString(`// Made by tools/trackprior/run.sh. Do not change: it belongs to version 2 of the track blocks.

package store

// trackPrior holds the chances every dense track starts with (densetrack.go), two bytes per context,
// deflated: the chance of a 0 in 1/65536, its lowest bit tells whether it is well known.
const trackPrior = ` + "`\n")
	for len(text) > 0 {
		n := 120
		if n > len(text) {
			n = len(text)
		}
		s.WriteString(text[:n] + "\n")
		text = text[n:]
	}
	s.WriteString("`\n")
	return []byte(s.String())
}
