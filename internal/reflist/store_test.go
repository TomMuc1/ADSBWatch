package reflist

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// build imports src and opens the result.
func build(t *testing.T, src io.Reader) (*List, Origin) {
	t.Helper()
	part := filepath.Join(t.TempDir(), PartName)
	o, err := Build(context.Background(), []Source{{"test.csv", src}}, part, 1234, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	l, err := Open(part)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, o
}

func buildFile(t *testing.T, name string) (*List, Origin) {
	t.Helper()
	f, err := os.Open(testdata + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return build(t, f)
}

func entries(t *testing.T, l *List) []Entry {
	t.Helper()
	rows, err := l.db.Query(`SELECT ` + entryColumns + ` FROM list ORDER BY hex`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var all []Entry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, e)
	}
	return all
}

// The table of testdata/reflist/README.md.
func TestBuildMergesDuplicates(t *testing.T) {
	l, o := buildFile(t, "duplicates.csv")
	want := []Entry{
		{Hex: "f00401", Registration: "XX-EAA", TypeCode: "A320", TypeDesc: "Airbus A320", Operator: "Example Air", Year: 2015, Military: true, Interesting: true},
		{Hex: "f00402", Registration: "XX-EAB", TypeCode: "C172", TypeDesc: "Cessna 172"},
		{Hex: "f00403", Registration: "XX-EAC", TypeCode: "PC12", TypeDesc: "Pilatus PC-12", Operator: "Sample Airways", Year: 2018},
		{Hex: "f00404", Registration: "XX-EAD", TypeCode: "DH8D", Operator: "First Operator"},
		{Hex: "f00405", Registration: "XX-EAE", TypeCode: "E190"},
	}
	if got := entries(t, l); !reflect.DeepEqual(got, want) {
		t.Errorf("entries:\n got %+v\nwant %+v", got, want)
	}
	wantOrigin := Origin{Sources: []SourceInfo{{Source: "test.csv", TimeMs: 1234, Counts: Counts{11, 10, 1}}}, Entries: 5}
	if !reflect.DeepEqual(o, wantOrigin) || !reflect.DeepEqual(l.Origin(), wantOrigin) {
		t.Errorf("origin: built %+v, stored %+v", o, l.Origin())
	}
	if e, ok := l.Lookup("f00404"); !ok || !reflect.DeepEqual(e, want[3]) {
		t.Errorf("Lookup: %+v %v", e, ok)
	}
	if _, ok := l.Lookup("f0ffff"); ok {
		t.Error("Lookup of an unknown hex")
	}
}

func TestBuildFlagYesWins(t *testing.T) {
	l, _ := build(t, strings.NewReader("f00001;XX-A;;0000\nf00001;XX-A;;1010\nf00001;XX-A;;0100\nf00001;XX-A;;0001\n"))
	e, _ := l.Lookup("f00001")
	if !e.Military || !e.Interesting || !e.PIA || !e.LADD {
		t.Errorf("flags: %+v", e)
	}
}

func TestBuildFailureRemovesPart(t *testing.T) {
	dir := t.TempDir()
	part := filepath.Join(dir, PartName)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	many := strings.Repeat("f00001;XX-A\n", 2*blockRows)
	during, stop := context.WithCancel(context.Background())
	for name, run := range map[string]func() error{
		"mostly invalid": func() error {
			_, err := Build(context.Background(), []Source{{"x", strings.NewReader("f00001;XX-A\nx\ny\n")}}, part, 0, 0, nil)
			return err
		},
		"cancelled before": func() error {
			_, err := Build(cancelled, []Source{{"x", strings.NewReader(many)}}, part, 0, 0, nil)
			return err
		},
		"cancelled in a pause": func() error {
			_, err := Build(during, []Source{{"x", strings.NewReader(many)}}, part, 0, time.Hour, func(int64) { stop() })
			return err
		},
	} {
		if err := run(); err == nil {
			t.Errorf("%s: no error", name)
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s: left %v", name, left)
		}
	}
}

func TestBuildReplacesOldPartAndReportsProgress(t *testing.T) {
	part := filepath.Join(t.TempDir(), "odd ?#% name.part")
	os.WriteFile(part, []byte("left over"), 0o600)
	src := strings.Repeat("f00001;XX-A\n", 2*blockRows+1)
	var steps []int64
	_, err := Build(context.Background(), []Source{{"x", strings.NewReader(src)}}, part, 0, time.Millisecond,
		func(n int64) { steps = append(steps, n) })
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 3 || steps[2] != int64(len(src)) {
		t.Errorf("progress: %v of %d", steps, len(src))
	}
	if fi, err := os.Stat(part); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("file: %v %v", fi, err)
	}
	l, err := Open(part)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}

func TestOpenErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := Open(filepath.Join(dir, FileName)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	for name, content := range map[string]string{"empty": "", "text": strings.Repeat("no database ", 100)} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(content), 0o600)
		if _, err := Open(p); key(err) != "err.reflist.damaged" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCleanParts(t *testing.T) {
	dir := t.TempDir()
	keep := []string{FileName, "adsbwatch-20261128-0000.zip.part"}
	for _, n := range append([]string{PartName, PartName + "-journal", DownloadPartName}, keep...) {
		os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600)
	}
	if err := CleanParts(dir); err != nil {
		t.Fatal(err)
	}
	var left []string
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		left = append(left, f.Name())
	}
	if !reflect.DeepEqual(left, []string{"adsbwatch-20261128-0000.zip.part", FileName}) {
		t.Errorf("left: %v", left)
	}
	if err := CleanParts(filepath.Join(dir, "none")); err != nil {
		t.Errorf("missing folder: %v", err)
	}
}

// TestBuildLarge imports a list of the size of a real one and watches the memory:
// the list must never be held in memory as a whole.
func TestBuildLarge(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	const lines = 650000
	r, w := io.Pipe()
	go func() {
		b := bufio.NewWriter(w)
		for i := 0; i < lines; i++ {
			// an odd factor gives every line another hex, in no particular order
			hex := (uint32(i) * 2654435761) & 0xffffff
			fmt.Fprintf(b, "%06x;XX-%06d;A320;00;AIRBUS A-320 example;2010;Example Air %d\n", hex, i, i%5000)
		}
		b.Flush()
		w.Close()
	}()
	runtime.GC()
	var m runtime.MemStats
	var peak uint64
	blocks := 0
	sample := func(int64) {
		blocks++
		runtime.ReadMemStats(&m)
		if m.HeapAlloc > peak {
			peak = m.HeapAlloc
		}
	}
	part := filepath.Join(t.TempDir(), PartName)
	start := time.Now()
	o, err := Build(context.Background(), []Source{{"x", r}}, part, 0, 0, sample)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(part)
	t.Logf("%d entries in %v, %d blocks, heap peak %.1f MB, file %.1f MB",
		o.Entries, time.Since(start).Round(100*time.Millisecond), blocks, float64(peak)/(1<<20), float64(fi.Size())/(1<<20))
	if o.Entries != lines || peak > 40<<20 {
		t.Errorf("entries %d, heap peak %d bytes", o.Entries, peak)
	}
}

func TestBuildTwoSources(t *testing.T) {
	first := "f00001;XX-A;A320\nf00002;;;0000\nf00003;XX-C;C172\n"
	second := "f00001;YY-A;B738;0100;Boeing 737;;Op Two\nf00002;YY-B;PC12\nf00004;YY-D;E190\nbad\n"
	part := filepath.Join(t.TempDir(), PartName)
	o, err := Build(context.Background(), []Source{{"one.csv", strings.NewReader(first)}, {"two.csv", strings.NewReader(second)}},
		part, 99, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	l, err := Open(part)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if o.Entries != 4 || len(o.Sources) != 2 || o.Sources[0].Source != "one.csv" || o.Sources[1].Source != "two.csv" ||
		o.Sources[0].Read != 3 || o.Sources[1].Read != 4 || o.Sources[1].Skipped != 1 || o.TimeMs() != 99 {
		t.Errorf("origin: %+v", o)
	}
	if !reflect.DeepEqual(l.Origin(), o) {
		t.Errorf("stored %+v, built %+v", l.Origin(), o)
	}
	// the field of the first list wins, an empty field is filled from the second list,
	// a flag "yes" from any list counts
	e, _ := l.Lookup("f00001")
	if e.Registration != "XX-A" || e.TypeCode != "A320" || e.TypeDesc != "Boeing 737" || e.Operator != "Op Two" || !e.Interesting {
		t.Errorf("f00001: %+v", e)
	}
	if e, _ := l.Lookup("f00002"); e.Registration != "YY-B" || e.TypeCode != "PC12" {
		t.Errorf("f00002: %+v", e)
	}
	if _, ok := l.Lookup("f00004"); !ok {
		t.Error("f00004 from the second list missing")
	}
}

func TestBuildSecondSourceUnusableRemovesPart(t *testing.T) {
	dir := t.TempDir()
	part := filepath.Join(dir, PartName)
	_, err := Build(context.Background(), []Source{{"one.csv", strings.NewReader("f00001;XX-A\n")},
		{"two.csv", strings.NewReader("f00001;XX-A\nx\ny\n")}}, part, 0, 0, nil)
	if err == nil {
		t.Fatal("no error")
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// A list built by version 1.11.x (schema 1) still opens.
func TestOpenSchema1(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	db, err := openFile(path, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE list(hex TEXT PRIMARY KEY, registration TEXT NOT NULL, type_code TEXT NOT NULL, type_desc TEXT NOT NULL,
  operator TEXT NOT NULL, year INTEGER NOT NULL, military INTEGER NOT NULL, interesting INTEGER NOT NULL,
  pia INTEGER NOT NULL, ladd INTEGER NOT NULL) WITHOUT ROWID`,
		`CREATE TABLE meta(source TEXT NOT NULL, loaded_ms INTEGER NOT NULL, lines_read INTEGER NOT NULL,
  lines_accepted INTEGER NOT NULL, lines_skipped INTEGER NOT NULL, entries INTEGER NOT NULL)`,
		`INSERT INTO list VALUES('f00001','XX-A','A320','','',0,0,0,0,0)`,
		`INSERT INTO meta VALUES('http://example.com/a.csv',5,3,2,1,1)`,
		`PRAGMA user_version = 1`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	want := Origin{Sources: []SourceInfo{{Source: "http://example.com/a.csv", TimeMs: 5, Counts: Counts{3, 2, 1}}}, Entries: 1}
	if !reflect.DeepEqual(l.Origin(), want) {
		t.Errorf("origin %+v", l.Origin())
	}
	if e, ok := l.Lookup("f00001"); !ok || e.Registration != "XX-A" {
		t.Errorf("lookup %+v %v", e, ok)
	}
}
