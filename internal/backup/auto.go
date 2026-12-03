package backup

// The automatic backup (SPEC 8): which of the weekly and monthly ZIPs are due, writing them
// and removing old ones. The folder holds only these files; others are never touched.

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"adsbwatch/internal/i18n"
)

const (
	weeklyKeep = 4
	// weeklyAge is a little less than a week, so that a run at the same time of night counts.
	weeklyAge = 6*24*time.Hour + 20*time.Hour
	// autoMinFree must be free before a backup is written; below autoWantFree old monthly
	// backups are removed afterwards.
	autoMinFree  = 1 << 30
	autoWantFree = 2 << 30
	// autoMode lets the group of the installing user read the backups.
	autoMode = 0o640
)

// Auto is the automatic backup of a running service. A nil Auto is switched off.
type Auto struct {
	// Dir is the backup folder.
	Dir   string
	State *StateFile
	// Build writes the backup ZIP to w.
	Build func(w io.Writer, now time.Time) error
	// Free reports the free bytes in a folder; nil = not checked.
	Free func(dir string) (uint64, error)
	// Event records a system event (level "info" or "warn", packed message).
	Event func(now time.Time, level, msg string)
	Logf  func(format string, args ...interface{})
}

// Run writes what is due. It stops without a message when ctx ends: the service is shutting
// down, and the next night tries again.
func (a *Auto) Run(ctx context.Context, now time.Time) {
	if a == nil {
		return
	}
	written, size, err := runAuto(a.Dir, now, a.Free, func(w io.Writer) error {
		return a.Build(ctxWriter{ctx, w}, now)
	})
	if ctx.Err() != nil {
		return
	}
	if len(written) > 0 {
		a.Event(now, "info", i18n.PackKey("event.autobackup_done", "name", strings.Join(written, ", "), "mb", (size+1<<20-1)>>20))
	}
	if err != nil {
		a.Event(now, "warn", i18n.PackKey("event.autobackup_failed", "error", err))
	}
	if err != nil || len(written) > 0 { // nothing due: an earlier failure still stands
		if serr := a.State.Update(func(s *State) { s.AutoError = i18n.Pack(err) }); serr != nil && a.Logf != nil {
			a.Logf("backup: %v", serr)
		}
	}
}

type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c ctxWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.w.Write(p)
}

var (
	weeklyName  = regexp.MustCompile(`^adsbwatch-weekly-\d{4}-\d{2}-\d{2}\.zip$`)
	monthlyName = regexp.MustCompile(`^adsbwatch-monthly-\d{4}-\d{2}\.zip$`)
	restName    = regexp.MustCompile(`^adsbwatch-(weekly-\d{4}-\d{2}-\d{2}|monthly-\d{4}-\d{2})\.zip\.tmp$`)
)

// AutoFile is one automatic backup.
type AutoFile struct {
	Name    string
	Size    int64
	ModTime time.Time
}

// listAuto returns the backups in dir, weekly and monthly, each oldest first.
func listAuto(dir string) (weekly, monthly []AutoFile, err error) {
	ents, err := os.ReadDir(dir) // sorted by name, and the names sort by date
	if err != nil {
		return nil, nil, err
	}
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		f := AutoFile{e.Name(), fi.Size(), fi.ModTime()}
		switch {
		case weeklyName.MatchString(f.Name):
			weekly = append(weekly, f)
		case monthlyName.MatchString(f.Name):
			monthly = append(monthly, f)
		}
	}
	return weekly, monthly, nil
}

// AutoSummary describes the automatic backups there are.
type AutoSummary struct {
	Newest time.Time // zero without backups
	Count  int
	Bytes  int64
}

// Summary reads the folder.
func Summary(dir string) (AutoSummary, error) {
	var s AutoSummary
	weekly, monthly, err := listAuto(dir)
	if err != nil {
		return s, err
	}
	files := append(weekly, monthly...)
	sort.Slice(files, func(i, j int) bool { return files[i].ModTime.Before(files[j].ModTime) })
	for _, f := range files {
		s.Count++
		s.Bytes += f.Size
		s.Newest = f.ModTime
	}
	return s, nil
}

func berlin() *time.Location {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		return time.UTC
	}
	return loc
}

// runAuto writes what is due in dir and removes what is too much. build writes the ZIP and is
// called at most once. written are the names of the new files and size that of one of them.
func runAuto(dir string, now time.Time, free func(string) (uint64, error), build func(io.Writer) error) (written []string, size int64, err error) {
	writeErr := func(err error) error { return i18n.E("err.autobackup.write", "error", err.Error()) }
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0, writeErr(err)
	}
	for _, e := range ents { // what an interrupted run left
		if restName.MatchString(e.Name()) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return nil, 0, writeErr(err)
			}
		}
	}
	weekly, monthly, err := listAuto(dir)
	if err != nil {
		return nil, 0, writeErr(err)
	}
	local := now.In(berlin())
	var due []string
	if n := len(weekly); n == 0 || now.Sub(weekly[n-1].ModTime) > weeklyAge {
		due = append(due, "adsbwatch-weekly-"+local.Format("2006-01-02")+".zip")
	}
	month := "adsbwatch-monthly-" + local.Format("2006-01") + ".zip"
	if n := len(monthly); n == 0 || monthly[n-1].Name < month {
		due = append(due, month)
	}
	if len(due) == 0 {
		return nil, 0, nil
	}
	if free != nil {
		n, err := free(dir)
		if err != nil {
			return nil, 0, writeErr(err)
		}
		if n < autoMinFree {
			return nil, 0, i18n.E("err.autobackup.no_space", "free", n>>20)
		}
	}
	first := ""
	for _, name := range due {
		path := filepath.Join(dir, name)
		fill := build
		if first != "" {
			fill = func(w io.Writer) error { // the same ZIP again
				f, err := os.Open(first)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = io.Copy(w, f)
				return err
			}
		}
		n, err := writeFile(path, now, fill)
		if err != nil {
			return written, size, writeErr(err)
		}
		first, size = path, n
		written = append(written, name)
	}

	if weekly, monthly, err = listAuto(dir); err != nil {
		return written, size, writeErr(err)
	}
	for ; len(weekly) > weeklyKeep; weekly = weekly[1:] {
		if err := os.Remove(filepath.Join(dir, weekly[0].Name)); err != nil {
			return written, size, writeErr(err)
		}
	}
	for ; free != nil && len(monthly) > 1; monthly = monthly[1:] {
		n, err := free(dir)
		if err != nil {
			return written, size, writeErr(err)
		}
		if n >= autoWantFree {
			break
		}
		if err := os.Remove(filepath.Join(dir, monthly[0].Name)); err != nil {
			return written, size, writeErr(err)
		}
	}
	return written, size, nil
}

// writeFile fills a temporary file next to path and renames it when it is complete.
func writeFile(path string, now time.Time, fill func(io.Writer) error) (size int64, err error) {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, autoMode)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if err = f.Chmod(autoMode); err != nil { // whatever the umask says
		return 0, err
	}
	if err = fill(f); err != nil {
		return 0, err
	}
	if err = f.Sync(); err != nil {
		return 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if err = f.Close(); err != nil {
		return 0, err
	}
	if err = os.Chtimes(tmp, now, now); err != nil {
		return 0, err
	}
	return fi.Size(), os.Rename(tmp, path)
}
