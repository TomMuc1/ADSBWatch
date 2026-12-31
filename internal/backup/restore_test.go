package backup

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"hash/crc32"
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
	dir  string
	wr   *store.Writer
	ac   *acdb.Lookup
	refs *reflist.Manager
	free func(string) (uint64, error)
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
	l := openLive(t, t.TempDir())
	d, _ := l.wr.DB()
	if _, err := d.SQL.Exec(`INSERT INTO meta(key, value) VALUES ('mark', ?)`, mark); err != nil {
		t.Fatal(err)
	}
	m := l.metricsSQL(t)
	if _, err := m.Exec(`INSERT INTO meta(key, value) VALUES ('mark', ?)`, mark); err != nil {
		t.Fatal(err)
	}
	m.Close()
	l.ac.Offer("f00001", acdb.Info{Registration: mark})
	if err := l.ac.Flush(time.Now()); err != nil {
		t.Fatal(err)
	}
	return l
}

// openLive opens the databases in dir.
func openLive(t *testing.T, dir string) *live {
	t.Helper()
	l := &live{dir: dir}
	db := filepath.Join(l.dir, DBName)
	l.wr = store.NewWriter(func() string { return db })
	if err := l.wr.Flush(time.Now()); err != nil {
		t.Fatal(err)
	}
	l.ac = acdb.New(func() string { return filepath.Join(l.dir, acdb.FileName) }, func() string { return "" }, time.Hour)
	if err := l.ac.Load(); err != nil {
		t.Fatal(err)
	}
	l.refs = reflist.NewManager(reflist.Options{Dir: func() string { return l.dir }})
	if err := l.refs.OpenExisting(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.stop)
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

// stop ends the service, start opens it again on the same folder.
func (l *live) stop() {
	l.refs.Close()
	l.ac.Close(time.Now())
	l.wr.Close(time.Now())
}

func (l *live) paths() Paths { return Paths{Settings: l.dir, DB: filepath.Join(l.dir, DBName)} }

func (l *live) prepare(t *testing.T, files ...string) (*Prepared, error) {
	t.Helper()
	var u []Upload
	for i, f := range files {
		u = append(u, l.upload(t, i, f))
	}
	cs, err := config.Open(l.dir)
	if err != nil {
		t.Fatal(err)
	}
	return PrepareRestore(context.Background(), u, l.paths(), l.free, cs.Import)
}

// restore does what the service does: check, release, end, exchange, start.
func (l *live) restore(t *testing.T, files ...string) error {
	t.Helper()
	p, err := l.prepare(t, files...)
	if err != nil {
		return err
	}
	return l.exchange(t, p)
}

func (l *live) exchange(t *testing.T, p *Prepared) error {
	t.Helper()
	cs, err := config.Open(l.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Release(cs.Import); err != nil {
		return err
	}
	l.stop()
	_, res, err := Start(l.dir, time.Now(), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	n := openLive(t, l.dir)
	l.wr, l.ac, l.refs = n.wr, n.ac, n.refs
	if res == nil {
		t.Fatal("no exchange")
	}
	return res.Err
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
	if err := m.QueryRow(`SELECT COALESCE(MAX(value), '-') FROM meta WHERE key = 'mark'`).Scan(&mm); err != nil {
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
		DBName:           func(d string) error { return l.wr.CopyTo(context.Background(), d, time.Now()) },
		MetricsName:      func(d string) error { return l.wr.CopyMetricsTo(context.Background(), d) },
		acdb.FileName:    func(d string) error { return l.ac.CopyTo(context.Background(), d, time.Now()) },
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

// lyingZip is a ZIP with metrics.db whose directory names another size than it has.
func lyingZip(t *testing.T, data []byte, change func(uint64) uint64) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "b.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	w, err := zw.CreateRaw(&zip.FileHeader{Name: MetricsName, Method: zip.Store, CRC32: crc32.ChecksumIEEE(data),
		CompressedSize64: uint64(len(data)), UncompressedSize64: change(uint64(len(data)))})
	if err != nil {
		t.Fatal(err)
	}
	w.Write(data)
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
	if err := l.restore(t, makeZip(t, source(t, true))); err != nil {
		t.Fatal(err)
	}
	if got := l.state(t); got != "new new new LIST-NEW" {
		t.Errorf("with list: %s", got)
	}
	l.clean(t)
	// without a list in the backup the loaded one stays
	s := newLive(t, "other")
	if err := l.restore(t, makeZip(t, s.files(t))); err != nil {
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
		err := l.restore(t, c.zip)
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
	if err := l.restore(t, z); err == nil {
		t.Error("restored without space")
	}
	// Room for all of it unpacked and 1 GB more is needed, to the byte.
	size := uint64(0)
	for _, b := range good {
		size += uint64(len(b))
	}
	l.free = func(string) (uint64, error) { return SpareBytes + size - 1, nil }
	if err := l.restore(t, z); err == nil || !strings.Contains(err.Error(), "MB needed") {
		t.Errorf("one byte short: %v", err)
	}
	// Sizes that are not true.
	l.free = nil
	for name, change := range map[string]func(real uint64) uint64{
		"smaller": func(n uint64) uint64 { return n - 100 },
		"larger":  func(n uint64) uint64 { return n + 100 },
		"huge":    func(n uint64) uint64 { return 1<<63 + n },
	} {
		if err := l.restore(t, lyingZip(t, good[MetricsName], change)); err == nil {
			t.Errorf("size %s: accepted", name)
		}
		l.clean(t)
	}
	l.free = func(string) (uint64, error) { return 40 << 30, nil }
	if err := l.restore(t, lyingZip(t, good[MetricsName], func(uint64) uint64 { return 50 << 30 })); err == nil || !strings.Contains(err.Error(), "52224 MB needed, 40960 MB free") {
		t.Errorf("50 GB on a 40 GB disk: %v", err)
	}
	if got := l.state(t); got != want {
		t.Errorf("changed: %s", got)
	}
	l.clean(t)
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
	// schema 7 had both tables in the overflight database (step 8 drops them) and no
	// zone_inside_ms (step 9)
	for _, q := range []string{
		`DROP TABLE tracks`,
		`DROP INDEX alarms_trigger`,
		`DROP INDEX passes_open`,
		`DROP INDEX passes_emergency`,
		`DROP TRIGGER passes_added`,
		`DROP TRIGGER passes_named`,
		`DROP TRIGGER passes_moved`,
		`DROP TRIGGER passes_changed`,
		`DROP TRIGGER passes_removed`,
		`DROP TRIGGER passes_counted`,
		`DROP TRIGGER passes_uncounted`,
		`DELETE FROM meta WHERE key = 'pass_count'`,
		`DROP TABLE hexes`,
		`DROP TABLE callsigns`,
		`DROP TABLE registrations`,
		`DROP TABLE types`,
		`DROP TABLE pass_days`,
		`DROP TABLE pass_lists`,
		`DROP TABLE pass_sums`,
		`DROP TABLE pass_dirty`,
		`DROP INDEX passes_near`,
		`DROP TABLE type_hexes`,
		`ALTER TABLE passes DROP COLUMN h1_m`,
		`ALTER TABLE passes DROP COLUMN h2_m`,
		`ALTER TABLE passes DROP COLUMN h5_m`,
		`ALTER TABLE passes DROP COLUMN h10_m`,
		`ALTER TABLE passes DROP COLUMN h20_m`,
		`ALTER TABLE passes DROP COLUMN h50_m`,
		`ALTER TABLE passes DROP COLUMN h100_m`,
		`ALTER TABLE passes DROP COLUMN h200_m`,
		`ALTER TABLE passes DROP COLUMN zone_inside_ms`,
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
	if err := l.restore(t, makeZip(t, files)); err != nil {
		t.Fatal(err)
	}
	if got := l.state(t); got != "new - new -" { // the previous metrics.db is gone
		t.Errorf("state: %s", got)
	}
	m := l.metricsSQL(t)
	defer m.Close()
	var n int
	// The values of the backup are in metrics.db: still in the table of 1.x, or converted.
	if err := m.QueryRow(`SELECT (SELECT COUNT(*) FROM q1 WHERE old = 1) +
(SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'metrics')`).Scan(&n); err != nil || n == 0 {
		t.Errorf("values of the backup in metrics.db: %d %v", n, err)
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
				`DROP TABLE tracks`,
				`DROP INDEX alarms_trigger`,
				`DROP INDEX passes_open`,
				`DROP INDEX passes_emergency`,
				`DROP TRIGGER passes_added`,
				`DROP TRIGGER passes_named`,
				`DROP TRIGGER passes_moved`,
				`DROP TRIGGER passes_changed`,
				`DROP TRIGGER passes_removed`,
				`DROP TRIGGER passes_counted`,
				`DROP TRIGGER passes_uncounted`,
				`DELETE FROM meta WHERE key = 'pass_count'`,
				`DROP TABLE hexes`,
				`DROP TABLE callsigns`,
				`DROP TABLE registrations`,
				`DROP TABLE types`,
				`DROP TABLE pass_days`,
				`DROP TABLE pass_lists`,
				`DROP TABLE pass_sums`,
				`DROP TABLE pass_dirty`,
				`DROP INDEX passes_near`,
				`DROP TABLE type_hexes`,
				`ALTER TABLE passes DROP COLUMN h1_m`,
				`ALTER TABLE passes DROP COLUMN h2_m`,
				`ALTER TABLE passes DROP COLUMN h5_m`,
				`ALTER TABLE passes DROP COLUMN h10_m`,
				`ALTER TABLE passes DROP COLUMN h20_m`,
				`ALTER TABLE passes DROP COLUMN h50_m`,
				`ALTER TABLE passes DROP COLUMN h100_m`,
				`ALTER TABLE passes DROP COLUMN h200_m`,
				`ALTER TABLE passes DROP COLUMN zone_inside_ms`,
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
		if err := l.restore(t, p); err != nil {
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
	write("my.db", "current")
	write("aircraft.db", "current")
	write("metrics.db", "current")
	write("metrics.db.restore.tmp", "x")
	write("my.db.restore.tmp", "x")
	write("aircraft.db.restore.tmp-wal", "x")
	write("restore0.part", "x")
	write("restorez1.part", "x")
	write("restore0.part-shm", "x")
	write("restorez1.part-wal", "x")
	write("backup-1.dl.tmp", "x")
	write("backup-2.dl.tmp-journal", "x")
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
	if b, _ := os.ReadFile(db); string(b) != "current" {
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
	if err := src.Change(func(_ *config.Config, pw *string) error { *pw = "secret-of-backup"; return nil }); err != nil {
		t.Fatal(err)
	}
	settings, err := src.Export()
	if err != nil {
		t.Fatal(err)
	}

	l := newLive(t, "old")
	l.loadList(t, "LIST-OLD")
	cs, err := config.Open(l.dir)
	if err != nil {
		t.Fatal(err)
	}
	c = cs.Get()
	c.Database.Path = filepath.Join(l.dir, DBName)
	if err := cs.Update(c); err != nil {
		t.Fatal(err)
	}
	if err := cs.Change(func(_ *config.Config, pw *string) error { *pw = "device"; return nil }); err != nil {
		t.Fatal(err)
	}
	now := func() (float64, string, string, string) {
		t.Helper()
		cs, err := config.Open(l.dir)
		if err != nil {
			t.Fatal(err)
		}
		return cs.Get().Zone.RadiusKm, cs.Get().Mail.User, cs.DBPath(), cs.MailPassword()
	}
	unchanged := func(what string) {
		t.Helper()
		if radius, user, _, pw := now(); radius != 3 || user != "" || pw != "device" {
			t.Errorf("%s: settings changed: radius %v, user %q", what, radius, user)
		}
	}
	files := source(t, true)

	// without config.json the settings stay
	if err := l.restore(t, makeZip(t, files)); err != nil {
		t.Fatal(err)
	}
	unchanged("no config.json")

	// a broken or invalid config.json changes nothing
	before := l.state(t)
	other := source(t, false)
	for _, bad := range []string{"{broken", `{"receiver":{},"database":{},"zone":{"radius_km":-1}}`} {
		other[ConfigName] = []byte(bad)
		if err := l.restore(t, makeZip(t, other)); err == nil {
			t.Fatalf("%s: no error", bad)
		}
		unchanged(bad)
		if got := l.state(t); got != before {
			t.Errorf("%s: databases changed: %s", bad, got)
		}
		l.clean(t)
	}

	files[ConfigName] = settings
	if err := l.restore(t, makeZip(t, files)); err != nil {
		t.Fatal(err)
	}
	radius, user, path, pw := now()
	if radius != 7 || user != "from-backup" {
		t.Errorf("not taken over: radius %v, user %q", radius, user)
	}
	if path != filepath.Join(l.dir, DBName) || pw != "" {
		t.Errorf("path %q changed or password kept for another account", path)
	}
	l.clean(t)

	// For the same account the password of the device stays.
	cs, err = config.Open(l.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Change(func(_ *config.Config, pw *string) error { *pw = "device"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := l.restore(t, makeZip(t, files)); err != nil {
		t.Fatal(err)
	}
	if _, _, _, pw := now(); pw != "device" {
		t.Error("password lost for the same account")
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
			p, err := l.prepare(t, path)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got := p.Replaces(); len(got) != 1 || got[0] != c.kind {
				t.Errorf("%s replaces %v", name, got)
			}
			if got := l.state(t); got != "old old old LIST-OLD" {
				t.Errorf("%s: changed before Release: %s", name, got)
			}
			err = l.exchange(t, p)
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
		return PrepareRestore(context.Background(), u, l.paths(), nil, nil)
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
	p, err := PrepareRestore(context.Background(), []Upload{u}, l.paths(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.Discard()
	l.clean(t)
}

// A database with damaged pages, which still opens, is refused; so is one of each other kind.
func TestRestoreRefusesDamage(t *testing.T) {
	good := source(t, true)
	l := newLive(t, "old")
	l.loadList(t, "LIST-OLD")
	want := l.state(t)
	for name, b := range good {
		for _, at := range []int{25, 50, 75, 99} { // percent
			bad := append([]byte(nil), b...)
			from := len(bad) / 4096 * at / 100 * 4096
			if from == 0 {
				from = 4096
			}
			for i := from; i < from+4096 && i < len(bad); i++ {
				bad[i] = byte(i*31 + 7)
			}
			for what, files := range map[string]string{"zip": makeZip(t, map[string][]byte{name: bad}), "single": filepath.Join(t.TempDir(), "x.db")} {
				if what == "single" {
					if err := os.WriteFile(files, bad, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if p, err := l.prepare(t, files); err == nil {
					p.Discard()
					t.Errorf("%s as %s with damage at %d %% accepted", name, what, at)
				}
				l.clean(t)
			}
		}
	}
	if got := l.state(t); got != want {
		t.Error(got)
	}
}

// A database that lacks a table would only fail in use.
func TestRestoreRefusesMissingTable(t *testing.T) {
	good := source(t, false)
	l := newLive(t, "old")
	want := l.state(t)
	for name, table := range map[string]string{DBName: "alarms", MetricsName: "q60_ac", acdb.FileName: "meta"} {
		file := filepath.Join(t.TempDir(), "x.db")
		if err := os.WriteFile(file, good[name], 0o600); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", "file:"+file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if p, err := l.prepare(t, file); err == nil || !strings.Contains(err.Error(), table) {
			t.Errorf("%s without %s: %v", name, table, err)
			p.Discard()
		}
		l.clean(t)
	}
	if got := l.state(t); got != want {
		t.Error(got)
	}
}

func TestRestoreCheckCancelled(t *testing.T) {
	l := newLive(t, "old")
	u := l.upload(t, 0, makeZip(t, source(t, false)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if p, err := PrepareRestore(ctx, []Upload{u}, l.paths(), nil, nil); p != nil || err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("%v", err)
	}
	l.clean(t)
}
