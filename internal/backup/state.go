package backup

// backup-state.json in the data folder: what is remembered about backups (SPEC 8). It is not
// part of a backup.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"adsbwatch/internal/i18n"
	"adsbwatch/internal/update"
)

// StateName is the file in the data folder.
const StateName = "backup-state.json"

// State is the content of the file.
type State struct {
	// The last download of a backup and the first start of a version that asks for one, in Unix
	// milliseconds, 0 = never.
	LastDownload int64 `json:"last_download,omitempty"`
	FirstStart   int64 `json:"first_start,omitempty"`
	// LowSpace: there is a warning that the space is running short; SpaceMailed: its mail is out;
	// SpaceListed: it is in the alert log, maybe without a mail (mails off or no recipient).
	LowSpace    bool `json:"low_space,omitempty"`
	SpaceMailed bool `json:"space_mailed,omitempty"`
	SpaceListed bool `json:"space_listed,omitempty"`
	// KeepSize is set while there is so little space that new overflights replace the oldest: the bytes the
	// overflight database had in use when that began, which it is not to exceed. DeletedBefore is the date
	// (2006-01-02) before which overflights were deleted for that, until there is enough space again.
	KeepSize      int64  `json:"keep_size,omitempty"`
	DeletedBefore string `json:"deleted_before,omitempty"`
	// LimitBefore is the date (2006-01-02) that the user has agreed to when setting a maximum size below the current
	// one: the next night deletes the overflights before it, no more and no less, and then forgets it.
	LimitBefore string `json:"limit_before,omitempty"`
	LimitAt     int64  `json:"limit_at,omitempty"` // when that was (Unix ms)
	// Maintained is when the last nightly maintenance began (Unix ms, 0 = unknown). Deleting: it is deleting overflights;
	// still set at a start, that was interrupted and goes on.
	Maintained int64 `json:"maintained,omitempty"`
	Deleting   bool  `json:"deleting,omitempty"`
	// Checked is when both databases were last checked for damage (Unix ms, 0 = never), Damage what was
	// found, DamageMailed and DamageListed are like those for the space.
	Checked      int64  `json:"checked,omitempty"`
	Damage       Damage `json:"damage"`
	DamageMailed bool   `json:"damage_mailed,omitempty"`
	DamageListed bool   `json:"damage_listed,omitempty"`
	// WeekDone is the Monday (2006-01-02) of the week whose weekly mail has gone out, "" = not known.
	WeekDone string `json:"week_done,omitempty"`
	// Version is the version of ADSBWatch that ran last, "" = not known (2.0 and before).
	Version string `json:"version,omitempty"`
	// Worse is the reported time of a reception worse than usual, empty = none.
	Worse Worse `json:"worse"`
	// Update is the last search for a new version of ADSBWatch.
	Update update.Memory `json:"update"`
	// UpdateReported is the start (Unix ms) of the last update whose result is in the system events.
	UpdateReported int64 `json:"update_reported,omitempty"`
	// Known is the folder in which the databases were seen, and Seen which. Missing are those that had gone at a start
	// and were created anew, with the time (Unix ms), until they are restored or cleared or a backup is downloaded.
	Known   string  `json:"known,omitempty"`
	Seen    PerFile `json:"seen"`
	Missing PerFile `json:"missing"`
	// Exchange is what the last restore or "Clear" has done, until the service has reported it.
	Exchange *exchange `json:"exchange,omitempty"`
}

// Worse says since when the reception is worse than usual (roughly) and when that was noticed (Unix ms), what was
// usual, by how many per cent both values were lower then, and the last mark before (text of store.Mark).
type Worse struct {
	Since      int64   `json:"since,omitempty"`
	At         int64   `json:"at,omitempty"`
	UsualRange float64 `json:"usual_range,omitempty"`
	UsualPerAc float64 `json:"usual_per_ac,omitempty"`
	RangeLess  int     `json:"range_less,omitempty"`
	PerAcLess  int     `json:"per_ac_less,omitempty"`
	Mark       string  `json:"mark,omitempty"`
	Mailed     bool    `json:"mailed,omitempty"` // the mail about it is out
}

// exchange is the stored form of a Result.
type exchange struct {
	Time     int64  `json:"time"` // Unix ms
	Kinds    []Kind `json:"kinds,omitempty"`
	Cleared  bool   `json:"cleared,omitempty"`
	LimitOff bool   `json:"limit_off,omitempty"`
	LimitGB  int    `json:"limit_gb,omitempty"`
	Error    string `json:"error,omitempty"` // i18n.Pack
}

func (r *Result) stored() *exchange {
	return &exchange{r.Time.UnixMilli(), r.Kinds, r.Cleared, r.LimitOff, r.LimitGB, i18n.Pack(r.Err)}
}

func (e *exchange) result() *Result {
	if e == nil {
		return nil
	}
	r := &Result{Time: time.UnixMilli(e.Time), Kinds: e.Kinds, Cleared: e.Cleared, LimitOff: e.LimitOff, LimitGB: e.LimitGB}
	if e.Error != "" {
		r.Err = errors.New(e.Error) // translated by i18n.Msg
	}
	return r
}

// Damage is what SQLite said about the damaged databases, "" = no damage known.
type Damage struct {
	Overflights string `json:"overflights,omitempty"`
	Metrics     string `json:"metrics,omitempty"`
}

// PerFile holds a time (Unix ms, 0 = none) for each database.
type PerFile struct {
	Overflights int64 `json:"overflights,omitempty"`
	Metrics     int64 `json:"metrics,omitempty"`
	Aircraft    int64 `json:"aircraft,omitempty"`
}

// of returns the place of a kind, nil for the others.
func (p *PerFile) of(k Kind) *int64 {
	switch k {
	case KindOverflights:
		return &p.Overflights
	case KindMetrics:
		return &p.Metrics
	case KindAircraft:
		return &p.Aircraft
	}
	return nil
}

// Look notes which databases are there, before the service opens them and creates those that are not. It returns the
// names of those that were there before and have gone or are empty; replaced are the kinds that a restore or
// "Clear" has just exchanged. Another folder is a new beginning, and one that is not there says nothing.
func (f *StateFile) Look(p Paths, replaced *Result, now time.Time) (gone []string, err error) {
	if st, err := os.Stat(p.Dir()); err != nil || !st.IsDir() {
		return nil, nil
	}
	err = f.Update(func(s *State) {
		if s.Known != p.Dir() {
			s.Known, s.Seen, s.Missing = p.Dir(), PerFile{}, PerFile{}
		}
		for _, k := range dataKinds {
			seen := s.Seen.of(k)
			if seen == nil {
				continue
			}
			if st, err := os.Stat(p.File(k)); err == nil && st.Size() > 0 {
				if *seen == 0 {
					*seen = now.UnixMilli()
				}
			} else if (err == nil || errors.Is(err, os.ErrNotExist)) && *seen > 0 && !replaced.Has(k) {
				*s.Missing.of(k), *seen = now.UnixMilli(), 0
				gone = append(gone, filepath.Base(p.File(k)))
			}
		}
	})
	return gone, err
}

// Any reports whether one of the databases is damaged.
func (d Damage) Any() bool { return d != Damage{} }

// CheckEvery is the time between two checks; with damage they are checked again every night.
const CheckEvery = 30 * 24 * time.Hour

// CheckDue reports whether the databases are to be checked.
func (s State) CheckDue(now time.Time) bool {
	age := now.Sub(time.UnixMilli(s.Checked))
	return s.Damage.Any() || age >= CheckEvery || age < 0
}

// Limit is the size that the overflight database is not to exceed (0 = no limit), if the user has set one of
// limit bytes.
func (s State) Limit(limit int64) int64 {
	if s.KeepSize > 0 && (limit == 0 || s.KeepSize < limit) {
		return s.KeepSize
	}
	return limit
}

// Agreed is LimitBefore as a time, zero without one.
func (s State) Agreed() time.Time {
	t, err := time.Parse("2006-01-02", s.LimitBefore)
	if err != nil {
		return time.Time{}
	}
	return t
}

// SetDamage notes the result for one of the two databases ("" = no damage). Damage that is new gets a mail
// of its own; it returns whether it is.
func (s *State) SetDamage(kind Kind, text string) (found bool) {
	d := &s.Damage.Overflights
	if kind == KindMetrics {
		d = &s.Damage.Metrics
	}
	found = text != "" && *d == ""
	*d = text
	if found || !s.Damage.Any() {
		s.DamageMailed, s.DamageListed = false, false
	}
	return found
}

// Reported notes that the exchange has been reported. It ends the warning about damaged databases that now have
// another file, and forgets the size of the previous overflight database and the date agreed to for it: nothing of the new one is to be
// deleted for that. kinds are the ones that were replaced.
func (f *StateFile) Reported(kinds ...Kind) error {
	return f.Update(func(s *State) {
		s.Exchange = nil
		for _, k := range kinds {
			if k == KindOverflights || k == KindMetrics {
				s.SetDamage(k, "")
			}
			if m := s.Missing.of(k); m != nil {
				*m = 0
			}
			if k == KindMetrics {
				s.Worse = Worse{}
			}
			if k == KindOverflights {
				s.KeepSize, s.LimitBefore, s.Deleting = 0, "", false
			}
		}
	})
}

// RemindAfter is how long after the last download, or the first start without one, a backup is due.
const RemindAfter = 30 * 24 * time.Hour

// stateMode lets the group of the installing user read the file.
const stateMode = 0o640

// Due reports whether a backup is to be downloaded. Without any time there is nothing to count from.
func (s State) Due(now time.Time) bool {
	last := s.LastDownload
	if last == 0 {
		last = s.FirstStart
	}
	return last > 0 && now.Sub(time.UnixMilli(last)) >= RemindAfter
}

// Days returns the whole days since the last download; ok is false if there was none.
func (s State) Days(now time.Time) (days int, ok bool) {
	if s.LastDownload == 0 {
		return 0, false
	}
	if days = int(now.Sub(time.UnixMilli(s.LastDownload)) / (24 * time.Hour)); days < 0 {
		days = 0
	}
	return days, true
}

// Started sets the first start if it is not known yet.
func (f *StateFile) Started(now time.Time) error {
	return f.Update(func(s *State) {
		if s.FirstStart == 0 {
			s.FirstStart = now.UnixMilli()
		}
	})
}

// Runs notes the version that runs now. changed reports whether another one ran before: a new installation is no
// change; before says whether there were data already when no version is known.
func (f *StateFile) Runs(version string, before bool) (changed bool, err error) {
	err = f.Update(func(s *State) {
		changed = s.Version != version && (s.Version != "" || before)
		s.Version = version
	})
	return changed, err
}

// StateFile reads the state once and then keeps it in memory, so that a warning is not repeated when the
// file cannot be written.
type StateFile struct {
	Path    string
	mu      sync.Mutex
	loaded  bool
	unsaved bool
	state   State
}

// Load returns the state. A missing or damaged file gives the empty state: it holds nothing
// that could not be started again.
func (f *StateFile) Load() State {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.load()
	return f.state
}

// Update changes the state and saves it. After an error the change still holds in memory and is saved with the
// next Update.
func (f *StateFile) Update(change func(*State)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.load(); err != nil {
		change(&f.state)
		return err
	}
	old := f.state
	change(&f.state)
	if f.state == old && !f.unsaved {
		return nil // spare the SD card
	}
	err := f.save(f.state)
	f.unsaved = err != nil
	return err
}

// load reads the file unless that is done. While it is there but cannot be read, it is not overwritten.
func (f *StateFile) load() error {
	if f.loaded {
		return nil
	}
	s, err := f.read()
	if err != nil {
		return err
	}
	f.state, f.loaded = s, true
	return nil
}

func (f *StateFile) save(s State) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.Path), ".state-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = tmp.Chmod(stateMode)
	if err == nil {
		_, err = tmp.Write(append(b, '\n'))
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), f.Path)
}

// read returns an error only if the file is there but cannot be read.
func (f *StateFile) read() (State, error) {
	var s State
	b, err := os.ReadFile(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if json.Unmarshal(b, &s) != nil {
		return State{}, nil
	}
	return s, nil
}
