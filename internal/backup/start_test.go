package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"adsbwatch/internal/acdb"
	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/reflist"
	"adsbwatch/internal/swap"
)

// folder is a data folder of a service that has ended, with the files of source(t) as "old".
func folder(t *testing.T) string {
	t.Helper()
	l := newLive(t, "old")
	l.loadList(t, "LIST-OLD")
	dir := t.TempDir()
	for name, b := range l.files(t) {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := config.Open(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func released(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	var paths []string
	for name, b := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p+swap.TmpSuffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	if err := swap.Marker(dir).Release(paths); err != nil {
		t.Fatal(err)
	}
}

func start(t *testing.T, dir string) (*config.Store, *Result) {
	t.Helper()
	cs, res, err := Start(dir, time.Now(), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if n := e.Name(); strings.Contains(n, "restore") || strings.Contains(n, swap.OldSuffix) {
			t.Errorf("left over: %s", n)
		}
	}
	return cs, res
}

// marks is live.state for the files in dir.
func marks(t *testing.T, dir string) string {
	t.Helper()
	l := openLive(t, dir)
	return l.state(t)
}

func TestStart(t *testing.T) {
	good := source(t, true)
	junk := []byte("SQLite format 3\x00" + strings.Repeat("junk", 2000))
	only := func(names ...string) map[string][]byte {
		m := map[string][]byte{}
		for _, n := range names {
			m[n] = good[n]
		}
		return m
	}
	broken := func(name string) map[string][]byte {
		m := only(DBName, MetricsName, acdb.FileName, reflist.FileName)
		m[name] = junk
		return m
	}
	for name, c := range map[string]struct {
		files   map[string][]byte
		want    string
		cleared bool
		says    string // of the error, "" = none
	}{
		"nothing":        {nil, "old old old LIST-OLD", false, ""},
		"all":            {only(DBName, MetricsName, acdb.FileName, reflist.FileName), "new new new LIST-NEW", false, ""},
		"overflights":    {only(DBName), "new old old LIST-OLD", false, ""},
		"metrics":        {only(MetricsName), "old new old LIST-OLD", false, ""},
		"clear aircraft": {map[string][]byte{acdb.FileName: {}}, "old old  LIST-OLD", true, ""},
		"clear metrics":  {map[string][]byte{MetricsName: {}}, "old - old LIST-OLD", true, ""},
		"broken 1":       {broken(MetricsName), "old old old LIST-OLD", false, MetricsName},
		"broken 2":       {broken(DBName), "old old old LIST-OLD", false, DBName},
		"broken 3":       {broken(acdb.FileName), "old old old LIST-OLD", false, acdb.FileName},
		"broken 4":       {broken(reflist.FileName), "old old old LIST-OLD", false, reflist.FileName},
	} {
		t.Run(name, func(t *testing.T) {
			dir := folder(t)
			if c.files != nil {
				released(t, dir, c.files)
			}
			_, res := start(t, dir)
			if (res != nil) != (c.files != nil) {
				t.Fatalf("result %+v", res)
			}
			if res != nil {
				if len(res.Kinds) != len(c.files) || res.Cleared != c.cleared {
					t.Errorf("%+v", res)
				}
				if (res.Err == nil) != (c.says == "") || res.Err != nil && !strings.Contains(res.Err.Error(), c.says) {
					t.Errorf("error %v", res.Err)
				}
			}
			if got := marks(t, dir); got != c.want {
				t.Errorf("%s, want %s", got, c.want)
			}
		})
	}
}

// The settings are part of the exchange, and come back with the rest.
func TestStartSettings(t *testing.T) {
	good := source(t, false)
	for _, works := range []bool{true, false} {
		dir := folder(t)
		cs, err := config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		c := cs.Get()
		c.Zone.RadiusKm = 9
		if err := cs.Update(c); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, ConfigName))
		if err != nil {
			t.Fatal(err)
		}
		c.Zone.RadiusKm = 5
		if err := cs.Update(c); err != nil {
			t.Fatal(err)
		}
		files := map[string][]byte{ConfigName: b, DBName: good[DBName]}
		if !works {
			files[DBName] = []byte("SQLite format 3\x00junk")
		}
		released(t, dir, files)
		cs, res := start(t, dir)
		want := map[bool]float64{true: 9, false: 5}[works]
		if got := cs.Get().Zone.RadiusKm; got != want || (res.Err == nil) != works {
			t.Errorf("works %v: radius %v, %v", works, got, res.Err)
		}
	}
}

// Restored overflights over the size limit switch it off, others do not.
func TestStartLimit(t *testing.T) {
	good := source(t, false)
	defer func(n int64) { config.BytesPerGB = n }(config.BytesPerGB)
	for _, c := range []struct {
		perGB int64
		files map[string][]byte
		off   bool
	}{
		{1 << 30, map[string][]byte{DBName: good[DBName]}, false},
		{100, map[string][]byte{DBName: good[DBName]}, true},
		{100, map[string][]byte{MetricsName: good[MetricsName]}, false},
		{100, map[string][]byte{DBName: good[DBName], acdb.FileName: []byte("SQLite format 3\x00junk")}, false}, // taken back
	} {
		dir := folder(t)
		cs, _ := config.Open(dir)
		s := cs.Get()
		s.Database.MaxGB = 3
		if err := cs.Update(s); err != nil {
			t.Fatal(err)
		}
		released(t, dir, c.files)
		config.BytesPerGB = c.perGB
		cs, res := start(t, dir)
		if res.LimitOff != c.off || (cs.Get().Database.MaxGB == 0) != c.off || c.off && res.LimitGB != 3 {
			t.Errorf("%d: %+v, limit now %d", c.perGB, res, cs.Get().Database.MaxGB)
		}
	}
}

// While an exchange is under way, Clean keeps the previous files.
func TestCleanKeepsDuringExchange(t *testing.T) {
	dir := folder(t)
	released(t, dir, map[string][]byte{DBName: source(t, false)[DBName]})
	db := filepath.Join(dir, DBName)
	if err := swap.Forward(db); err != nil {
		t.Fatal(err)
	}
	if err := swap.Marker(dir).Set(swap.Swapped); err != nil {
		t.Fatal(err)
	}
	if err := swap.Marker(dir).Set(swap.Back); err != nil {
		t.Fatal(err)
	}
	if _, res := start(t, dir); res.Err == nil {
		t.Error("not reported as interrupted")
	}
	if got := marks(t, dir); got != "old old old LIST-OLD" {
		t.Error(got)
	}
}

// The result is there again at every start until it has been reported.
func TestStartResultKept(t *testing.T) {
	good := source(t, false)
	for name, files := range map[string]map[string][]byte{
		"works":  {DBName: good[DBName]},
		"broken": {DBName: []byte("SQLite format 3\x00junk")},
	} {
		dir := folder(t)
		released(t, dir, files)
		_, first := start(t, dir)
		_, again := start(t, dir) // the one before ended at once
		if again == nil || len(again.Kinds) != 1 || again.Kinds[0] != KindOverflights || again.Time.UnixMilli() != first.Time.UnixMilli() ||
			i18n.Msg("de", again.Err) != i18n.Msg("de", first.Err) {
			t.Errorf("%s: %+v, first %+v", name, again, first)
		}
		if err := (&StateFile{Path: filepath.Join(dir, StateName)}).Reported(); err != nil {
			t.Fatal(err)
		}
		if _, res := start(t, dir); res != nil {
			t.Errorf("%s: reported again: %+v", name, res)
		}
	}
}

// Interrupted while the previous files are removed, the result still names all that were replaced.
func TestStartResultInterruptedAtTheEnd(t *testing.T) {
	good := source(t, false)
	dir := folder(t)
	released(t, dir, map[string][]byte{DBName: good[DBName], MetricsName: good[MetricsName]})
	start(t, dir)
	for _, f := range []string{string(swap.Done), MetricsName + swap.OldSuffix} { // as after the first removal
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, res := start(t, dir); res == nil || res.Err != nil || len(res.Kinds) != 2 {
		t.Errorf("%+v", res)
	}
}

// While the folder of the databases is not there, nothing is replaced, not even the settings, and that is said.
func TestStartWithoutFolder(t *testing.T) {
	good := source(t, false)
	for _, withSettings := range []bool{false, true} {
		dir, data := t.TempDir(), folder(t)
		cs, err := config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		c := cs.Get()
		c.Database.Path = filepath.Join(data, DBName)
		c.Zone.RadiusKm = 5
		if err := cs.Update(c); err != nil {
			t.Fatal(err)
		}
		paths := []string{filepath.Join(data, DBName)}
		if err := os.WriteFile(paths[0]+swap.TmpSuffix, good[DBName], 0o600); err != nil {
			t.Fatal(err)
		}
		if withSettings {
			settings := filepath.Join(dir, ConfigName)
			b, err := os.ReadFile(settings)
			if err != nil {
				t.Fatal(err)
			}
			b = []byte(strings.Replace(string(b), `"radius_km": 5`, `"radius_km": 9`, 1))
			if err := os.WriteFile(settings+swap.TmpSuffix, b, 0o600); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, settings)
		}
		if err := swap.Marker(dir).Release(paths); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(data, data+"_away"); err != nil {
			t.Fatal(err)
		}
		cs, res := start(t, dir)
		if res == nil || res.Err == nil || !strings.Contains(res.Err.Error(), data) || cs.Get().Zone.RadiusKm != 5 {
			t.Errorf("settings %v: %+v, radius %v", withSettings, res, cs.Get().Zone.RadiusKm)
		}
		if err := os.Rename(data+"_away", data); err != nil {
			t.Fatal(err)
		}
		start(t, dir)
		start(t, data) // nothing left over there either
		if got := marks(t, data); got != "old old old LIST-OLD" {
			t.Error(got)
		}
	}
}
