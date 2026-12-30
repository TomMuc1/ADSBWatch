package reflist

// Work on the databases as a whole (clear, restore) takes the job slot of the list, so that
// no import runs meanwhile and the other way round.

// Claim is the reserved job slot. Finish must be called exactly once.
type Claim struct {
	m      *Manager
	before error // message of the last job, kept if nothing about the list changes
}

// Claim reserves the job slot; ErrBusy while a job runs.
func (m *Manager) Claim() (*Claim, error) {
	m.mu.Lock()
	before := m.job.Err
	m.mu.Unlock()
	if err := m.begin(PhaseHeld); err != nil {
		return nil, err
	}
	return &Claim{m: m, before: before}, nil
}

// Finish gives the slot back. With changed, Changed first brings the aircraft data and the
// overflights in line, in the background and while the slot is still taken.
func (c *Claim) Finish(changed bool) {
	m := c.m
	if !changed {
		m.finish(c.before)
		return
	}
	m.run("apply", func() error {
		m.phase(PhaseApply, 0)
		m.changed(m.State().Loaded)
		return nil
	})
}
