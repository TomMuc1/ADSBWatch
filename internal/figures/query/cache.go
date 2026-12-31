package query

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"adsbwatch/internal/figures"
	"adsbwatch/internal/metrics"
	"adsbwatch/internal/store"
)

const (
	// LongSpan is the length of a range from which a query counts as long: only one runs at a
	// time (the others wait) and its result is kept for CacheAge. The same query asked again,
	// also by a request that waited, does not read the database again.
	LongSpan = 30 * 24 * time.Hour
	CacheAge = 10 * time.Minute
	// openEnd is how close to now the end of a range has to be to count as "until now": the
	// result is then kept for the next request, which asks a few seconds later. The curves end with the last whole
	// minute, so it is more than one; the range may be shorter by as much and still be a long one.
	openEnd = 65 * time.Second
)

// Generation is implemented by a Source whose figures can be replaced as a whole (Clear,
// restore): the number changes with each replacement and results kept before it are dropped.
type Generation interface {
	Generation() uint64
}

type cacheEntry struct {
	at time.Time
	v  any
}

// cached returns the result of calc for a long range r (see LongSpan) from the memory of q or
// calculates it, one long query at a time. key says everything else the result depends on;
// from is the start of the range as the query counts it.
// A result held is shared by all callers: they must not change it. A failure is not kept, and neither is what was
// calculated without metrics.db.
func cached[T any](q *Q, key string, from int64, r Range, now time.Time, calc func() (T, error)) (T, error) {
	if r.To.Sub(r.From) < LongSpan-openEnd {
		return calc()
	}
	end := strconv.FormatInt(r.To.Unix(), 10)
	if d := now.Sub(r.To); d >= 0 && d < openEnd {
		end = "now"
	}
	key += "|" + strconv.FormatInt(from, 10) + "|" + end + "|" + r.loc().String()
	gen := q.generation()
	look := func() (v T, ok bool) {
		q.cacheMu.Lock()
		defer q.cacheMu.Unlock()
		e, found := q.cache[key]
		if found && q.cacheGen == gen && now.Sub(e.at) < CacheAge {
			return e.v.(T), true
		}
		return v, false
	}
	if v, ok := look(); ok {
		return v, nil
	}
	q.long.Lock()
	defer q.long.Unlock()
	if v, ok := look(); ok {
		return v, nil
	}
	v, err := calc()
	if h, ok := any(v).(interface{ readable() bool }); err != nil || ok && !h.readable() || q.generation() != gen { // the last: replaced while calculating
		return v, err
	}
	q.cacheMu.Lock()
	defer q.cacheMu.Unlock()
	if q.cache == nil || q.cacheGen != gen {
		q.cache, q.cacheGen = map[string]cacheEntry{}, gen
	}
	for k, e := range q.cache {
		if now.Sub(e.at) >= CacheAge {
			delete(q.cache, k)
		}
	}
	q.cache[key] = cacheEntry{at: now, v: v}
	return v, nil
}

func (q *Q) generation() uint64 {
	if g, ok := q.Src.(Generation); ok {
		return g.Generation()
	}
	return 0
}

func keysKey(keys []metrics.Key) string {
	if keys == nil {
		return "all"
	}
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k.String() + ",")
	}
	return b.String()
}

// readAhead is a Source that serves what it has read before for spans of time, so that
// queries over neighbouring ranges (Reference) read each row once.
type readAhead struct {
	Source
	need  store.Need
	spans []aheadSpan
	ok    bool
}

type aheadSpan struct {
	from, to    int64
	hours, mins []*figures.Block
	withMins    bool
}

// newReadAhead reads the parts need of the hours and, with minutes, of the minute rows of the
// spans [from, to).
func newReadAhead(src Source, spans [][2]int64, need store.Need, minutes bool) (*readAhead, error) {
	a := &readAhead{Source: src, need: need}
	for _, s := range spans {
		sp := aheadSpan{from: s[0], to: s[1], withMins: minutes}
		var err error
		var ok bool
		if sp.hours, ok, err = src.ReadNeeded(s[0], s[1], figures.Hour, need); err != nil {
			return nil, err
		}
		a.ok = a.ok || ok
		if minutes {
			if sp.mins, _, err = src.ReadNeeded(s[0], s[1], figures.Minute, need); err != nil {
				return nil, err
			}
		}
		a.spans = append(a.spans, sp)
	}
	return a, nil
}

func (a *readAhead) ReadNeeded(from, to, res int64, need store.Need) ([]*figures.Block, bool, error) {
	for _, s := range a.spans {
		if from < s.from || to > s.to || need&^a.need != 0 || res == figures.Minute && !s.withMins {
			continue
		}
		src := s.hours
		if res == figures.Minute {
			src = s.mins
		}
		lo := sort.Search(len(src), func(i int) bool { return src[i].TS >= from })
		hi := sort.Search(len(src), func(i int) bool { return src[i].TS >= to })
		return src[lo:hi], a.ok, nil
	}
	return a.Source.ReadNeeded(from, to, res, need)
}
