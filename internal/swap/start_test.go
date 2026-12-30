package swap

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type interrupted struct{}

// upTo runs fn and interrupts it before its n-th change of the disk; it reports whether fn came to its end.
func upTo(n int, fn func()) (finished bool) {
	defer func() {
		step = func() {}
		if r := recover(); r != nil {
			if _, ok := r.(interrupted); !ok {
				panic(r)
			}
		}
	}()
	step = func() {
		if n--; n < 0 {
			panic(interrupted{})
		}
	}
	fn()
	return true
}

func put(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func content(t *testing.T, dir string) string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e.Name()+"="+string(b))
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

// scene is a folder with every case: a file with a log, one that is emptied, one that did not exist and one
// that is not part of the exchange.
func scene(t *testing.T) (dir string, paths []string) {
	dir = t.TempDir()
	put(t, dir, map[string]string{
		"a.db": "old a", "a.db-wal": "old log", "a.db-shm": "x", "a.db" + TmpSuffix: "new a",
		"b.db": "old b", "b.db" + TmpSuffix: "",
		"c.db" + TmpSuffix: "new c",
		"d.db":             "old d", "d.db-wal": "log d",
	})
	for _, n := range []string{"a.db", "b.db", "c.db", "d.db"} {
		paths = append(paths, filepath.Join(dir, n))
	}
	return dir, paths
}

const (
	before = "a.db-wal=old log a.db=old a b.db=old b d.db-wal=log d d.db=old d"
	after  = "a.db=new a b.db= c.db=new c d.db-wal=log d d.db=old d"
)

// resume is what a start does; works says whether the new files can be opened.
func resume(t *testing.T, m Marker, paths []string, works bool) {
	check := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if m.State() == Ready {
		for _, p := range paths {
			check(Forward(p))
		}
		check(m.Set(Swapped))
	}
	if m.State() == Swapped {
		if works {
			check(m.Set(Done))
		} else {
			check(m.Set(Back))
		}
	}
	if m.State() == Back {
		for _, p := range paths {
			check(Backward(p))
		}
	}
	for _, p := range paths {
		step()
		check(Remove(p + OldSuffix))
	}
	check(m.Set(None))
}

// Interrupted before any change of the disk, once or twice, the next start always ends with all new files,
// or with all previous ones if the new ones do not work.
func TestInterruptedAnywhere(t *testing.T) {
	defer func(f func(string) error) { syncDir = f }(syncDir)
	syncDir = func(string) error { return nil }
	for _, works := range []bool{true, false} {
		want := after
		if !works {
			want = before
		}
		for first := 0; ; first++ {
			whole := false
			for second := 0; ; second++ {
				dir, paths := scene(t)
				m := Marker(dir)
				if err := m.Release(paths); err != nil {
					t.Fatal(err)
				}
				whole = upTo(first, func() { resume(t, m, paths, works) })
				ended := upTo(second, func() { resume(t, m, paths, works) })
				resume(t, m, paths, works)
				if got := content(t, dir); got != want {
					t.Fatalf("works %v, interrupted at %d and %d:\n got %s\nwant %s", works, first, second, got, want)
				}
				if ended {
					break
				}
			}
			if whole {
				if first < 10 {
					t.Fatalf("only %d steps", first)
				}
				break
			}
		}
	}
}

func TestReleaseOnlyOnce(t *testing.T) {
	dir, paths := scene(t)
	m := Marker(dir)
	put(t, dir, map[string]string{"a.db.old": "of an older exchange", "a.db.old-wal": "x"})
	if m.State() != None {
		t.Fatal(m.State())
	}
	if err := m.Release(paths); err != nil {
		t.Fatal(err)
	}
	if exists(paths[0]+OldSuffix) || exists(paths[0]+OldSuffix+"-wal") {
		t.Error("the file of an older exchange would be taken for the previous one")
	}
	if err := m.Release(paths); err == nil {
		t.Error("released twice")
	}
	if err := Marker(filepath.Join(dir, "missing")).Release(nil); err == nil {
		t.Error("released without a folder")
	}
}

// Logs left behind by a database that is gone do not get into the new one.
func TestLogsWithoutDatabase(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, map[string]string{"a.db-wal": "lone", "a.db-shm": "x", "a.db-journal": "y", "a.db" + TmpSuffix: "new a"})
	if err := Forward(filepath.Join(dir, "a.db")); err != nil {
		t.Fatal(err)
	}
	if got := content(t, dir); got != "a.db.old= a.db=new a" {
		t.Error(got)
	}
}
