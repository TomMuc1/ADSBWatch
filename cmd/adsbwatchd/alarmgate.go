package main

import (
	"sync"

	"adsbwatch/internal/store"
)

// alarmGate holds back the entries of the alert log until the overflights of the same tick are
// with the writer. Otherwise a write in between would store an entry without its overflight.
// Entries come from the tick and, for mails that end quickly, from other goroutines.
type alarmGate struct {
	add  func(store.AlarmRec)
	mu   sync.Mutex
	held bool
	wait []store.AlarmRec
}

func (g *alarmGate) Add(a store.AlarmRec) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held {
		g.wait = append(g.wait, a)
		return
	}
	g.add(a)
}

// Hold starts holding back, Release hands on what has come since.
func (g *alarmGate) Hold() {
	g.mu.Lock()
	g.held = true
	g.mu.Unlock()
}

func (g *alarmGate) Release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, a := range g.wait {
		g.add(a)
	}
	g.held, g.wait = false, nil
}
