package store

import "time"

// Platform write policy (macOS: Mac mini with a hard disk/SSD, write often).
// Deliberately fixed per build target and not a setting: see platform_linux.go.
const (
	// MaxBuffered is the most positions kept in memory while the database is unreachable
	// (SPEC 8). Beyond that the oldest are dropped.
	MaxBuffered = 50000
	// FlushEvery is how often the buffer is written in one transaction.
	FlushEvery = 5 * time.Second
	// EarlyFlushAt = 0: no early write (FlushEvery is short anyway).
	EarlyFlushAt  = 0
	EarlyFlushGap = time.Minute
	// FlushOnRead: 0 = reading pages never triggers an extra write.
	FlushOnRead = time.Duration(0)
)
