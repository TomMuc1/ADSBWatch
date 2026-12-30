package web

import (
	"context"
	"errors"
	"sync"
	"time"

	"adsbwatch/internal/safe"
	"adsbwatch/internal/store"
)

// statsTTL is how long computed statistics are served; long ranges change slowly and take
// the longest to compute.
var statsTTL = map[string]time.Duration{
	store.Range24h: time.Minute,
	store.Range7d:  time.Minute,
	store.Range30d: 10 * time.Minute,
	store.Range90d: 10 * time.Minute,
	store.Range1y:  time.Hour,
	store.RangeMax: time.Hour,
}

// statsAtOnce is the number of computations that may run at the same time; more would slow each other and
// everything else down.
const statsAtOnce = 2

// statsPatience is how long a computation goes on that nobody waits for any more: somebody who loads the page
// again gets its result.
const statsPatience = 700 * time.Millisecond

// statsReply is the answer of /api/stats. Computed is when the values were computed (Unix ms).
type statsReply struct {
	store.Stats
	Computed int64 `json:"computed"`
}

type statsKey struct{ rng, units, zone string }

// statsEntry is one computation, running or finished. The result fields are set before done
// is closed and never change afterwards.
type statsEntry struct {
	done    chan struct{}
	at      time.Time
	reply   statsReply
	err     error
	cancel  context.CancelFunc
	waiting int // requests, under the lock of the cache
}

func (e *statsEntry) finished() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

// statsCache keeps the statistics of one database in memory. The zero value is ready.
type statsCache struct {
	mu      sync.Mutex
	path    string // database the entries belong to
	entries map[statsKey]*statsEntry
	slots   chan struct{} // one for each running computation
}

// leave ends the wait of a request for e. A computation nobody waits for is broken off.
func (c *statsCache) leave(e *statsEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.waiting--; e.waiting > 0 || e.finished() {
		return
	}
	time.AfterFunc(statsPatience, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if e.waiting > 0 || e.finished() {
			return
		}
		e.cancel()
		for k, x := range c.entries { // the next request starts anew
			if x == e {
				delete(c.entries, k)
			}
		}
	})
}

// clear forgets everything, including running computations: later requests start anew.
func (c *statsCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = nil
}

// OverflightsChanged makes the next statistics be computed anew; call it after overflights were deleted.
func (s *Server) OverflightsChanged() { s.statsCache.clear() }

// get returns the entry for key, which the caller leaves when it does not need it any more. If there is none that is running or fresh, it starts
// compute in the background; compute reports whether its result may be kept. Failures are
// never kept. The entry is usable once its done channel is closed.
func (c *statsCache) get(path string, key statsKey, now time.Time, compute func(ctx context.Context) (statsReply, bool, error)) *statsEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || c.path != path {
		c.path, c.entries = path, map[statsKey]*statsEntry{}
	}
	if e := c.entries[key]; e != nil {
		if !e.finished() {
			e.waiting++
			return e
		}
		// A negative age means that the clock was set back.
		if age := now.Sub(e.at); age >= 0 && age < statsTTL[key.rng] {
			e.waiting++
			return e
		}
	}
	if c.slots == nil {
		c.slots = make(chan struct{}, statsAtOnce)
	}
	slots := c.slots
	ctx, cancel := context.WithCancel(context.Background())
	e := &statsEntry{done: make(chan struct{}), at: now, err: errors.New("computation aborted"), cancel: cancel, waiting: 1}
	entries := c.entries
	entries[key] = e
	safe.Go("statistics", func() {
		keep := false
		defer func() { // also after a panic
			cancel()
			c.mu.Lock()
			if (!keep || e.err != nil) && entries[key] == e {
				delete(entries, key)
			}
			close(e.done)
			c.mu.Unlock()
		}()
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-ctx.Done():
			return
		}
		rep, ok, err := compute(ctx)
		rep.Computed = e.at.UnixMilli()
		e.reply, keep, e.err = rep, ok, err
	})
	return e
}
