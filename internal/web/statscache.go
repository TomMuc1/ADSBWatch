package web

import (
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

// statsReply is the answer of /api/stats. Computed is when the values were computed (Unix ms).
type statsReply struct {
	store.Stats
	Computed int64 `json:"computed"`
}

type statsKey struct{ rng, units, zone string }

// statsEntry is one computation, running or finished. The result fields are set before done
// is closed and never change afterwards.
type statsEntry struct {
	done  chan struct{}
	at    time.Time
	reply statsReply
	err   error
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
}

// clear forgets everything, including running computations: later requests start anew.
func (c *statsCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = nil
}

// get returns the entry for key. If there is none that is running or fresh, it starts
// compute in the background; compute reports whether its result may be kept. Failures are
// never kept. The entry is usable once its done channel is closed.
func (c *statsCache) get(path string, key statsKey, now time.Time, compute func() (store.Stats, bool, error)) *statsEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || c.path != path {
		c.path, c.entries = path, map[statsKey]*statsEntry{}
	}
	if e := c.entries[key]; e != nil {
		if !e.finished() {
			return e
		}
		// A negative age means that the clock was set back.
		if age := now.Sub(e.at); age >= 0 && age < statsTTL[key.rng] {
			return e
		}
	}
	e := &statsEntry{done: make(chan struct{}), at: now, err: errors.New("computation aborted")}
	entries := c.entries
	entries[key] = e
	safe.Go("statistics", func() {
		keep := false
		defer func() { // also after a panic
			c.mu.Lock()
			if (!keep || e.err != nil) && entries[key] == e {
				delete(entries, key)
			}
			close(e.done)
			c.mu.Unlock()
		}()
		st, ok, err := compute()
		e.reply, keep, e.err = statsReply{st, e.at.UnixMilli()}, ok, err
	})
	return e
}
