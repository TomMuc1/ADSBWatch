package query

import "adsbwatch/internal/store"

// Stats is the result of Q.Stats.
type Stats struct {
	Head
	// Passes are the passes (and their aircraft, missions, alarms) with first contact in
	// the range.
	Passes store.Figures
}

// Stats returns the figures of the passes and alarms of r.
func (q *Q) Stats(r Range) (Stats, error) {
	now := q.now()
	var out Stats
	r, ok := r.clip(now)
	if !ok {
		return out, nil
	}
	if q.Passes != nil {
		var err error
		if out.Passes, err = q.Passes.Figures(r.From, r.To); err != nil {
			return out, err
		}
	}
	g, err := q.gather([]int64{r.From.Unix(), r.To.Unix()}, now.Unix(), 0, false, false, r.loc())
	if err != nil {
		return out, err
	}
	out.Head, _, err = q.head(r, g)
	return out, err
}

// Week is the result of Q.Week: the reception and the statistics of a week.
type Week struct {
	Reception Reception
	Stats     Stats
}

// Week returns Reception and Stats of r, meant for Monday to Sunday of the weekly mail.
func (q *Q) Week(r Range) (Week, error) {
	var w Week
	var err error
	if w.Reception, err = q.Reception(r); err != nil {
		return w, err
	}
	w.Stats, err = q.Stats(r)
	return w, err
}
