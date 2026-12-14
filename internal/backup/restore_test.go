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
	failM  bool
	failO  bool
	failAC bool
	failL  bool
	free   func(string) (uint64, error)
}

// metricsSQL opens the metrics.db of l beside the writer's own connection.
func (l *live) metricsSQL(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(l.dir, MetricsName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	return db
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
	m := l.metricsSQL(t)
	if _, err := m.Exec(`INSERT INTO metrics(res, ts, data) VALUES (60, 1, ?)`, mark); err != nil {
		t.Fatal(err)
	}
	m.Close()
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
		Overflights: func(src string) (string, error) {
			if l.failO {
				return "", errors.New("overflights fail")
			}
			return l.wr.Replace(time.Now(), src)
		},
		Metrics: func(src string) (string, error) {
			if l.failM {
				l.failM = false // taking back must work
				return "", errors.New("metrics fail")
			}
			return l.wr.ReplaceMetrics(time.Now(), src)
		},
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
	p, err := PrepareRestore(context.Background(), []Upload{l.upload(t, 0, zipPath)}, l.dir, l.free)
	if err != nil {
		return err
	}
	return p.Apply(tg)
}

// upload copies the file at path into the data folder, as the web server receives it.
func (l *live) upload(t *testing.T, i int, path string) Upload {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	u := Upload{Path: UploadPath(l.dir, i), Name: filepath.Base(path)}
	if err := os.WriteFile(u.Path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return u
}

// state is "<mark of the overflights> <mark in metrics.db> <registration in aircraft.db>
// <registration in the list>".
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
	m := l.metricsSQL(t)
	defer m.Close()
	var mm string
	if err := m.QueryRow(`SELECT COALESCE(MAX(CAST(data AS TEXT)), '-') FROM metrics WHERE res = 60 AND ts = 1`).Scan(&mm); err != nil {
		t.Fatal(err)
	}
	return mark + " " + mm + " " + l.ac.Peek("f00001").Registration + " " + e.Registration
}

// files are the databases of l as the entries of a backup.
func (l *live) files(t *testing.T) map[string][]byte {
	t.Helper()
	tmp := t.TempDir()
	out := map[string][]byte{}
	for name, cp := range map[string]func(string) error{
		DBName:           func(d string) error { return l.wr.CopyTo(d, time.Now()) },
		MetricsName:      func(d string) error { return l.wr.CopyMetricsTo(d, time.Now()) },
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
		if strings.Contains(e.Name(), swap.TmpSuffix) || strings.Contains(e.Name(), swap.OldSuffix) || strings.HasSuffix(e.Name(), ".part") {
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
	if got := l.state(t); got != "new new new LIST-NEW" {
		t.Errorf("with list: %s", got)
	}
	l.clean(t)
	// without a list in the backup the loaded one stays
	s := newLive(t, "other")
	if err := l.restore(t, makeZip(t, s.files(t)), nil); err != nil {
		t.Fatal(err)
	}
	if got := l.state(t); got != "other other other LIST-NEW" {
		t.Errorf("without list: %s", got)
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
		"nothing in it":   {makeZip(t, map[string][]byte{"__MACOSX/x": garbage}), "nothing"},
		"unknown content": {makeZip(t, with("other.json", []byte("{}"))), "other.json"},
		"twice":           {makeZip(t, with("copy.db", good[DBName])), "same kind"},
		"six files":       {makeZip(t, map[string][]byte{"1": garbage, "2": garbage, "3": garbage, "4": garbage, "5": garbage, "6": garbage}), "6 files"},
		"zip in zip":      {makeZip(t, map[string][]byte{"in.zip": []byte("PK\x03\x04rest")}), "on its own"},
		"empty object":    {makeZip(t, with(ConfigName, []byte("{}"))), ConfigName},
		"backup state":    {makeZip(t, with("backup-state.json", []byte(`{"last_download":1,"first_start":1}`))), "backup-state.json"},
		"newer overflows": {makeZip(t, with(DBName, newer(DBName))), DBName},
		"newer aircraft":  {makeZip(t, with(acdb.FileName, newer(acdb.FileName))), acdb.FileName},
		"broken database": {makeZip(t, with(DBName, garbage)), DBName},
		"empty file":      {makeZip(t, with(DBName, []byte{})), DBName},
		"broken list":     {makeZip(t, with(reflist.FileName, garbage)), reflist.FileName},
		"broken metrics":  {makeZip(t, with(MetricsName, garbage)), MetricsName},
		"newer metrics":   {makeZip(t, with(MetricsName, newer(MetricsName))), MetricsName},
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
	l.free = func(string) (uint64, error) { return 100, nil }
	if err := l.restore(t, z, nil); err == nil {
		t.Error("restored without space")
	}
	l.free = nil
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
	for _, step := range []*bool{&l.failM, &l.failO, &l.failAC, &l.failL} {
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

// A backup of 1.10.0 has no metrics.db: its reception values and events are in its overflight
// database (schema 7). The running metrics.db is replaced by an empty one, which then takes them.
func TestRestoreBackupWithoutMetrics(t *testing.T) {
	l := newLive(t, "old")
	files := source(t, false)
	delete(files, MetricsName)
	p := filepath.Join(t.TempDir(), DBName)
	if err := os.WriteFile(p, files[DBName], 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	// schema 7 had both tables in the overflight database (step 8 drops them)
	for _, q := range []string{
		`CREATE TABLE metrics(res INTEGER, ts INTEGER, data BLOB, PRIMARY KEY(res, ts)) WITHOUT ROWID`,
		`CREATE TABLE events(id INTEGER PRIMARY KEY, ts INTEGER, level TEXT, message TEXT)`,
		`INSERT INTO metrics(res, ts, data) VALUES (60, 1, 'v110'), (60, 61000, 'x')`,
		`INSERT INTO events(id, ts, level, message) VALUES (5, 1000, 'warn', 'from 1.10.0')`,
		`PRAGMA user_version = 7`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	if files[DBName], err = os.ReadFile(p); err != nil {
		t.Fatal(err)
	}
	if err := l.restore(t, makeZip(t, files), nil); err != nil {
		t.Fatal(err)
	}
	if got := l.state(t); got != "new v110 new -" {
		t.Errorf("state: %s", got)
	}
	m := l.metricsSQL(t)
	defer m.Close()
	var n int
	if err := m.QueryRow(`SELECT COUNT(*) FROM metrics`).Scan(&n); err != nil || n != 2 {
		t.Errorf("values in metrics.db: %d %v (the previous ones must be gone)", n, err)
	}
	if err := m.QueryRow(`SELECT COUNT(*) FROM events WHERE message = 'from 1.10.0'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("event of the backup: %d %v", n, err)
	}
	d, _ := l.wr.DB()
	if v, _ := d.Version(); v != store.SchemaVersion() {
		t.Errorf("overflight database at schema %d", v)
	}
	l.clean(t)
}

// An overflight database alone replaces the values only if it is of 1.10.0 or older.
func TestRestoreOverflightsAlone(t *testing.T) {
	good := source(t, false)
	for _, c := range []struct {
		schema int
		want   string
	}{{8, "new old old -"}, {7, "new - old -"}} {
		p := filepath.Join(t.TempDir(), "o.db")
		if err := os.WriteFile(p, good[DBName], 0o600); err != nil {
			t.Fatal(err)
		}
		if c.schema == 7 {
			db, err := sql.Open("sqlite", "file:"+p)
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{
				`CREATE TABLE metrics(res INTEGER, ts INTEGER, data BLOB, PRIMARY KEY(res, ts)) WITHOUT ROWID`,
				`CREATE TABLE events(id INTEGER PRIMARY KEY, ts INTEGER, level TEXT, message TEXT)`,
				`PRAGMA user_version = 7`,
			} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			db.Close()
		}
		l := newLive(t, "old")
		if err := l.restore(t, p, nil); err != nil {
			t.Fatal(err)
		}
		if got := l.state(t); got != c.want {
			t.Errorf("schema %d: %s, want %s", c.schema, got, c.want)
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
	write("metrics.db", "current")
	write("metrics.db.old", "replaced")
	write("metrics.db.restore.tmp", "x")
	write("my.db.restore.tmp", "x")
	write("aircraft.db.restore.tmp-wal", "x")
	write("restore0.part", "x")
	write("restorez1.part", "x")
	write("adsbwatch-20261101-0800.zip", "archive of an older version")
	if err := Clean(db); err != nil {
		t.Fatal(err)
	}
	var left []string
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		left = append(left, e.Name())
	}
	if got := strings.Join(left, " "); got != "adsbwatch-20261101-0800.zip aircraft.db metrics.db my.db" {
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

// onlyNew are the states after restoring one kind of file from "new" onto "old".
func TestRestoreSingleFiles(t *testing.T) {
	good := source(t, true)
	for name, c := range map[string]struct {
		kind Kind
		want string
	}{
		DBName:           {KindOverflights, "new old old LIST-OLD"},
		MetricsName:      {KindMetrics, "old new old LIST-OLD"},
		acdb.FileName:    {KindAircraft, "old old new LIST-OLD"},
		reflist.FileName: {KindList, "old old old LIST-NEW"},
	} {
		// renamed, in a folder of the ZIP with what macOS adds, and as a single file
		single := filepath.Join(t.TempDir(), "renamed.db")
		if err := os.WriteFile(single, good[name], 0o600); err != nil {
			t.Fatal(err)
		}
		folder := makeZip(t, map[string][]byte{"some folder/x.bin": good[name], "__MACOSX/some folder/._x.bin": []byte("mac"),
			".DS_Store": []byte("mac"), "some folder/._x.bin": []byte("mac")})
		for _, path := range []string{single, folder} {
			l := newLive(t, "old")
			l.loadList(t, "LIST-OLD")
			p, err := PrepareRestore(context.Background(), []Upload{l.upload(t, 0, path)}, l.dir, nil)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got := p.Replaces(); len(got) != 1 || got[0] != c.kind {
				t.Errorf("%s replaces %v", name, got)
			}
			if got := l.state(t); got != "old old old LIST-OLD" {
				t.Errorf("%s: changed before Apply: %s", name, got)
			}
			cl, err := l.refs.Claim()
			if err != nil {
				t.Fatal(err)
			}
			l.claim = cl
			err = p.Apply(l.targets())
			cl.Finish(false)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got := l.state(t); got != c.want {
				t.Errorf("%s: %s, want %s", name, got, c.want)
			}
			l.clean(t)
		}
	}
}

// Several single files at once; more than one of a kind, a ZIP beside them or too many are
// refused.
func TestRestoreSeveralFiles(t *testing.T) {
	good := source(t, true)
	l := newLive(t, "old")
	l.loadList(t, "LIST-OLD")
	want := l.state(t)
	dir := t.TempDir()
	file := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	db, ac := file("a.db", good[DBName]), file("b.db", good[acdb.FileName])
	prepare := func(paths ...string) (*Prepared, error) {
		var u []Upload
		for i, p := range paths {
			u = append(u, l.upload(t, i, p))
		}
		return PrepareRestore(context.Background(), u, l.dir, nil)
	}
	for says, paths := range map[string][]string{
		"same kind":  {db, db},
		"on its own": {db, makeZip(t, good)},
		"6 files":    {db, db, db, db, db, db},
		"not.json":   {db, file("not.json", []byte(`{"zone":{}}`))},
	} {
		if p, err := prepare(paths...); p != nil || err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v", says, err)
		}
		if got := l.state(t); got != want {
			t.Fatalf("%s changed something: %s", says, got)
		}
		l.clean(t)
	}
	p, err := prepare(db, ac)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Replaces(); len(got) != 2 || got[0] != KindOverflights || got[1] != KindAircraft {
		t.Errorf("replaces %v", got)
	}
	p.Discard()
	l.clean(t)
}

// A database in WAL mode, copied without its log (from a running Pi), is still recognised.
func TestRestoreCopyOfRunningDatabase(t *testing.T) {
	l := newLive(t, "old")
	s := newLive(t, "new")
	d, err := s.wr.DB()
	if err != nil {
		t.Fatal(err)
	}
	// only what has reached the main file is in the copy
	if _, err := d.SQL.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(s.dir, DBName))
	if err != nil {
		t.Fatal(err)
	}
	u := Upload{Path: UploadPath(l.dir, 0), Name: DBName}
	if err := os.WriteFile(u.Path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := PrepareRestore(context.Background(), []Upload{u}, l.dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.Discard()
	l.clean(t)
}
