package reflist

// Work on the databases as a whole (clear, restore) takes the job slot of the list, so that
// no import runs meanwhile and the other way round.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/swap"
)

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
	if err := m.begin(PhaseApply); err != nil {
		return nil, err
	}
	return &Claim{m: m, before: before}, nil
}

// Restore puts the list file at src in place of the loaded one, or removes the list if src is
// "". If the new file cannot be used, the previous list stays. It does not call Changed.
func (c *Claim) Restore(src string) error {
	m := c.m
	final := filepath.Join(m.opt.Dir(), FileName)
	m.listMu.Lock()
	defer m.listMu.Unlock()
	if src == "" {
		if _, err := os.Stat(final); errors.Is(err, fs.ErrNotExist) && m.list == nil {
			return nil
		}
	}
	sw, err := swap.In(final, src)
	if err != nil {
		return i18n.E("err.reflist.write", "error", err.Error())
	}
	var l *List
	if src != "" {
		if l, err = Open(final); err != nil {
			if e := sw.Undo(); e != nil {
				m.logf("aircraft list: %v", e)
			}
			return err
		}
	}
	if m.list != nil {
		m.list.Close()
	}
	m.list, m.path = l, final
	c.before = nil
	if sw.Old != "" {
		if err := swap.Remove(sw.Old); err != nil {
			m.logf("aircraft list: %v", err)
		}
	}
	return nil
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
		m.changed(m.State().Loaded)
		return nil
	})
}
