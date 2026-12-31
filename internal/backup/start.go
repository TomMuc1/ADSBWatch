package backup

import (
	"os"
	"path/filepath"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/store"
	"adsbwatch/internal/swap"
)

// The second half of a restore or "Clear" (SPEC 8): the service has ended and the files are exchanged when it
// starts, before anything else runs.

// Result is what a restore or "Clear" has done.
type Result struct {
	Time    time.Time
	Kinds   []Kind // what was replaced, or would have been
	Cleared bool   // with empty files
	// LimitOff: the size limit was switched off, because the restored overflights are over it; LimitGB is
	// what it was.
	LimitOff bool
	LimitGB  int
	Err      error // why everything is as it was before
}

// Has tells whether k was replaced.
func (r *Result) Has(k Kind) bool {
	if r == nil || r.Err != nil {
		return false
	}
	for _, x := range r.Kinds {
		if x == k {
			return true
		}
	}
	return false
}

// dataKinds are the databases in the order they are opened: an overflight database of 1.10.0 or older hands its
// values over to metrics.db.
var dataKinds = []Kind{KindMetrics, KindOverflights, KindAircraft, KindList}

// Start opens the settings in dir and brings a restore or "Clear" to its end that was released before the
// last stop; the result is nil if there was none. It is kept in the state file until StateFile.Reported, so a
// start that ended before that does not lose it. Older databases are migrated here. If one of the new files
// cannot be used, all previous ones come back. An interrupted Start is continued by the next one.
func Start(dir string, now time.Time, logf func(string, ...any)) (*config.Store, *Result, error) {
	m := swap.Marker(dir)
	notes := &StateFile{Path: filepath.Join(dir, StateName)}
	known := notes.Load().Exchange.result()
	if m.State() == swap.None {
		cs, err := config.Open(dir)
		if err != nil {
			return nil, nil, err
		}
		if err := Clean(cs.DBPath()); err != nil {
			logf("database: %v", err)
		}
		return cs, known, nil
	}
	if s := m.State(); s != swap.Done && s != swap.Back {
		known = nil // of an earlier one
	}
	res := &Result{Time: now}
	settings := Paths{Settings: dir}.File(KindSettings)
	// The settings go first and come back first: they name the folder of the databases, which is the same in
	// both versions.
	failed := func(err error) {
		if err != nil && res.Err == nil {
			res.Err = err
		}
	}
	var err error
	switch m.State() {
	case swap.Ready:
		err = swap.Forward(settings)
	case swap.Back:
		res.Err = i18n.E("err.restore.interrupted")
		err = swap.Backward(settings)
	}
	if err != nil {
		return nil, nil, err // nothing can be renamed: the next start tries again
	}
	cs, err := config.Open(dir)
	if err != nil {
		return nil, nil, err
	}
	path := Paths{Settings: dir, DB: cs.DBPath()}.File
	if m.State() == swap.Ready {
		for _, k := range dataKinds {
			if err := swap.Forward(path(k)); err != nil {
				failed(i18n.E("err.replace.rename", "error", err.Error()))
				break
			}
		}
	}
	res.Cleared = true
	for _, k := range kinds {
		if _, err := os.Stat(path(k) + swap.OldSuffix); err != nil {
			continue
		}
		res.Kinds = append(res.Kinds, k)
		if st, err := os.Stat(path(k)); err != nil || st.Size() > 0 {
			res.Cleared = false
		}
	}
	res.Cleared = res.Cleared && len(res.Kinds) > 0
	if m.State() == swap.Ready && res.Err == nil && !present(path) {
		failed(i18n.E("err.restore.no_folder", "path", filepath.Dir(cs.DBPath())))
	}
	set := func(s swap.State) {
		if err := m.Set(s); err != nil {
			failed(i18n.E("err.replace.rename", "error", err.Error()))
		}
	}
	if res.Err == nil && m.State() == swap.Ready {
		if res.Cleared { // empty files need no trial, and a full card needs the room of the previous ones
			set(swap.Done)
		} else {
			set(swap.Swapped)
		}
	}
	if res.Err == nil && m.State() == swap.Swapped {
		for _, k := range dataKinds {
			if res.Has(k) {
				if err := try(k, path(k), now); err != nil {
					failed(fileError(filepath.Base(path(k)), i18n.E("err.replace.new_db", "error", err)))
					break
				}
			}
		}
		if res.Err == nil {
			failed(limitOff(cs, path(KindOverflights), res))
		}
		if res.Err == nil {
			set(swap.Done)
		}
	}
	if res.Err != nil && m.State() != swap.Done {
		if err := m.Set(swap.Back); err != nil {
			return nil, nil, err
		}
		for _, k := range append([]Kind{KindSettings}, dataKinds...) {
			if err := swap.Backward(path(k)); err != nil {
				return nil, nil, err
			}
		}
		if cs, err = config.Open(dir); err != nil {
			return nil, nil, err
		}
		res.LimitOff = false
	}
	if known != nil { // interrupted below, when some of the previous files were gone already
		res = known
	} else if err := notes.Update(func(s *State) { s.Exchange = res.stored() }); err != nil {
		logf("backup state: %v", err)
	}
	for _, k := range kinds {
		if err := swap.Remove(path(k) + swap.OldSuffix); err != nil {
			logf("restore: %v", err)
			return cs, res, nil // the marker stays, the next start removes it
		}
	}
	if err := m.Set(swap.None); err != nil {
		logf("restore: %v", err)
		return cs, res, nil
	}
	if err := Clean(cs.DBPath()); err != nil {
		logf("database: %v", err)
	}
	os.Remove(settings + swap.TmpSuffix) // of a restore taken back
	return cs, res, nil
}

// present reports whether any database is where path says. Without one the folder is not there yet, for example
// on a drive that is not mounted.
func present(path func(Kind) string) bool {
	for _, k := range dataKinds {
		for _, p := range []string{path(k), path(k) + swap.OldSuffix} {
			if _, err := os.Stat(p); err == nil {
				return true
			}
		}
	}
	return false
}

// limitOff switches the size limit off if the restored overflights are over it: restoring must never delete
// any of them.
func limitOff(cs *config.Store, path string, res *Result) error {
	c := cs.Get()
	gb := c.Database.MaxGB
	if gb == 0 || !res.Has(KindOverflights) {
		return nil
	}
	d, err := store.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	used, err := d.Used()
	if err != nil || used <= c.Database.LimitBytes() {
		return err
	}
	if err := cs.ChangeField("database.max_gb", func(c *config.Config) { c.Database.MaxGB = 0 }); err != nil {
		return i18n.E("err.web.save_failed", "error", err)
	}
	res.LimitOff, res.LimitGB = true, gb
	return nil
}

// try opens a new file as the service does, which migrates it, and closes it again.
func try(k Kind, path string, now time.Time) error {
	switch k {
	case KindMetrics:
		d, err := store.OpenMetrics(path)
		if err != nil {
			return err
		}
		return d.Close()
	case KindOverflights:
		d, err := store.Open(path)
		if err != nil {
			return err
		}
		return d.Close()
	case KindAircraft:
		l := acdb.New(func() string { return path }, func() string { return "" }, time.Hour)
		if err := l.Load(); err != nil {
			return err
		}
		return l.Close(now)
	case KindList:
		l, err := reflist.Open(path)
		if err != nil {
			return err
		}
		return l.Close()
	}
	return nil
}
