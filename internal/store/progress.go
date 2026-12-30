package store

import (
	"sync/atomic"
	"time"
)

// Job is work on the databases that goes on in the background and can take hours (SPEC 8): Done of Total
// are finished, Total 0 = not known.
type Job struct {
	Kind  string `json:"kind"` // JobTracks, JobMissions or JobDeleting
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
}

const (
	JobTracks   = "tracks"   // the tracks are being packed
	JobMissions = "missions" // the missions of all overflights are evaluated again
	JobDeleting = "deleting" // the oldest overflights are being deleted
)

// progress is how far such work is; of two runs at the same time it shows the newer one.
type progress struct{ now atomic.Pointer[run] }

type run struct {
	since time.Time
	total int64
	done  atomic.Int64
}

func (p *progress) start(done, total int64) *run {
	r := &run{since: time.Now(), total: total}
	r.done.Store(done)
	p.now.Store(r)
	return r
}

func (p *progress) end(r *run) { p.now.CompareAndSwap(r, nil) }

// Jobs returns what goes on in the background and does not end at once.
func (w *Writer) Jobs() []Job {
	w.mu.Lock()
	db := w.db
	w.mu.Unlock()
	jobs := []Job{}
	add := func(kind string, p *progress) {
		if r := p.now.Load(); r != nil && time.Since(r.since) > prepareSoon {
			j := Job{Kind: kind, Done: r.done.Load(), Total: r.total}
			if j.Total > 0 { // what came in meanwhile was not counted
				j.Done = min64(j.Done, j.Total)
			}
			jobs = append(jobs, j)
		}
	}
	add(JobDeleting, &w.deleting)
	if db != nil {
		add(JobTracks, &db.tracksRun)
		add(JobMissions, &db.missionsRun)
	}
	return jobs
}
