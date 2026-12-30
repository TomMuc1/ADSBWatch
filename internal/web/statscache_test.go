package web

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"adsbwatch/internal/store"
)

// countingStats is a pass server that counts how often the database is asked for, with a
// settable clock. While fail is set, the database is unreachable.
func countingStats(t *testing.T) (s *Server, calls *int32, clock *time.Time, fail *atomic.Value) {
	s = passServer(t)
	open := s.DB
	calls, fail = new(int32), &atomic.Value{}
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	clock = &now
	s.Now = func() time.Time { return *clock }
	s.DB = func() (*store.DB, error) {
		atomic.AddInt32(calls, 1)
		if fail.Load() == true {
			return nil, errors.New("gone")
		}
		return open()
	}
	return
}

type statsAnswer struct {
	Computed, To int64
	Total        struct{ Passes int }
}

func askStats(t *testing.T, s *Server, query string) (int, statsAnswer) {
	t.Helper()
	var a statsAnswer
	return getJSON(t, s, "/api/stats?"+query, &a), a
}

func TestStatsCacheHitAndExpiry(t *testing.T) {
	for rng, ttl := range map[string]time.Duration{"24h": time.Minute, "7d": time.Minute, "30d": 10 * time.Minute,
		"90d": 10 * time.Minute, "1y": time.Hour, "max": time.Hour} {
		s, calls, clock, _ := countingStats(t)
		start := *clock
		_, first := askStats(t, s, "range="+rng)
		*clock = start.Add(ttl - time.Second)
		_, hit := askStats(t, s, "range="+rng)
		if *calls != 1 || hit != first || first.Computed != start.UnixMilli() || first.To != first.Computed {
			t.Errorf("%s hit: %d calls, %+v %+v", rng, *calls, first, hit)
		}
		*clock = start.Add(ttl)
		if _, a := askStats(t, s, "range="+rng); *calls != 2 || a.Computed != clock.UnixMilli() {
			t.Errorf("%s expiry: %d calls, %+v", rng, *calls, a)
		}
		*clock = start // the clock was set back
		if askStats(t, s, "range="+rng); *calls != 3 {
			t.Errorf("%s clock set back: %d calls", rng, *calls)
		}
	}
}

func TestStatsCacheKeys(t *testing.T) {
	s, calls, _, _ := countingStats(t)
	for _, q := range []string{"range=7d", "range=30d", "range=30d&units=aviation", "range=7d", "range=30d&units=metric", "units=aviation"} {
		askStats(t, s, q)
	}
	if *calls != 3 {
		t.Errorf("calls: %d", *calls)
	}
}

func TestStatsCacheErrorsAreNotKept(t *testing.T) {
	s, calls, _, fail := countingStats(t)
	fail.Store(true)
	for i := 0; i < 2; i++ {
		if c, _ := askStats(t, s, "range=30d"); c != 503 {
			t.Errorf("unreachable: %d", c)
		}
	}
	fail.Store(false)
	if c, a := askStats(t, s, "range=30d"); c != 200 || a.Total.Passes != 3 || *calls != 3 {
		t.Errorf("after the failure: %d %+v, %d calls", c, a, *calls)
	}
	// A query that fails: 500, and again not kept.
	db, _ := s.DB()
	db.Close()
	*calls = 0
	for i := 0; i < 2; i++ {
		if c, _ := askStats(t, s, "range=7d"); c != 500 {
			t.Errorf("closed database: %d", c)
		}
	}
	if *calls != 2 {
		t.Errorf("calls: %d", *calls)
	}
}

func TestStatsCacheComputesOnce(t *testing.T) {
	s, calls, _, _ := countingStats(t)
	count := s.DB
	entered, release := make(chan struct{}, 20), make(chan struct{})
	s.DB = func() (*store.DB, error) {
		db, err := count()
		entered <- struct{}{}
		<-release
		return db, err
	}
	h := s.Handler()

	// The first browser gives up while the computation is still running: somebody loads the page again.
	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan struct{})
	go func() {
		r := httptest.NewRequest("GET", "/api/stats?range=30d", nil).WithContext(ctx)
		r.RemoteAddr = "127.0.0.1:1"
		h.ServeHTTP(httptest.NewRecorder(), r)
		close(gone)
	}()
	<-entered
	cancel()
	<-gone

	var wg sync.WaitGroup
	var bad int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w := get(h, "/api/stats?range=30d", "127.0.0.1:1"); w.Code != 200 {
				atomic.AddInt32(&bad, 1)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond) // let them join the running computation
	close(release)
	wg.Wait()
	if n := atomic.LoadInt32(calls); n != 1 || bad != 0 {
		t.Errorf("%d calls, %d failed requests", n, bad)
	}
}

func TestStatsCacheClear(t *testing.T) {
	s, calls, _, _ := countingStats(t)
	s.Config = cfgServer(t).Config
	open := s.DB
	s.DB = func() (*store.DB, error) {
		db, err := open()
		if err == nil {
			db = &store.DB{SQL: db.SQL, Path: s.Config.DBPath()} // the configured database is open
		}
		return db, err
	}
	askStats(t, s, "range=30d")
	askStats(t, s, "range=30d")
	if *calls != 1 {
		t.Fatalf("hit: %d calls", *calls)
	}
	s.OverflightsChanged() // the nightly run has deleted some
	if askStats(t, s, "range=30d"); *calls != 2 {
		t.Errorf("after deleting: %d calls", *calls)
	}
	// The path changed in another way.
	c := s.Config.Get()
	c.Database.Path = filepath.Join(t.TempDir(), "third.db")
	if err := s.Config.Update(c); err != nil {
		t.Fatal(err)
	}
	if askStats(t, s, "range=30d"); *calls != 3 {
		t.Errorf("other path: %d calls", *calls)
	}
}

func TestStatsCacheOldDatabaseNotKept(t *testing.T) {
	s, calls, _, _ := countingStats(t)
	s.Config = cfgServer(t).Config // configures another path than the open database has
	askStats(t, s, "range=30d")
	if c, _ := askStats(t, s, "range=30d"); c != 200 || *calls != 2 {
		t.Errorf("%d, %d calls", c, *calls)
	}
}

func TestStatsCacheClearDuringComputationAndPanic(t *testing.T) {
	var c statsCache
	now := time.Unix(1000, 0)
	key := statsKey{"30d", "metric", "UTC"}
	release := make(chan struct{})
	n := 0
	value := func(passes int, wait bool) func(context.Context) (statsReply, bool, error) {
		n++
		return func(context.Context) (statsReply, bool, error) {
			if wait {
				<-release
			}
			return statsReply{Stats: store.Stats{Total: store.StatTotals{Passes: passes}}}, true, nil
		}
	}
	old := c.get("p", key, now, value(1, true))
	c.clear()
	fresh := c.get("p", key, now, value(2, false))
	<-fresh.done
	close(release)
	<-old.done
	if got := c.get("p", key, now, value(3, false)); old == fresh || got != fresh || got.reply.Total.Passes != 2 {
		t.Errorf("the cleared computation came back: %+v", got.reply.Total)
	}
	boom := c.get("p", statsKey{"7d", "metric", "UTC"}, now, func(context.Context) (statsReply, bool, error) { panic("boom") })
	<-boom.done
	again := c.get("p", statsKey{"7d", "metric", "UTC"}, now, value(4, false))
	<-again.done
	if boom.err == nil || again == boom || again.err != nil {
		t.Errorf("panic: %v %v", boom.err, again.err)
	}
}

// A computation nobody waits for ends, and the next request starts anew.
func TestStatsCacheAbandoned(t *testing.T) {
	var c statsCache
	key := statsKey{"max", "metric", "UTC"}
	ended := make(chan struct{})
	endless := func(ctx context.Context) (statsReply, bool, error) {
		<-ctx.Done()
		close(ended)
		return statsReply{}, true, ctx.Err()
	}
	a := c.get("p", key, time.Unix(1000, 0), endless)
	b := c.get("p", key, time.Unix(1000, 0), nil)
	c.leave(a)
	select {
	case <-ended:
		t.Fatal("ended although somebody waits")
	case <-time.After(statsPatience + 200*time.Millisecond):
	}
	c.leave(b)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("goes on for nobody")
	}
	again := c.get("p", key, time.Unix(1000, 0), func(context.Context) (statsReply, bool, error) { return statsReply{}, true, nil })
	if <-again.done; again == a || again.err != nil {
		t.Errorf("the abandoned computation came back: %v", again.err)
	}
}

func TestStatsCacheAtMostTwoAtOnce(t *testing.T) {
	var c statsCache
	var now, most int32
	var entries []*statsEntry
	for _, rng := range []string{"24h", "7d", "30d", "90d", "1y", "max"} {
		entries = append(entries, c.get("p", statsKey{rng, "metric", "UTC"}, time.Unix(1000, 0), func(context.Context) (statsReply, bool, error) {
			if n := atomic.AddInt32(&now, 1); n > atomic.LoadInt32(&most) {
				atomic.StoreInt32(&most, n)
			}
			time.Sleep(20 * time.Millisecond)
			atomic.AddInt32(&now, -1)
			return statsReply{}, true, nil
		}))
	}
	for _, e := range entries {
		if <-e.done; e.err != nil {
			t.Error(e.err)
		}
	}
	if most != statsAtOnce {
		t.Errorf("%d at once", most)
	}
}
