package backup

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/store"
	"adsbwatch/internal/swap"
)

// live is a data folder with running databases.
type live struct {
	dir    string
	wr     *store.Writer
	ac     *acdb.Lookup
	refs   *reflist.Manager
	claim  *reflist.Claim
	failAC bool
	failL  bool
}

func newLive(t *testing.T, mark string) *live {
	t.Helper()
	l := &live{dir: t.TempDir()}
	db := filepath.Join(l.dir, DBName)
	l.wr = store.NewWriter(func() string { return db })
	if err := l.wr.Flush(time.Now()); err != nil {
		t.Fatal(err)
	}
	d, _ := l.wr.DB()
	if _, err := d.SQL.Exec(`INSERT INTO meta(key, value) VALUES ('mark', ?)`, mark); err != nil {
		t.Fatal(err)
	}
	l.ac = acdb.New(func() string { return filepath.Join(l.dir, acdb.FileName) }, func() string { return "" }, time.Hour)
	if err := l.ac.Load(); err != nil {
		t.Fatal(err)
	}
	l.ac.Offer("f00001", acdb.Info{Registration: mark})
	if err := l.ac.Flush(time.Now()); err != nil {
		t.Fatal(err)
	}
	l.refs = reflist.NewManager(reflist.Options{Dir: func() string { return l.dir }})
	t.Cleanup(func() {
		l.refs.Close()
		l.ac.Close(time.Now())
		l.wr.Close(time.Now())
	})
	return l
}

func (l *live) loadList(t *testing.T, reg string) {
	t.Helper()
	csv := "hex;registration;type_code\nf00001;" + reg + ";A320\n"
	if err := l.refs.Upload("a.csv", strings.NewReader(csv), int64(len(csv))); err != nil {
		t.Fatal(err)
	}
	l.refs.Wait()
}

func (l *live) targets() Targets {
	return Targets{
		Overflights: func(src string) (string, error) { return l.wr.Replace(time.Now(), src) },
		Aircraft: func(src string) (string, error) {
			if l.failAC {
				return "", errors.New("aircraft fail")
			}
			return l.ac.Replace(time.Now(), src)
		},
		List: func(src string) error {
			if l.failL {
				return errors.New("list fail")
			}
			return l.claim.Restore(src)
		},
	}
}

func (l *live) restore(t *testing.T, zipPath string, change func(*Targets)) error {
	t.Helper()
	c, err := l.refs.Claim()
	if err != nil {
		t.Fatal(err)
	}
	l.claim = c
	defer c.Finish(false)
	tg := l.targets()
	if change != nil {
		change(&tg)
	}
	return Restore(context.Background(), zipPath, l.dir, tg)
}

// state is "<mark of the overflights> <registration in aircraft.db> <registration in the list>".
func (l *live) state(t *testing.T) string {
	t.Helper()
	d, err := l.wr.DB()
	if err != nil {
		t.Fatal(err)
	}
	var mark string
	if err := d.SQL.QueryRow(`SELECT value FROM meta WHERE key = 'mark'`).Scan(&mark); err != nil {
		t.Fatal(err)
	}
	e, ok := l.refs.Lookup("f00001")
	if !ok {
		e.Registration = "-"
	}
	return mark + " " + l.ac.Peek("f00001").Registration + " " + e.Registration
}

// files are the databases of l as the entries of a backup.
func (l *live) files(t *testing.T) map[string][]byte {
	t.Helper()
	tmp := t.TempDir()
	out := map[string][]byte{}
	for name, cp := range map[string]func(string) error{
		DBName:           func(d string) error { return l.wr.CopyTo(d, time.Now()) },
		acdb.FileName:    func(d string) error { return l.ac.CopyTo(d, time.Now()) },
		reflist.FileName: l.refs.CopyTo,
	} {
		p := filepath.Join(tmp, name)
		if err := cp(p); errors.Is(err, reflist.ErrNotLoaded) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[name] = b
	}
	return out
}

func makeZip(t *testing.T, files map[string][]byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "b.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(files[n])
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

// clean fails if the restore left files behind.
func (l *live) clean(t *testing.T) {
	t.Helper()
	ents, _ := os.ReadDir(l.dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), swap.TmpSuffix) || strings.Contains(e.Name(), swap.OldSuffix) {
			t.Errorf("left over: %s", e.Name())
		}
	}
}

func source(t *testing.T, list bool) map[string][]byte {
	t.Helper()
	s := newLive(t, "new")
	if list {
		s.loadList(t, "LIST-NEW")
	}
	return s.files(t)
}

func TestRestore(t *testing.T) {
	l := newLive(t, "old")
	if err := l.restore(t, makeZip(t, source(t, true)), nil); err != nil {
		t.Fatal(err)
	}
	if got := l.state(t); got != "new new LIST-NEW" {
		t.Errorf("with list: %s", got)
	}
	l.clean(t)
	// without a list in the backup there is none afterwards
	if err := l.restore(t, makeZip(t, source(t, false)), nil); err != nil {
		t.Fatal(err)
	}
	if got := l.state(t); got != "new new -" {
		t.Errorf("without list: %s", got)
	}
	if _, err := os.Stat(filepath.Join(l.dir, reflist.FileName)); !os.IsNotExist(err) {
		t.Error("list file still there")
	}
	l.clean(t)
}

func TestRestoreRefusesAndChangesNothing(t *testing.T) {
	l := newLive(t, "old")
	l.loadList(t, "LIST-OLD")
	want := l.state(t)
	good := source(t, true)
	with := func(name string, data []byte) map[string][]byte {
		m := map[string][]byte{}
		for k, v := range good {
			m[k] = v
		}
		if data == nil {
			delete(m, name)
		} else {
			m[name] = data
		}
		return m
	}
	newer := func(name string) []byte {
		p := filepath.Join(t.TempDir(), name)
		os.WriteFile(p, good[name], 0o600)
		db, err := sql.Open("sqlite", "file:"+p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`PRAGMA user_version = 99`); err != nil {
			t.Fatal(err)
		}
		db.Close()
		b, _ := os.ReadFile(p)
		return b
	}
	garbage := []byte(strings.Repeat("garbage ", 200))
	notZip := filepath.Join(t.TempDir(), "x.zip")
	os.WriteFile(notZip, garbage, 0o600)

	for name, c := range map[string]struct {
		zip, says string
	}{
		"not a zip":       {notZip, "ZIP"},
		"no overflights":  {makeZip(t, with(DBName, nil)), DBName},
		"no aircraft":     {makeZip(t, with(acdb.FileName, nil)), acdb.FileName},
		"unknown name":    {makeZip(t, with("other.json", []byte("{}"))), "other.json"},
		"path":            {makeZip(t, with("../adsbwatch.db", good[DBName])), "../"},
		"newer overflows": {makeZip(t, with(DBName, newer(DBName))), DBName},
		"newer aircraft":  {makeZip(t, with(acdb.FileName, newer(acdb.FileName))), acdb.FileName},
		"broken database": {makeZip(t, with(DBName, garbage)), DBName},
		"empty database":  {makeZip(t, with(DBName, []byte{})), DBName},
		"broken list":     {makeZip(t, with(reflist.FileName, garbage)), reflist.FileName},
	} {
		err := l.restore(t, c.zip, nil)
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", name, err)
		}
		if got := l.state(t); got != want {
			t.Fatalf("%s changed something: %s", name, got)
		}
		l.clean(t)
	}

	z := makeZip(t, good)
	if err := l.restore(t, z, func(tg *Targets) { tg.Free = func(string) (uint64, error) { return 100, nil } }); err == nil {
		t.Error("restored without space")
	}
	defer func(n uint64) { maxUnpacked = n }(maxUnpacked)
	maxUnpacked = 1000
	if err := l.restore(t, z, nil); err == nil {
		t.Error("too large accepted")
	}
	if got := l.state(t); got != want {
		t.Errorf("changed: %s", got)
	}
	l.clean(t)
}

// If a later step fails, the databases already replaced are taken back.
func TestRestoreRollsBack(t *testing.T) {
	l := newLive(t, "old")
	l.loadList(t, "LIST-OLD")
	want := l.state(t)
	z := makeZip(t, source(t, true))
	for _, step := range []*bool{&l.failAC, &l.failL} {
		*step = true
		if err := l.restore(t, z, nil); err == nil {
			t.Fatal("no error")
		}
		*step = false
		if got := l.state(t); got != want {
			t.Errorf("not taken back: %s, want %s", got, want)
		}
		l.clean(t)
	}
}

func TestClean(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "my.db")
	write := func(name, content string) { os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600) }
	write("my.db.old", "the only copy") // interrupted between the two renames
	write("aircraft.db", "current")
	write("aircraft.db.old", "replaced")
	write("my.db.restore.tmp", "x")
	write("aircraft.db.restore.tmp-wal", "x")
	write(UploadName, "x")
	write("adsbwatch-20261101-0800.zip", "archive of an older version")
	if err := Clean(db); err != nil {
		t.Fatal(err)
	}
	var left []string
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		left = append(left, e.Name())
	}
	if got := strings.Join(left, " "); got != "adsbwatch-20261101-0800.zip aircraft.db my.db" {
		t.Errorf("left: %s", got)
	}
	if b, _ := os.ReadFile(db); string(b) != "the only copy" {
		t.Errorf("database: %q", b)
	}
	if err := Clean(filepath.Join(dir, "missing", "x.db")); err != nil {
		t.Errorf("missing folder: %v", err)
	}
}

// The settings of a backup are put in effect, except the database path and the password.
func TestRestoreSettings(t *testing.T) {
	src, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := src.Get()
	c.Zone.RadiusKm, c.Database.Path, c.Mail.User = 7, "/elsewhere/x.db", "from-backup"
	if err := src.Update(c); err != nil {
		t.Fatal(err)
	}
	if err := src.SetMailPassword("secret-of-backup"); err != nil {
		t.Fatal(err)
	}
	settings, err := src.Export()
	if err != nil {
		t.Fatal(err)
	}

	l := newLive(t, "old")
	l.loadList(t, "LIST-OLD")
	cs, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c = cs.Get()
	c.Database.Path = filepath.Join(l.dir, DBName)
	if err := cs.Update(c); err != nil {
		t.Fatal(err)
	}
	if err := cs.SetMailPassword("device"); err != nil {
		t.Fatal(err)
	}
	use := func(tg *Targets) { tg.Settings = cs.PrepareImport }
	unchanged := func(what string) {
		t.Helper()
		if got := cs.Get(); got.Zone.RadiusKm != 3 || got.Mail.User != "" || cs.MailPassword() != "device" {
			t.Errorf("%s: settings changed: radius %v, user %q", what, got.Zone.RadiusKm, got.Mail.User)
		}
	}
	files := source(t, true)

	// without config.json the settings stay
	if err := l.restore(t, makeZip(t, files), use); err != nil {
		t.Fatal(err)
	}
	unchanged("no config.json")

	// a broken or invalid config.json changes nothing
	before := l.state(t)
	other := source(t, false)
	for _, bad := range []string{"{broken", `{"zone":{"radius_km":-1}}`} {
		other[ConfigName] = []byte(bad)
		if err := l.restore(t, makeZip(t, other), use); err == nil {
			t.Fatalf("%s: no error", bad)
		}
		unchanged(bad)
		if got := l.state(t); got != before {
			t.Errorf("%s: databases changed: %s", bad, got)
		}
		l.clean(t)
	}

	// a later failure takes the settings back
	files[ConfigName] = settings
	l.failL = true
	if err := l.restore(t, makeZip(t, files), use); err == nil {
		t.Fatal("no error")
	}
	l.failL = false
	unchanged("rolled back")

	if err := l.restore(t, makeZip(t, files), use); err != nil {
		t.Fatal(err)
	}
	got := cs.Get()
	if got.Zone.RadiusKm != 7 || got.Mail.User != "from-backup" {
		t.Errorf("not taken over: radius %v, user %q", got.Zone.RadiusKm, got.Mail.User)
	}
	if got.Database.Path != filepath.Join(l.dir, DBName) || cs.MailPassword() != "device" {
		t.Errorf("path %q or password changed", got.Database.Path)
	}
	l.clean(t)
}
