package store

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"
)

// randomFilter mixes two to four conditions, half of them ones that many overflights fulfil.
func randomFilter(r *rand.Rand, lo, hi int64) PassFilter {
	var f PassFilter
	pick := func(l ...string) string { return l[r.Intn(len(l))] }
	for n := 2 + r.Intn(3); n > 0; n-- {
		switch r.Intn(8) {
		case 0:
			f.Type = pick("a", "a32", "b73", "airbus", "eurofighter", "c17", "e", "h")
		case 1:
			f.Callsign = pick("1", "a", "dlh", "ryr", "exa", "7", "zz")
		case 2:
			f.Registration = pick("d", "d-", "D-A", "da", "g", "1", "9h")
		case 3:
			f.Hex = pick("3", "4", "ab", "3c", "400", "f")
		case 4:
			d := []float64{2000, 10000, 50000, 100000, 300000}[r.Intn(5)]
			f.MaxDistM = &d
		case 5:
			h := []float64{500, 1500, 5000, 11000}[r.Intn(4)]
			f.MaxHeightM = &h
		case 6:
			f.Einsatz = pick("any", "mil", "gov")
		case 7:
			if r.Intn(2) == 0 {
				f.OnlyAlarm = true
			} else {
				a, b := lo+r.Int63n(hi-lo), lo+r.Int63n(hi-lo)
				f.From, f.To = time.UnixMilli(min64(a, b)), time.UnixMilli(a+b-min64(a, b))
			}
		}
	}
	return f
}

func (f PassFilter) String() string {
	num := func(p *float64) string {
		if p == nil {
			return "-"
		}
		return strconv.FormatFloat(*p, 'f', 0, 64)
	}
	t := ""
	if !f.From.IsZero() {
		t = fmt.Sprintf(" %.0f days", f.To.Sub(f.From).Hours()/24)
	}
	return fmt.Sprintf("type=%s call=%s reg=%s hex=%s dist=%s alt=%s einsatz=%s alarm=%v%s", f.Type, f.Callsign, f.Registration, f.Hex,
		num(f.MaxDistM), num(f.MaxHeightM), f.Einsatz, f.OnlyAlarm, t)
}

// Conditions that each many overflights fulfil: the search starts with the smallest part (narrow).
func TestSearchManyConditions(t *testing.T) {
	t.Parallel()
	d := statDB(t)
	const n = 40000
	r := rand.New(rand.NewSource(1))
	tx, err := d.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	pick := func(l ...any) any { return l[r.Intn(len(l))] }
	for i := 0; i < n; i++ {
		h := r.Float64() * 12000
		if _, err := tx.Exec(`INSERT INTO passes(hex, callsign, registration, type_code, first_ts, min_dist_m, min_height_m, h20_m, h50_m, h100_m, h200_m, einsatz)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, fmt.Sprintf("%06x", 0x3c0000+r.Intn(900)), pick("DLH1", "RYR17", "EXA7", nil), pick("D-AXAB", "D-DAXA", "G-ABCD", nil),
			pick("A320", "A321", "B738", nil), t0.UnixMilli()+int64(r.Intn(2000))*100000, r.Float64()*150000, h, h, h, h, h, pick("mil", "gov?", "mil?")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	narrowed := 0
	for i := 0; i < 60; i++ {
		f := randomFilter(r, t0.UnixMilli(), t0.UnixMilli()+2000*100000)
		pg := PassPaging{Desc: i%2 == 0, PerPage: PerPage}
		got, err := d.ListPasses(bg, f, pg)
		want, err2 := listPassesTwice(d, f, pg)
		if err != nil || err2 != nil {
			t.Fatal(f, err, err2)
		}
		if want.More = want.Total > MaxExactMatches; want.More {
			want.Total = MaxExactMatches
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%v: %d matches, want %d, or others", f, got.Total, want.Total)
		}
		if parts := f.quick(); len(parts) > 1 && want.Total > 0 {
			narrowed++
			for small := range parts {
				if _, n, err := (search{d, bg}).narrow(f, parts, small); err != nil || n < MaxExactMatches && n != want.Total {
					t.Errorf("%v from part %d: %d matches, want %d, %v", f, small, n, want.Total, err)
				}
			}
		}
	}
	if narrowed < 20 {
		t.Errorf("only %d searches", narrowed)
	}
}

// TestSearchMix runs random searches on a large file: ADSB_SEARCHMIX_DB=<adsbwatch.db>, ADSB_SEARCHMIX_N how many,
// ADSB_SEARCHMIX_CHECK=1 compares each with plain SQL (in several threads, the times mean nothing then), else it prints
// the slowest ones.
func TestSearchMix(t *testing.T) {
	path := os.Getenv("ADSB_SEARCHMIX_DB")
	if path == "" {
		t.Skip("set ADSB_SEARCHMIX_DB")
	}
	count, _ := strconv.Atoi(os.Getenv("ADSB_SEARCHMIX_N"))
	check := os.Getenv("ADSB_SEARCHMIX_CHECK") != ""
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var lo, hi int64
	if err := d.SQL.QueryRow(`SELECT MIN(first_ts), MAX(first_ts) FROM passes`).Scan(&lo, &hi); err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(7))
	filters := make(chan PassFilter, count)
	for i := 0; i < count; i++ {
		filters <- randomFilter(r, lo, hi)
	}
	close(filters)
	type run struct {
		f    PassFilter
		took time.Duration
		n    int
	}
	var mu sync.Mutex
	var runs []run
	var wg sync.WaitGroup
	threads := 1
	if check {
		threads = 6
	}
	for i := 0; i < threads; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range filters {
				pg := PassPaging{Desc: true, PerPage: PerPage}
				ctx, cancel := context.WithTimeout(bg, 20*time.Second)
				start := time.Now()
				got, err := d.ListPasses(ctx, f, pg)
				took := time.Since(start)
				cancel()
				if err != nil {
					t.Errorf("%v: %v after %v", f, err, took)
				} else if check {
					want, err := listPassesTwice(d, f, pg)
					if want.More = want.Total > MaxExactMatches; want.More {
						want.Total = MaxExactMatches
					}
					if err != nil || !reflect.DeepEqual(got, want) {
						t.Errorf("%v: %d matches, want %d, or others (%v)", f, got.Total, want.Total, err)
					}
				}
				mu.Lock()
				runs = append(runs, run{f, took, got.Total})
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	sort.Slice(runs, func(i, j int) bool { return runs[i].took > runs[j].took })
	slow := 0
	for _, x := range runs {
		if x.took > time.Second {
			slow++
		}
	}
	fmt.Printf("%d searches, median %v, over 1 s: %d\n", len(runs), runs[len(runs)/2].took.Round(time.Millisecond), slow)
	for i, x := range runs {
		if i < 12 && !check {
			fmt.Printf("  %6.2f s %6d  %v\n", x.took.Seconds(), x.n, x.f)
		}
	}
}
