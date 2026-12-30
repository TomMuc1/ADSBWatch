package adsb

// PosTolerance (s): seen_pos and the clock of the poll are rounded (dump1090-fa: 0.1 s), so
// the time of one and the same position wobbles between two polls by less than this.
const PosTolerance = 0.25

// IsNewPosition is the one rule for "a position was received" (SPEC 3), used by
// the figures counter and by the passes: the position is new when its coordinates changed
// or its time is newer than the last counted position by more than PosTolerance seconds.
// Equal coordinates with a clearly newer time count too (a standing aircraft keeps sending).
// secsSince is the time of this position minus the time of the last counted one.
func IsNewPosition(secsSince float64, moved bool) bool {
	return moved || secsSince > PosTolerance
}
