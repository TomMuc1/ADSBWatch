package store

import "time"

// Platform write policy (Raspberry Pi: SD card, spare it by writing rarely).
// Deliberately fixed per build target and not a setting, so it can neither be forgotten on
// the Pi nor set by accident on the Mac. Power loss or a crash loses at most FlushEvery of
// data (accepted); stopping the service always writes everything.
const (
	// MaxBuffered: an hour of buffering needs room (8 GB RAM on the Pi 4).
	MaxBuffered = 2000000
	// FlushEvery is how often the buffer is written in one transaction.
	FlushEvery = 60 * time.Minute
	// EarlyFlushAt: write before FlushEvery once this many positions wait (a big station
	// would otherwise fill the memory within the hour), but not more often than EarlyFlushGap.
	EarlyFlushAt  = 100000
	EarlyFlushGap = time.Minute
	// FlushOnRead: pages that query the database (search, detail, statistics, alarm log)
	// write pending data first, at most once per this interval.
	FlushOnRead = time.Minute
)
