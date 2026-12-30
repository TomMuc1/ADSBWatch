package store

import "math"

// StatPeak is a step (index into Stats.T) and its value.
type StatPeak struct {
	I int `json:"i"`
	N int `json:"n"`
}

// StatSummary is what the page shows besides the curve of one figure; the server computes
// it, the page only formats. All fields are nil/empty without passes in the range.
type StatSummary struct {
	// Change is the difference to the window before in whole percent (up positive); nil
	// without a comparison, or when the figure was 0 there, or for missions and alarms.
	Change *int `json:"change,omitempty"`
	// Fewest and Most are the steps with the fewest and the most, of equal ones the latest.
	// The running step and steps before the first pass do not count as the fewest.
	Fewest *StatPeak `json:"fewest,omitempty"`
	Most   *StatPeak `json:"most,omitempty"`
	// Avg is the mean per day (per hour for 24h): the sum of the steps divided by Stats.Days.
	// Nil where it does not follow from the steps: aircraft counted per week or month.
	Avg *float64 `json:"avg,omitempty"`
}

// StatSummaries has one StatSummary per figure.
type StatSummaries struct {
	Passes   StatSummary `json:"passes"`
	Aircraft StatSummary `json:"aircraft"`
	Missions StatSummary `json:"missions"`
	Alarms   StatSummary `json:"alarms"`
}

// summarize fills Stats.Summary from the series.
func (s *Stats) summarize() {
	s.Summary = StatSummaries{}
	if s.Total.Passes == 0 {
		return
	}
	one := func(sum *StatSummary, values []int, total int, prev *int, summable bool) {
		if prev != nil && *prev > 0 {
			// Rounded half up, like the page did.
			c := int(math.Floor((float64(total)/float64(*prev)-1)*100 + 0.5))
			sum.Change = &c
		}
		min, max := -1, -1
		for i, v := range values {
			if max < 0 || v >= values[max] {
				max = i
			}
			before := i+1 < len(s.T) && s.T[i+1] <= s.First
			if i < len(values)-1 && !before && (min < 0 || v <= values[min]) {
				min = i
			}
		}
		if min >= 0 {
			sum.Fewest = &StatPeak{min, values[min]}
		}
		if max >= 0 {
			sum.Most = &StatPeak{max, values[max]}
		}
		if s.Days > 0 && summable {
			n := 0
			for _, v := range values {
				n += v
			}
			a := float64(n) / float64(s.Days)
			sum.Avg = &a
		}
	}
	var pp, pa *int
	if s.Prev != nil {
		pp, pa = &s.Prev.Passes, &s.Prev.Aircraft
	}
	perDay := s.Step == StepHour || s.Step == StepDay
	one(&s.Summary.Passes, s.Series.Passes, s.Total.Passes, pp, true)
	one(&s.Summary.Aircraft, s.Series.Aircraft, s.Total.Aircraft, pa, perDay)
	one(&s.Summary.Missions, s.Series.Missions, s.Total.Missions, nil, true)
	one(&s.Summary.Alarms, s.Series.Alarms, s.Total.Alarms, nil, true)
}
