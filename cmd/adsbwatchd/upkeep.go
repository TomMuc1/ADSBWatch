package main

import (
	"context"
	"log"
	"time"

	"adsbwatch/internal/alarm"
	"adsbwatch/internal/backup"
	"adsbwatch/internal/config"
	"adsbwatch/internal/safe"
	"adsbwatch/internal/store"
)

// everyMinute runs fn once a minute until ctx ends, then done is closed. Each such work has a loop of its own: a check
// of the databases or the maintenance can take an hour and must not hold up the others. fn gets the time at which it
// starts, not that of the tick.
func everyMinute(ctx context.Context, name string, fn func(now time.Time)) (done chan struct{}) {
	done = make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				safe.Do(name, func() { fn(time.Now()) })
			}
		}
	}()
	return done
}

// upkeep is the nightly maintenance (SPEC 8): oldest overflights over the size limit, analyze, checkpoint, monthly
// VACUUM and the monthly check for damage.
type upkeep struct {
	started time.Time
	wr      *store.Writer
	cs      *config.Store
	state   *backup.StateFile
	eng     *alarm.Engine
	files   func() []alarm.CheckedFile
	changed func() // overflights were deleted
}

func (u *upkeep) update(change func(*backup.State)) {
	if err := u.state.Update(change); err != nil {
		log.Printf("backup state: %v", err)
	}
}

// due reports whether the maintenance is to start now. Deleting that was interrupted goes on at once.
func (u *upkeep) due(now time.Time) bool {
	s, loc := u.state.Load(), u.cs.Get().Location() // read each time: the setting applies at once
	if s.Deleting {
		return true
	}
	if s.LimitBefore != "" && now.Before(store.NextMaint(time.UnixMilli(s.LimitAt), loc)) {
		return false // the user was told that nothing goes before the night
	}
	return store.MaintDue(now, time.UnixMilli(s.Maintained), u.started, loc)
}

func (u *upkeep) tick(ctx context.Context, now time.Time) {
	if !u.due(now) {
		return
	}
	u.wr.BeforeDelete = func() { u.update(func(s *backup.State) { s.Deleting = true }) }
	agreed := u.state.Load().LimitBefore
	n, before, err := u.wr.DeleteOver(ctx, now, func() (int64, time.Time) {
		s := u.state.Load()
		return s.Limit(u.cs.Get().Database.LimitBytes()), s.Agreed()
	})
	if err == store.ErrNoDB {
		return // database unreachable: try again next minute
	}
	if err != nil {
		log.Printf("size limit: %v", err)
	}
	if n > 0 {
		log.Printf("size limit: %d overflights before %s deleted", n, before.Format("2006-01-02"))
		u.changed()
		u.update(func(s *backup.State) {
			if s.KeepSize > 0 {
				s.DeletedBefore = before.Format("2006-01-02")
			}
		})
	}
	if ctx.Err() != nil {
		return // the next start goes on
	}
	u.update(func(s *backup.State) {
		s.Deleting = false
		if err == nil && !s.Damage.Any() && s.LimitBefore == agreed { // else the next night goes on, or there is another one
			s.LimitBefore = ""
		}
	})
	res, err := u.wr.Maintain(now)
	if err == store.ErrNoDB {
		return // as above
	}
	u.update(func(s *backup.State) { s.Maintained = now.UnixMilli() })
	if err != nil {
		log.Printf("maintenance failed: %v", err)
	} else {
		log.Printf("maintenance finished, vacuumed: %v", res.Vacuumed)
	}
	u.eng.CheckFiles(ctx, u.files(), u.state, time.Now())
}
