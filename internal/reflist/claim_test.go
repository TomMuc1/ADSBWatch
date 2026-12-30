package reflist

import (
	"context"
	"testing"
)

// While a claim holds the slot nothing about the list is under way; the aircraft are brought in line only by Finish(true).
func TestClaimPhases(t *testing.T) {
	var m *Manager
	phase := ""
	m = NewManager(Options{Dir: t.TempDir, Changed: func(context.Context, bool) { phase = m.State().Job.Phase }})
	c, err := m.Claim()
	if err != nil {
		t.Fatal(err)
	}
	if j := m.State().Job; !j.Running || j.Phase != PhaseHeld {
		t.Errorf("claimed: %+v", j)
	}
	if _, err := m.Claim(); err != ErrBusy {
		t.Errorf("second claim: %v", err)
	}
	c.Finish(true)
	m.wg.Wait()
	if phase != PhaseApply || m.State().Job.Running {
		t.Errorf("phase %q, %+v", phase, m.State().Job)
	}
}
