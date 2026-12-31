package clock

import "time"

// DayStart is the first moment of a calendar day in loc; month and day may lie outside their ranges, as with
// time.Date. Usually this is 00:00. In some zones (Azores, Chile, Cuba) the clocks change at midnight: the day on
// which they go forward has no 00:00, and time.Date then gives a time of the day before.
func DayStart(year int, month time.Month, day int, loc *time.Location) time.Time {
	t := time.Date(year, month, day, 0, 0, 0, 0, loc)
	if t.Hour() >= 12 { // still the day before
		_, t = t.ZoneBounds()
	}
	return t
}

// DayOf is the start of the calendar day of t in loc.
func DayOf(t time.Time, loc *time.Location) time.Time { return AddDays(t, 0, loc) }

// AddDays is the start of the calendar day n days after the one of t in loc.
func AddDays(t time.Time, n int, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return DayStart(y, m, d+n, loc)
}
