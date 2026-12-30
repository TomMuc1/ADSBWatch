package store

import (
	"syscall"
	"time"
)

// Platform write policy (Raspberry Pi: SD card, spare it by writing rarely).
// Deliberately fixed per build target and not a setting, so it can neither be forgotten on
// the Pi nor set by accident on the Mac. Power loss or a crash loses at most FlushEvery of
// data (accepted); stopping the service always writes everything.
const (
	// FlushEvery is how often the buffer is written in one transaction.
	FlushEvery = 60 * time.Minute
	// EarlyFlushAt: write before FlushEvery once this many positions wait (a big station
	// would otherwise fill the memory within the hour), but not more often than EarlyFlushGap.
	EarlyFlushAt  = 100000
	EarlyFlushGap = time.Minute
	// FlushOnRead: pages that query the database (search, detail, statistics, alarm log)
	// start writing pending data, at most once per this interval.
	FlushOnRead = time.Minute
)

// MaxBuffered is the most positions kept in memory while the database is unreachable (SPEC 8). Beyond that the oldest
// are dropped.
var MaxBuffered = maxBuffered(memory())

// maxBuffered is the limit for a computer with ram bytes: a waiting position takes about 250 bytes, the same again
// while it is written, and Go needs up to twice of what is in use. That is less than half of the memory.
func maxBuffered(ram uint64) int { return min(max(int(ram/2500), 2*EarlyFlushAt), 2000000) }

// memory is the size of the main memory, 0 if unknown.
func memory() uint64 {
	var s syscall.Sysinfo_t
	if syscall.Sysinfo(&s) != nil {
		return 0
	}
	return uint64(s.Totalram) * uint64(s.Unit)
}
