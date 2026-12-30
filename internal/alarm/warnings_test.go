package alarm

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/store"
)

const testGB = uint64(1) << 30

// warnRig is a rig with a state file that can be opened anew, and the keys of the system events.
type warnRig struct {
	*rig
	path   string
	st     *backup.StateFile
	events []string
}

func newWarnRig(t *testing.T) *warnRig {
	r := &warnRig{rig: newRig(t), path: filepath.Join(t.TempDir(), backup.StateName)}
	r.e.Event = func(_ time.Time, level, msg string) { r.events = append(r.events, level+" "+i18n.PackedKey(msg)) }
	r.restart()
	return r
}

func (r *warnRig) restart() { r.st = &backup.StateFile{Path: r.path} }

func (r *warnRig) systemAlarms(on bool) {
	r.t.Helper()
	c := r.store.Get()
	c.Alarm.SystemAlarms = on
	if err := r.store.Update(c); err != nil {
		r.t.Fatal(err)
	}
}

// want checks the numbers of mails and events so far.
func (r *warnRig) want(what string, mails int, events ...string) {
	r.t.Helper()
	r.e.wg.Wait()
	if r.count() != mails || strings.Join(r.events, ",") != strings.Join(events, ",") {
		r.t.Errorf("%s: %d mails, events %v; want %d, %v", what, r.count(), r.events, mails, events)
	}
}

func noSize() (int64, error) { return 0, store.ErrNoDB }

// The maintenance and the checks run beside the warnings: what they note while a mail is being made stays.
func TestWarningsKeepNews(t *testing.T) {
	r, files := damageRig(t)
	event := r.e.Event
	r.e.Event = func(now time.Time, level, msg string) {
		event(now, level, msg)
		r.st.Update(func(s *backup.State) { s.DeletedBefore = "2026-03-04" })
	}
	r.e.SpaceTick(store.DiskInfo{FreeBytes: 1, TotalBytes: 100, NeedBytes: 50}, noSize, r.st, r.now)
	if d := r.st.Load().DeletedBefore; d != "2026-03-04" {
		t.Errorf("deleted before %q", d)
	}
	r.st.Update(func(s *backup.State) { s.SetDamage(backup.KindMetrics, "x") })
	r.e.BaseURL = func() string { // while the mail is made
		r.st.Update(func(s *backup.State) { s.SetDamage(backup.KindOverflights, "y") })
		return ""
	}
	r.e.DamageTick(files, r.st, r.now)
	if r.st.Load().DamageMailed {
		t.Error("the second damage counts as mailed")
	}
}

// Below the second threshold the size of that moment is kept until there is enough space again.
func TestSpaceReplacing(t *testing.T) {
	r := newWarnRig(t)
	used, err := int64(0), error(nil)
	tick := func(free uint64) {
		r.now = r.now.Add(time.Minute)
		r.e.SpaceTick(store.DiskInfo{FreeBytes: free, TotalBytes: 30 * testGB, NeedBytes: 9 * testGB, ReplaceBytes: 7 * testGB},
			func() (int64, error) { return used, err }, r.st, r.now)
	}
	keeps := func(what string, size, limit, want int64) {
		t.Helper()
		if s := r.st.Load(); s.KeepSize != size || s.Limit(limit) != want {
			t.Errorf("%s: keeps %d, limit %d; want %d, %d", what, s.KeepSize, s.Limit(limit), size, want)
		}
	}
	low, replacing, ok := "warn event.space_low", "warn event.space_replacing", "info event.space_ok"
	tick(8 * testGB)
	keeps("only a warning", 0, 0, 0)
	err = store.ErrNoDB
	tick(6 * testGB)
	keeps("size unknown", 0, 5, 5)
	used, err = 1000, nil
	tick(6 * testGB)
	keeps("replacing", 1000, 0, 1000)
	keeps("larger limit of the user", 1000, 2000, 1000)
	keeps("smaller limit of the user", 1000, 500, 500)
	used = 1200 // grown until the night
	tick(1)
	keeps("another program fills the card", 1000, 0, 1000)
	r.restart()
	tick(7*testGB + testGB/2 - 1)
	keeps("after a restart, not far enough above", 1000, 0, 1000)
	r.want("replacing", 1, low, replacing)
	r.st.Update(func(s *backup.State) { s.DeletedBefore = "2026-03-04" })
	tick(8 * testGB)
	keeps("grows again", 0, 0, 0)
	if r.st.Load().DeletedBefore == "" {
		t.Error("the date is gone while there is a warning")
	}
	tick(6 * testGB)
	keeps("again", 1200, 0, 1200)
	r.st.Update(func(s *backup.State) { s.LimitBefore = "2026-03-04" })
	if e := r.st.Reported(backup.KindOverflights); e != nil {
		t.Fatal(e)
	}
	if d := r.st.Load().LimitBefore; d != "" {
		t.Errorf("another database was restored, still to delete before %s", d)
	}
	keeps("another database was restored", 0, 0, 0)
	used = 9000
	tick(6 * testGB)
	keeps("nothing of that is deleted", 9000, 0, 9000)
	tick(20 * testGB)
	keeps("enough", 0, 0, 0)
	if r.st.Load().DeletedBefore != "" {
		t.Error("the date stays")
	}
	r.want("enough", 1, low, replacing, replacing, replacing, ok)

	// A mail that is due later names the date.
	r.st.Update(func(s *backup.State) { s.LowSpace, s.DeletedBefore = true, "2026-03-04" })
	tick(6 * testGB)
	if r.e.wg.Wait(); r.count() != 2 || !strings.Contains(r.bodies[1], "vor dem 04.03.2026") {
		t.Errorf("mail: %v", r.bodies)
	}
}

func TestSpaceWarning(t *testing.T) {
	r := newWarnRig(t)
	r.e.BaseURL = func() string { return "http://192.168.1.10:8090" }
	need := store.SpaceNeeded(2 * testGB)
	if need != 9*testGB {
		t.Fatalf("2 GB of databases need %d bytes", need)
	}
	tick := func(free uint64) {
		r.now = r.now.Add(time.Minute)
		r.e.SpaceTick(store.DiskInfo{FreeBytes: free, TotalBytes: 30 * testGB, NeedBytes: need, ReplaceBytes: store.SpaceReplace(2 * testGB)}, noSize, r.st, r.now)
	}
	low, ok := "warn event.space_low", "info event.space_ok"
	tick(need)
	r.want("enough", 0)
	tick(need - 1)
	tick(need - testGB)
	r.want("low", 1, low)
	if r.mails[0] != "ADS-B System: freier Platz wird knapp" || !strings.Contains(r.bodies[0], "9216 MB") || !strings.Contains(r.bodies[0], "7,0 GB ersetzen") ||
		!strings.Contains(r.bodies[0], "http://192.168.1.10:8090/settings.html") {
		t.Errorf("mail %q: %s", r.mails[0], r.bodies[0])
	}
	r.restart()
	tick(need - 1)
	r.want("after a restart", 1, low)
	tick(need + testGB/2 - 1) // not far enough above
	r.want("just above", 1, low)
	if !r.st.Load().LowSpace {
		t.Error("the warning ended too early")
	}
	r.e.SpaceTick(store.DiskInfo{Error: "x"}, noSize, r.st, r.now) // unknown changes nothing
	r.want("unknown", 1, low)
	tick(need + testGB/2)
	tick(need)
	r.want("enough again", 1, low, ok)
	tick(need - 1)
	r.want("low again", 2, low, ok, low)
}

func TestSpaceWarningWithoutSystemAlarms(t *testing.T) {
	r := newWarnRig(t)
	r.systemAlarms(false)
	d := store.DiskInfo{FreeBytes: 1, TotalBytes: 100, NeedBytes: 50}
	r.e.SpaceTick(d, noSize, r.st, r.now)
	r.e.SpaceTick(d, noSize, r.st, r.now)
	r.want("switched off", 0, "warn event.space_low")
	if !r.st.Load().LowSpace {
		t.Error("no hint on the pages")
	}
	r.systemAlarms(true)
	r.e.SpaceTick(d, noSize, r.st, r.now)
	r.e.SpaceTick(d, noSize, r.st, r.now)
	r.want("switched on", 1, "warn event.space_low")
}

// The state cannot be saved, for example on a full card: still only one mail.
func TestSpaceWarningStateNotSaved(t *testing.T) {
	r := newWarnRig(t)
	r.path = filepath.Join(t.TempDir(), "missing", backup.StateName)
	r.restart()
	d := store.DiskInfo{FreeBytes: 1, TotalBytes: 100, NeedBytes: 50}
	for i := 0; i < 3; i++ {
		r.e.SpaceTick(d, noSize, r.st, r.now)
	}
	r.want("not saved", 1, "warn event.space_low")
}

// damageRig has two small databases to check.
func damageRig(t *testing.T) (*warnRig, []CheckedFile) {
	r, dir := newWarnRig(t), t.TempDir()
	files := []CheckedFile{{backup.KindOverflights, filepath.Join(dir, "adsbwatch.db")}, {backup.KindMetrics, filepath.Join(dir, "metrics.db")}}
	for i, open := range []func(string) (*store.DB, error){store.Open, store.OpenMetrics} {
		d, err := open(files[i].Path)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return r, files
}

// swapFile puts content in the place of the file and returns what was there.
func swapFile(t *testing.T, path string, content []byte) []byte {
	t.Helper()
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return old
}

func TestCheckFilesAndMail(t *testing.T) {
	r, files := damageRig(t)
	ctx := context.Background()
	night := func(days int) {
		r.now = r.now.AddDate(0, 0, days)
		r.e.CheckFiles(ctx, files, r.st, r.now)
		r.e.DamageTick(files, r.st, r.now)
		r.e.DamageTick(files, r.st, r.now.Add(time.Minute))
	}
	const found = "error event.db_damaged"
	night(0)
	r.want("sound", 0)
	if s := r.st.Load(); s.Checked != r.now.UnixMilli() || s.Damage.Any() {
		t.Fatalf("%+v", s)
	}
	junk := bytes.Repeat([]byte("not a database "), 100)
	good := swapFile(t, files[0].Path, junk)
	night(29)
	r.want("not due yet", 0)
	night(1)
	r.want("damaged", 1, found)
	if r.mails[0] != "ADS-B System: Datenbank beschädigt" || !strings.Contains(r.bodies[0], "adsbwatch.db") || strings.Contains(r.bodies[0], "metrics.db") ||
		!strings.Contains(r.bodies[0], "Sicherung") {
		t.Errorf("mail %q: %s", r.mails[0], r.bodies[0])
	}
	r.restart()
	night(1)
	r.want("the night after, restarted", 1, found)
	swapFile(t, files[1].Path, junk)
	night(1)
	r.want("the other one, too", 2, found, found)
	if !strings.Contains(r.bodies[1], "metrics.db") {
		t.Errorf("second mail: %s", r.bodies[1])
	}
	swapFile(t, files[0].Path, good)
	night(1)
	if s := r.st.Load(); s.Damage.Overflights != "" || s.Damage.Metrics == "" {
		t.Errorf("one is sound again: %+v", s.Damage)
	}
	if err := r.st.Update(func(s *backup.State) { s.SetDamage(backup.KindMetrics, "") }); err != nil { // replaced
		t.Fatal(err)
	}
	r.e.DamageTick(files, r.st, r.now)
	if s := r.st.Load(); s.Damage.Any() || s.DamageMailed {
		t.Errorf("both are over: %+v", s)
	}
	r.want("over", 2, found, found)
	night(30)
	r.want("damaged again", 3, found, found, found)
}

// What cannot be read or is ended is no damage and is tried again in the next night.
func TestCheckFilesNotPossible(t *testing.T) {
	r, files := damageRig(t)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	r.e.CheckFiles(ended, files, r.st, r.now)
	if s := r.st.Load(); s.Checked != 0 || s.Damage.Any() {
		t.Errorf("ended: %+v", s)
	}
	if err := os.Rename(files[1].Path, files[1].Path+".away"); err != nil {
		t.Fatal(err)
	}
	r.e.CheckFiles(context.Background(), files, r.st, r.now)
	if s := r.st.Load(); s.Checked != 0 || s.Damage.Any() || !s.CheckDue(r.now.AddDate(0, 0, 1)) {
		t.Errorf("missing file: %+v", s)
	}
	r.want("not possible", 0)
}

func TestDamageMailWithoutSystemAlarms(t *testing.T) {
	r, files := damageRig(t)
	r.systemAlarms(false)
	r.st.Update(func(s *backup.State) { s.SetDamage(backup.KindMetrics, "x") })
	r.e.DamageTick(files, r.st, r.now)
	r.want("switched off", 0)
	r.systemAlarms(true)
	r.e.DamageTick(files, r.st, r.now)
	r.want("switched on", 1)
}

// Without a mail, because mails are off or there is no recipient, a warning is listed once; the mail follows as
// soon as one can go out.
func TestWarningsFollowWhenMailsAreOn(t *testing.T) {
	for _, what := range []string{"mails off", "no recipient"} {
		r, files := damageRig(t)
		var mu sync.Mutex // two mails go out at the same time
		var list []string
		r.e.Log = func(en Entry) { mu.Lock(); defer mu.Unlock(); list = append(list, en.Status) }
		mails := func(on bool) {
			c := r.store.Get()
			c.Mail.Send, c.Mail.Recipients = true, []string{"a@example.com"}
			if !on && what == "mails off" {
				c.Mail.Send = false
			} else if !on {
				c.Mail.Recipients = nil
			}
			if err := r.store.Update(c); err != nil {
				t.Fatal(err)
			}
		}
		tick := func() {
			d := store.DiskInfo{FreeBytes: 1, TotalBytes: 100, NeedBytes: 50}
			for i := 0; i < 3; i++ {
				r.e.SpaceTick(d, noSize, r.st, r.now)
				r.e.DamageTick(files, r.st, r.now)
			}
			r.e.wg.Wait()
		}
		r.st.Update(func(s *backup.State) { s.SetDamage(backup.KindMetrics, "x") })
		mails(false)
		tick()
		r.restart()
		tick()
		if r.count() != 0 || len(list) != 2 {
			t.Errorf("%s: %d mails, listed %v", what, r.count(), list)
		}
		mails(true)
		tick()
		mails(false)
		tick()
		mails(true)
		tick()
		if r.count() != 2 || len(list) != 4 {
			t.Errorf("%s, then on: %d mails, listed %v", what, r.count(), list)
		}
	}
}
