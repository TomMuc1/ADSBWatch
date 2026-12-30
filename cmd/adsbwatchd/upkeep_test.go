package main

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"adsbwatch/internal/alarm"
	"adsbwatch/internal/backup"
	"adsbwatch/internal/config"
	"adsbwatch/internal/store"
)

// A check that takes half an hour does not hold up the look at the free space, and a panic ends nothing.
func TestEveryMinuteIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var space, checks atomic.Int32
		a := everyMinute(ctx, "check", func(time.Time) { checks.Add(1); time.Sleep(30*time.Minute + time.Second) })
		b := everyMinute(ctx, "space", func(now time.Time) {
			if space.Add(1) == 3 {
				panic("test")
			}
			if time.Since(now) != 0 {
				t.Error("not the time of now")
			}
		})
		time.Sleep(30*time.Minute + time.Millisecond)
		if space.Load() != 30 || checks.Load() != 1 {
			t.Errorf("%d looks at the space during %d check", space.Load(), checks.Load())
		}
		cancel()
		<-a
		<-b
	})
}

// Deleting that the end of the service interrupts goes on right after the next start, up to the date agreed to. A date
// agreed to in the daytime waits for the night.
func TestUpkeepGoesOnAfterRestart(t *testing.T) {
	dir := t.TempDir()
	cs, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := cs.Get()
	c.Database.MaxGB = 1
	if err := cs.Update(c); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	agreed := now.UTC().Add(-15 * 24 * time.Hour).Truncate(24 * time.Hour)
	var up *upkeep
	start := func() {
		wr := store.NewWriter(cs.DBPath)
		if err := wr.Flush(now); err != nil {
			t.Fatal(err)
		}
		up = &upkeep{started: now, wr: wr, cs: cs, state: &backup.StateFile{Path: filepath.Join(dir, backup.StateName)}, eng: alarm.NewEngine(cs),
			files: func() []alarm.CheckedFile { return nil }, changed: func() {}}
	}
	left := func() (all, old int) {
		db, err := up.wr.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SQL.QueryRow(`SELECT COUNT(*), COALESCE(SUM(first_ts < ?), 0) FROM passes`, agreed.UnixMilli()).Scan(&all, &old); err != nil {
			t.Fatal(err)
		}
		return all, old
	}
	start()
	db, err := up.wr.DB()
	if err != nil {
		t.Fatal(err)
	}
	for d := 0; d < 30; d++ {
		ts := now.Add(-time.Duration(d) * 24 * time.Hour).UnixMilli()
		if _, err := db.SQL.Exec(`INSERT INTO passes(hex, first_ts, last_ts) VALUES ('abc123', ?, ?)`, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	up.update(func(s *backup.State) { s.LimitBefore, s.LimitAt = agreed.Format("2006-01-02"), now.UnixMilli() })
	night := store.NextMaint(now, cs.Get().Location())
	up.started = now.Add(-100 * time.Hour)
	if up.due(now) || !up.due(night) {
		t.Error("agreed in the daytime: not due exactly from the night on")
	}
	up.update(func(s *backup.State) { s.LimitAt = 0 })

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if _, old := left(); old < 14 {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	up.tick(ctx, now)
	if _, old := left(); old == 0 || !up.state.Load().Deleting || up.state.Load().Maintained != 0 {
		t.Fatalf("interrupted: %d left, %+v", old, up.state.Load())
	}
	up.wr.Close(now)
	start()
	if !up.due(now) {
		t.Fatal("does not go on")
	}
	up.tick(context.Background(), now)
	all, old := left()
	if s := up.state.Load(); old != 0 || all < 14 || s.Deleting || s.LimitBefore != "" || s.Maintained != now.UnixMilli() {
		t.Errorf("%d left, %d of them old, %+v", all, old, s)
	}
	if up.due(now.Add(time.Minute)) {
		t.Error("due again")
	}
	up.wr.Close(now)
}
