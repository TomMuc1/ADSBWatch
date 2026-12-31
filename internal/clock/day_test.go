package clock

import (
	"testing"
	"time"
	_ "time/tzdata"
)

// Every day begins right after the day before, in zones that change at midnight, at another time and never.
func TestDays(t *testing.T) {
	for _, name := range []string{"America/Santiago", "America/Havana", "Atlantic/Azores", "America/Asuncion", "Asia/Beirut",
		"Africa/Cairo", "Europe/Berlin", "Australia/Lord_Howe", "Asia/Kolkata", "UTC"} {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		date := time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC) // counts the dates
		day := DayStart(2022, 1, 1, loc)
		for i := 0; i < 5*365; i++ {
			want := date.Format("2006-01-02")
			if got := day.Format("2006-01-02"); got != want {
				t.Fatalf("%s: %v, want a time of %s", name, day, want)
			}
			if before := day.Add(-time.Second).Format("2006-01-02"); before == want {
				t.Fatalf("%s: %v is not the start of the day", name, day)
			}
			next := AddDays(day, 1, loc)
			if l := next.Sub(day); l < 23*time.Hour || l > 25*time.Hour {
				t.Fatalf("%s: %v has %v", name, day, l)
			}
			if last := next.Add(-time.Second); !DayOf(last, loc).Equal(day) || !AddDays(next, -1, loc).Equal(day) {
				t.Fatalf("%s: back from %v: %v and %v, want %v", name, next, DayOf(last, loc), AddDays(next, -1, loc), day)
			}
			day, date = next, date.AddDate(0, 0, 1)
		}
	}
}
